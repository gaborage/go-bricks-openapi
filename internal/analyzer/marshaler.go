package analyzer

import (
	"go/ast"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// The Marshaler guard (CONTEXT.md, "Marshaler type"): a named type with any of
// encoding/json's seven own-format methods is written through that method, not
// through its underlying type, so its underlying type documents nothing about
// its wire form.

const jsontextImportPath = "encoding/json/jsontext"

// The seven methods encoding/json (v1 and v2) dispatches to instead of the
// underlying type.
const (
	methodMarshalJSON       = "MarshalJSON"
	methodMarshalText       = "MarshalText"
	methodMarshalJSONTo     = "MarshalJSONTo"
	methodAppendText        = "AppendText"
	methodUnmarshalJSON     = "UnmarshalJSON"
	methodUnmarshalText     = "UnmarshalText"
	methodUnmarshalJSONFrom = "UnmarshalJSONFrom"
)

// methodBits is a set of the seven methods, one bit each.
type methodBits uint8

const (
	bitMarshalJSON methodBits = 1 << iota
	bitMarshalText
	bitMarshalJSONTo
	bitAppendText
	bitUnmarshalJSON
	bitUnmarshalText
	bitUnmarshalJSONFrom
)

// marshalerMethods is what a type's own method set says about its JSON form.
type marshalerMethods struct {
	encode bool       // MarshalJSON, MarshalJSONTo, MarshalText or AppendText
	decode bool       // UnmarshalJSON, UnmarshalJSONFrom or UnmarshalText
	first  string     // the first matching method name met, for the warning
	has    methodBits // every matching method
	ptr    methodBits // the matching methods not in the value method set (pointer receiver only)
	// owner is the typeKey of the type declaring the first matching method,
	// when it is declared on the type or a type it aliases (depth 0); "" when
	// it is promoted, or well-known. A Stated schema is looked up on it.
	owner string
}

func (m marshalerMethods) found() bool { return m.encode || m.decode }

// ptrEncode returns the first encode-side method (in marshalerMethodOrder)
// that is not in the value method set, or "" when every one is: encoding/json
// skips such a method on a non-addressable value (a map value, a payload
// returned by value), so no one Stated schema fits every position (#117).
func (m marshalerMethods) ptrEncode() string {
	for _, method := range marshalerMethodOrder {
		if sig := marshalerSignatures[method]; sig.encode && m.ptr&sig.bit != 0 {
			return method
		}
	}
	return ""
}

// textBothWays reports whether encoding/json writes and reads the type as a
// JSON string on every toolchain and in every position (ADR 0002):
// MarshalText in the value method set with no MarshalJSON or MarshalJSONTo,
// and UnmarshalText with no UnmarshalJSON or UnmarshalJSONFrom. AppendText
// alone does not count: the classic encoding/json ignores it and writes the
// underlying type. Nor does a MarshalText only on the pointer: encoding/json
// skips it on a non-addressable value (a map value, a Result[T] payload) and
// writes the underlying type there. UnmarshalText may be on the pointer: a
// decode target is always addressable.
func (m marshalerMethods) textBothWays() bool {
	const jsonSpecific = bitMarshalJSON | bitMarshalJSONTo | bitUnmarshalJSON | bitUnmarshalJSONFrom
	return m.has&bitMarshalText != 0 && m.has&bitUnmarshalText != 0 && m.has&jsonSpecific == 0 && m.ptr&bitMarshalText == 0
}

// typePred tests one parameter or result type; imports maps the method's own
// file's import names to paths.
type typePred func(e ast.Expr, imports map[string]string) bool

// methodSignature is the exact parameter and result list one of the seven
// methods must have to count, and which side of the wire it is on.
type methodSignature struct {
	params  []typePred
	results []typePred
	encode  bool
	bit     methodBits
}

var (
	jsontextEncoderPtr = jsontextPtr("Encoder")
	jsontextDecoderPtr = jsontextPtr("Decoder")

	// marshalerSignatures is the single table of the seven methods.
	marshalerSignatures = map[string]methodSignature{
		methodMarshalJSON:       {results: []typePred{isByteSliceExpr, isErrorIdent}, encode: true, bit: bitMarshalJSON},
		methodMarshalText:       {results: []typePred{isByteSliceExpr, isErrorIdent}, encode: true, bit: bitMarshalText},
		methodMarshalJSONTo:     {params: []typePred{jsontextEncoderPtr}, results: []typePred{isErrorIdent}, encode: true, bit: bitMarshalJSONTo},
		methodAppendText:        {params: []typePred{isByteSliceExpr}, results: []typePred{isByteSliceExpr, isErrorIdent}, encode: true, bit: bitAppendText},
		methodUnmarshalJSON:     {params: []typePred{isByteSliceExpr}, results: []typePred{isErrorIdent}, bit: bitUnmarshalJSON},
		methodUnmarshalText:     {params: []typePred{isByteSliceExpr}, results: []typePred{isErrorIdent}, bit: bitUnmarshalText},
		methodUnmarshalJSONFrom: {params: []typePred{jsontextDecoderPtr}, results: []typePred{isErrorIdent}, bit: bitUnmarshalJSONFrom},
	}

	// marshalerMethodOrder fixes the order a method set is read in, so the
	// method a warning names is deterministic.
	marshalerMethodOrder = []string{
		methodMarshalJSON, methodMarshalJSONTo, methodMarshalText, methodAppendText,
		methodUnmarshalJSON, methodUnmarshalJSONFrom, methodUnmarshalText,
	}

	// wellKnownMethodSets are the out-of-module types whose methods are known
	// without their source, each method with its receiver, as Go 1.27's
	// standard library and the UUID libraries declare it. A directly used
	// well-known type keeps its well-known schema, except one with an
	// encode-side method only on the pointer (math/big's Int, Float and Rat:
	// pointerOnlyWellKnownLeaf); embedding one promotes its methods, a pointer
	// embed putting its pointer methods in the embedding struct's value method
	// set. time.Time, net.IP and the netip types have had AppendText since Go
	// 1.24, below the go 1.26 floor. Every decode-side method here is on the
	// pointer, which textBothWays allows: a decode target is always
	// addressable. json.Number has
	// MarshalJSONTo and UnmarshalJSONFrom only in the jsonv2-backed
	// encoding/json (GOEXPERIMENT=jsonv2 since Go 1.25, the default build
	// since Go 1.27): an embedding struct is written as a bare number there
	// and as an object with a Number field otherwise, so, as for any type
	// with only jsonv2 methods (ADR 0002), it is a Marshaler type either way.
	// Every method of big.Int, big.Float and big.Rat is on the pointer:
	// big.Int has MarshalJSON, so it is never a text type, while *big.Float
	// and *big.Rat are text both ways.
	wellKnownMethodSets = map[string][]wellKnownMethod{
		models.WellKnownTimeTime: {
			onValue(methodMarshalJSON), onValue(methodMarshalText), onValue(methodAppendText),
			onPointer(methodUnmarshalJSON), onPointer(methodUnmarshalText),
		},
		models.WellKnownUUID:          {onValue(methodMarshalText), onPointer(methodUnmarshalText)},
		models.WellKnownRawMessage:    {onValue(methodMarshalJSON), onPointer(methodUnmarshalJSON)},
		models.WellKnownJSONNumber:    {onValue(methodMarshalJSONTo), onPointer(methodUnmarshalJSONFrom)},
		models.WellKnownNetIP:         textOnValue,
		models.WellKnownNetipAddr:     textOnValue,
		models.WellKnownNetipPrefix:   textOnValue,
		models.WellKnownNetipAddrPort: textOnValue,
		models.WellKnownBigInt: {
			onPointer(methodMarshalJSON), onPointer(methodMarshalText), onPointer(methodAppendText),
			onPointer(methodUnmarshalJSON), onPointer(methodUnmarshalText),
		},
		models.WellKnownBigFloat: textOnPointer,
		models.WellKnownBigRat:   textOnPointer,
	}
)

// wellKnownMethod is one method of a well-known type's method set and
// whether its receiver is the pointer (it is missing from the value method
// set).
type wellKnownMethod struct {
	name string
	ptr  bool
}

// onValue and onPointer record a well-known method with a value or a
// pointer receiver.
func onValue(method string) wellKnownMethod   { return wellKnownMethod{name: method} }
func onPointer(method string) wellKnownMethod { return wellKnownMethod{name: method, ptr: true} }

var (
	// textOnValue is the text types' method set: MarshalText and AppendText
	// on the value, UnmarshalText on the pointer (net.IP, the netip types).
	textOnValue = []wellKnownMethod{onValue(methodMarshalText), onValue(methodAppendText), onPointer(methodUnmarshalText)}
	// textOnPointer is the same three methods, every one on the pointer
	// (big.Float, big.Rat).
	textOnPointer = []wellKnownMethod{onPointer(methodMarshalText), onPointer(methodAppendText), onPointer(methodUnmarshalText)}
)

// marshalerSet scans every file of c's package for methods of name (receiver
// name or *name) that match one of the seven signatures exactly. A method
// declared on an alias receiver name counts only where that alias name is
// used (accepted residual).
func (a *ProjectAnalyzer) marshalerSet(name string, c resolveCtx) marshalerMethods {
	var m marshalerMethods
	for _, pf := range a.samePackageFiles(c.file, c.path) {
		m = a.methodsInFile(pf.file, name, m)
	}
	return m
}

// methodsInFile folds the matching methods of name declared in file into m.
// The file's imports are resolved once, and only when a candidate appears.
func (a *ProjectAnalyzer) methodsInFile(file *ast.File, name string, m marshalerMethods) marshalerMethods {
	a.visitMarshalerMethods(file, name, func(method string, exact, ptr bool) {
		if exact {
			m = m.with(method, ptr)
		}
	})
	return m
}

// visitMarshalerMethods calls visit for every method of name (receiver name
// or *name) declared in file under one of the seven names, with whether its
// signature is exact and whether its receiver is the pointer.
func (a *ProjectAnalyzer) visitMarshalerMethods(file *ast.File, name string, visit func(method string, exact, ptr bool)) {
	for _, decl := range file.Decls {
		fd, sig := a.marshalerCandidate(decl, name)
		if fd == nil {
			continue
		}
		_, ptr := ast.Unparen(fd.Recv.List[0].Type).(*ast.StarExpr)
		visit(fd.Name.Name, a.exactSignature(fd.Type, sig, file, a.fileSet.Position(file.Pos()).Filename), ptr)
	}
}

// marshalerCandidate returns decl and the signature it must have when decl is
// a method of name (receiver name or *name, or, for a generic type, name[P]
// or *name[P]: issue 114) named like one of the seven methods, else nil.
// Generic receivers are matched here only, never in isMethodOnStruct, which
// module and handler discovery share.
func (a *ProjectAnalyzer) marshalerCandidate(decl ast.Decl, name string) (*ast.FuncDecl, methodSignature) {
	fd, ok := decl.(*ast.FuncDecl)
	if !ok || !a.isMethodOnStruct(fd.Recv, name) && genericRecvName(fd.Recv) != name {
		return nil, methodSignature{}
	}
	sig, known := marshalerSignatures[fd.Name.Name]
	if !known {
		return nil, methodSignature{}
	}
	return fd, sig
}

// with records one matching method: its side, its name if it is the first,
// and whether it is missing from the value method set (ptrOnly).
func (m marshalerMethods) with(method string, ptrOnly bool) marshalerMethods {
	if m.first == "" {
		m.first = method
	}
	sig := marshalerSignatures[method]
	m.encode = m.encode || sig.encode
	m.decode = m.decode || !sig.encode
	m.has |= sig.bit
	if ptrOnly {
		m.ptr |= sig.bit
	}
	return m
}

// exactSignature reports whether ft, a method's type written in file (at
// path), is exactly sig's, in Go's own byte and error: a package that declares
// another type of one of those names means that type by it. A receiver type
// parameter so named (func (b *Box[byte]) ...) is read as the builtin, since
// what it is depends on the instantiation and a method set is kept per
// declared type (accepted residual).
func (a *ProjectAnalyzer) exactSignature(ft *ast.FuncType, sig methodSignature, file *ast.File, path string) bool {
	params, results := fieldTypes(ft.Params), fieldTypes(ft.Results)
	imports := a.fileImports(file)
	if !matchTypes(params, sig.params, imports) || !matchTypes(results, sig.results, imports) {
		return false
	}
	return !slices.ContainsFunc(append(params, results...), func(t ast.Expr) bool {
		if arr, ok := t.(*ast.ArrayType); ok {
			t = arr.Elt
		}
		id, ok := t.(*ast.Ident)
		return ok && !a.meansBuiltin(id.Name, file, path)
	})
}

// meansBuiltin reports whether name, one of byte, uint8 and error written in
// file (at path), can be the builtin type of that name: not declared in the
// package, or declared as an alias that leads to it (type byte = uint8),
// through the module's other packages too. One of several build-tagged
// declarations doing so is enough, and an alias of a type outside the module,
// which cannot be read, is taken at its word, as is a chain too long to follow.
func (a *ProjectAnalyzer) meansBuiltin(name string, file *ast.File, path string) bool {
	return a.leadsToBuiltin(name, name, file, path, maxNamedResolutionDepth)
}

// leadsToBuiltin is meansBuiltin for target, the type that name's alias chain
// has reached, written in file (at path), with depth links left to follow.
func (a *ProjectAnalyzer) leadsToBuiltin(name, target string, file *ast.File, path string, depth int) bool {
	decls := a.localTypeDecls(target, file, path)
	if len(decls) == 0 {
		return target == name || (name != frameworkTypeError && (target == goTypeByte || target == goTypeUint8))
	}
	return depth == 0 || slices.ContainsFunc(decls, func(d typeDecl) bool {
		if !d.spec.Assign.IsValid() {
			return false
		}
		switch rhs := ast.Unparen(d.spec.Type).(type) {
		case *ast.Ident:
			return a.leadsToBuiltin(name, rhs.Name, d.file, d.path, depth-1)
		case *ast.SelectorExpr:
			site, typeName, inModule := a.inModuleTypeSite(a.typeShape(rhs).Name, d.file)
			return !inModule || a.leadsToBuiltin(name, typeName, site.file, site.path, depth-1)
		default:
			return false
		}
	})
}

// matchTypes reports whether types has exactly one entry per predicate, each
// satisfying it.
func matchTypes(types []ast.Expr, preds []typePred, imports map[string]string) bool {
	if len(types) != len(preds) {
		return false
	}
	for i, pred := range preds {
		if !pred(types[i], imports) {
			return false
		}
	}
	return true
}

// fieldTypes flattens a field list into one type per declared name, or one
// type for an unnamed field. A nil list yields an empty slice.
func fieldTypes(fl *ast.FieldList) []ast.Expr {
	out := []ast.Expr{}
	if fl == nil {
		return out
	}
	for _, f := range fl.List {
		n := max(len(f.Names), 1)
		for range n {
			out = append(out, f.Type)
		}
	}
	return out
}

// isByteSliceExpr matches []byte or []uint8.
func isByteSliceExpr(e ast.Expr, _ map[string]string) bool {
	arr, ok := e.(*ast.ArrayType)
	if !ok || arr.Len != nil {
		return false
	}
	elt, ok := arr.Elt.(*ast.Ident)
	return ok && (elt.Name == goTypeByte || elt.Name == goTypeUint8)
}

// isErrorIdent matches the builtin error.
func isErrorIdent(e ast.Expr, _ map[string]string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == frameworkTypeError
}

// jsontextPtr matches *jsontext.<typeName>, where the package name maps
// through the method's own file's imports to encoding/json/jsontext exactly
// (an aliased import counts).
func jsontextPtr(typeName string) typePred {
	return func(e ast.Expr, imports map[string]string) bool {
		star, ok := e.(*ast.StarExpr)
		if !ok {
			return false
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != typeName {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && imports[pkg.Name] == jsontextImportPath
	}
}

// methodEntry is one of the seven method names in a type's method set, as
// Go's selector rules see it (#111).
type methodEntry struct {
	depth     int    // 0: declared on the type or a type it aliases; n: promoted through n embeddings
	exact     bool   // the selected method has the exact interface signature
	ambiguous bool   // two embeds tie at the shallowest depth: in no method set, and it hides deeper ones
	ptrOnly   bool   // in the pointer's method set only: declared on *T, or promoted only through value embeds from such
	owner     string // depth 0: the declaring type, as a warning names it
	ownerKey  string // depth 0: the declaring type's typeKey, "" for a well-known type
	via       string // depth > 0: the embedded field it is promoted through, as written
}

// methodSet maps each of the seven names a type's method set holds to its
// entry. A name absent from the map is not in the set.
type methodSet map[string]methodEntry

// over adds to ms every name of deeper that ms lacks: a shallower name
// shadows a deeper one.
func (ms methodSet) over(deeper methodSet) methodSet {
	for name, e := range deeper {
		if _, ok := ms[name]; !ok {
			ms[name] = e
		}
	}
	return ms
}

// marshaler reads ms in marshalerMethodOrder: what its exact, unambiguous
// entries say about the type's JSON form, and the fallback the first one
// names (typeName is the struct a promoted method belongs to).
func (ms methodSet) marshaler(typeName string) (m marshalerMethods, fb fieldFallback) {
	for _, method := range marshalerMethodOrder {
		e, ok := ms[method]
		if !ok || !e.exact || e.ambiguous {
			continue
		}
		if !m.found() {
			fb = e.fallback(typeName, method)
			if e.depth == 0 {
				m.owner = e.ownerKey
			}
		}
		m = m.with(method, e.ptrOnly)
	}
	return m, fb
}

// fallback is the warning an entry raises when its method makes the type {}.
func (e methodEntry) fallback(typeName, method string) fieldFallback {
	if e.depth == 0 {
		return fieldFallback{kind: fallbackMarshaler, typeName: e.owner, detail: method}
	}
	return fieldFallback{kind: fallbackMarshalerPromoted, typeName: typeName, detail: method, via: e.via}
}

// embedMethods is the method set of one embedded field, the field's type as
// written (its pointer shed), which its promoted entries name, and whether it
// is embedded by pointer.
type embedMethods struct {
	via string
	set methodSet
	ptr bool
}

// promote folds the method sets of a struct's embedded fields into the set
// they promote into the struct (Go's selector rules): each name at its
// shallowest depth plus one, from the one embed providing it there; two
// embeds tying at that depth make it ambiguous. A pointer embed puts its
// target's pointer-only methods in the struct's value method set; a value
// embed keeps them pointer-only.
func promote(embeds []embedMethods) methodSet {
	out := methodSet{}
	for _, em := range embeds {
		for name, e := range em.set {
			cand := methodEntry{depth: e.depth + 1, exact: e.exact, ambiguous: e.ambiguous, ptrOnly: e.ptrOnly && !em.ptr, via: em.via}
			prev, seen := out[name]
			switch {
			case !seen || cand.depth < prev.depth:
				out[name] = cand
			case cand.depth == prev.depth:
				out[name] = methodEntry{depth: cand.depth, ambiguous: true}
			}
		}
	}
	return out
}

// declaredMethods returns the methods declared on name (receiver name or
// *name) in every file of c's package under one of the seven names, exact or
// not: a non-exact one is in the method set, so it shadows a promoted one.
func (a *ProjectAnalyzer) declaredMethods(name string, c resolveCtx) methodSet {
	ms := methodSet{}
	owner, ownerKey := c.display(name), c.typeKey(name)
	for _, pf := range a.samePackageFiles(c.file, c.path) {
		a.visitMarshalerMethods(pf.file, name, func(method string, exact, ptr bool) {
			e := ms[method]
			ms[method] = methodEntry{exact: e.exact || exact, ptrOnly: e.ptrOnly || ptr, owner: owner, ownerKey: ownerKey}
		})
	}
	return ms
}

// methodSetOf returns the method set of the named type name declared in c's
// package: the methods declared on it (when keep) and on every type it
// aliases, over what the struct at the end of its chain promotes. A defined
// type drops its target's declared methods but keeps what the target's struct
// promotes. open holds the typeKeys being walked: a type met again (S{*S})
// adds nothing, which is exact, since everything it would add again sits
// deeper than its first occurrence and is shadowed there. There is no depth
// cap: Go promotes through any depth of embedding, and open bounds the walk.
//
// A set computed without a cycle cut does not depend on the path to it, so
// it is memoized (per type, keep and the home package its owners are
// displayed from): a diamond of embeds is walked once per type, not once per
// path. A set a cycle cut shortened is path-dependent and recomputed.
func (a *ProjectAnalyzer) methodSetOf(name string, c resolveCtx, keep bool, open []string) methodSet {
	key := c.typeKey(name)
	if slices.Contains(open, key) {
		a.methodSetCuts++
		return methodSet{}
	}
	memoKey := c.st.home + "\x00" + key + "\x00" + strconv.FormatBool(keep)
	if ms, ok := a.methodSetMemo[memoKey]; ok {
		return maps.Clone(ms)
	}
	cuts := a.methodSetCuts
	ms := a.computeMethodSet(name, c, keep, append(slices.Clip(open), key))
	if a.methodSetCuts == cuts {
		if a.methodSetMemo == nil {
			a.methodSetMemo = map[string]methodSet{}
		}
		a.methodSetMemo[memoKey] = maps.Clone(ms)
	}
	return ms
}

// computeMethodSet is methodSetOf's walk, with name's key already on open.
func (a *ProjectAnalyzer) computeMethodSet(name string, c resolveCtx, keep bool, open []string) methodSet {
	a.methodSetWalks++
	if a.interfaceCopiesDisagree(name, c, open) {
		return methodSet{}
	}
	own := methodSet{}
	if keep {
		own = a.declaredMethods(name, c)
	}
	ts, file, path, ok := a.resolveLocalTypeSpec(c.file, c.path, name)
	if !ok {
		return own
	}
	rhs := a.rhsMethodSet(ts.Type, c.in(file, path), keep && ts.Assign.IsValid(), open)
	if _, literal := ast.Unparen(ts.Type).(*ast.InterfaceType); literal || !ts.Assign.IsValid() {
		rhs.ownedBy(c.display(name), c.typeKey(name))
	}
	return own.over(rhs)
}

// interfaceCopiesDisagree reports whether name's build-tagged declarations
// in c's package (localTypeDecls) disagree on an interface's marshal methods
// (#179): at least one declares an interface (specEndsAtInterface) holding one
// of the seven methods, and another is no interface or holds a different
// set. Every copy is read, so the answer does not depend on file order; a
// lone declaration, or copies none of which is such an interface, never
// disagree here (struct copies are structCopiesDisagree's). computeMethodSet
// gives such a name an empty method set, so nothing is promoted from it, and
// interfaceCopiesFallback notes it where it is resolved.
func (a *ProjectAnalyzer) interfaceCopiesDisagree(name string, c resolveCtx, open []string) bool {
	decls := a.localTypeDecls(name, c.file, c.path)
	if len(decls) < 2 {
		return false
	}
	sets, others := a.interfaceCopySets(decls, c, open)
	if !slices.ContainsFunc(sets, func(ms methodSet) bool { m, _ := ms.marshaler(""); return m.found() }) {
		return false
	}
	return others > 0 || slices.ContainsFunc(sets[1:], func(ms methodSet) bool { return !sameExactMethods(sets[0], ms) })
}

// interfaceCopySets returns the method set of each of decls that ends at an
// interface, in order, and how many do not.
func (a *ProjectAnalyzer) interfaceCopySets(decls []typeDecl, c resolveCtx, open []string) (sets []methodSet, others int) {
	for _, d := range decls {
		if !a.specEndsAtInterface(d.spec, d.file, d.path, 0) {
			others++
			continue
		}
		sets = append(sets, a.rhsMethodSet(d.spec.Type, c.in(d.file, d.path), false, open))
	}
	return sets, others
}

// sameExactMethods reports whether x and y hold the same method names, each
// exact in both or in neither.
func sameExactMethods(x, y methodSet) bool {
	return maps.EqualFunc(x, y, func(e, f methodEntry) bool { return e.exact == f.exact })
}

// ownedBy names owner as the declaring type of every depth-0 entry of ms.
// computeMethodSet calls it for an interface literal's name and for a defined
// type, whose right-hand side holds an exact depth-0 entry only when it ends
// at an interface (#179): a defined type drops a non-interface target's
// declared methods but keeps an interface's, as the Go spec says. Those
// methods are then its own, so its warning names it and its own Stated
// schema applies, as a struct promoting a method takes its own directive.
func (ms methodSet) ownedBy(owner, ownerKey string) {
	for name, e := range ms {
		if e.depth == 0 {
			e.owner, e.ownerKey = owner, ownerKey
			ms[name] = e
		}
	}
}

// rhsMethodSet returns the method set a declaration's right-hand side
// contributes, parentheses shed: what a struct literal promotes, what an
// interface literal declares (whatever keep), or the set of the named type
// it names (keep false for a defined type's target), an Instantiation's
// being its generic type's (issue 114: type RA = rawOf[int]).
func (a *ProjectAnalyzer) rhsMethodSet(rhs ast.Expr, c resolveCtx, keep bool, open []string) methodSet {
	switch t := ast.Unparen(rhs).(type) {
	case *ast.StructType:
		return a.promotedMethods(t, c, open)
	case *ast.InterfaceType:
		return a.interfaceMethods(t, c, open)
	case *ast.Ident:
		return a.methodSetOf(t.Name, c, keep, open)
	case *ast.SelectorExpr:
		return a.qualifiedMethodSet(a.typeShape(t).Name, c, keep, open)
	case *ast.IndexExpr, *ast.IndexListExpr:
		return a.rhsMethodSet(unwrapGenericType(t), c, keep, open)
	default:
		return methodSet{}
	}
}

// interfaceMethods returns the method set an interface literal declares
// (#179): each of its methods under one of the seven names, exact when its
// signature matches (exactSignature, in c's file), and the
// methods of each interface it embeds, unioned at the interface's own depth.
// An interface has no promotion depth, and identical methods from
// overlapping embeds are one method, not an ambiguity (two that differ do
// not compile). Every entry is depth 0 and in the value method set;
// computeMethodSet names the declaring type as its owner. An embedded
// interface from outside the module contributes nothing (accepted residual).
func (a *ProjectAnalyzer) interfaceMethods(it *ast.InterfaceType, c resolveCtx, open []string) methodSet {
	ms := methodSet{}
	for _, f := range it.Methods.List {
		if len(f.Names) == 0 {
			for name, e := range a.interfaceEmbedSet(f.Type, c, open) {
				ms.union(name, e.exact)
			}
			continue
		}
		sig, known := marshalerSignatures[f.Names[0].Name]
		ft, isFunc := f.Type.(*ast.FuncType)
		if !known || !isFunc {
			continue
		}
		ms.union(f.Names[0].Name, a.exactSignature(ft, sig, c.file, c.path))
	}
	return ms
}

// union adds method to an interface's method set at depth 0, exact when
// any declaration of it is.
func (ms methodSet) union(method string, exact bool) {
	ms[method] = methodEntry{exact: ms[method].exact || exact}
}

// interfaceEmbedSet returns the method set of an interface's embedded
// element t: a local or in-module qualified name's, keep false (an
// interface's methods survive it, and nothing else is embedded in an
// interface a field can have), or an embedded interface literal's own
// (interfaceMethods). A union or approximation element
// (constraint-only) contributes nothing.
func (a *ProjectAnalyzer) interfaceEmbedSet(t ast.Expr, c resolveCtx, open []string) methodSet {
	switch e := ast.Unparen(t).(type) {
	case *ast.Ident:
		return a.methodSetOf(e.Name, c, false, open)
	case *ast.SelectorExpr:
		return a.qualifiedMethodSet(a.typeShape(e).Name, c, false, open)
	case *ast.InterfaceType:
		// An embedded interface literal (interface{ interface{ M() } }) is
		// read in place, its methods at the embedding interface's depth.
		return a.interfaceMethods(e, c, open)
	default:
		return methodSet{}
	}
}

// qualifiedMethodSet returns the method set of q.T: an in-module type's, in
// its declaring package, else a well-known type's, named through c's file's
// imports (wellKnownName, wellKnownMethodSets), else none (a third-party type
// is not read).
func (a *ProjectAnalyzer) qualifiedMethodSet(qualified string, c resolveCtx, keep bool, open []string) methodSet {
	if site, name, ok := a.inModuleTypeSite(qualified, c.file); ok {
		return a.methodSetOf(name, c.in(site.file, site.path), keep, open)
	}
	if !keep {
		return methodSet{}
	}
	name, _ := a.wellKnownName(qualified, c.file)
	return wellKnownMethodSet(name, qualified)
}

// wellKnownMethodSet returns the method set of the well-known type name
// (wellKnownMethodSets), each method exact and at depth 0 with its receiver,
// owned by written, the type as written; empty for a name with no entry.
func wellKnownMethodSet(name, written string) methodSet {
	ms := methodSet{}
	for _, m := range wellKnownMethodSets[name] {
		ms[m.name] = methodEntry{exact: true, ptrOnly: m.ptr, owner: written}
	}
	return ms
}

// promotedMethods returns the method set a struct literal's embedded fields
// promote, whatever their json tag: by value, by pointer, local, from another
// package of the module, or well-known. A field of the struct named like one
// of the seven methods (an embedded one by its type's name) sits at the
// struct's own depth as a non-exact entry: like a method there, it shadows a
// deeper promoted method and, once embedded, ties with one at its depth.
func (a *ProjectAnalyzer) promotedMethods(st *ast.StructType, c resolveCtx, open []string) methodSet {
	var embeds []embedMethods
	var fieldNames []string
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			embeds = append(embeds, a.embedMethodSet(f, c, open))
			fieldNames = append(fieldNames, embeddedFieldName(f.Type))
			continue
		}
		for _, n := range f.Names {
			fieldNames = append(fieldNames, n.Name)
		}
	}
	ms := promote(embeds)
	for _, n := range fieldNames {
		if _, isMethodName := marshalerSignatures[n]; isMethodName {
			ms[n] = methodEntry{}
		}
	}
	return ms
}

// embeddedFieldName is the field name Go gives an embedded field of type t:
// its type name, without pointer, package qualifier or type arguments.
func embeddedFieldName(t ast.Expr) string {
	switch e := t.(type) {
	case *ast.StarExpr:
		return embeddedFieldName(e.X)
	case *ast.IndexExpr:
		return embeddedFieldName(e.X)
	case *ast.IndexListExpr:
		return embeddedFieldName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.Ident:
		return e.Name
	default:
		return ""
	}
}

// embedMethodSet returns one embedded field's method set, its target's, and
// whether it is a pointer embed (which promotes the target's pointer-only
// methods into the value method set). A generic or builtin embed contributes
// nothing.
func (a *ProjectAnalyzer) embedMethodSet(f *ast.Field, c resolveCtx, open []string) embedMethods {
	s := a.typeShape(f.Type)
	ptr := false
	if s.Kind == models.ShapePointer && s.Elem != nil {
		s, ptr = *s.Elem, true
	}
	via := s.Name
	if s.Kind == models.ShapeInstantiation && s.Inst != nil {
		via = s.Inst.Written
	}
	return embedMethods{via: via, ptr: ptr, set: a.namedMethodSet(s, c, open)}
}

// namedMethodSet returns the method set of the named type s names, written in
// c's file: a local or qualified name's, or an Instantiation's, whose methods
// are those declared on its generic receiver and on what its declaration names
// (issue 114). Any other Shape has none.
func (a *ProjectAnalyzer) namedMethodSet(s models.TypeShape, c resolveCtx, open []string) methodSet {
	name := s.Name
	if s.Kind == models.ShapeInstantiation && s.Inst != nil {
		name = s.Inst.Base
	} else if s.Kind != models.ShapeNamed {
		return methodSet{}
	}
	if strings.Contains(name, ".") {
		return a.qualifiedMethodSet(name, c, true, open)
	}
	return a.methodSetOf(name, c, true, open)
}
