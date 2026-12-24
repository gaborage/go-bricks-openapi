package analyzer

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// Named type resolution (CONTEXT.md, "Resolution"; docs/adr/0002). Each field
// is resolved once, at extraction, in the file that declares its struct: every
// named non-struct type of the module (local, or declared in another in-module
// package and resolved in that package) is substituted by what it stands for,
// at every depth, and every struct leaf becomes a ShapeRef that registration
// stamps with its final component name.

// maxNamedResolutionDepth bounds how many named types may be open at once in
// one field's resolution: nine, the hops followChain's `depth > 8`
// cap allows. A deeper chain is cut like a recursion.
const maxNamedResolutionDepth = 9

// Field fallback warnings. Each is raised at most once per field declaration.
// Every one opens with the field's declared type, as written, then names the
// named type where its resolution stopped and why.
const (
	marshalerFieldWarning = "field %s at %s has type %s: %s has its own %s method, which encoding/json uses instead of its " +
		"underlying type — emitting an untyped schema ({}); parameters are typed by kind and unaffected"
	recursiveFieldWarning = "field %s at %s has type %s: %s contains itself — the recursion is cut to an untyped schema ({})"
	depthCapFieldWarning  = "field %s at %s has type %s: its named types nest more than %d deep, so %s is cut to an untyped " +
		"schema ({}) as if it were recursive"
	unresolvableFieldWarning = "field %s at %s has type %s: %s resolves to no schema (a type from outside the module, " +
		"an in-module package whose buildable files all carry a build constraint " +
		"and whose first one by name has another package clause, or a name with no declaration in its package) — emitting an untyped object"
	definedOverQualifiedFieldWarning = "field %s at %s has type %s: %s is a defined type over %s, which resolves to no schema " +
		"(a defined type drops its target's methods, and a type from outside the module is not resolved) — emitting an untyped object"
	declsDisagreeFieldWarning = "field %s at %s has type %s: %s's build-tagged declarations disagree on shape (%s; build " +
		"constraints are not evaluated) — emitting an untyped object"
	untypedBuiltinFieldWarning = "field %s at %s has type %s, which holds the builtin %s, a Go type with no JSON schema " +
		"— emitting an untyped object"
	funcChanFieldWarning = "field %s at %s has type %s, which holds a %s, a Go type encoding/json cannot marshal " +
		"— emitting an untyped object"
	unregisteredRefFieldWarning = "field %s at %s has type %s: struct %s could not be registered as a component " +
		"— emitting an untyped object"
	unknownFieldPosition          = "unknown position"
	marshalerPromotedFieldWarning = "field %s at %s has type %s: %s has the %s method promoted from its embedded %s, which " +
		"encoding/json uses instead of its fields — emitting an untyped schema ({}); parameters are typed by kind and unaffected"
)

// The two causes a fallbackDeclsDisagree names (fieldFallback.detail), in the
// parenthetical of its field, payload and request warnings.
const (
	declsShapeCause = "no common container shape or scalar kind"
	declsClashCause = "they reach two structs of one name in different packages"
	// declsInterfaceCause: one declares an interface holding a marshal method,
	// another no interface or one with other marshal methods (#179).
	declsInterfaceCause = "not all of them declare an interface with the same marshal methods"
)

type resolveMode int

const (
	identityMode   resolveMode = iota // methods count: a direct use, an alias, a nested element
	underlyingMode                    // a defined type's underlying: methods are dropped
)

type fallbackKind int

const (
	fallbackNone fallbackKind = iota
	fallbackMarshaler
	fallbackRecursive
	fallbackDepthCap
	fallbackUnresolvable
	fallbackDefinedOverQualified
	fallbackDeclsDisagree
	fallbackUntypedBuiltin
	fallbackMarshalerPromoted
	fallbackGeneric
	fallbackFuncChan
)

// fieldFallback is the first fallback a field's resolution met.
type fieldFallback struct {
	kind     fallbackKind
	typeName string // the named type where resolution stopped
	// detail is the Marshaler method (fallbackMarshaler), the qualified
	// underlying (fallbackDefinedOverQualified), the builtin
	// (fallbackUntypedBuiltin), func or chan (fallbackFuncChan), the generic type of the Instantiation, as
	// written (fallbackGeneric, whose typeName is the whole Instantiation),
	// the cause the declarations disagree (fallbackDeclsDisagree:
	// declsShapeCause or declsClashCause), or instCutDetail on a
	// fallbackRecursive or fallbackDepthCap whose cut is an Instantiation
	// (issue 114), which a request keeps the generic request warning for.
	detail string
	// structCopies marks a fallbackDeclsDisagree whose declarations each
	// reach a struct, but not the same one (structCopiesVerdict): every build
	// binds a struct, so a request of the type is no F26 non-struct.
	structCopies bool
	// via is the embedded field a promoted Marshaler method comes through
	// (fallbackMarshalerPromoted), as written.
	via string
	// site is the file the Instantiation was written in (fallbackGeneric),
	// where its generic type is looked up.
	site *pkgFile
}

// resolveState is the state shared by one field's resolution.
type resolveState struct {
	param bool // path/query/header param: exempt from the Marshaler guard
	// inline is set only by resolveField, for a body field outside
	// requestParamFields, and by resolvePayload: their anonymous structs are
	// extracted and documented inline (resolveStruct). A quiet run, a
	// resolution that only classifies a type (marshalerNamed,
	// requestInstantiation), and requestParamFields, which discards a
	// Marshaler request's body fields, leave them unextracted.
	inline   bool
	depth    int                // registration depth of the struct declaring the field: an anonymous struct is extracted one deeper
	home     string             // the field's own package directory: display qualifies names declared elsewhere
	stack    []string           // typeKeys of the named types being resolved
	first    fieldFallback      // the first fallback noted, which picks the warning
	refSites map[string]pkgFile // ShapeRef leaf name -> file it was written in (registered there), first wins
	refDirs  map[string]string  // ShapeRef leaf name -> directory declaring the struct it reaches, recorded with refSites
	// openInsts maps the identity of each Instantiation on the stack to the
	// Instantiation as written where it was opened (resolveState.open).
	openInsts map[string]string
}

// note records fb unless an earlier fallback was already noted.
func (s *resolveState) note(fb fieldFallback) {
	if s.first.kind == fallbackNone {
		s.first = fb
	}
}

// cut reports whether key (a typeKey) must not be opened, and why:
// fallbackRecursive when it is already being resolved, fallbackDepthCap when
// maxNamedResolutionDepth names are open, else fallbackNone. It is checked
// before pushing.
func (s *resolveState) cut(key string) fallbackKind {
	if slices.Contains(s.stack, key) {
		return fallbackRecursive
	}
	if len(s.stack) >= maxNamedResolutionDepth {
		return fallbackDepthCap
	}
	return fallbackNone
}

// fieldSite is what registration needs from extraction, keyed by the field's
// Resolution root pointer in ProjectAnalyzer.fieldSites.
type fieldSite struct {
	loc      string             // fieldLoc(field), for the field's warnings
	declared string             // the field's type as written, for the field's warnings
	refSites map[string]pkgFile // from resolveState.refSites
	refDirs  map[string]string  // from resolveState.refDirs, which an enclosing anonymous struct folds (foldInlineRefSites)
	first    fieldFallback      // from resolveState.first, warned once the field survives the merge
}

// resolveCtx is the file a type expression was written in plus the shared
// per-field resolution state.
type resolveCtx struct {
	file *ast.File
	path string
	// definer is the defined type whose underlying chain is being resolved,
	// so a chain that ends in an unresolvable qualified type names it rather
	// than an alias met on the way. resolveDecl sets it on entering a defined
	// declaration in identity mode, the only way into a noted underlying chain
	// (the quiet Marshaler run's notes are discarded); a stale value under a
	// composite is overwritten there before any underlying chain can note it.
	definer string
	// byteElem is set while a slice's element is resolved: a byte-kind
	// Marshaler type with only decode-side methods is then a plain byte, so
	// the slice stays base64 (#97). Pointer, array and map nodes clear it.
	byteElem bool
	// ptrElem is set while a pointer's element is resolved, and kept through
	// a named type's declarations (an alias of a well-known type, *BI): the
	// element is then addressable, so a well-known type whose encode-side
	// methods are all on the pointer (math/big's Int, Float and Rat) is
	// written through them (pointerOnlyWellKnownLeaf). Slice, array and map
	// nodes clear it.
	ptrElem bool
	// env binds the type parameters of the generic declaration being
	// resolved to an Instantiation's arguments (issue 114); nil outside one.
	// resolveDecl clears it on entering any other declaration.
	env typeEnv
	st  *resolveState
}

// pkgFile is one parsed file of a package and its path.
type pkgFile struct {
	file *ast.File
	path string
}

// typeDecl is one declaration of a local named type and the file declaring it.
type typeDecl struct {
	spec *ast.TypeSpec
	file *ast.File
	path string
}

func newResolveCtx(file *ast.File, path string, param bool) resolveCtx {
	return resolveCtx{file: file, path: path, st: &resolveState{
		param: param, home: filepath.Dir(path), refSites: map[string]pkgFile{}, refDirs: map[string]string{},
	}}
}

// typeKey identifies name declared in c's package: the directory keeps a
// local Tags apart from another package's Tags on the recursion stack.
func (c resolveCtx) typeKey(name string) string {
	return typeKeyOf(c.path, name)
}

// typeKeyOf identifies name declared in the package of the file at path: its
// directory plus the name.
func typeKeyOf(path, name string) string {
	return filepath.Dir(path) + "\x00" + name
}

// display is name as a warning shows it: bare in the field's own package,
// qualified by its package clause in any other.
func (c resolveCtx) display(name string) string {
	if filepath.Dir(c.path) == c.st.home {
		return name
	}
	return c.file.Name.Name + "." + name
}

// in is c with the same state, resolving in another file.
func (c resolveCtx) in(file *ast.File, path string) resolveCtx {
	c.file, c.path = file, path
	return c
}

// quiet is c with a private copy of the state: what it notes and the ref
// sites it records are discarded. The stack is cloned so the quiet run's
// pushes cannot overwrite the caller's backing array. The isolation is
// required: marshalerLeaf notes the Marshaler fallback after its quiet run of
// the type's underlying form, so a note from that run (a defined type over
// an unresolvable qualified type, or a recursion cut) must not become the
// field's warning. Nothing descends into a Marshaler's Elem, so the
// discarded ref sites register nothing, and no anonymous struct is extracted
// in it (inline is not copied): extracting one would raise extraction-time
// warnings for a type documented as {}.
func (c resolveCtx) quiet() resolveCtx {
	c.st = &resolveState{
		param: c.st.param, home: c.st.home, stack: slices.Clone(c.st.stack), refSites: map[string]pkgFile{}, refDirs: map[string]string{},
		openInsts: maps.Clone(c.st.openInsts),
	}
	return c
}

// recordRef notes the file a ShapeRef leaf's name was written in, so the leaf
// registers against that file's imports and declarations, and dir, the
// directory declaring the struct the name reaches (through any alias or
// defined type), so resolveEachDecl can tell one name bound to two structs
// apart from one struct reached twice.
func (c resolveCtx) recordRef(name, dir string) {
	if _, seen := c.st.refSites[name]; !seen {
		c.st.refSites[name] = pkgFile{file: c.file, path: c.path}
		c.st.refDirs[name] = dir
	}
}

// resolveField stamps f's Resolution and records its site: where its ref
// leaves register and the fallback it noted. extractStructFields calls it
// only for a field that survives dropDominatedFields and dropDuplicateParams.
// It raises no warning: registerStructAt warns once the field list is final
// (warnResolvedField). A json:"-" body field is skipped. depth is the
// registration depth of the struct declaring the field, which an anonymous
// struct in a body field's type shares; while requestParamFields reads a
// Marshaler request (quietEmbeds), none is extracted. env binds the type
// parameters of the generic struct declaring the field (nil for any other).
func (a *ProjectAnalyzer) resolveField(f *models.FieldInfo, field *ast.Field, astFile *ast.File, filePath string, depth int, env typeEnv) {
	if isJSONExcluded(f) {
		return
	}
	c := newResolveCtx(astFile, filePath, f.ParamType != "")
	c.env = env
	c.st.inline, c.st.depth = f.ParamType == "" && !a.quietEmbeds, depth
	r := a.resolveShape(f.Shape, c)
	if f.ParamType != "" && a.paramBindsText(f.Shape, &r, f.ParamType, c) {
		// The parameter travels as one text value, so nothing its type is
		// made of registers or warns.
		r = textParamShape(r)
		c.st.first, c.st.refSites, c.st.refDirs = fieldFallback{}, map[string]pkgFile{}, map[string]string{}
	}
	f.Resolution = &r
	a.fieldSites[f.Resolution] = fieldSite{
		loc: a.fieldLoc(field), declared: types.ExprString(field.Type), refSites: c.st.refSites, refDirs: c.st.refDirs, first: c.st.first,
	}
}

// warnResolvedField raises a resolved field's one warning, from the site
// resolveField recorded: the uintptr one when any leaf is a uintptr (it
// outranks every fallback), else the first fallback's. A field with no site
// (json:"-", or hand-built) never warns. Then the fields of the anonymous
// structs it holds warn as fields (warnInlineFields).
func (a *ProjectAnalyzer) warnResolvedField(f *models.FieldInfo) {
	if f.Resolution == nil {
		return
	}
	if site, ok := a.fieldSites[f.Resolution]; ok {
		if holdsUintptr(f.Resolution) {
			a.warnUintptrField(f, site.loc)
		} else {
			a.warnFieldFallback(f, &site)
		}
	}
	a.warnInlineFields(f.Resolution)
}

// resolveShape resolves every named leaf of s. Container nodes are copied
// fresh (registration mutates leaves in place); a map's Key is kept as is.
func (a *ProjectAnalyzer) resolveShape(s models.TypeShape, c resolveCtx) models.TypeShape {
	switch s.Kind {
	case models.ShapePointer, models.ShapeArray, models.ShapeMap:
		c.byteElem = false
		c.ptrElem = s.Kind == models.ShapePointer
		s.Elem = a.resolveElem(s.Elem, c)
	case models.ShapeSlice:
		c.ptrElem = false
		s.Elem = a.resolveSliceElem(s.Elem, c)
	case models.ShapeNamed:
		return a.resolveNamed(s, c)
	case models.ShapePrimitive:
		noteUntypedBuiltin(s.Name, c)
	case models.ShapeInstantiation:
		return a.resolveInstantiation(s, c)
	case models.ShapeStruct:
		return a.resolveStruct(s, c)
	default:
		noteFuncChan(s, c)
	}
	return s
}

// noteFuncChan notes a func or chan leaf (ShapeUnknown named UnknownFunc or
// UnknownChan), which encoding/json cannot marshal. Any other unmodelled leaf
// notes nothing.
func noteFuncChan(s models.TypeShape, c resolveCtx) {
	if s.Kind == models.ShapeUnknown && (s.Name == models.UnknownFunc || s.Name == models.UnknownChan) {
		c.st.note(fieldFallback{kind: fallbackFuncChan, typeName: s.Name, detail: s.Name})
	}
}

// noteInstantiation notes an Instantiation whose generic type the tool
// cannot read (outside the module, undeclared, or with another number of
// type parameters), so it is not resolved, with the file it was written in.
func noteInstantiation(inst *models.Instantiation, c resolveCtx) {
	if inst != nil {
		c.st.note(fieldFallback{kind: fallbackGeneric, typeName: inst.Written, detail: inst.Base, site: &pkgFile{file: c.file, path: c.path}})
	}
}

// resolveElem resolves a container element into a freshly allocated node.
func (a *ProjectAnalyzer) resolveElem(e *models.TypeShape, c resolveCtx) *models.TypeShape {
	if e == nil {
		return nil
	}
	r := a.resolveShape(*e, c)
	return &r
}

// noteUntypedBuiltin notes a builtin with no JSON schema (error, complex64,
// complex128: models.UntypedBuiltinNames).
func noteUntypedBuiltin(name string, c resolveCtx) {
	if models.UntypedBuiltinNames[name] {
		c.st.note(fieldFallback{kind: fallbackUntypedBuiltin, typeName: name, detail: name})
	}
}

// resolveSliceElem resolves a slice element with byteElem set, so the
// byte-slice rule (#97) is decided where the element's methods are known.
func (a *ProjectAnalyzer) resolveSliceElem(e *models.TypeShape, c resolveCtx) *models.TypeShape {
	c.byteElem = true
	return a.resolveElem(e, c)
}

// isBytePrimitive reports whether s is the builtin byte or uint8.
func isBytePrimitive(s *models.TypeShape) bool {
	return s != nil && s.Kind == models.ShapePrimitive && (s.Name == goTypeByte || s.Name == goTypeUint8)
}

// resolveQualified resolves a qualified leaf (q.T): an in-module struct is a
// ref, a well-known type is resolved by wellKnownLeaf, spelled as the tables
// spell it (wellKnownName: t.Time under t "time" is time.Time), an in-module
// named type resolves in its declaring package (inModuleTypeSite), and
// anything else is unresolvable (it emits object).
func (a *ProjectAnalyzer) resolveQualified(leaf models.TypeShape, c resolveCtx) models.TypeShape {
	if q, ok := a.resolveQualifiedStruct(leaf.Name, c.file); ok {
		if r, isMarshaler := a.structMarshalerLeaf(q.typeName, c.in(q.file, q.filePath), identityMode); isMarshaler {
			return r
		}
		c.recordRef(leaf.Name, filepath.Dir(q.filePath))
		return models.TypeShape{Kind: models.ShapeRef, Name: leaf.Name}
	}
	if name, ok := a.wellKnownName(leaf.Name, c.file); ok {
		return wellKnownLeaf(name, c)
	}
	if site, name, ok := a.inModuleTypeSite(leaf.Name, c.file); ok {
		return a.resolveLocal(models.TypeShape{Kind: models.ShapeNamed, Name: name}, c.in(site.file, site.path), identityMode)
	}
	c.st.note(fieldFallback{kind: fallbackUnresolvable, typeName: leaf.Name})
	return leaf
}

// wellKnownLeaf resolves the well-known type name: a kind-backed type is its
// builtin, a named []byte its byte slice, a type written through
// pointer-only methods at a value position a Marshaler leaf
// (pointerOnlyWellKnownLeaf), and any other a named leaf the generator types
// from its table.
func wellKnownLeaf(name string, c resolveCtx) models.TypeShape {
	if b, kindBacked := knownUnderlyingBuiltins[name]; kindBacked {
		return models.TypeShape{Kind: models.ShapePrimitive, Name: b}
	}
	if knownByteSlices[name] {
		return byteSliceShape()
	}
	if r, ok := pointerOnlyWellKnownLeaf(name, c); ok {
		return r
	}
	return models.TypeShape{Kind: models.ShapeNamed, Name: name}
}

// pointerOnlyWellKnownLeaf resolves a well-known type with an encode-side
// method only on the pointer (wellKnownMethodSets: math/big's Int, Float and
// Rat) in a body position that is no pointer's element: a noted Marshaler
// leaf ({}), since encoding/json skips such a method on a value it cannot
// address (a map value, a payload returned by value) and writes the
// struct's unexported fields as {}. ok is false for any other type, for a
// pointer's element (c.ptrElem), which is always addressable and keeps the
// well-known leaf (ADR 0002's table-entry exception), and for a parameter,
// which go-bricks binds by kind and the binder judges (issue 121).
func pointerOnlyWellKnownLeaf(name string, c resolveCtx) (models.TypeShape, bool) {
	if c.st.param || c.ptrElem {
		return models.TypeShape{}, false
	}
	m, fb := wellKnownMethodSet(name, name).marshaler(name)
	if m.ptrEncode() == "" {
		return models.TypeShape{}, false
	}
	c.st.note(fb)
	return models.TypeShape{Kind: models.ShapeMarshaler, Name: name}, true
}

// wellKnownName returns the key of the well-known tables that qualified (q.T,
// as written in file) names, through the import q denotes (fileImports). An
// in-module package names no key, whatever its name, so the caller resolves
// its type from source. A package owning keys of the tables
// (wellKnownPackages) names its package name joined to T, under an alias too.
// Any other package, or a qualifier no import binds, names the spelling as
// written, so a drop-in package re-exporting a well-known type through a type
// alias (another json package's json.Number) is still read as that type. ok
// reports whether the key is one of the tables' (time.Location is not).
func (a *ProjectAnalyzer) wellKnownName(qualified string, file *ast.File) (string, bool) {
	qual, name, _ := strings.Cut(qualified, ".")
	key := qualified
	if path, ok := a.fileImports(file)[qual]; ok {
		if _, inModule := a.inModuleDir(path); inModule {
			return "", false
		}
		if pkg, owner := wellKnownPackages[path]; owner {
			key = pkg + "." + name
		}
	}
	return key, spelledLikeWellKnown(key)
}

// spelledLikeWellKnown reports whether name is a key of the well-known tables:
// models.WellKnownTypeNames, knownUnderlyingBuiltins or knownByteSlices, which
// together hold every key of wellKnownMethodSets and kindBackedUnderlying.
func spelledLikeWellKnown(name string) bool {
	_, kindBacked := knownUnderlyingBuiltins[name]
	return kindBacked || knownByteSlices[name] || models.WellKnownTypeNames[name]
}

// inModuleTypeSite finds the declaring file of a qualified named type
// (q.T) in another package of the module: q maps through file's imports to an
// in-module directory, and the first file in sorted path order that declares
// T, among files of the imported package (those sharing importableClause's
// clause), is the site. ok is false for stdlib and third-party packages, an
// unknown qualifier, an unreadable directory, a directory with no importable
// file, or a name the package does not declare.
func (a *ProjectAnalyzer) inModuleTypeSite(qualified string, file *ast.File) (site pkgFile, name string, ok bool) {
	// Callers pass dotted names only; an undotted one maps to no import.
	qual, name, _ := strings.Cut(qualified, ".")
	dir, ok := a.inModuleDir(a.fileImports(file)[qual])
	if !ok {
		return pkgFile{}, "", false
	}
	files, err := a.parsePackageDir(dir)
	if err != nil {
		return pkgFile{}, "", false
	}
	clause, ok := importableClause(files)
	if !ok {
		return pkgFile{}, "", false
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if f := files[p]; f.Name.Name == clause && typeSpecInFile(f, name) != nil {
			return pkgFile{file: f, path: p}, name, true
		}
	}
	return pkgFile{}, "", false
}

// importableClause returns the package clause of the package a directory's
// files build (packageClause, without its certainty). ok is false when no
// file qualifies.
func importableClause(files map[string]*ast.File) (string, bool) {
	clause, ok, _ := packageClause(files)
	return clause, ok
}

// packageClause returns the package clause of the package a directory's files
// build. Files the go command never builds into an importable package
// (neverImportable) are skipped. Of the rest, a file with no build constraint
// (no //go:build line and no GOOS/GOARCH file-name suffix, osArchSuffixed) is
// in every build, so on valid code its clause is the package's: the first
// such file in sorted path order names it, and sure is true. When every
// remaining file is constrained, the first that is not build-ignored names it
// (a //go:build ignore generator or tool, whatever its clause, never does),
// and sure is false: a file of another clause under a constraint other than
// ignore (//go:build tools) may have been taken for the package. ok is false
// when no file qualifies.
func packageClause(files map[string]*ast.File) (clause string, ok, sure bool) {
	for _, p := range slices.Sorted(maps.Keys(files)) {
		f := files[p]
		if neverImportable(p, f) {
			continue
		}
		if fileBuildConstraint(f) == nil && !osArchSuffixed(filepath.Base(p)) {
			return f.Name.Name, true, true
		}
		if !ok && !buildIgnored(f) {
			clause, ok = f.Name.Name, true
		}
	}
	return clause, ok, false
}

// documentationPackageName is the package clause go/build never builds,
// whatever the tags: a file declaring it documents a directory and is no
// part of its package.
const documentationPackageName = "documentation"

// neverImportable reports whether the go command never builds the file at
// path into an importable package, whatever the tags: package main, package
// documentation, or a file whose name starts with _ or . (go/build skips
// both as editor or temporary files).
func neverImportable(path string, f *ast.File) bool {
	base := filepath.Base(path)
	return f.Name.Name == mainPackageName || f.Name.Name == documentationPackageName ||
		strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".")
}

// knownOS and knownArch are go/build's GOOS and GOARCH values for file-name
// matching (internal/syslist, which is not importable): past, present and
// future ports, never removed. unix is a build tag only, not a file suffix.
var (
	knownOS = map[string]bool{
		"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true, "hurd": true,
		"illumos": true, "ios": true, "js": true, "linux": true, "nacl": true, "netbsd": true,
		"openbsd": true, "plan9": true, "solaris": true, "wasip1": true, "windows": true, "zos": true,
	}
	knownArch = map[string]bool{
		"386": true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true, "arm64": true,
		"arm64be": true, "loong64": true, "mips": true, "mipsle": true, "mips64": true, "mips64le": true,
		"mips64p32": true, "mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true, "riscv": true,
		"riscv64": true, "s390": true, "s390x": true, "sparc": true, "sparc64": true, "wasm": true,
	}
)

// osArchSuffixed reports whether the file name base carries go/build's
// implicit build constraint (goodOSArchFile): cut at its first dot and with a
// trailing _test element dropped, the element after its last underscore is a
// known GOOS or GOARCH (x_linux.go, x_amd64.go, x_linux_amd64.go,
// x_windows_test.pb.go; not linux.go or x_unix.go). Only its presence is read,
// never which platforms it selects. parsePackageDir skips only names ending in
// _test.go, so it does read a name such as x_windows_test.pb.go, which
// go/build constrains.
func osArchSuffixed(base string) bool {
	name, _, _ := strings.Cut(base, ".")
	name = strings.TrimSuffix(name, "_test")
	i := strings.LastIndex(name, "_")
	if i < 0 {
		return false
	}
	suffix := name[i+1:]
	return knownOS[suffix] || knownArch[suffix]
}

// inPackage reports whether resolveQualifiedStruct searches the file at path
// for a struct of the package packageClause named. A file of that clause is
// always searched. When the clause is sure (an unconstrained file named it),
// no other file is. When it is not, any other file the go command can build
// (not neverImportable, not build-ignored) is searched too: a sorted-first
// file of another clause under a constraint other than ignore may have named
// the package.
func inPackage(path string, f *ast.File, clause string, sure bool) bool {
	if f.Name.Name == clause {
		return true
	}
	return !sure && !neverImportable(path, f) && !buildIgnored(f)
}

// buildExcluded reports whether no build compiles the file at path, whatever
// its other tags: go/build skips a name starting with _ or . (editor and
// temporary files), and a //go:build ignore file (buildIgnored). Unlike
// neverImportable it says nothing about the package clause, so the files of
// package main are not excluded.
func buildExcluded(path string, f *ast.File) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") || buildIgnored(f)
}

// buildIgnored reports whether f's build constraint requires the ignore tag:
// it holds with every tag set, but not once ignore alone is unset. Other
// constraints are not evaluated (a //go:build !linux file is not ignored).
func buildIgnored(f *ast.File) bool {
	x := fileBuildConstraint(f)
	if x == nil {
		return false
	}
	return x.Eval(func(string) bool { return true }) && !x.Eval(func(tag string) bool { return tag != buildIgnoreTag })
}

// fileBuildConstraint returns the first //go:build (or // +build) line before
// f's package clause, parsed, or nil when there is none or it does not parse.
func fileBuildConstraint(f *ast.File) constraint.Expr {
	for _, g := range f.Comments {
		if g.Pos() >= f.Package {
			return nil
		}
		for _, c := range g.List {
			if constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text) {
				x, err := constraint.Parse(c.Text)
				if err != nil {
					return nil
				}
				return x
			}
		}
	}
	return nil
}

// resolveLocal resolves a named type declared in c's package (the field's
// own, or the package inModuleTypeSite found). Outside a parameter, a name
// whose build-tagged declarations disagree on an interface's marshal methods
// is an untyped object, noted (interfaceCopiesFallback). A struct (or a chain ending at
// one) is a ref, recorded with the directory of the struct the chain reaches,
// which may be another package's; a non-param name whose chain ends at an
// interface declaring one of the seven methods is a leaf of its method set
// (interfaceMarshalerLeaf); a name already open, or one past the depth cap,
// is cut; in identity mode a non-param Marshaler type is a Marshaler leaf
// (marshalerLeaf); anything else resolves through its declarations.
func (a *ProjectAnalyzer) resolveLocal(leaf models.TypeShape, c resolveCtx, mode resolveMode) models.TypeShape {
	name := leaf.Name
	if r, disagree := a.interfaceCopiesFallback(name, c); disagree {
		return r
	}
	if _, _, _, structPath, ok := a.resolveTypeSpecChain(c.file, c.path, name); ok {
		if r, isMarshaler := a.structMarshalerLeaf(name, c, mode); isMarshaler {
			return r
		}
		c.recordRef(name, filepath.Dir(structPath))
		return models.TypeShape{Kind: models.ShapeRef, Name: name}
	}
	if r, isMarshaler := a.interfaceMarshalerLeaf(name, c, mode); isMarshaler {
		return r
	}
	if why := c.st.cut(c.typeKey(name)); why != fallbackNone {
		c.st.note(fieldFallback{kind: why, typeName: c.display(name)})
		return models.TypeShape{Kind: models.ShapeRecursive, Name: name}
	}
	decls := a.localTypeDecls(name, c.file, c.path)
	if len(decls) == 0 {
		c.st.note(fieldFallback{kind: fallbackUnresolvable, typeName: c.display(name)})
		return leaf
	}
	if mode == identityMode && !c.st.param {
		if m := a.marshalerSet(name, c); m.found() {
			return a.marshalerLeaf(name, decls, c, m)
		}
	}
	return a.resolveDecls(name, decls, c, mode)
}

// marshalerLeaf resolves name, a Marshaler type with methods m met in
// identity mode: a Marshaler leaf over its quietly resolved underlying type,
// noted, except as a slice element (c.byteElem) of a byte-kind type with only
// decode-side methods, which is that plain byte, unnoted, so the slice stays
// base64 (#97). The rule is decided here, in the declaring package's context,
// because only here are the type's own methods known. A leaf whose type has a
// Stated schema (#117) carries it and is not noted.
func (a *ProjectAnalyzer) marshalerLeaf(name string, decls []typeDecl, c resolveCtx, m marshalerMethods) models.TypeShape {
	stated := a.statedSchema(c.typeKey(name))
	if m.textBothWays() {
		return models.TypeShape{Kind: models.ShapeText, Name: name, Stated: stated}
	}
	under := a.resolveDecls(name, decls, c.quiet(), underlyingMode)
	if c.byteElem && !m.encode && isBytePrimitive(&under) {
		return under
	}
	if stated == nil {
		c.st.note(fieldFallback{kind: fallbackMarshaler, typeName: c.display(name), detail: m.first})
	}
	return models.TypeShape{Kind: models.ShapeMarshaler, Name: name, Elem: &under, Stated: stated}
}

// interfaceMarshalerLeaf resolves name when its chain of named types ends at
// an interface literal (endsAtInterface) whose method set (methodSetOf: its
// declared and embedded methods) holds one of the seven methods, as
// structMarshalerLeaf does a struct's (#179); else ok is false. A defined type
// over an interface keeps the interface's methods, so mode drops nothing
// here. encoding/json v1 picks a field's encoder from the static interface
// type, so the leaf follows the interface's methods, not the held value's.
func (a *ProjectAnalyzer) interfaceMarshalerLeaf(name string, c resolveCtx, mode resolveMode) (models.TypeShape, bool) {
	if c.st.param || !a.endsAtInterface(c.file, c.path, name, 0) {
		return models.TypeShape{}, false
	}
	return a.structMarshalerLeaf(name, c, mode)
}

// endsAtInterface reports whether name, declared in file's package, is an
// interface literal or a chain of local or in-module qualified named types
// ending at one, within followChain's depth cap.
func (a *ProjectAnalyzer) endsAtInterface(file *ast.File, path, name string, depth int) bool {
	if depth >= maxNamedResolutionDepth {
		return false
	}
	ts, tsFile, tsPath, ok := a.resolveLocalTypeSpec(file, path, name)
	return ok && a.specEndsAtInterface(ts, tsFile, tsPath, depth)
}

// specEndsAtInterface is endsAtInterface for one declaration, ts in file.
// A name further down the chain is read through its first declaration:
// when that name's build-tagged copies disagree, its own resolution notes it
// (interfaceCopiesFallback) and its method set is empty
// (interfaceCopiesDisagree), whatever the file order.
func (a *ProjectAnalyzer) specEndsAtInterface(ts *ast.TypeSpec, file *ast.File, path string, depth int) bool {
	switch t := ast.Unparen(ts.Type).(type) {
	case *ast.InterfaceType:
		return true
	case *ast.Ident:
		return a.endsAtInterface(file, path, t.Name, depth+1)
	case *ast.SelectorExpr:
		site, target, inModule := a.inModuleTypeSite(a.typeShape(t).Name, file)
		return inModule && a.endsAtInterface(site.file, site.path, target, depth+1)
	default:
		return false
	}
}

// interfaceCopiesFallback resolves name, outside a parameter, when its
// build-tagged declarations disagree on an interface's marshal methods
// (interfaceCopiesDisagree): one declaring an interface that holds one of
// the seven methods beside one that is no interface or holds other ones.
// Which applies depends on the build, so name is an untyped object, noted
// as a disagreement, in either file order (#179). So is a name whose chain
// of aliases and defined types reaches such a name (type A = BT, type D BT),
// the warning naming the one whose copies disagree: otherwise the chain
// would accept BT's struct copy and A would get a component. A parameter is
// bound by kind and never reads the methods, so it resolves as before.
func (a *ProjectAnalyzer) interfaceCopiesFallback(name string, c resolveCtx) (models.TypeShape, bool) {
	if c.st.param {
		return models.TypeShape{}, false
	}
	at, atCtx, disagree := a.chainCopiesDisagree(name, c, 0)
	if !disagree {
		return models.TypeShape{}, false
	}
	c.st.note(fieldFallback{kind: fallbackDeclsDisagree, typeName: atCtx.display(at), detail: declsInterfaceCause})
	return models.TypeShape{Kind: models.ShapeNamed, Name: name}, true
}

// chainCopiesDisagree returns the first name on name's chain of local and
// in-module qualified named types (name itself, then each declaration's
// right-hand side, within the depth cap) whose build-tagged copies disagree
// on an interface's marshal methods (interfaceCopiesDisagree), with the
// context declaring it.
func (a *ProjectAnalyzer) chainCopiesDisagree(name string, c resolveCtx, depth int) (string, resolveCtx, bool) {
	if depth >= maxNamedResolutionDepth {
		return "", c, false
	}
	if a.interfaceCopiesDisagree(name, c, nil) {
		return name, c, true
	}
	ts, file, path, ok := a.resolveLocalTypeSpec(c.file, c.path, name)
	if !ok {
		return "", c, false
	}
	switch t := ast.Unparen(ts.Type).(type) {
	case *ast.Ident:
		return a.chainCopiesDisagree(t.Name, c.in(file, path), depth+1)
	case *ast.SelectorExpr:
		site, target, inModule := a.inModuleTypeSite(a.typeShape(t).Name, file)
		if !inModule {
			return "", c, false
		}
		return a.chainCopiesDisagree(target, c.in(site.file, site.path), depth+1)
	default:
		return "", c, false
	}
}

// structMarshalerLeaf resolves name, a named type whose chain ends at a
// struct (or, through interfaceMarshalerLeaf, at an interface), in a body
// position: a text leaf when its method set (declared and
// promoted: methodSetOf) makes it a string both ways, a noted Marshaler leaf
// when it holds any other of the seven methods, else ok is false and it stays
// a ref. In underlying mode name's declared methods are dropped. A parameter
// is bound by kind, so it is never a Marshaler leaf. In identity mode the
// leaf carries the Stated schema (#117) of the type declaring its first
// method, an alias's target included, or else of name itself (a struct
// promoting the method takes its own directive, never its embed's); a defined
// type, resolved in underlying mode, inherits none.
func (a *ProjectAnalyzer) structMarshalerLeaf(name string, c resolveCtx, mode resolveMode) (models.TypeShape, bool) {
	if c.st.param {
		return models.TypeShape{}, false
	}
	m, fb := a.methodSetOf(name, c, mode == identityMode, nil).marshaler(c.display(name))
	if !m.found() {
		return models.TypeShape{}, false
	}
	var stated *models.StatedSchema
	if mode == identityMode {
		stated = a.statedSchema(cmp.Or(m.owner, c.typeKey(name)))
	}
	return methodSetLeaf(m, fb, name, stated, c), true
}

// methodSetLeaf is the leaf of a struct whose method set holds m (found): a
// text leaf named name when m makes the struct a string both ways, else a
// Marshaler leaf, noting fb unless stated, the struct's Stated schema, is set.
func methodSetLeaf(m marshalerMethods, fb fieldFallback, name string, stated *models.StatedSchema, c resolveCtx) models.TypeShape {
	if m.textBothWays() {
		return models.TypeShape{Kind: models.ShapeText, Name: name, Stated: stated}
	}
	if stated == nil {
		c.st.note(fb)
	}
	return models.TypeShape{Kind: models.ShapeMarshaler, Name: name, Stated: stated}
}

// resolveDecls resolves every declaration of name with name open, then merges
// the build-tagged variants: leaf by leaf, else the first scalar's kind, else
// name is unresolvable (a lone declaration that resolves always merges).
// Variants that reach two structs of one short name in different directories
// (type W dw.Items beside type W lx.Items) never merge leaf by leaf: their
// equal ref names would document one struct for both. Variants that each
// reach a struct, but not the same one (structCopiesDisagree: type W dw.Item
// beside type W lx.Item), disagree before any is resolved, the cause taken
// from the structs they reach. The disagreement's cause is noted with it: a
// clash when the shapes merge but a ref name reaches two directories, else
// the shapes.
func (a *ProjectAnalyzer) resolveDecls(name string, decls []typeDecl, c resolveCtx, mode resolveMode) models.TypeShape {
	if cause, disagree := a.structCopiesDisagree(decls, 0); disagree {
		c.st.note(fieldFallback{kind: fallbackDeclsDisagree, typeName: c.display(name), detail: cause, structCopies: true})
		return models.TypeShape{Kind: models.ShapeNamed, Name: name}
	}
	c.st.stack = append(c.st.stack, c.typeKey(name))
	defer func() { c.st.stack = c.st.stack[:len(c.st.stack)-1] }()
	results, clashed := a.resolveEachDecl(name, decls, c, mode)
	merged, ok := mergeDecls(results)
	if ok && !clashed {
		return merged
	}
	if kind := firstScalarKind(results); kind != "" {
		return models.TypeShape{Kind: models.ShapeKindOnly, Name: kind}
	}
	cause := declsShapeCause
	if ok {
		cause = declsClashCause
	}
	c.st.note(fieldFallback{kind: fallbackDeclsDisagree, typeName: c.display(name), detail: cause})
	return models.TypeShape{Kind: models.ShapeNamed, Name: name}
}

// declsCause is the parenthetical cause of fb, a fallbackDeclsDisagree:
// its detail, else the shapes.
func declsCause(fb fieldFallback) string {
	return cmp.Or(fb.detail, declsShapeCause)
}

// resolveEachDecl resolves each declaration of name with ref sites of its
// own, then folds them into c's, first wins. clashed reports a ref name two
// declarations recorded with different declaring directories: one name, two
// types, whether reached through two qualifiers (dw.Items, lx.Items) or one
// qualifier imported from two packages. A field has a single leaf path, so
// only sibling declarations can clash, and each clash is seen by the
// innermost type whose declarations diverge.
func (a *ProjectAnalyzer) resolveEachDecl(name string, decls []typeDecl, c resolveCtx, mode resolveMode) (results []models.TypeShape, clashed bool) {
	outerSites, outerDirs := c.st.refSites, c.st.refDirs
	defer func() { c.st.refSites, c.st.refDirs = outerSites, outerDirs }()
	results = make([]models.TypeShape, 0, len(decls))
	for _, d := range decls {
		c.st.refSites, c.st.refDirs = map[string]pkgFile{}, map[string]string{}
		results = append(results, a.resolveDecl(name, d, c, mode))
		clashed = foldRefSites(outerSites, outerDirs, c.st.refSites, c.st.refDirs) || clashed
	}
	return results, clashed
}

// foldRefSites adds the ref sites and declaring directories one declaration
// recorded (sites, dirs) that intoSites and intoDirs miss, reporting whether
// a name both hold has different declaring directories. recordRef writes
// both maps together, so they share their keys.
func foldRefSites(intoSites map[string]pkgFile, intoDirs map[string]string, sites map[string]pkgFile, dirs map[string]string) (clashed bool) {
	for name, dir := range dirs {
		prev, ok := intoDirs[name]
		if !ok {
			intoSites[name], intoDirs[name] = sites[name], dir
			continue
		}
		clashed = clashed || prev != dir
	}
	return clashed
}

// resolveDecl resolves one declaration in its own file. In identity mode an
// alias is its target, methods included; a defined type (or any declaration
// in underlying mode) is its target's underlying type, and a defined type
// met in identity mode opens a new underlying chain it is the definer of.
func (a *ProjectAnalyzer) resolveDecl(name string, d typeDecl, c resolveCtx, mode resolveMode) models.TypeShape {
	dc := c.in(d.file, d.path)
	dc.env = nil // a type parameter is bound only inside its own declaration
	if mode == identityMode {
		if d.spec.Assign.IsValid() {
			return a.resolveShape(a.typeShape(d.spec.Type), dc)
		}
		dc.definer = dc.display(name)
	}
	return a.resolveUnderlying(name, d.spec.Type, dc)
}

// resolveUnderlying resolves the underlying type of name's declaration rhs:
// a builtin or composite as written (nested leaves keep identity mode), a
// local name by its own underlying (dropping its methods), and a qualified
// name when kind-backed (through c's file's imports) or declared in another
// package of the module (by its own underlying, dropping its methods) — any
// other qualified underlying (time.Time, uuid.UUID, decimal.Decimal) leaves
// name unresolvable, noted against the chain's definer (name itself when
// resolution started in underlying mode).
func (a *ProjectAnalyzer) resolveUnderlying(name string, rhs ast.Expr, c resolveCtx) models.TypeShape {
	s := a.typeShape(rhs)
	if s.Kind == models.ShapeInstantiation {
		return a.underlyingInstantiation(s, c)
	}
	if s.Kind != models.ShapeNamed {
		return a.resolveShape(s, c)
	}
	if !strings.Contains(s.Name, ".") {
		return a.resolveLocal(s, c, underlyingMode)
	}
	if u, ok := a.kindBackedUnderlying(s.Name, c.file); ok {
		return u
	}
	if site, target, ok := a.inModuleTypeSite(s.Name, c.file); ok {
		return a.resolveLocal(models.TypeShape{Kind: models.ShapeNamed, Name: target}, c.in(site.file, site.path), underlyingMode)
	}
	definer := c.definer
	if definer == "" {
		definer = c.display(name)
	}
	c.st.note(fieldFallback{kind: fallbackDefinedOverQualified, typeName: definer, detail: s.Name})
	return models.TypeShape{Kind: models.ShapeNamed, Name: name}
}

// kindBackedUnderlying returns the underlying type of a qualified well-known
// type a defined chain may end in, written in file (wellKnownName): the
// knownUnderlyingBuiltins, knownByteSlices (net.HardwareAddr, net.IPMask:
// []byte), plus json.RawMessage and net.IP ([]byte) and json.Number (string). The last three apply only at the end of a defined
// chain, which drops their methods; used directly they stay well-known
// leaves. The netip structs have no kind to fall back to: a defined type over
// one keeps the defined-type warning.
func (a *ProjectAnalyzer) kindBackedUnderlying(qualified string, file *ast.File) (models.TypeShape, bool) {
	name, ok := a.wellKnownName(qualified, file)
	if !ok {
		return models.TypeShape{}, false
	}
	if b, ok := knownUnderlyingBuiltins[name]; ok {
		return models.TypeShape{Kind: models.ShapePrimitive, Name: b}, true
	}
	if knownByteSlices[name] {
		return byteSliceShape(), true
	}
	switch name {
	case models.WellKnownRawMessage, models.WellKnownNetIP:
		return byteSliceShape(), true
	case models.WellKnownJSONNumber:
		return models.TypeShape{Kind: models.ShapePrimitive, Name: goTypeString}, true
	}
	return models.TypeShape{}, false
}

// mergeDecls folds the resolutions of a type's declarations pairwise.
func mergeDecls(results []models.TypeShape) (models.TypeShape, bool) {
	merged := results[0]
	for _, r := range results[1:] {
		var ok bool
		if merged, ok = mergeShapes(merged, r); !ok {
			return models.TypeShape{}, false
		}
	}
	return merged, true
}

// mergeShapes merges two declarations' resolutions: containers of one kind
// merge their elements, equal leaves are kept, scalar leaves of one OpenAPI
// kind merge to that kind alone (#92), and an anonymous struct cut merges
// with an extracted one, the first kept (cutAgainstExtraction).
func mergeShapes(x, y models.TypeShape) (models.TypeShape, bool) {
	if cutAgainstExtraction(x, y) {
		return x, true
	}
	if x.Kind == y.Kind {
		if merged, ok := mergeSameKind(x, y); ok {
			return merged, true
		}
	}
	if kind := leafKind(x); kind != "" && kind == leafKind(y) {
		return models.TypeShape{Kind: models.ShapeKindOnly, Name: kind}, true
	}
	return models.TypeShape{}, false
}

// mergeSameKind merges two shapes of one kind: containers by their elements,
// primitives when they are one builtin, extracted anonymous structs when they
// are written alike (the first's extraction is kept) and unextracted ones
// always, unmodelled leaves (a func, a chan) always, other leaves when they
// are one name.
func mergeSameKind(x, y models.TypeShape) (models.TypeShape, bool) {
	switch x.Kind {
	case models.ShapePointer, models.ShapeSlice, models.ShapeArray, models.ShapeMap:
		return mergeElems(x, y)
	case models.ShapePrimitive:
		return x, sameBuiltin(x.Name, y.Name)
	case models.ShapeInstantiation:
		return x, x.Inst != nil && y.Inst != nil && x.Inst.Written == y.Inst.Written
	case models.ShapeStruct:
		// Outside a resolution that documents it inline, a literal is a bare
		// object however it is written, so its text carries nothing to compare.
		if x.Struct == nil || y.Struct == nil || x.Struct.Fields == nil || y.Struct.Fields == nil {
			return x, true
		}
		return x, sameLiteral(x.Struct, y.Struct)
	case models.ShapeUnknown:
		// Unmodelled leaves all emit an untyped object; a func or chan
		// leaf's Name is diagnostic only (issue 158), so it never splits
		// a common container shape.
		return x, true
	default:
		return x, x.Name == y.Name
	}
}

// cutAgainstExtraction reports whether one of two declarations' resolutions
// is an anonymous struct resolveStruct cut to {} (isLiteralCut) and the other
// an extracted one, which merge with the first kept. Build-tagged
// declarations reach their literals one at a time, so one can be cut where
// another is extracted, and the first is what one declaration documents:
//   - inside the first declaration's literal of type L []struct{ Next L },
//     Next resolves L's first declaration to the cut of that open literal and
//     the second's to an extraction, so the cut is kept;
//   - inside an anonymous struct, the first declaration's literal can use up
//     maxLiteralExtractions and the second's be cut, so the extraction is
//     kept, and the second's text is never compared with it.
//
// Elsewhere, whether the literals are written alike is compared where both
// are extracted (mergeSameKind).
func cutAgainstExtraction(x, y models.TypeShape) bool {
	return (isLiteralCut(x) && isExtractedLiteral(y)) || (isLiteralCut(y) && isExtractedLiteral(x))
}

// isLiteralCut reports whether s is an anonymous struct resolveStruct cut to
// {}: a cycle, the depth limit or maxLiteralExtractions.
func isLiteralCut(s models.TypeShape) bool {
	return s.Kind == models.ShapeRecursive && s.Name == anonStructDisplay
}

// isExtractedLiteral reports whether s is an anonymous struct whose fields
// were extracted (non-nil Fields).
func isExtractedLiteral(s models.TypeShape) bool {
	return s.Kind == models.ShapeStruct && s.Struct != nil && s.Struct.Fields != nil
}

// mergeElems merges the elements of two containers of one kind.
func mergeElems(x, y models.TypeShape) (models.TypeShape, bool) {
	if x.Elem == nil || y.Elem == nil {
		return x, x.Elem == nil && y.Elem == nil
	}
	e, ok := mergeShapes(*x.Elem, *y.Elem)
	if !ok {
		return models.TypeShape{}, false
	}
	x.Elem = &e
	return x, true
}

// leafKind is the OpenAPI kind of a scalar leaf: primitiveKind of a
// primitive, the Name of a kind-only leaf, else "".
func leafKind(s models.TypeShape) string {
	switch s.Kind {
	case models.ShapePrimitive:
		return primitiveKind(s.Name)
	case models.ShapeKindOnly:
		return s.Name
	default:
		return ""
	}
}

// firstScalarKind is the kind of the first declaration that is a scalar leaf.
func firstScalarKind(results []models.TypeShape) string {
	for _, r := range results {
		if kind := leafKind(r); kind != "" {
			return kind
		}
	}
	return ""
}

// samePackageFiles returns file first, then every other file of its package
// in its directory in sorted path order. Files of another package in the
// directory (a //go:build ignore generator) are skipped, and an unreadable
// directory yields just file.
func (a *ProjectAnalyzer) samePackageFiles(file *ast.File, path string) []pkgFile {
	out := []pkgFile{{file: file, path: path}}
	files, err := a.parsePackageDir(filepath.Dir(path))
	if err != nil {
		return out
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if p == path || files[p].Name.Name != file.Name.Name {
			continue
		}
		out = append(out, pkgFile{file: files[p], path: p})
	}
	return out
}

// localTypeDecls returns every declaration of name in file's package, in
// samePackageFiles order. A file no build compiles (buildExcluded: a name
// starting with _ or ., or //go:build ignore) is skipped, except file itself.
// Other build constraints are not evaluated, so a type declared in several
// build-tagged files has one entry per file.
func (a *ProjectAnalyzer) localTypeDecls(name string, file *ast.File, path string) []typeDecl {
	var decls []typeDecl
	for _, pf := range a.samePackageFiles(file, path) {
		if pf.path != path && buildExcluded(pf.path, pf.file) {
			continue
		}
		if ts := typeSpecInFile(pf.file, name); ts != nil {
			decls = append(decls, typeDecl{spec: ts, file: pf.file, path: pf.path})
		}
	}
	return decls
}

// walkResolvedLeaves calls fn on every leaf of s, descending through pointer,
// slice, array and map elements only: never into a map's Key, never into a
// Marshaler leaf's Elem (nothing under it is emitted or registered), and
// never into an anonymous struct's Fields, which are fields with Resolutions
// and sites of their own (warnInlineFields and registerInlineRefs reach
// them).
func walkResolvedLeaves(s *models.TypeShape, fn func(leaf *models.TypeShape)) {
	if s == nil {
		return
	}
	switch s.Kind {
	case models.ShapePointer, models.ShapeSlice, models.ShapeArray, models.ShapeMap:
		walkResolvedLeaves(s.Elem, fn)
	default:
		fn(s)
	}
}

// holdsUintptr reports whether any emitted leaf of s is the builtin uintptr.
func holdsUintptr(s *models.TypeShape) bool {
	found := false
	walkResolvedLeaves(s, func(leaf *models.TypeShape) {
		found = found || (leaf.Kind == models.ShapePrimitive && leaf.Name == goTypeUintptr)
	})
	return found
}

// fieldLoc renders a field's position as a project-relative file:line:col.
func (a *ProjectAnalyzer) fieldLoc(field *ast.Field) string {
	return a.nodeLoc(field)
}

// nodeLoc renders a node's position as a project-relative file:line:col.
func (a *ProjectAnalyzer) nodeLoc(n ast.Node) string {
	pos := a.fileSet.Position(n.Pos())
	return fmt.Sprintf("%s:%d:%d", relToRoot(a.projectRoot, pos.Filename), pos.Line, pos.Column)
}

// markOnce reports whether loc is new to seen, recording it.
func markOnce(seen map[string]struct{}, loc string) bool {
	if _, dup := seen[loc]; dup {
		return false
	}
	seen[loc] = struct{}{}
	return true
}

// markFieldWarning is markOnce for the one warning about the field declared
// at loc, which its caller raises next: it also records the index that
// warning takes, so a binding warning can take its place (setBindingWarning).
func (a *ProjectAnalyzer) markFieldWarning(seen map[string]struct{}, loc string) bool {
	if !markOnce(seen, loc) {
		return false
	}
	a.fieldWarnings[loc] = len(a.warnings)
	return true
}

// warnFieldFallback raises the warning for the first fallback noted in a
// field's site, once per field declaration. The warning names the field's
// declared type, then the named type where resolution stopped.
func (a *ProjectAnalyzer) warnFieldFallback(f *models.FieldInfo, site *fieldSite) {
	fb := site.first
	if fb.kind == fallbackNone {
		return
	}
	if !a.markFieldWarning(a.fieldWarned, site.loc) {
		return
	}
	head := []any{f.Name, site.loc, site.declared}
	switch fb.kind {
	case fallbackMarshaler:
		a.addWarningf(marshalerFieldWarning, append(head, fb.typeName, fb.detail)...)
	case fallbackRecursive:
		a.addWarningf(recursiveFieldWarning, append(head, fb.typeName)...)
	case fallbackDepthCap:
		a.addWarningf(depthCapFieldWarning, append(head, maxNamedResolutionDepth, fb.typeName)...)
	case fallbackUnresolvable:
		a.addWarningf(unresolvableFieldWarning, append(head, fb.typeName)...)
	case fallbackDefinedOverQualified:
		a.addWarningf(definedOverQualifiedFieldWarning, append(head, fb.typeName, fb.detail)...)
	case fallbackDeclsDisagree:
		a.addWarningf(declsDisagreeFieldWarning, append(head, fb.typeName, declsCause(fb))...)
	case fallbackMarshalerPromoted:
		a.addWarningf(marshalerPromotedFieldWarning, append(head, fb.typeName, fb.detail, fb.via)...)
	case fallbackGeneric:
		a.addWarningf(genericFieldWarning, append(head, fb.typeName)...)
	case fallbackFuncChan:
		a.addWarningf(funcChanFieldWarning, append(head, fb.detail)...)
	default:
		a.addWarningf(untypedBuiltinFieldWarning, append(head, fb.detail)...)
	}
}

// registerLeafAt registers one ShapeRef leaf in the file its name was
// written in and stamps its final component name, reporting success. A leaf
// that cannot register is demoted to a named leaf (it emits object); the
// caller warns.
func (a *ProjectAnalyzer) registerLeafAt(leaf *models.TypeShape, site pkgFile, depth int) bool {
	if handled, ok := a.registerInstanceLeaf(leaf, depth); handled {
		return ok
	}
	if reg := a.registerTypeAt(leaf.Name, site.file.Name.Name, site.file, site.path, depth); reg != nil {
		leaf.Name = reg.Name
		return true
	}
	leaf.Kind = models.ShapeNamed
	return false
}

// registerRefLeaf registers one ShapeRef leaf in the file its name was
// written in, stamping the final component name. A leaf that cannot register
// is demoted to a named leaf (it emits object) and warns, unless the depth cap
// truncated it, which raised its own warning.
func (a *ProjectAnalyzer) registerRefLeaf(leaf *models.TypeShape, f *models.FieldInfo, site pkgFile, depth int) {
	if a.registerLeafAt(leaf, site, depth) || depth > maxTypeRegistrationDepth {
		return
	}
	fs := a.fieldSites[f.Resolution]
	if fs.loc == "" { // defensive: every extracted field has a site; only a hand-built FieldInfo lacks one
		a.addWarningf(unregisteredRefFieldWarning, f.Name, unknownFieldPosition, leaf.Name, leaf.Name)
		return
	}
	if a.markFieldWarning(a.fieldWarned, fs.loc) {
		a.addWarningf(unregisteredRefFieldWarning, f.Name, fs.loc, fs.declared, leaf.Name)
	}
}
