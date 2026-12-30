package analyzer

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

const (
	serverImportPath = "github.com/gaborage/go-bricks/server"
	appImportPath    = "github.com/gaborage/go-bricks/app"

	// Framework types that should be filtered out from request/response extraction
	frameworkTypeHandlerContext = "HandlerContext"
	frameworkTypeAPIError       = "IAPIError"
	frameworkTypeError          = "error"
	frameworkPkgServer          = "server"
	frameworkPkgApp             = "app"
	stdlibPkgHTTP               = "http"
	frameworkTypeModuleDeps     = "ModuleDeps"

	// Framework response wrappers. Result[R] / ResultWithMeta[R] are unwrapped to
	// the inner response type R; NoContentResult marks a bodyless 204 response.
	resultTypeName          = "Result"
	resultWithMetaTypeName  = "ResultWithMeta"
	noContentResultTypeName = "NoContentResult"

	// resultStatusFieldName is the Result field carrying the HTTP status, read
	// both from a composite-literal key and from a later `res.Status = ...` write.
	resultStatusFieldName = "Status"
	// defaultSuccessStatus is the status a Result carries when its Status field is
	// left at its zero value — the framework serves that as 200.
	defaultSuccessStatus = 200

	// Module interface method names
	moduleMethodName           = "Name"
	moduleMethodInit           = "Init"
	moduleMethodRegisterRoutes = "RegisterRoutes"
	moduleMethodShutdown       = "Shutdown"

	// RouteRegistrar.Group(prefix) — sub-router with a path prefix.
	groupMethodName        = "Group"
	routeRegistrarTypeName = "RouteRegistrar"

	// server.TenantOwnedGroup(registrar, prefix, policy) — a sub-router whose
	// routes resolve their own tenant (go-bricks v0.73.0, ADR-164). Its prefix
	// joins as a Group's does.
	tenantOwnedGroupFuncName = "TenantOwnedGroup"

	// RouteRegistrar.Add(method, path, handler, middleware...) — the raw route
	// form. go-bricks v0.47 (#638) made it emit a RouteDescriptor so raw routes
	// are discoverable alongside typed ones; recognized here as a bare route (no
	// request/response body).
	addMethodName = "Add"

	// Go primitive type names used in AST inspection
	goTypeString = "string"

	// HTTP method names
	httpMethodPost = "POST"

	// registerHandlerFuncName is the exported generic registration form:
	// server.RegisterHandler[T, R](hr, r, method, path, handler, opts...).
	registerHandlerFuncName = "RegisterHandler"

	// File and directory names
	goFileExt     = ".go"
	testFileExt   = "_test.go"
	goModFileName = "go.mod"

	// Directories to skip during discovery
	vendorDir      = "vendor"
	gitDir         = ".git"
	nodeModulesDir = "node_modules"

	// Struct tag names
	tagJSON     = "json"
	tagParam    = "param"
	tagQuery    = "query"
	tagHeader   = "header"
	tagDoc      = "doc"
	tagExample  = "example"
	tagValidate = "validate"

	// Parameter types for OpenAPI
	paramTypePath   = "path"
	paramTypeQuery  = "query"
	paramTypeHeader = "header"

	// Special tag values
	jsonSkipValue      = "-"
	jsonStringOption   = "string"
	boolTrueString     = "true"
	constraintRequired = "required"
)

// maxTypeRegistrationDepth bounds struct-registration recursion so a crafted
// deep chain of DISTINCT types (which the identity cycle guard cannot stop)
// cannot exhaust the stack. Set far above any realistic schema nesting; a chain
// deeper than this is treated as pathological input and truncated with a
// warning. Mirrors the alias-chain cap pattern (maxNamedResolutionDepth /
// resolveTypeSpecChain), applied to both the field-ref and embedded-promotion
// recursion cycles.
const maxTypeRegistrationDepth = 1000

// ProjectAnalyzer analyzes Go-Bricks projects to extract module and route information
type ProjectAnalyzer struct {
	projectRoot      string
	modulePath       string // go.mod module path; prefix for translating in-module imports to dirs
	fileSet          *token.FileSet
	constants        map[string]string                  // Map of constant names to their values
	warnings         []string                           // Non-fatal diagnostics collected during analysis
	unresolvedRoutes []models.UnresolvedRoute           // Route registrations dropped because their path did not resolve
	typeRegistry     map[string]*models.TypeInfo        // Named struct types reachable from routes (by final schema name)
	pkgCache         map[string]map[string]*ast.File    // dir -> (file path -> parsed AST), populated on demand
	chainMemo        map[chainMemoKey]chainMemoEntry    // followSpec results over pkgCache's ASTs, reset with it
	nameAssign       map[string]string                  // "dir\x00pkg\x00Type" -> final schema name (collision qualification)
	usedNames        map[string]struct{}                // final schema names already taken
	directives       map[string]map[int]*directiveGroup // filename -> end line of a Directive comment group -> the group and its attached flag
	directiveFiles   map[string]struct{}                // files already Directive-indexed (keeps diagnostics once-only)
	statedDecls      map[string][]statedDecl            // typeKey -> declarations whose doc comment carries a valid schema directive (#117)
	schemaVerdicts   map[string]schemaVerdict           // typeKey -> memoized Stated schema verdict (schemaVerdictFor)
	depthWarned      bool                               // once-latch: registration-depth cap already warned this run
	tagWarned        map[string]struct{}                // dedupes malformed-struct-tag warnings by "file:line:col"
	uintptrWarned    map[string]struct{}                // dedupes uintptr-field warnings by "file:line:col"
	fieldWarned      map[string]struct{}                // dedupes field fallback warnings by "file:line:col"
	fieldWarnings    map[string]int                     // "file:line:col" -> index in warnings of that field's one warning (markFieldWarning)
	metaPending      map[*models.TypeInfo]*metaTarget   // accepted //openapi:meta type, as stamped on its routes -> its target (registerRouteMeta)
	quietEmbeds      bool                               // requestParamFields is reading a Marshaler request: dropped embeds do not warn, and no anonymous struct is extracted
	fieldSites       map[*models.TypeShape]fieldSite    // field Resolution root -> where its ref leaves register
	openLiterals     []string                           // structIdentity of each anonymous struct being extracted, outermost first (resolveStruct's cycle guard)
	literalCycles    map[string]string                  // anonymous struct -> another on a cycle the outermost open one's extraction found (closesLiteralCycle's union-find forest)
	literalExtracts  int                                // anonymous structs the outermost open one's extraction has expanded, itself included (maxLiteralExtractions)
	literalRoot      *ast.StructType                    // the outermost open anonymous struct, which maxLiteralExtractions' warning names
	literalWarned    bool                               // once-latch: maxLiteralExtractions already warned this run
	methodSetMemo    map[string]methodSet               // "home\x00typeKey\x00keep" -> a method set no cut shortened (methodSetOf)
	methodSetCuts    int                                // cycle cuts methodSetOf has hit: a change marks a path-dependent set
	methodSetWalks   int                                // method sets methodSetOf computed rather than recalled
	curEnv           typeEnv                            // the bindings the fields being built resolve under: the Instantiation whose struct is extracted (extractUnder)
	instances        map[string]*instance               // provisional ShapeRef name -> struct Instantiation it refers to (structInstantiation)
	baseAssign       map[string]string                  // "dir\x00Generic" -> the name its Instantiations' component names start with (genericBaseName)
	baseUsed         map[string]bool                    // generic base names already taken
}

// New creates a new project analyzer
func New(projectRoot string) *ProjectAnalyzer {
	// Resolve to an absolute path so filepath.Walk sees the root by its real
	// directory name. A relative root of "." (the CLI default and the
	// README's documented invocation) otherwise reaches shouldSkipDir as the
	// name ".", which skips the walk root and discovers zero modules.
	if abs, err := filepath.Abs(projectRoot); err == nil {
		projectRoot = abs
	}
	return &ProjectAnalyzer{
		projectRoot:    projectRoot,
		fileSet:        token.NewFileSet(),
		constants:      make(map[string]string),
		typeRegistry:   make(map[string]*models.TypeInfo),
		pkgCache:       make(map[string]map[string]*ast.File),
		chainMemo:      make(map[chainMemoKey]chainMemoEntry),
		nameAssign:     make(map[string]string),
		usedNames:      make(map[string]struct{}),
		directives:     map[string]map[int]*directiveGroup{},
		directiveFiles: map[string]struct{}{},
		uintptrWarned:  make(map[string]struct{}),
		fieldWarned:    make(map[string]struct{}),
		fieldWarnings:  make(map[string]int),
		fieldSites:     make(map[*models.TypeShape]fieldSite),
		literalCycles:  make(map[string]string),
		instances:      make(map[string]*instance),
		baseAssign:     make(map[string]string),
		baseUsed:       make(map[string]bool),
	}
}

// addWarningf records a non-fatal diagnostic (e.g. a route whose path could not
// be resolved to a literal). Callers surface these to the user after analysis.
func (a *ProjectAnalyzer) addWarningf(format string, args ...any) {
	a.warnings = append(a.warnings, fmt.Sprintf(format, args...))
}

// Warnings returns a copy of the non-fatal diagnostics collected during the last
// analysis. The returned slice is cloned so callers cannot mutate analyzer state.
func (a *ProjectAnalyzer) Warnings() []string {
	return slices.Clone(a.warnings)
}

// UnresolvedRoutes returns a copy of the Unresolved routes collected during the
// last analysis — the registrations the walk found but whose path it could not
// reduce to a string (see CONTEXT.md, "Unresolved route"). Each entry has a
// companion warning in Warnings; the count is derived from this list, never
// stored. The slice is cloned so callers cannot mutate analyzer state.
func (a *ProjectAnalyzer) UnresolvedRoutes() []models.UnresolvedRoute {
	out := slices.Clone(a.unresolvedRoutes)
	// Sorted by source position so the rendered order is a property of the
	// project's source, not of the directory/file walk order (which varies with
	// discovery and would make the CLI output unstable across platforms).
	slices.SortStableFunc(out, func(x, y models.UnresolvedRoute) int {
		if c := strings.Compare(x.File, y.File); c != 0 {
			return c
		}
		if c := cmp.Compare(x.Line, y.Line); c != 0 {
			return c
		}
		return cmp.Compare(x.Col, y.Col)
	})
	return out
}

// warnDepthExceeded records ONE diagnostic the first time the registration depth
// cap truncates a type chain (from EITHER recursion cycle — field-ref or
// embedded promotion), so --strict surfaces the pathological input without
// flooding. The latch is what makes "warn once" real: addWarningf just appends,
// and this can fire many times on a branching over-depth input. It takes no type
// name on purpose — extractStructFields (Cycle B) has no type name at its
// truncation point, so a generic message lets BOTH cycles share one helper.
func (a *ProjectAnalyzer) warnDepthExceeded() {
	if a.depthWarned {
		return
	}
	a.depthWarned = true
	a.addWarningf("type nesting exceeded the registration depth limit (%d) — schema truncated; check for an unbounded or excessively deep type chain", maxTypeRegistrationDepth)
}

// isFrameworkType checks if a type should be filtered out as a framework type.
// Returns true for framework types that shouldn't be treated as request/response types.
func (a *ProjectAnalyzer) isFrameworkType(typeName, pkgName string) bool {
	// Standard framework types (HandlerContext, IAPIError, error)
	if typeName == frameworkTypeHandlerContext ||
		typeName == frameworkTypeAPIError ||
		typeName == frameworkTypeError {
		return true
	}

	// Qualified server package types (server.HandlerContext, server.IAPIError)
	if pkgName == frameworkPkgServer &&
		(typeName == frameworkTypeHandlerContext || typeName == frameworkTypeAPIError) {
		return true
	}

	return false
}

// AnalyzeProject discovers modules and routes from a go-bricks project
func (a *ProjectAnalyzer) AnalyzeProject() (*models.Project, error) {
	project := &models.Project{
		Name:        "Go-Bricks API",
		Version:     "1.0.0",
		Description: "Generated API specification",
		Modules:     []models.Module{},
	}

	// Reset per-run state so repeated analyses on the same analyzer don't
	// accumulate stale warnings or type-registry entries.
	a.warnings = nil
	a.unresolvedRoutes = nil
	a.typeRegistry = make(map[string]*models.TypeInfo)
	a.pkgCache = make(map[string]map[string]*ast.File)
	a.chainMemo = make(map[chainMemoKey]chainMemoEntry)
	a.directives = make(map[string]map[int]*directiveGroup)
	a.directiveFiles = make(map[string]struct{})
	a.metaPending = nil
	a.statedDecls = nil
	a.schemaVerdicts = nil
	a.nameAssign = make(map[string]string)
	a.usedNames = make(map[string]struct{})
	a.depthWarned = false
	a.tagWarned = nil
	a.uintptrWarned = make(map[string]struct{})
	a.fieldWarned = make(map[string]struct{})
	a.fieldWarnings = make(map[string]int)
	a.fieldSites = make(map[*models.TypeShape]fieldSite)
	a.openLiterals = nil
	a.literalCycles = make(map[string]string)
	a.literalExtracts = 0
	a.literalRoot = nil
	a.literalWarned = false
	a.methodSetMemo = nil
	a.methodSetCuts = 0

	// Discover project metadata from go.mod
	a.discoverProjectMetadata(project)

	// Discover modules by walking the project directory
	modules, err := a.discoverModules()
	if err != nil {
		return nil, fmt.Errorf("failed to discover modules: %w", err)
	}

	// Every module's routes are known: keep the first registration of each
	// route node, project-wide, and warn on the rest.
	a.dropDuplicateRoutes(modules)
	// Only now, with every loser dropped, register the meta types the kept
	// routes' //openapi:meta directives name: a loser's would be an orphan.
	a.registerRouteMeta(modules)

	project.Modules = modules
	project.Types = a.typeRegistry
	return project, nil
}

// discoverProjectMetadata extracts project information from go.mod
func (a *ProjectAnalyzer) discoverProjectMetadata(project *models.Project) {
	goModPath := filepath.Join(a.projectRoot, goModFileName)
	if a.validateProjectPath(goModPath) != nil {
		return // Skip if path validation fails
	}
	// #nosec G304 - goModPath is validated to be within project root
	content, err := os.ReadFile(goModPath)
	if err != nil {
		return
	}
	a.parseGoModForProjectName(project, content)
}

// parseGoModForProjectName extracts the project name from go.mod content
func (a *ProjectAnalyzer) parseGoModForProjectName(project *models.Project, content []byte) {
	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "module ") {
			continue
		}
		moduleName := strings.TrimSpace(strings.TrimPrefix(line, "module"))
		a.modulePath = moduleName // full module path for in-module import resolution
		// Extract just the last part as the project name
		parts := strings.Split(moduleName, "/")
		if len(parts) > 0 {
			name := parts[len(parts)-1]
			if name != "" {
				project.Name = strings.ToUpper(name[:1]) + name[1:] + " API"
			}
		}
		break
	}
}

// discoverModules finds all go-bricks modules in the project and, afterward,
// surfaces near-miss diagnostics for packages that produced no real module and
// Detached directives in the files the walk visited.
func (a *ProjectAnalyzer) discoverModules() ([]models.Module, error) {
	d := &moduleDiscoverer{
		analyzer:   a,
		modules:    []models.Module{},
		seen:       make(map[string]bool),
		moduleDirs: make(map[string]bool),
		nearMiss:   make(map[string]nearMissCandidate),
		files:      make(map[string]bool),
	}

	err := filepath.Walk(a.projectRoot, d.walk)

	// Surface a near-miss only for a directory (Go package) that produced no real
	// module — so a struct that looks like a module but has a wrong RegisterRoutes
	// signature does not silently drop its routes, while a package that does have a
	// valid module (anywhere in it) is never falsely flagged. Sorted for
	// deterministic output across the unordered walk.
	dirs := make([]string, 0, len(d.nearMiss))
	for dir := range d.nearMiss {
		if !d.moduleDirs[dir] {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	for _, dir := range dirs {
		c := d.nearMiss[dir]
		a.addWarningf("struct %q in %s has Name, Init, and Shutdown but an unrecognized %s signature; "+
			"it is skipped and its routes are omitted (want func(*server.HandlerRegistry, server.RouteRegistrar))",
			c.structName, c.relFile, moduleMethodRegisterRoutes)
	}

	// Every registration the walk will ever recognise has now been recognised.
	a.warnDetachedDirectives(d.files)

	return d.modules, err
}

// nearMissCandidate identifies a struct that looks like a module but has an
// unrecognized RegisterRoutes signature, plus a project-relative file path so the
// diagnostic can point the user at the right package.
type nearMissCandidate struct {
	structName string
	relFile    string
}

// moduleDiscoverer holds the state for module discovery
type moduleDiscoverer struct {
	analyzer   *ProjectAnalyzer
	modules    []models.Module
	seen       map[string]bool              // module directories already added (dedup modules)
	moduleDirs map[string]bool              // directories that produced a real module
	nearMiss   map[string]nearMissCandidate // directory -> first near-miss struct
	files      map[string]bool              // Go source files the walk visited: this service's own code
}

// walk is the callback function for filepath.Walk to discover modules
func (d *moduleDiscoverer) walk(path string, info os.FileInfo, err error) error {
	if err != nil {
		return nil // Skip errors to continue discovery
	}

	if info.IsDir() {
		if d.dirShouldSkip(path, info.Name()) {
			return filepath.SkipDir
		}
		return nil
	}

	if !strings.HasSuffix(path, goFileExt) || strings.HasSuffix(path, testFileExt) {
		return nil
	}
	d.files[path] = true

	module, nearMiss, err := d.analyzer.analyzeGoFile(path)
	if err != nil {
		d.warnSkippedFile(path, err)
		return nil
	}

	dir := filepath.Dir(path)
	if module != nil {
		d.moduleDirs[dir] = true
		if !d.seen[dir] {
			d.modules = append(d.modules, *module)
			d.seen[dir] = true
		}
		return nil
	}

	if nearMiss != "" {
		d.recordNearMiss(dir, path, nearMiss)
	}

	return nil
}

// warnSkippedFile records a warning that path could not be parsed and was
// therefore skipped: it may have declared modules/routes that are now missing
// from the spec, so this is surfaced so --strict can gate on the drop.
func (d *moduleDiscoverer) warnSkippedFile(path string, err error) {
	rel, relErr := filepath.Rel(d.analyzer.projectRoot, path)
	if relErr != nil {
		rel = path
	}
	d.analyzer.addWarningf("skipping %s: %v", rel, err)
}

// recordNearMiss records the first near-miss struct found in dir (a struct
// that looks like a module but has an unrecognized RegisterRoutes signature),
// so discoverModules can warn about it iff the package never produced a real
// module.
func (d *moduleDiscoverer) recordNearMiss(dir, path, nearMiss string) {
	if _, ok := d.nearMiss[dir]; !ok {
		rel, relErr := filepath.Rel(d.analyzer.projectRoot, path)
		if relErr != nil {
			rel = path
		}
		d.nearMiss[dir] = nearMissCandidate{structName: nearMiss, relFile: rel}
	}
}

// shouldSkipDir checks if a directory should be skipped during discovery
func shouldSkipDir(name string) bool {
	return name == vendorDir || name == gitDir || strings.HasPrefix(name, ".") || name == nodeModulesDir
}

// dirShouldSkip reports whether the walk should skip a directory entirely: a
// name-based skip (vendor/.git/dotdirs/node_modules) OR a non-root
// subdirectory that is its own Go module (has a go.mod).
func (d *moduleDiscoverer) dirShouldSkip(path, name string) bool {
	if shouldSkipDir(name) {
		return true
	}
	if filepath.Clean(path) != filepath.Clean(d.analyzer.projectRoot) {
		if _, err := os.Stat(filepath.Join(path, goModFileName)); err == nil {
			return true // nested Go module: not part of this service
		}
	}
	return false
}

// parseGoFile is the single entry point for parsing a source file into the
// shared FileSet: it parses with comments and indexes Directives, so
// the "every parsed file is directive-indexed" invariant holds by
// construction. src may be nil (the parser reads the file) or the file's
// bytes when the caller already read them; it is typed any because a typed
// nil []byte would make parser.ParseFile parse empty source instead of
// reading the file.
func (a *ProjectAnalyzer) parseGoFile(filePath string, src any) (*ast.File, error) {
	astFile, err := parser.ParseFile(a.fileSet, filePath, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	a.indexDirectives(astFile)
	return astFile, nil
}

// analyzeGoFile parses a Go file and extracts module information. The second
// return value is the name of a near-miss module struct found in the file (empty
// if none); discoverModules resolves it against the set of packages that produced
// a real module before deciding whether to warn.
func (a *ProjectAnalyzer) analyzeGoFile(filePath string) (module *models.Module, nearMiss string, err error) {
	if err := a.validateGoFilePath(filePath); err != nil {
		return nil, "", fmt.Errorf("invalid file path %s: %w", filePath, err)
	}

	// #nosec G304 - filePath validated within project root (incl. symlink
	// resolution) by validateGoFilePath before this read.
	src, err := os.ReadFile(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read file %s: %w", filePath, err)
	}

	// Parse the Go file
	astFile, err := a.parseGoFile(filePath, src)
	if err != nil {
		return nil, "", fmt.Errorf("failed to parse file %s: %w", filePath, err)
	}

	// Extract constants first (needed for route path resolution)
	a.extractConstants(astFile)

	// Check if this file contains a go-bricks module
	module, structName, nearMiss := a.extractModuleFromAST(astFile, filePath)
	if module == nil {
		return nil, nearMiss, nil // Not a module file (nearMiss may be set)
	}

	// Extract routes from the RegisterRoutes method, including other files in
	// the package. Each route's Module is set at build time (the discovering
	// module's name, overridable per route via server.WithModule).
	module.Routes = a.extractRoutesFromPackage(astFile, filePath, structName, module.Name)

	// Stamp the owning package onto each route (no per-route override exists
	// for Package) so later passes can disambiguate component names.
	for i := range module.Routes {
		module.Routes[i].Package = module.Package
	}

	return module, "", nil
}

// extractModuleFromAST checks if the AST contains a go-bricks module. It also
// returns the name of a "near miss" struct (looks like a module but has an
// unrecognized RegisterRoutes signature) found in this file, so discoverModules
// can warn about it iff the package has no real module.
func (a *ProjectAnalyzer) extractModuleFromAST(astFile *ast.File, filePath string) (module *models.Module, structName, nearMiss string) {
	structName, nearMiss = a.findModuleStruct(astFile, filePath)
	if structName == "" {
		return nil, "", nearMiss
	}

	// Use package name as module name and extract package-level description
	moduleDescription := a.extractPackageDescription(astFile)
	packageName := astFile.Name.Name

	module = &models.Module{
		Name:        packageName,
		Package:     packageName,
		Description: moduleDescription,
		Routes:      []models.Route{},
	}
	return module, structName, ""
}

// findModuleStruct iterates declarations to find a go-bricks module struct. It
// returns the first valid module struct (and an empty nearMiss, since the package
// then has a module); if no module is found it returns the first near-miss struct
// (valid Name+Init but an unrecognized RegisterRoutes signature) so the caller can
// surface it.
func (a *ProjectAnalyzer) findModuleStruct(astFile *ast.File, filePath string) (moduleStruct, nearMiss string) {
	for _, name := range structTypeNames(astFile) {
		isModule, isNearMiss := a.hasModuleMethods(astFile, name, filePath)
		if isModule {
			return name, ""
		}
		if isNearMiss && nearMiss == "" {
			nearMiss = name
		}
	}
	return "", nearMiss
}

// structTypeNames returns the names of all struct type declarations in the file.
func structTypeNames(astFile *ast.File) []string {
	var names []string
	for _, decl := range astFile.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			if typeSpec, ok := spec.(*ast.TypeSpec); ok {
				if _, isStruct := typeSpec.Type.(*ast.StructType); isStruct {
					names = append(names, typeSpec.Name.Name)
				}
			}
		}
	}
	return names
}

// hasModuleMethods reports whether a struct is a go-bricks module, and — when it
// is not — whether it is a "near miss": it has a valid Name and Init and declares
// a RegisterRoutes method, but that method's signature is unrecognized. A near
// miss is a struct the developer almost certainly intended as a module; the
// caller decides whether to surface it (only when the package has no real module,
// resolved in discoverModules) so a single signature typo doesn't drop a module's
// routes with no feedback.
func (a *ProjectAnalyzer) hasModuleMethods(astFile *ast.File, structName, filePath string) (isModule, isNearMiss bool) {
	requiredMethods := map[string]bool{
		moduleMethodName:           false,
		moduleMethodInit:           false,
		moduleMethodRegisterRoutes: false,
		moduleMethodShutdown:       false,
	}

	files, err := a.parsePackage(filePath, astFile.Name.Name)
	if err != nil || files == nil {
		files = map[string]*ast.File{filePath: astFile}
	}
	for _, file := range files {
		serverAliases := a.extractImportAliases(file, serverImportPath)
		appAliases := a.extractImportAliases(file, appImportPath)
		a.collectMethodFlagsFromFile(file, structName, requiredMethods, serverAliases, appAliases)
	}

	// A real module satisfies the go-bricks Module interface (Name + Init +
	// Shutdown) and registers routes. Requiring Shutdown avoids treating a
	// non-compliant struct as a module (which would also wrongly suppress a
	// near-miss diagnostic for its package).
	isCore := requiredMethods[moduleMethodName] &&
		requiredMethods[moduleMethodInit] &&
		requiredMethods[moduleMethodShutdown]
	if isCore && requiredMethods[moduleMethodRegisterRoutes] {
		return true, false
	}
	// Near miss: a complete module shape (Name + Init + Shutdown) that declares a
	// RegisterRoutes method (by name) but with an unrecognized signature.
	nearMiss := isCore && a.structDeclaresMethod(files, structName, moduleMethodRegisterRoutes)
	return false, nearMiss
}

// structDeclaresMethod reports whether any file declares a method named
// methodName on structName, regardless of the method's signature.
func (a *ProjectAnalyzer) structDeclaresMethod(files map[string]*ast.File, structName, methodName string) bool {
	for _, file := range files {
		for _, decl := range file.Decls {
			funcDecl, ok := decl.(*ast.FuncDecl)
			if !ok || funcDecl.Name.Name != methodName {
				continue
			}
			if a.isMethodOnStruct(funcDecl.Recv, structName) {
				return true
			}
		}
	}
	return false
}

// isMethodOnStruct checks if a function is a method on the specified struct
func (a *ProjectAnalyzer) isMethodOnStruct(recv *ast.FieldList, structName string) bool {
	if recv == nil || len(recv.List) == 0 {
		return false
	}

	field := recv.List[0]
	switch t := field.Type.(type) {
	case *ast.StarExpr:
		if ident, ok := t.X.(*ast.Ident); ok {
			return ident.Name == structName
		}
	case *ast.Ident:
		return t.Name == structName
	}

	return false
}

// isModuleDepsField checks if a field is of type *app.ModuleDeps
func (a *ProjectAnalyzer) isModuleDepsField(field *ast.Field) bool {
	starExpr, ok := field.Type.(*ast.StarExpr)
	if !ok {
		return false
	}

	selExpr, ok := starExpr.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}

	pkgIdent, ok := selExpr.X.(*ast.Ident)
	if !ok {
		return false
	}

	return pkgIdent.Name == frameworkPkgApp && selExpr.Sel.Name == frameworkTypeModuleDeps
}

// extractRoutesFromPackage extracts route registrations for the module across
// the entire package. moduleName is stamped onto each route at build time (a
// per-route server.WithModule option overrides it).
func (a *ProjectAnalyzer) extractRoutesFromPackage(astFile *ast.File, filePath, structName, moduleName string) []models.Route {
	// One route-node set for the module's whole walk: every file and every
	// delegate walker, so a losing registration never registers its payload.
	nodes := routeNodes{}
	files, err := a.parsePackage(filePath, astFile.Name.Name)
	if err != nil || files == nil {
		return a.collectRoutesFromFile(astFile, filePath, structName, moduleName, map[string]struct{}{frameworkPkgServer: {}}, nodes)
	}

	var routes []models.Route

	// Reset constants map to prevent leakage from previous packages
	a.constants = make(map[string]string)

	// First collect constants so paths can be resolved regardless of declaration order
	for _, file := range files {
		a.extractConstants(file)
	}

	// Sorted, so the first of two registrations of one route node is the same
	// on every run (map order would pick a different winner between files).
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		aliases := a.extractImportAliases(file, serverImportPath)
		if len(aliases) == 0 {
			continue
		}
		// Each file is walked with its OWN path: the resolver skips the file
		// whose path it is given, so pairing this AST with the Module-struct
		// file's path would hide that file's named types from every handler here.
		routes = append(routes, a.collectRoutesFromFile(file, path, structName, moduleName, aliases, nodes)...)
	}

	return routes
}

// collectRoutesFromFile gathers routes for a specific module struct from a single file
func (a *ProjectAnalyzer) collectRoutesFromFile(astFile *ast.File, filePath, structName, moduleName string, serverAliases map[string]struct{}, nodes routeNodes) []models.Route {
	var routes []models.Route

	for _, decl := range astFile.Decls {
		funcDecl, ok := decl.(*ast.FuncDecl)
		if !ok || funcDecl.Name.Name != moduleMethodRegisterRoutes || funcDecl.Body == nil {
			continue
		}

		if !a.isMethodOnStruct(funcDecl.Recv, structName) {
			continue
		}

		if !a.isValidRegisterRoutesSignature(funcDecl, serverAliases) {
			continue
		}

		recvVar := receiverVarName(funcDecl.Recv)
		_, rootRegistrar := a.routeRegistrarParam(funcDecl, serverAliases)
		routes = append(routes, a.extractRoutesFromFuncBodyWithAliases(funcDecl.Body, &walkSetup{
			astFile:       astFile,
			filePath:      filePath,
			structName:    structName,
			recvVar:       recvVar,
			rootRegistrar: rootRegistrar,
			moduleName:    moduleName,
			serverAliases: serverAliases,
			signature:     funcDecl.Type,
			nodes:         nodes,
		})...)
	}

	return routes
}

// extractRoutesFromFuncBody extracts route registrations from a function body
// using only the default "server" alias and no handler/helper context.
func (a *ProjectAnalyzer) extractRoutesFromFuncBody(body *ast.BlockStmt) []models.Route {
	return a.extractRoutesFromFuncBodyWithAliases(body, &walkSetup{
		serverAliases: map[string]struct{}{frameworkPkgServer: {}},
	})
}

// walkSetup is the per-method context for walking a RegisterRoutes body,
// grouped so the walk entry point keeps a sane arity (Sonar S107).
type walkSetup struct {
	astFile       *ast.File
	signature     *ast.FuncType
	filePath      string
	structName    string
	recvVar       string
	rootRegistrar string
	moduleName    string
	serverAliases map[string]struct{}
	nodes         routeNodes // the module's route-node set; nil tracks nothing
}

// extractRoutesFromFuncBodyWithAliases walks a RegisterRoutes body (and the
// same-receiver helper methods and handler-field delegates it calls) to
// collect every route registration, including those nested inside
// if/for/range/blocks and those registered on a r.Group(prefix) registrar.
func (a *ProjectAnalyzer) extractRoutesFromFuncBodyWithAliases(body *ast.BlockStmt, setup *walkSetup) []models.Route {
	w := &routeWalker{
		a:             a,
		astFile:       setup.astFile,
		filePath:      setup.filePath,
		structName:    setup.structName,
		recvVar:       setup.recvVar,
		moduleName:    setup.moduleName,
		serverAliases: setup.serverAliases,
		constants:     a.constants,
		signature:     setup.signature,
		nodes:         setup.nodes,
		// Seed the recursion stack with the entry method so a helper that calls
		// back into RegisterRoutes cannot re-walk it (cycle guard for the root).
		stack: map[string]bool{walkStackKey(setup.filePath, setup.structName, moduleMethodRegisterRoutes): true},
	}
	// The method's own registrar param is a known registrar with no prefix;
	// holding a binding is what fail-loud delegation checks key on.
	seed := prefixMap{}
	if setup.rootRegistrar != "" {
		seed[setup.rootRegistrar] = registrarPrefix{resolved: true}
	}
	w.walkBody(body, seed)
	return w.routes
}

// walkStackKey is the cycle-guard key for a registration method, qualified by
// the file's directory (= package): bare struct names collide across packages
// in nested delegation chains (Handler is a common delegate name), and a false
// collision silently drops the deeper package's routes.
func walkStackKey(filePath, structName, method string) string {
	return filepath.Dir(filePath) + "#" + structName + "." + method
}

// routeWalker collects routes from a RegisterRoutes method body and the
// same-receiver helper methods / handler-field delegates it transitively calls.
type routeWalker struct {
	a             *ProjectAnalyzer
	astFile       *ast.File
	filePath      string
	structName    string // struct owning the walked method, for handler resolution
	recvVar       string // receiver var name of the walked method; "" if none
	moduleName    string // owning go-bricks module name, stamped on routes at build time
	serverAliases map[string]struct{}
	// constants is the package-level string constants of the package that
	// declares the walked method: the outermost scope a route path or group
	// prefix resolves against (see resolvePathExpr).
	constants map[string]string
	// signature is the walked method's own function type; its parameters and
	// named results bind names for the whole body and so must shadow
	// package-level constants of the same name.
	signature *ast.FuncType
	stack     map[string]bool // "<struct>.<method>" keys currently on the walk stack (cycle guard)
	// delegates memoizes per-field delegate resolution for this walk: the
	// struct/package/alias lookup would otherwise rerun on every matching
	// call node (nil entry = resolution failed).
	delegates map[string]*delegateContext
	// localNames is the set of names locally declared (:= or var) anywhere in
	// the walked body — a body-wide, not block-scoped, approximation (see
	// collectLocalNames). A bare call to one of these names binds to the
	// local, never a same-named package-level function.
	localNames map[string]bool
	// shadows is where the walked body hides a name behind a local, so that
	// a local named like the server import is not read as the package.
	shadows shadowIndex
	// nodes is the owning module's route-node set, shared with every walker
	// of the module (see routeNodes).
	nodes routeNodes
	// viaSite is the chain of delegate calls that led to this walker, each a
	// file:line:col, innermost first and joined by " via " ("" for a
	// RegisterRoutes body itself), so a helper called twice, at any depth,
	// yields two distinguishable registration sites.
	viaSite string
	routes  []models.Route
}

// walkBody collects server.METHOD route registrations from a body (with
// r.Group(prefix) prefixes applied) and recurses into same-receiver helpers.
// seed carries registrar->prefix bindings inherited from a caller (so a helper
// invoked with a grouped registrar inherits that group's prefix).
//
// Registrar writes are recorded in the same scoped walk that visits the
// registrations, so each registration reads the registrar binding in effect at
// its own position (see registrarTracker), never the last one in the body.
func (w *routeWalker) walkBody(body *ast.BlockStmt, seed prefixMap) {
	if body == nil {
		return
	}
	outer := funcTypeBindings(w.signature, w.recvVar, body.Pos())
	registrars := newRegistrarTracker(body, outer, seed)
	maps.Copy(registrars.proven, w.typedRegistrars(body))
	if w.localNames == nil {
		w.localNames = map[string]bool{}
	}
	for name := range collectLocalNames(body) {
		w.localNames[name] = true
	}
	w.shadows = newShadowIndex(&ast.FuncDecl{Body: body})
	w.shadows.add(outer, body.End())
	walkScoped(body, outer, func(n ast.Node, scopes constScopes) {
		registrars.advance(n)
		view := bindingView{scopes: scopes, registrars: registrars}
		if call, ok := n.(*ast.CallExpr); ok {
			w.visitCall(call, view)
			return
		}
		w.recordBindings(n, view)
	})
}

// typedRegistrars returns the variables body declares as server.RouteRegistrar:
// the parameters of its closures, and var declarations with that type. Each
// enters scope where scopeBindings puts it.
func (w *routeWalker) typedRegistrars(body *ast.BlockStmt) map[declKey]bool {
	typed := map[declKey]bool{}
	add := func(names []*ast.Ident, t ast.Expr, from token.Pos) {
		if !w.a.isRouteRegistrarType(t, w.serverAliases) {
			return
		}
		for _, name := range names {
			typed[declKey{name: name.Name, from: from}] = true
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.FuncLit:
			for _, p := range d.Type.Params.List {
				add(p.Names, p.Type, d.Body.Pos())
			}
		case *ast.ValueSpec:
			add(d.Names, d.Type, d.End())
		}
		return true
	})
	return typed
}

// visitCall dispatches one call node to the route builders, falling through to
// helper recursion when the call is not itself a route registration.
func (w *routeWalker) visitCall(call *ast.CallExpr, view bindingView) {
	if route := w.routeFromCall(call, view); route != nil {
		w.routes = append(w.routes, *route)
		return
	}
	if route := w.routeFromAddCall(call, view); route != nil {
		w.routes = append(w.routes, *route)
		return
	}
	if route := w.routeFromWebSocketCall(call, view); route != nil {
		w.routes = append(w.routes, *route)
		return
	}
	w.maybeRecurseHelper(call, view)
}

// recordBindings records the registrar bindings node n writes (see
// bindingWrites). A Group(...) call or a known registrar makes its target a
// registrar; any other value replaces the binding of a variable that already
// is one with an untraced binding, so its routes fail loudly instead of
// keeping a stale prefix, and leaves every other variable alone.
func (w *routeWalker) recordBindings(n ast.Node, view bindingView) {
	writes, at := bindingWrites(n)
	if len(writes) == 0 {
		return
	}
	// Go evaluates every right-hand side before assigning any, so each value
	// is read from the bindings in effect before the statement.
	values := make([]registrarPrefix, len(writes))
	traced := make([]bool, len(writes))
	proven := make([]bool, len(writes))
	for i := range writes {
		values[i], traced[i] = w.writtenValue(writes[i].rhs, view)
		proven[i] = w.provenRegistrar(writes[i].rhs, view)
	}
	for i := range writes {
		key := keyAt(writes[i].lhs.Name, at, view.scopes)
		if traced[i] || view.registrars.holds(key) {
			view.registrars.assign(key, n.Pos(), at, values[i])
		}
		if proven[i] {
			view.registrars.proven[key] = true
		}
	}
}

// writtenValue is the registrar binding an expression carries, assigned or
// passed as a registrar argument: the composed prefix of a Group(...) or
// server.TenantOwnedGroup(...) call, or a known registrar's own binding,
// parenthesized or not. A Group call counts on any variable, or on another
// such call (r.Group("/a").Group("/b")). traced is false for anything else,
// whose binding is untraced.
func (w *routeWalker) writtenValue(rhs ast.Expr, view bindingView) (value registrarPrefix, traced bool) {
	rhs = ast.Unparen(rhs)
	if parent, arg, ok := groupCallArg(rhs); ok && w.opensGroup(parent) {
		return w.groupBinding(w.parentBinding(parent, view), arg, view), true
	}
	if parent, arg, ok := w.tenantGroupArgs(rhs); ok {
		return w.groupBinding(w.parentBinding(parent, view), arg, view), true
	}
	if ident, ok := rhs.(*ast.Ident); ok {
		if known, exists := view.registrar(ident); exists {
			return known, true
		}
	}
	return untracedPrefix(), false
}

// opensGroup reports whether a Group call on parent is read as opening a
// group: parent is a variable, or itself opens one. A Group method on any
// other expression (db.Model(x).Group("a")) is not a registrar's.
func (w *routeWalker) opensGroup(parent ast.Expr) bool {
	if _, isIdent := parent.(*ast.Ident); isIdent {
		return true
	}
	if _, _, ok := w.tenantGroupArgs(parent); ok {
		return true
	}
	outer, _, ok := groupCallArg(parent)
	return ok && w.opensGroup(outer)
}

// isRegistrar reports whether expr is read as a registrar where nothing says
// one is expected: a known one, or a call that surely opens a group
// (provenRegistrar). writtenValue also reads a Group call on a variable the
// walk holds no binding for, which is wrong here: slog.Group("http") is no
// registrar, and neither is a group opened on a variable that holds such a
// value.
func (w *routeWalker) isRegistrar(expr ast.Expr, view bindingView) bool {
	if ident, ok := ast.Unparen(expr).(*ast.Ident); ok {
		_, known := view.registrar(ident)
		return known
	}
	return w.provenRegistrar(expr, view)
}

// provenRegistrar reports whether expr is a registrar by more than a Group
// method: a variable proven to be one (bindingView.proven), a
// server.TenantOwnedGroup(...) call, or a Group(...) call on either.
func (w *routeWalker) provenRegistrar(expr ast.Expr, view bindingView) bool {
	expr = ast.Unparen(expr)
	if ident, ok := expr.(*ast.Ident); ok {
		return view.proven(ident)
	}
	if _, _, ok := w.tenantGroupArgs(expr); ok {
		return true
	}
	parent, _, ok := groupCallArg(expr)
	return ok && w.provenRegistrar(parent, view)
}

// registrarName names a registrar expression in a diagnostic: the variable,
// or the call that opens an inline group.
func registrarName(expr ast.Expr) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Name
	case *ast.CallExpr:
		return types.ExprString(e.Fun)
	default:
		return ""
	}
}

// tenantGroupArgs narrows an expression to
// `server.TenantOwnedGroup(parent, prefix, policy)`, honoring an aliased
// server import that no local hides, and returns the parent registrar and
// prefix arguments.
func (w *routeWalker) tenantGroupArgs(expr ast.Expr) (parent, prefix ast.Expr, ok bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) < 2 {
		return nil, nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != tenantOwnedGroupFuncName {
		return nil, nil, false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !w.a.aliasContains(w.serverAliases, pkg.Name, frameworkPkgServer) || w.shadows.shadows(pkg.Name, pkg.Pos()) {
		return nil, nil, false
	}
	return call.Args[0], call.Args[1], true
}

// parentBinding is the binding of the registrar a group is opened on. An
// identifier the walk holds no binding for — a closure parameter under a fresh
// name, a package-level variable, a local not assigned a registrar —
// contributes an empty, resolved prefix. One that shadows a group registrar is
// untraced (see bindingView.shadowedRegistrar), and so is any other expression
// writtenValue cannot follow.
func (w *routeWalker) parentBinding(parent ast.Expr, view bindingView) registrarPrefix {
	value, traced := w.writtenValue(parent, view)
	if _, isIdent := ast.Unparen(parent).(*ast.Ident); isIdent && !traced {
		return registrarPrefix{resolved: true}
	}
	return value
}

// groupBinding is the accumulated prefix of a group opened on a registrar
// bound to inherited: that binding plus the resolved argument in go-bricks'
// canonical prefix form (normalizeGroupPrefix), so the accumulated prefix is
// canonical and joinRoutePath can join it to a route path. The argument is
// resolved through the same lexical constant chain as a route path, so a group
// opened on a function-local constant keeps its prefix. An unresolvable arg (or
// an unresolved parent) still yields a registrar — with resolved=false, so the
// routes registered on it fail loudly instead of losing their prefix.
func (w *routeWalker) groupBinding(inherited registrarPrefix, arg ast.Expr, view bindingView) registrarPrefix {
	value, resolved := resolvePathExpr(arg, view.scopes, w.constants)
	return registrarPrefix{
		path:     inherited.path + normalizeGroupPrefix(value),
		resolved: inherited.resolved && resolved,
		cause:    inherited.cause,
	}
}

// collectLocalNames returns the set of names locally declared anywhere in
// body via a short variable declaration (x := ...) or a var statement, so
// maybeRecurseHelper can tell a bare call to one of these names apart from a
// call to a same-named package-level function: Go binds the call to the local
// (almost always a closure shadowing a helper of the same name), never the
// package declaration. It is a body-wide, not block-scoped, approximation —
// unlike registrar bindings, which registrarTracker scopes lexically.
//
// Over-skipping is possible only when a package helper's name collides with
// an unrelated func-typed local declared in a different block of the same
// body; that is a rare theoretical false-negative, accepted as out of
// proportion to fix with full block-scope tracking.
func collectLocalNames(body *ast.BlockStmt) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			addDefinedNames(names, stmt)
		case *ast.GenDecl:
			addVarNames(names, stmt)
		}
		return true
	})
	return names
}

// addDefinedNames records into names the identifiers bound by a short
// variable declaration (x := ...), skipping the blank identifier.
func addDefinedNames(names map[string]bool, stmt *ast.AssignStmt) {
	if stmt.Tok != token.DEFINE {
		return
	}
	for _, lhs := range stmt.Lhs {
		if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
			names[id.Name] = true
		}
	}
}

// addVarNames records into names the identifiers bound by a var
// declaration, skipping the blank identifier.
func addVarNames(names map[string]bool, stmt *ast.GenDecl) {
	if stmt.Tok != token.VAR {
		return
	}
	for _, spec := range stmt.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, id := range vs.Names {
			if id.Name != "_" {
				names[id.Name] = true
			}
		}
	}
}

// routeFromCall builds a route from a server.METHOD(...) call, or nil if the call
// is not a route registration. Unresolvable paths drop the route with a warning.
func (w *routeWalker) routeFromCall(call *ast.CallExpr, view bindingView) *models.Route {
	shape, ok := w.a.validateServerCall(call, w.serverAliases)
	if !ok {
		return nil
	}
	route := w.registeredRoute(call, "server."+shape.method, shape.method, shape.pathIdx, view)
	if route == nil {
		return nil
	}
	if !w.nodes.claim(route.NodeKey) {
		// A later registration of a route node the module already claimed:
		// dropDuplicateRoutes warns and removes it, so none of its payload
		// types may be registered (they would be orphan components).
		return route
	}
	if shape.handlerIdx() < len(call.Args) {
		handlerName, handler := w.a.extractHandlerInfo(call.Args[shape.handlerIdx()], w.astFile, w.filePath, w.structName)
		route.HandlerName = handlerName
		route.Request, route.Response = handler.request, handler.response
		route.SuccessStatus, route.NotModified = handler.successStatus, handler.notModified
		// Inferred error statuses land first; applyRouteDirectives unions the
		// declared ones on top.
		route.ErrorStatuses = handler.errorStatuses
		route.ResultWrapper = handler.wrapper
		route.ResponseHeaders = handler.headers
	}
	for i := shape.optsIdx(); i < len(call.Args); i++ {
		w.a.extractRouteMetadata(call.Args[i], route, w.serverAliases)
	}
	w.a.applyRouteDirectives(route, call.Pos())
	return route
}

// registeredRoute builds the bare route of a registration call that takes its
// registrar at Args[1] and its path at Args[pathIdx], or nil, with a warning
// naming form, when the path or the registrar's group prefix is unresolvable.
func (w *routeWalker) registeredRoute(call *ast.CallExpr, form, method string, pathIdx int, view bindingView) *models.Route {
	w.a.markDirectivesAttached(call.Pos())

	rawPath, resolved := resolvePathExpr(call.Args[pathIdx], view.scopes, w.constants)
	if !resolved {
		w.a.warnUnresolvedPath(call.Pos(), form)
		return nil
	}
	prefix, recv := w.registrarPrefixFor(call.Args[1], view)
	if !prefix.resolved {
		w.a.warnUnresolvedGroupPrefix(call.Pos(), form, recv, prefix)
		return nil
	}
	return w.baseRoute(call, method, joinRoutePath(prefix.path, rawPath))
}

// baseRoute builds the route a registration call declares for method and
// joined, the full path go-bricks joins: its OpenAPI-templated Path, the raw
// path, route-node key and site the duplicate-route pass reads, and the
// owning module (set at build time; a WithModule option overrides it, so no
// later stamping pass needs a zero-value sentinel).
func (w *routeWalker) baseRoute(call *ast.CallExpr, method, joined string) *models.Route {
	method = strings.ToUpper(method)
	return &models.Route{
		Method:     method,
		Tags:       []string{},
		Path:       normalizePath(joined),
		Module:     w.moduleName,
		SourcePath: joined,
		NodeKey:    routeNodeKey(method, joined),
		Site:       w.site(call),
	}
}

// site renders a call's position, followed by the delegate call chain that
// reached it, innermost first, when the call sits in a delegate.
func (w *routeWalker) site(call *ast.CallExpr) string {
	if w.viaSite == "" {
		return w.a.nodeLoc(call)
	}
	return w.a.nodeLoc(call) + " via " + w.viaSite
}

// delegateSite is the viaSite a child walker for the delegate call inherits:
// the call's own site, chain included, so two calls of one helper from the
// same outer delegate stay distinguishable.
func (w *routeWalker) delegateSite(call *ast.CallExpr) string {
	return w.site(call)
}

// addCallPrefix resolves a <registrar>.Add(...) call to its known group prefix.
// It returns ok=false (silently) unless the receiver is surely a registrar at
// the call's position (isRegistrar), a variable or a group opened inline: any
// other .Add is a map's, a slice wrapper's or a WaitGroup's. recv names the
// receiver (registrarName) in a warning on a malformed registrar route.
func (w *routeWalker) addCallPrefix(call *ast.CallExpr, view bindingView) (prefix registrarPrefix, recv string, ok bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != addMethodName || !w.isRegistrar(sel.X, view) {
		return registrarPrefix{}, "", false
	}
	prefix, _ = w.writtenValue(sel.X, view)
	return prefix, registrarName(sel.X), true
}

// registrarPrefixFor resolves a route registration's registrar argument to the
// group prefix in effect at the registration. The prefix is unresolved when the
// argument names a group, or opens one inline, whose own prefix is unresolvable
// or path-dependent: the route must be dropped as an Unresolved route rather
// than emitted at a wrong path. An argument the walk cannot follow to a
// registrar carries no prefix and is not a failure. recv names the registrar in
// a diagnostic: the variable, or the call that opens an inline group.
func (w *routeWalker) registrarPrefixFor(arg ast.Expr, view bindingView) (prefix registrarPrefix, recv string) {
	recv = registrarName(arg)
	if known, traced := w.writtenValue(arg, view); traced {
		return known, recv
	}
	return registrarPrefix{resolved: true}, recv
}

// routeFromAddCall builds a bare route from a <registrar>.Add(method, path,
// handler, middleware...) call, or nil if the call is not a raw route
// registration on a known registrar. Unlike routeFromCall, Add carries no
// request/response models (its variadic is ...MiddlewareFunc, not RouteOption),
// so the emitted route has nil Request/Response — a bare route, matching what
// the framework records in its RouteDescriptor at runtime.
func (w *routeWalker) routeFromAddCall(call *ast.CallExpr, view bindingView) *models.Route {
	group, recv, ok := w.addCallPrefix(call, view)
	if !ok {
		return nil
	}
	w.a.markDirectivesAttached(call.Pos())
	if len(call.Args) < 3 {
		w.a.addWarningf("skipping a %s.Add route: expected at least 3 arguments (method, path, handler), got %d", recv, len(call.Args))
		return nil
	}

	m, ok := w.a.staticHTTPMethod(call.Args[0])
	if !ok || !w.a.isHTTPMethod(m) {
		w.a.addWarningf("skipping a %s.Add route: its method argument is not a static HTTP method (string literal or http.MethodX constant)", recv)
		return nil
	}
	rawPath, resolved := resolvePathExpr(call.Args[1], view.scopes, w.constants)
	if !resolved {
		w.a.warnUnresolvedPath(call.Pos(), recv+"."+addMethodName)
		return nil
	}
	if !group.resolved {
		w.a.warnUnresolvedGroupPrefix(call.Pos(), recv+"."+addMethodName, recv, group)
		return nil
	}

	route := w.baseRoute(call, m, joinRoutePath(group.path, rawPath))
	// Add registers no payload, so a loser needs no early return here; the
	// claim only stops a later typed registration of the node registering one.
	w.nodes.claim(route.NodeKey)
	// Raw Add routes are schema-free: the framework records them with zero-valued
	// type fields (no request/response models), so resolve only the handler name
	// — never the request/response schema — even if a typed handler is referenced.
	if name, _, _, ok := w.a.resolveHandler(call.Args[2], w.structName, w.astFile, w.filePath); ok {
		route.HandlerName = name
	}
	w.a.applyRouteDirectives(route, call.Pos())
	return route
}

// maybeRecurseHelper recurses into route-registration targets reachable from
// the walked body: same-receiver helpers (m.helper(hr, r)) and handler-field
// delegates (m.handler.RegisterRoutes(hr, r) — the idiomatic pattern where a
// module forwards the registry to a struct field, in-package or in an in-module
// sibling package). The RouteRegistrar-parameter requirement excludes
// non-registration methods so their internal server.* calls are not mistaken
// for routes. The struct-qualified stack guards against infinite recursion.
func (w *routeWalker) maybeRecurseHelper(call *ast.CallExpr, view bindingView) {
	if w.astFile == nil {
		return
	}
	if ident, ok := call.Fun.(*ast.Ident); ok {
		if w.localNames[ident.Name] {
			// The identifier is a local binding (almost always a closure) that
			// shadows any package-level function of the same name; a bare call
			// to it binds to the local, not the package helper. A closure's
			// routes are already discovered by the inline ast.Inspect walk over
			// its body, so skipping here drops nothing for that (overwhelmingly
			// common) case. A non-closure local delegate (helper := getHelper())
			// stays an unfollowed local-variable delegate — a pre-existing,
			// deliberately deferred limitation, not a regression introduced by
			// this guard. Deliberately silent: warning here would false-positive
			// on the common closure-shadow case, whose spec is already complete.
			return
		}
		w.recurseIntoPackageFunc(ident.Name, call, view)
		return
	}
	if w.recvVar == "" {
		return
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	switch recv := sel.X.(type) {
	case *ast.Ident:
		// m.helper(...) — the walked struct itself is the target ("self" context).
		if recv.Name != w.recvVar {
			return
		}
		self := delegateContext{structName: w.structName, astFile: w.astFile, filePath: w.filePath, serverAliases: w.serverAliases}
		w.recurseInto(call, self, "", sel.Sel.Name, view)
	case *ast.SelectorExpr:
		// m.field.method(...) — handler-field delegation (in-package or
		// in-module cross-package). Deeper chains (m.a.b.method) are out of
		// scope and fall through the Ident assertion below.
		base, ok := recv.X.(*ast.Ident)
		if !ok || base.Name != w.recvVar {
			return
		}
		fieldName := recv.Sel.Name
		delegate, ok := w.delegateFor(fieldName)
		if !ok {
			w.warnIfRegistrarPassed(call, w.recvVar+"."+fieldName+"."+sel.Sel.Name, view)
			return
		}
		w.recurseInto(call, delegate, fieldName, sel.Sel.Name, view)
	}
}

// delegateFor memoizes resolveDelegateContext per field for this walk (a nil
// cache entry records a failed resolution, the normal case for non-handler
// fields like loggers and services).
func (w *routeWalker) delegateFor(fieldName string) (delegateContext, bool) {
	if dc, seen := w.delegates[fieldName]; seen {
		if dc == nil {
			return delegateContext{}, false
		}
		return *dc, true
	}
	if w.delegates == nil {
		w.delegates = map[string]*delegateContext{}
	}
	dc, ok := w.a.resolveDelegateContext(w.astFile, w.filePath, w.structName, fieldName, w.serverAliases)
	if !ok {
		w.delegates[fieldName] = nil
		return delegateContext{}, false
	}
	w.delegates[fieldName] = &dc
	return dc, true
}

// recurseInto walks a route-registration method on the target context — the
// walked struct itself (same-receiver helper, fieldName "") or a handler-field
// delegate. The RouteRegistrar-parameter requirement excludes non-registration
// methods; a target that fails it while RECEIVING a registrar is warned about
// (its routes are being dropped), others are ordinary method calls and stay
// silent. A child walker carries the target's struct and the method's own
// file/alias context so handler signatures and imports resolve where it is
// declared.
func (w *routeWalker) recurseInto(call *ast.CallExpr, target delegateContext, fieldName, method string, view bindingView) {
	key := walkStackKey(target.filePath, target.structName, method)
	if w.stack[key] {
		return
	}
	decl, declFile, declPath := w.a.findMethodDecl(target.astFile, target.filePath, target.structName, method)
	// Import aliases are file-scoped, and the method need not be declared in
	// the target's file (see recurseIntoPackageFunc).
	serverAliases := target.serverAliases
	if decl != nil {
		serverAliases = w.a.extractImportAliases(declFile, serverImportPath)
	}
	idx, paramName := w.a.routeRegistrarParam(decl, serverAliases)
	if idx < 0 {
		callTarget := w.recvVar + "." + method
		if fieldName != "" {
			callTarget = w.recvVar + "." + fieldName + "." + method
		}
		w.warnIfRegistrarPassed(call, callTarget, view)
		return
	}
	seed := w.seedFromCall(call, idx, paramName, view)
	if _, ok := seed[paramName]; !ok && paramName != "" {
		// The param is typed server.RouteRegistrar: it is a known registrar in
		// the callee body even when the caller's argument carried no prefix.
		seed[paramName] = registrarPrefix{resolved: true}
	}
	constants := w.constants
	if target.constants != nil {
		constants = target.constants
	}
	dw := &routeWalker{
		a:             w.a,
		astFile:       declFile,
		filePath:      declPath,
		structName:    target.structName,
		recvVar:       receiverVarName(decl.Recv),
		moduleName:    w.moduleName,
		serverAliases: serverAliases,
		constants:     constants,
		signature:     decl.Type,
		stack:         w.stack, // shared: cycles across delegation chains must terminate
		nodes:         w.nodes,
		viaSite:       w.delegateSite(call),
	}
	w.stack[key] = true
	dw.walkBody(decl.Body, seed)
	delete(w.stack, key)
	w.routes = append(w.routes, dw.routes...)
}

// recurseIntoPackageFunc walks a package-level helper called with a route
// registrar (registerUserRoutes(hr, r)). Only functions declaring a
// server.RouteRegistrar parameter are followed; a bare call that receives a
// known registrar but cannot be followed is warned about (its registrations
// are being dropped). Go builtins (len, append, panic) resolve to no
// declaration and never receive a registrar, so they stay silent.
func (w *routeWalker) recurseIntoPackageFunc(funcName string, call *ast.CallExpr, view bindingView) {
	decl, declFile, declPath := w.a.findPackageFuncDecl(w.astFile, w.filePath, funcName)
	if decl == nil {
		w.warnIfRegistrarPassed(call, funcName, view)
		return
	}
	// Import aliases are file-scoped: a bare-identifier helper is guaranteed
	// same-package but NOT guaranteed same-file, so the callee's own file must
	// be consulted rather than reusing the caller's aliases (mirrors the
	// qualified branch of resolveDelegateContext, which does the same for a
	// cross-package delegate's file).
	calleeAliases := w.a.extractImportAliases(declFile, serverImportPath)
	key := walkStackKey(declPath, "", funcName)
	if w.stack[key] {
		return
	}
	idx, paramName := w.a.routeRegistrarParam(decl, calleeAliases)
	if idx < 0 {
		w.warnIfRegistrarPassed(call, funcName, view)
		return
	}
	seed := w.seedFromCall(call, idx, paramName, view)
	if _, ok := seed[paramName]; !ok && paramName != "" {
		// The param is typed server.RouteRegistrar: it is a known registrar in
		// the callee body even when the caller's argument carried no prefix.
		seed[paramName] = registrarPrefix{resolved: true}
	}
	dw := &routeWalker{
		a:             w.a,
		astFile:       declFile,
		filePath:      declPath,
		structName:    "", // free function: no receiver context
		recvVar:       "",
		moduleName:    w.moduleName,
		serverAliases: calleeAliases, // callee's own file aliases, not the caller's
		constants:     w.constants,   // same package as the caller
		signature:     decl.Type,
		stack:         w.stack,
		nodes:         w.nodes,
		viaSite:       w.delegateSite(call),
	}
	w.stack[key] = true
	dw.walkBody(decl.Body, seed)
	delete(w.stack, key)
	w.routes = append(w.routes, dw.routes...)
}

// seedFromCall threads the group prefix bound to the call's registrar argument
// at the call's position into the callee's registrar parameter name (presence
// with an empty prefix still counts — it marks the param as a known registrar
// in the callee).
func (w *routeWalker) seedFromCall(call *ast.CallExpr, idx int, paramName string, view bindingView) prefixMap {
	seed := prefixMap{}
	if paramName != "" && idx < len(call.Args) {
		if prefix, known := w.writtenValue(call.Args[idx], view); known {
			seed[paramName] = prefix
		}
	}
	return seed
}

// warnIfRegistrarPassed emits a diagnostic when an unresolvable call receives a
// known registrar (a binding in effect covers the method's own registrar param
// and every Group-derived one) — the strongest static signal that route
// registrations are being dropped. target is the human-readable call
// description, e.g. "m.handler.RegisterRoutes" or a bare "registerUserRoutes".
// Calls without a registrar stay silent.
func (w *routeWalker) warnIfRegistrarPassed(call *ast.CallExpr, target string, view bindingView) {
	for _, arg := range call.Args {
		if w.isRegistrar(arg, view) {
			w.a.addWarningf("skipping %s(...): it receives a route registrar but its routes could not be resolved (delegate type or method not found)",
				target)
			return
		}
	}
}

// routeRegistrarParam returns the positional index and name of a function's
// server.RouteRegistrar parameter, or (-1, "") if it has none. The index is
// counted over flattened parameter names so it lines up with call arguments.
// serverAliases lets it recognize an aliased server import.
func (a *ProjectAnalyzer) routeRegistrarParam(decl *ast.FuncDecl, serverAliases map[string]struct{}) (idx int, name string) {
	if decl == nil || decl.Type.Params == nil {
		return -1, ""
	}
	pos := 0
	for _, field := range decl.Type.Params.List {
		isReg := a.isRouteRegistrarType(field.Type, serverAliases)
		if len(field.Names) == 0 {
			if isReg {
				return pos, ""
			}
			pos++
			continue
		}
		for _, n := range field.Names {
			if isReg {
				return pos, n.Name
			}
			pos++
		}
	}
	return -1, ""
}

// isRouteRegistrarType reports whether expr is server.RouteRegistrar (honoring an
// aliased server import).
func (a *ProjectAnalyzer) isRouteRegistrarType(expr ast.Expr, serverAliases map[string]struct{}) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) && sel.Sel.Name == routeRegistrarTypeName
}

// routeCallShape locates a registration call's arguments: server.GET keeps the
// path at Args[2]; server.RegisterHandler carries an explicit method at
// Args[2], shifting the path to Args[3]. The handler always follows the path
// and options follow the handler, so both derive from pathIdx.
type routeCallShape struct {
	method  string
	pathIdx int
}

func (s routeCallShape) handlerIdx() int { return s.pathIdx + 1 }
func (s routeCallShape) optsIdx() int    { return s.pathIdx + 2 }

// validateServerCall reports whether call is a route registration —
// server.METHOD(hr, r, path, handler, opts...) or
// server.RegisterHandler(hr, r, method, path, handler, opts...) — and returns
// its argument shape. A RegisterHandler whose method argument is not a string
// literal or http.MethodX constant is warned about and skipped (the route
// cannot be documented without a static method).
func (a *ProjectAnalyzer) validateServerCall(callExpr *ast.CallExpr, serverAliases map[string]struct{}) (routeCallShape, bool) {
	// An explicitly-instantiated generic call — server.RegisterHandler[Req, Resp](...)
	// — has Fun of *ast.IndexExpr (one type arg) or *ast.IndexListExpr (two+),
	// wrapping the server.RegisterHandler selector. Unwrap to the selector so the
	// route is recognized; the call's ARGUMENTS are identical to the inferred form.
	fun := callExpr.Fun
	switch idx := fun.(type) {
	case *ast.IndexExpr:
		fun = idx.X
	case *ast.IndexListExpr:
		fun = idx.X
	}

	selExpr, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return routeCallShape{}, false
	}
	pkgIdent, ok := selExpr.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, pkgIdent.Name, frameworkPkgServer) {
		return routeCallShape{}, false
	}

	name := selExpr.Sel.Name
	if name == registerHandlerFuncName {
		if len(callExpr.Args) < 5 {
			return routeCallShape{}, false
		}
		// Recognised as a registration even if its method then fails to
		// resolve: the skip warning below covers the route, so its directives
		// are attached rather than reported as detached.
		a.markDirectivesAttached(callExpr.Pos())
		method, ok := a.staticHTTPMethod(callExpr.Args[2])
		if !ok || !a.isHTTPMethod(method) {
			a.addWarningf("skipping a server.RegisterHandler route: its method argument is not a static HTTP method (string literal or http.MethodX constant)")
			return routeCallShape{}, false
		}
		return routeCallShape{method: method, pathIdx: 3}, true
	}

	if !a.isHTTPMethod(name) || len(callExpr.Args) < 3 {
		return routeCallShape{}, false
	}
	return routeCallShape{method: name, pathIdx: 2}, true
}

// staticHTTPMethod resolves a method argument that is a string literal ("GET")
// or an http.MethodX selector (http.MethodGet) to its method name.
func (a *ProjectAnalyzer) staticHTTPMethod(arg ast.Expr) (string, bool) {
	if lit := a.extractStringFromExpr(arg); lit != "" {
		return lit, true
	}
	if m, ok := arg.(*ast.SelectorExpr); ok {
		if pkg, ok := m.X.(*ast.Ident); ok && pkg.Name == stdlibPkgHTTP && strings.HasPrefix(m.Sel.Name, "Method") {
			return strings.ToUpper(strings.TrimPrefix(m.Sel.Name, "Method")), true
		}
	}
	return "", false
}

// findMethodDecl finds the declaration of method methodName on structName and
// the file holding it, searching the current file then the rest of the package (through the
// per-dir parse cache, so a directory resolved earlier in the walk — e.g. by
// resolveQualifiedStruct — is not re-read and re-parsed). The package's files
// are searched in file-name order, so a method declared in more than one file
// (build constraints are ignored) resolves to the same copy on every run.
func (a *ProjectAnalyzer) findMethodDecl(astFile *ast.File, filePath, structName, methodName string) (*ast.FuncDecl, *ast.File, string) {
	if decl := a.findMethodInFile(astFile, structName, methodName); decl != nil {
		return decl, astFile, filePath
	}
	if filePath == "" {
		return nil, nil, ""
	}
	files, err := a.parsePackageDir(filepath.Dir(filePath))
	if err == nil {
		for _, path := range slices.Sorted(maps.Keys(files)) {
			if decl := a.findMethodInFile(files[path], structName, methodName); decl != nil {
				return decl, files[path], path
			}
		}
	}
	return nil, nil, ""
}

// findMethodInFile finds a method named methodName on structName within one file.
func (a *ProjectAnalyzer) findMethodInFile(astFile *ast.File, structName, methodName string) *ast.FuncDecl {
	for _, decl := range astFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != methodName || fn.Body == nil {
			continue
		}
		if a.isMethodOnStruct(fn.Recv, structName) {
			return fn
		}
	}
	return nil
}

// findPackageFuncDecl finds a package-level (receiver-less) function by name:
// current file first, then the file's package directory. Mirrors findMethodDecl.
func (a *ProjectAnalyzer) findPackageFuncDecl(astFile *ast.File, filePath, funcName string) (*ast.FuncDecl, *ast.File, string) {
	if decl := findFuncInFile(astFile, funcName); decl != nil {
		return decl, astFile, filePath
	}
	if filePath == "" {
		return nil, nil, ""
	}
	files, err := a.parsePackageDir(filepath.Dir(filePath))
	if err == nil {
		for _, path := range slices.Sorted(maps.Keys(files)) {
			if decl := findFuncInFile(files[path], funcName); decl != nil {
				return decl, files[path], path
			}
		}
	}
	return nil, nil, ""
}

// findFuncInFile finds a package-level (receiver-less) function named name
// within one file.
func findFuncInFile(astFile *ast.File, name string) *ast.FuncDecl {
	for _, d := range astFile.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name && fn.Body != nil {
			return fn
		}
	}
	return nil
}

// receiverVarName returns the receiver variable name of a method, or "" if the
// receiver is unnamed (e.g. func (*Module) ...).
func receiverVarName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 || len(recv.List[0].Names) == 0 {
		return ""
	}
	return recv.List[0].Names[0].Name
}

// handlerAnalysis is everything one handler declaration contributes to its
// route: the request and response Shapes, the constructor-derived success
// status, and the error statuses inferred from the constructors its body calls.
//
// requestType is the request parameter's type as written (`*string`,
// `[]Item`), or "" when the handler takes no request. It is set even when
// request is nil — a type-literal parameter ([]T, map, interface{}), an
// anonymous struct (struct{…}, *struct{…}) or a generic instantiation
// (Box[A]) resolves to no TypeInfo — so populateRequestType can still screen
// it. requestExpr is that type's
// expression, nil when there is no request.
//
// responseInst is the Instantiation, as written, a payload that resolved to
// no TypeInfo holds (Result[Page[A]]), or "": the payload warning names it.
type handlerAnalysis struct {
	request       *models.TypeInfo
	requestType   string
	requestExpr   ast.Expr
	response      *models.TypeInfo
	responseType  string // the payload type as written, for payload warnings
	responseInst  string
	successStatus int
	notModified   bool // a 304 is served beside successStatus
	errorStatuses []int
	// wrapper is the result wrapper the handler's first result is.
	wrapper models.ResultWrapper
	// headers are the response header names the handler writes to its
	// result (extractResponseHeaders).
	headers []string
}

// found reports whether the analysis came from a matched handler declaration.
// A declaration carrying neither a request parameter nor a response Shape nor
// a generic payload is not treated as the handler, so the search continues
// into the rest of the package. A request-less handler whose payload is
// carried (a map, a nested slice or a pointer to a container included), or
// holds an Instantiation (Result[Page[A]]), is found, so its success and
// error statuses are kept.
func (h *handlerAnalysis) found() bool {
	return h.request != nil || h.requestType != "" || h.response != nil || h.responseInst != ""
}

// extractHandlerInfo extracts the handler name and its analysis from a route
// registration's handler argument.
func (a *ProjectAnalyzer) extractHandlerInfo(
	handlerArg ast.Expr,
	astFile *ast.File,
	filePath string,
	structName string,
) (handlerName string, handler handlerAnalysis) {
	handlerName, receiverType, isPackageFunc, ok := a.resolveHandler(handlerArg, structName, astFile, filePath)
	if !ok {
		return "", handlerAnalysis{}
	}

	// Extract handler signature if we have required context.
	if astFile != nil && filePath != "" {
		h, err := a.extractHandlerSignature(astFile, filePath, receiverType, isPackageFunc, handlerName)
		if err != nil {
			// Don't fail — some routes use inline or external handlers.
			return handlerName, handlerAnalysis{}
		}
		return handlerName, h
	}

	return handlerName, handlerAnalysis{}
}

// resolveHandler determines the handler name and where to find its signature from
// the handler argument of a route registration. It supports:
//
//	m.createUser    — a method on the module struct (receiver = the module)
//	m.h.createUser   — a method on the type of a module field (the documented
//	                   Enhanced Handler Pattern; receiver = the field's type)
//	Ping             — a package-level function (isPackageFunc = true)
//
// Returns ok=false when the argument is not a recognizable handler reference
// (e.g. an inline function literal).
func (a *ProjectAnalyzer) resolveHandler(
	arg ast.Expr, moduleStruct string, astFile *ast.File, filePath string,
) (handlerName, receiverType string, isPackageFunc, ok bool) {
	switch h := arg.(type) {
	case *ast.Ident:
		// Bare function reference: server.GET(hr, r, path, Ping).
		return h.Name, "", true, true
	case *ast.SelectorExpr:
		handlerName = h.Sel.Name
		switch x := h.X.(type) {
		case *ast.Ident:
			// m.createUser — the qualifier is the module receiver variable.
			return handlerName, moduleStruct, false, true
		case *ast.SelectorExpr:
			// m.h.createUser — the qualifier is a module field; resolve its type.
			// Only single-level field indirection is supported: x.Sel is taken as a
			// field of the module struct. Deeper chains (m.a.b.createUser) resolve
			// x.Sel against the module and fail closed (no types) if it is not a
			// module field, rather than emitting a wrong schema.
			return handlerName, a.resolveFieldType(moduleStruct, x.Sel.Name, astFile, filePath), false, true
		}
	}
	return "", "", false, false
}

// resolveFieldType returns the base type name of field fieldName on structName
// (leading pointer and package qualifier stripped), or "" if it cannot be
// resolved (struct or field not found).
func (a *ProjectAnalyzer) resolveFieldType(structName, fieldName string, astFile *ast.File, filePath string) string {
	if expr, _ := a.fieldTypeExprOf(structName, fieldName, astFile, filePath); expr != nil {
		return baseTypeName(expr)
	}
	return ""
}

// fieldTypeExprOf returns the declared type expression of field fieldName on
// structName with the file declaring the struct (structDeclSite), whose
// imports a qualified type expression was written under; expr is nil when
// the struct or field cannot be resolved. Single source of the struct-field
// lookup shared by resolveFieldType (unqualified name) and fieldTypeExpr
// (qualified name).
func (a *ProjectAnalyzer) fieldTypeExprOf(structName, fieldName string, astFile *ast.File, filePath string) (expr ast.Expr, declFile *ast.File) {
	if structName == "" {
		return nil, nil
	}
	structType, declFile, _, ok := a.structDeclSite(astFile, filePath, structName)
	if !ok || structType.Fields == nil {
		return nil, nil
	}
	for _, field := range structType.Fields.List {
		for _, name := range field.Names {
			if name.Name == fieldName {
				return field.Type, declFile
			}
		}
	}
	return nil, nil
}

// delegateContext is the file/package context of a module field's struct type,
// letting the walker recurse into the delegate's methods with the aliases of
// the file that declares them.
type delegateContext struct {
	structName    string
	astFile       *ast.File
	filePath      string
	serverAliases map[string]struct{}
	// constants is the delegate's own package's string constants, set only
	// for a delegate in another package, and then never nil, even for a
	// package that declares none; nil keeps the caller's, which a
	// same-package delegate shares.
	constants map[string]string
}

// resolveDelegateContext resolves module field fieldName to an in-module struct.
// ok=false for external or unresolvable field types — the normal case for
// non-handler fields (loggers, services), so callers must not warn on it alone.
// callerAliases is reused for a same-package delegate (same file, same imports);
// only a cross-package delegate needs a fresh alias scan of its own file.
func (a *ProjectAnalyzer) resolveDelegateContext(astFile *ast.File, filePath, moduleStruct, fieldName string, callerAliases map[string]struct{}) (delegateContext, bool) {
	fieldType, qualified, declFile := a.fieldTypeExpr(moduleStruct, fieldName, astFile, filePath)
	if fieldType == "" {
		return delegateContext{}, false
	}
	if qualified {
		// The qualifier was written in the file declaring the module struct,
		// which need not be the one calling the delegate (astFile).
		q, ok := a.resolveQualifiedStruct(fieldType, declFile)
		if !ok {
			return delegateContext{}, false
		}
		return delegateContext{
			structName:    q.typeName,
			astFile:       q.file,
			filePath:      q.filePath,
			serverAliases: a.extractImportAliases(q.file, serverImportPath),
			// A path the delegate names by a bare identifier is a constant
			// of its own package, never of the module's.
			constants: a.packageConstants(q.filePath, q.pkg),
		}, true
	}
	// Same package: findMethodDecl searches the whole package from this file,
	// so keep the current file context (matching same-receiver helper behavior,
	// which also uses the entry file's aliases for cross-file helpers).
	return delegateContext{
		structName:    fieldType,
		astFile:       astFile,
		filePath:      filePath,
		serverAliases: callerAliases,
	}, true
}

// fieldTypeExpr returns the declared type of field fieldName on structName:
// ("Handler", false) for an in-package type, ("handlers.Handler", true) for a
// package-qualified one, ("", false) when unresolvable. Pointers are stripped.
// declFile is the file declaring structName, whose imports a qualified name
// resolves against.
func (a *ProjectAnalyzer) fieldTypeExpr(structName, fieldName string, astFile *ast.File, filePath string) (name string, qualified bool, declFile *ast.File) {
	expr, declFile := a.fieldTypeExprOf(structName, fieldName, astFile, filePath)
	if expr != nil {
		name, qualified = qualifiedTypeName(expr)
	}
	return name, qualified, declFile
}

// qualifiedTypeName renders a field type expression as an (optionally
// package-qualified) type name, stripping a leading pointer.
func qualifiedTypeName(expr ast.Expr) (string, bool) {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return qualifiedTypeName(t.X)
	case *ast.Ident:
		return t.Name, false
	case *ast.SelectorExpr:
		if pkg, ok := t.X.(*ast.Ident); ok {
			return pkg.Name + "." + t.Sel.Name, true
		}
	}
	return "", false
}

// baseTypeName returns the unqualified type name of an expression, stripping a
// leading pointer and any package qualifier (e.g. *pkg.Handler -> Handler).
func baseTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return baseTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	}
	return ""
}

// isHTTPMethod checks if the method name is a valid HTTP method
func (a *ProjectAnalyzer) isHTTPMethod(method string) bool {
	httpMethods := []string{"GET", httpMethodPost, "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"}
	methodUpper := strings.ToUpper(method)
	return slices.Contains(httpMethods, methodUpper)
}

// extractRouteMetadata extracts metadata from server.WithXXX calls
func (a *ProjectAnalyzer) extractRouteMetadata(arg ast.Expr, route *models.Route, serverAliases map[string]struct{}) {
	callExpr, ok := arg.(*ast.CallExpr)
	if !ok {
		return
	}

	selExpr, ok := callExpr.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}

	pkg, ok := selExpr.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) {
		return
	}

	switch selExpr.Sel.Name {
	case "WithTags":
		route.Tags = a.extractStringLiterals(callExpr.Args)
	case "WithSummary":
		route.Summary = a.extractStringFromFirstArg(callExpr)
	case "WithDescription":
		route.Description = a.extractStringFromFirstArg(callExpr)
	case "WithHandlerName":
		// An explicit operationId override; kept distinct from the handler method
		// name (HandlerName) so the generator module-qualifies the derived id but
		// honors the explicit one verbatim.
		if name := a.extractStringFromFirstArg(callExpr); name != "" {
			route.OperationID = name
		}
	case "WithRawResponse":
		route.RawResponse = true
	case "WithModule":
		// Overrides RouteDescriptor.ModuleName at runtime; mirror it so
		// tags/operationId grouping matches the live registry.
		if name := a.extractStringFromFirstArg(callExpr); name != "" {
			route.Module = name
		}
	}
}

// extractStringFromFirstArg extracts a string from the first argument of a call expression
func (a *ProjectAnalyzer) extractStringFromFirstArg(callExpr *ast.CallExpr) string {
	if len(callExpr.Args) > 0 {
		if lit, ok := callExpr.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			return unquoteLiteral(lit.Value)
		}
	}
	return ""
}

// extractStringLiterals extracts string literals from function arguments
func (a *ProjectAnalyzer) extractStringLiterals(args []ast.Expr) []string {
	var results []string
	for _, arg := range args {
		if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			results = append(results, unquoteLiteral(lit.Value))
		}
	}
	return results
}

// extractCommentDescription extracts description from comment group
func (a *ProjectAnalyzer) extractCommentDescription(commentGroup *ast.CommentGroup) string {
	if commentGroup == nil {
		return ""
	}

	var lines []string
	for _, comment := range commentGroup.List {
		text := strings.TrimPrefix(comment.Text, "//")
		text = strings.TrimPrefix(text, "/*")
		text = strings.TrimSuffix(text, "*/")
		text = strings.TrimSpace(text)
		if text != "" {
			lines = append(lines, text)
		}
	}

	return strings.Join(lines, " ")
}

// unresolvedRoutePathWarning is the shared diagnostic for an Unresolved route:
// a registration the walk found but whose path expression it could not reduce
// to a string. The verb is the registration form ("server.GET", "r.Add").
const unresolvedRoutePathWarning = "unresolved route: skipping the %s registration, whose path argument is not a string literal or a resolvable constant"

// groupPrefixWarningHead opens every group-prefix diagnostic below. The verbs
// are the registration form and the group registrar's variable name.
const groupPrefixWarningHead = "unresolved route: skipping the %s registration on registrar %q, whose group prefix "

// unresolvedGroupPrefixWarning is the diagnostic for a route registered on a
// group whose own prefix could not be resolved. The route is dropped rather
// than emitted at a prefix-less — and therefore wrong — path.
const unresolvedGroupPrefixWarning = groupPrefixWarningHead + unresolvedPrefixCause

// unresolvedPrefixCause is the explanation shared by the unresolved-prefix
// warning and its Reason.
const unresolvedPrefixCause = "is not a string literal or a resolvable constant"

// pathDependentGroupPrefixWarning is the diagnostic for a route registered on
// a group whose prefix depends on control flow: the registrar (or one it
// derives from) is reassigned inside a nested block, loop or closure, or after
// a closure that reads it and may run later, so no single prefix is in effect
// at the registration. The route is dropped rather than emitted under a
// guessed prefix.
const pathDependentGroupPrefixWarning = groupPrefixWarningHead + pathDependentCause

// pathDependentCause is the explanation shared by the path-dependent warning and
// its Reason.
const pathDependentCause = "depends on control flow: it, or a registrar it derives from, is reassigned inside a nested block, loop or closure, or after a closure that reads it"

// untracedGroupPrefixWarning is the diagnostic for a route registered on a
// group whose value the walk cannot follow to a Group(...) call: the
// registrar (or one it derives from) was assigned a call result or other
// untraceable value, or is a parameter or local shadowing a group registrar.
const untracedGroupPrefixWarning = groupPrefixWarningHead + untracedCause

// untracedCause is the explanation shared by the untraced warning and its
// Reason.
const untracedCause = "cannot be traced: it, or a registrar it derives from, holds a value that is not a Group(...) call or another known registrar"

// unresolvedPathReason, unresolvedPrefixReason, pathDependentPrefixReason and
// untracedPrefixReason are the machine-facing halves of the warnings above:
// the Reason carried by the models.UnresolvedRoute record, without the
// "skipping the ..." narration a warning line needs.
const (
	unresolvedPathReason      = "path argument is not a string literal or a resolvable constant"
	unresolvedPrefixReason    = groupPrefixReasonHead + unresolvedPrefixCause
	pathDependentPrefixReason = groupPrefixReasonHead + pathDependentCause
	untracedPrefixReason      = groupPrefixReasonHead + untracedCause
)

// groupPrefixReasonHead opens every group-prefix Reason; its verb is the group
// registrar's variable name.
const groupPrefixReasonHead = "group prefix on registrar %q "

// warnUnresolvedPath drops a registration whose path expression did not resolve:
// it emits the user-facing warning AND records the structured Unresolved-route
// entry the commands render. Both diagnostics are raised here, together, so the
// warning list and the record list can never disagree about what was dropped.
func (a *ProjectAnalyzer) warnUnresolvedPath(pos token.Pos, form string) {
	a.addWarningf(unresolvedRoutePathWarning, form)
	a.addUnresolvedRoute(pos, form, unresolvedPathReason)
}

// warnUnresolvedGroupPrefix is warnUnresolvedPath's sibling for a registration
// dropped because the group it was registered on has an unresolved prefix.
// recv is the group registrar's variable name, and prefix its binding, whose
// cause picks the diagnostic.
func (a *ProjectAnalyzer) warnUnresolvedGroupPrefix(pos token.Pos, form, recv string, prefix registrarPrefix) {
	warning, reason := groupPrefixDiagnostic(prefix.cause)
	a.addWarningf(warning, form, recv)
	a.addUnresolvedRoute(pos, form, fmt.Sprintf(reason, recv))
}

// groupPrefixDiagnostic returns the warning and Reason formats for an
// unresolved group prefix with the given cause; the zero cause is an
// unresolvable Group argument.
func groupPrefixDiagnostic(cause prefixCause) (warning, reason string) {
	switch cause {
	case causePathDependent:
		return pathDependentGroupPrefixWarning, pathDependentPrefixReason
	case causeUntraced:
		return untracedGroupPrefixWarning, untracedPrefixReason
	}
	return unresolvedGroupPrefixWarning, unresolvedPrefixReason
}

// addUnresolvedRoute appends one Unresolved-route record, resolving pos to a
// project-relative file:line for display.
func (a *ProjectAnalyzer) addUnresolvedRoute(pos token.Pos, form, reason string) {
	p := a.fileSet.Position(pos)
	a.unresolvedRoutes = append(a.unresolvedRoutes, models.UnresolvedRoute{
		Form:   form,
		File:   relToRoot(a.projectRoot, p.Filename),
		Line:   p.Line,
		Col:    p.Column,
		Reason: reason,
	})
}

// extractPathFromArg resolves a route path argument with no enclosing lexical
// scope, i.e. against the module package's constants only. Callers inside a
// walked function body use resolvePathExpr with the scope chain in effect and
// the walked package's constants.
func (a *ProjectAnalyzer) extractPathFromArg(arg ast.Expr) (string, bool) {
	return resolvePathExpr(arg, nil, a.constants)
}

// resolvePathExpr resolves a route path expression to a string. It handles
// string literals, string constants (looked up through the lexical scope chain
// innermost-first, then pkgConsts, the package-level constants of the package
// whose code is being read), parenthesized expressions, and "+" concatenation
// folded recursively. The bool result is false when any leaf fails to resolve
// (a `var`, a `:=` local, a qualified pkg.Const, a call such as fmt.Sprintf);
// the caller then drops the route with the unresolved-route warning rather
// than emitting a garbage path key.
func resolvePathExpr(arg ast.Expr, scopes constScopes, pkgConsts map[string]string) (string, bool) {
	switch expr := arg.(type) {
	case *ast.BasicLit:
		// Direct string literal.
		if expr.Kind == token.STRING {
			return unquoteLiteral(expr.Value), true
		}
	case *ast.ParenExpr:
		return resolvePathExpr(expr.X, scopes, pkgConsts)
	case *ast.Ident:
		return lookupConst(expr.Name, scopes, expr.Pos(), pkgConsts)
	case *ast.BinaryExpr:
		// String concatenation: fold only when both operands resolve.
		if expr.Op == token.ADD {
			left, lok := resolvePathExpr(expr.X, scopes, pkgConsts)
			right, rok := resolvePathExpr(expr.Y, scopes, pkgConsts)
			if lok && rok {
				return left + right, true
			}
		}
	}
	return "", false
}

// lookupConst resolves a bare identifier used at position at to a string
// constant. The innermost lexical binding visible at that position wins, and
// the package-level map is consulted only when no local binding is visible: a
// local declaration shadows a package-level constant of the same name even when
// it carries no resolvable value (`const n = 42`, `var p = compute()`), so the
// path is reported unresolved rather than silently taking the outer value.
func lookupConst(name string, scopes constScopes, at token.Pos, pkgConsts map[string]string) (string, bool) {
	if local, found := scopes.resolve(name, at); found {
		return local.value, local.ok
	}
	value, ok := pkgConsts[name]
	return value, ok
}

// normalizePath converts an Echo-style route path into OpenAPI 3.0 path
// templating. It follows echo's DefaultRouter.Add: an unescaped ":" starts a
// path parameter anywhere in a segment, its name running to the next "/"
// (further colons included) or to an inline verb (paramNameEnd), and OpenAPI
// templates it with braces. An escaped "\:" is a literal colon; echo drops the
// backslash, so the path does too.
// Everything else is preserved verbatim:
//
//	/users/:id             -> /users/{id}
//	/orgs/:orgID/users/:id -> /orgs/{orgID}/users/{id}
//	/files/file_:name/raw  -> /files/file_{name}/raw
//	/n/a:x:y               -> /n/a{x:y}
//	/e/a\:x                -> /e/a:x
//	/x/\:a:b               -> /x/:a{b}
//	/orders/:id\:cancel    -> /orders/{id}:cancel
//
// A bare ":" with no name is left untouched (defensive — emitting "{}" would
// produce an invalid template).
//
// Echo catch-all wildcards ("/files/*", "/assets/*filepath") are intentionally
// left as literal segments. Templating them ("{path}") would require a matching
// declared path parameter to satisfy OpenAPI; the generator now synthesizes a
// declared parameter for every {var} a path template contains (see
// appendMissingPathParams in the generator package), but a bare "*" carries no
// parameter name to synthesize from — "/assets/*filepath" would need a naming
// convention of its own, which is still deferred.
func normalizePath(path string) string {
	if !strings.Contains(path, ":") {
		return path
	}

	var b strings.Builder
	b.Grow(len(path) + 2)
	for i := 0; i < len(path); i++ {
		switch {
		case strings.HasPrefix(path[i:], `\:`):
			b.WriteByte(':')
			i++
		case path[i] == ':':
			name := path[i+1 : paramNameEnd(path, i+1)]
			if name == "" {
				b.WriteByte(':')
				continue
			}
			b.WriteString("{" + name + "}")
			i += len(name)
		default:
			b.WriteByte(path[i])
		}
	}
	return b.String()
}

// extractConstants adds the file's package-level string constants to the
// module package's map, the outermost scope of route path resolution in the
// module's own methods.
func (a *ProjectAnalyzer) extractConstants(astFile *ast.File) {
	collectFileConstants(astFile, a.constants)
}

// collectFileConstants adds astFile's package-level string constants to into.
func collectFileConstants(astFile *ast.File, into map[string]string) {
	for _, decl := range astFile.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}

		for _, spec := range genDecl.Specs {
			collectConstStrings(spec, into)
		}
	}
}

// packageConstants returns the package-level string constants of package
// packageName in filePath's directory, across all of its files: what a bare
// identifier in a method that package declares can name. Files are read in a
// stable order, so a name declared in two build-tagged variants resolves the
// same way on every run.
func (a *ProjectAnalyzer) packageConstants(filePath, packageName string) map[string]string {
	consts := make(map[string]string)
	files, _ := a.parsePackageDir(filepath.Dir(filePath)) // cached: the delegate's lookup already parsed it
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if files[path].Name.Name == packageName {
			collectFileConstants(files[path], consts)
		}
	}
	return consts
}

// packageDeclares reports whether the package of the file at path declares name
// as a package-level constant or variable, in a file some build compiles
// (buildExcluded).
func (a *ProjectAnalyzer) packageDeclares(path, name string) bool {
	if path == "" {
		return false
	}
	files, _ := a.parsePackageDir(filepath.Dir(path)) // cached: route analysis already parsed it
	file, ok := files[path]
	if !ok {
		return false
	}
	return slices.ContainsFunc(a.samePackageFiles(file, path), func(pf pkgFile) bool {
		if pf.path != path && buildExcluded(pf.path, pf.file) {
			return false
		}
		return slices.ContainsFunc(pf.file.Decls, func(d ast.Decl) bool { return declaresValue(d, name) })
	})
}

// declaresValue reports whether decl declares a constant or variable called name.
func declaresValue(decl ast.Decl, name string) bool {
	gen, ok := decl.(*ast.GenDecl)
	return ok && slices.ContainsFunc(gen.Specs, func(spec ast.Spec) bool {
		vs, ok := spec.(*ast.ValueSpec)
		return ok && slices.ContainsFunc(vs.Names, func(id *ast.Ident) bool { return id.Name == name })
	})
}

// extractStringFromExpr extracts string value from an expression
func (a *ProjectAnalyzer) extractStringFromExpr(expr ast.Expr) string {
	value, _ := stringLiteralValue(expr)
	return value
}

// extractPackageDescription extracts description from package-level comments
func (a *ProjectAnalyzer) extractPackageDescription(astFile *ast.File) string {
	if astFile.Doc == nil {
		return ""
	}

	var lines []string
	for _, comment := range astFile.Doc.List {
		text := strings.TrimPrefix(comment.Text, "//")
		text = strings.TrimPrefix(text, "/*")
		text = strings.TrimSuffix(text, "*/")
		text = strings.TrimSpace(text)

		// Skip package declaration comments
		if strings.HasPrefix(text, "Package ") {
			// Extract the description part after the package name
			parts := strings.SplitN(text, " ", 3)
			if len(parts) >= 3 {
				text = strings.TrimSpace(parts[2])
			}
		}

		if text != "" {
			lines = append(lines, text)
		}
	}

	return strings.Join(lines, " ")
}

// parsePackage returns the parsed files of packageName in filePath's directory.
// It delegates to parsePackageDir so a directory is read, parsed, and
// directive-indexed once per analysis regardless of how many callers ask
// (module detection alone asks once per candidate struct).
func (a *ProjectAnalyzer) parsePackage(filePath, packageName string) (map[string]*ast.File, error) {
	all, err := a.parsePackageDir(filepath.Dir(filePath))
	if err != nil {
		return nil, err
	}
	files := make(map[string]*ast.File)
	for path, astFile := range all {
		if astFile.Name.Name == packageName {
			files[path] = astFile
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("package %s not found in %s", packageName, filepath.Dir(filePath))
	}
	return files, nil
}

// extractImportAliases returns the aliases used for a specific import path within a file
func (a *ProjectAnalyzer) extractImportAliases(astFile *ast.File, importPath string) map[string]struct{} {
	aliases := make(map[string]struct{})
	found := false
	for _, imp := range astFile.Imports {
		path := unquoteLiteral(imp.Path.Value)
		if path != importPath {
			continue
		}
		found = true
		if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = struct{}{}
			continue
		}
		if imp.Name == nil {
			aliases[filepath.Base(importPath)] = struct{}{}
		}
	}

	if !found {
		return map[string]struct{}{}
	}

	if len(aliases) == 0 {
		aliases[filepath.Base(importPath)] = struct{}{}
	}

	return aliases
}

// collectMethodFlagsFromFile inspects a file for module methods with valid signatures
func (a *ProjectAnalyzer) collectMethodFlagsFromFile(astFile *ast.File, structName string, flags map[string]bool, serverAliases, appAliases map[string]struct{}) {
	for _, decl := range astFile.Decls {
		funcDecl, ok := decl.(*ast.FuncDecl)
		if !ok || funcDecl.Recv == nil {
			continue
		}

		if !a.isMethodOnStruct(funcDecl.Recv, structName) {
			continue
		}

		a.checkMethodSignature(funcDecl, flags, serverAliases, appAliases)
	}
}

// checkMethodSignature checks a single method's signature and updates flags
func (a *ProjectAnalyzer) checkMethodSignature(funcDecl *ast.FuncDecl, flags map[string]bool, serverAliases, appAliases map[string]struct{}) {
	switch funcDecl.Name.Name {
	case moduleMethodName:
		if a.isValidNameSignature(funcDecl) {
			flags[moduleMethodName] = true
		}
	case moduleMethodInit:
		if a.isValidInitSignature(funcDecl, appAliases) {
			flags[moduleMethodInit] = true
		}
	case moduleMethodRegisterRoutes:
		if a.isValidRegisterRoutesSignature(funcDecl, serverAliases) {
			flags[moduleMethodRegisterRoutes] = true
		}
	case moduleMethodShutdown:
		if a.isValidShutdownSignature(funcDecl) {
			flags[moduleMethodShutdown] = true
		}
	}
}

func (a *ProjectAnalyzer) isValidNameSignature(funcDecl *ast.FuncDecl) bool {
	if funcDecl.Type.Params != nil && len(funcDecl.Type.Params.List) > 0 {
		return false
	}
	if funcDecl.Type.Results == nil || len(funcDecl.Type.Results.List) != 1 {
		return false
	}
	if ident, ok := funcDecl.Type.Results.List[0].Type.(*ast.Ident); ok {
		return ident.Name == goTypeString
	}
	return false
}

func (a *ProjectAnalyzer) isValidInitSignature(funcDecl *ast.FuncDecl, appAliases map[string]struct{}) bool {
	if funcDecl.Type.Params == nil || len(funcDecl.Type.Params.List) != 1 {
		return false
	}

	param := funcDecl.Type.Params.List[0]
	starExpr, ok := param.Type.(*ast.StarExpr)
	if !ok {
		return false
	}

	selExpr, ok := starExpr.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}

	pkgIdent, ok := selExpr.X.(*ast.Ident)
	if !ok || !a.aliasContains(appAliases, pkgIdent.Name, frameworkPkgApp) {
		return false
	}

	if selExpr.Sel.Name != frameworkTypeModuleDeps {
		return false
	}

	if funcDecl.Type.Results == nil || len(funcDecl.Type.Results.List) != 1 {
		return false
	}

	if ident, ok := funcDecl.Type.Results.List[0].Type.(*ast.Ident); ok {
		return ident.Name == frameworkTypeError
	}

	return false
}

func (a *ProjectAnalyzer) isValidRegisterRoutesSignature(funcDecl *ast.FuncDecl, serverAliases map[string]struct{}) bool {
	if funcDecl.Type.Params == nil || len(funcDecl.Type.Params.List) < 2 {
		return false
	}

	firstParam := funcDecl.Type.Params.List[0]
	firstStar, ok := firstParam.Type.(*ast.StarExpr)
	if !ok {
		return false
	}

	firstSel, ok := firstStar.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}

	firstPkg, ok := firstSel.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, firstPkg.Name, frameworkPkgServer) {
		return false
	}

	if firstSel.Sel.Name != "HandlerRegistry" {
		return false
	}

	secondParam := funcDecl.Type.Params.List[1]
	secondSel, ok := secondParam.Type.(*ast.SelectorExpr)
	if !ok {
		return false
	}

	secondPkg, ok := secondSel.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, secondPkg.Name, frameworkPkgServer) {
		return false
	}

	if secondSel.Sel.Name != "RouteRegistrar" {
		return false
	}

	// RegisterRoutes does not return values
	return funcDecl.Type.Results == nil || len(funcDecl.Type.Results.List) == 0
}

func (a *ProjectAnalyzer) isValidShutdownSignature(funcDecl *ast.FuncDecl) bool {
	if funcDecl.Type.Params != nil && len(funcDecl.Type.Params.List) > 0 {
		return false
	}

	if funcDecl.Type.Results == nil || len(funcDecl.Type.Results.List) != 1 {
		return false
	}

	if ident, ok := funcDecl.Type.Results.List[0].Type.(*ast.Ident); ok {
		return ident.Name == frameworkTypeError
	}

	return false
}

func (a *ProjectAnalyzer) aliasContains(aliases map[string]struct{}, name, defaultAlias string) bool {
	if len(aliases) == 0 {
		return name == defaultAlias
	}
	_, ok := aliases[name]
	return ok
}

// validateProjectPath validates that a path is within the project root and safe to read
func (a *ProjectAnalyzer) validateProjectPath(path string) error {
	// Get absolute paths for comparison
	absProjectRoot, err := filepath.Abs(a.projectRoot)
	if err != nil {
		return fmt.Errorf("failed to get absolute project root: %w", err)
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("failed to get absolute path: %w", err)
	}

	// Clean both paths to resolve any .. or . components
	cleanProjectRoot := filepath.Clean(absProjectRoot)
	cleanPath := filepath.Clean(absPath)

	// Compute relative path from project root to target path
	relPath, err := filepath.Rel(cleanProjectRoot, cleanPath)
	if err != nil {
		return fmt.Errorf("failed to compute relative path: %w", err)
	}

	// Reject any path that begins with ".." or equals ".."
	if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		return errors.New("path is outside project root")
	}

	return nil
}

// validateGoFilePath validates that a Go file path is safe to read
func (a *ProjectAnalyzer) validateGoFilePath(filePath string) error {
	// Get absolute paths for comparison
	absProjectRoot, err := filepath.Abs(a.projectRoot)
	if err != nil {
		return fmt.Errorf("failed to get absolute project root: %w", err)
	}

	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("failed to get absolute path: %w", err)
	}

	// Clean both paths to resolve any .. or . components
	cleanProjectRoot := filepath.Clean(absProjectRoot)
	cleanPath := filepath.Clean(absPath)

	// Compute relative path from project root to target path
	relPath, err := filepath.Rel(cleanProjectRoot, cleanPath)
	if err != nil {
		return fmt.Errorf("failed to compute relative path: %w", err)
	}

	// Reject any path that begins with ".." or equals ".."
	if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		return errors.New("path is outside project root")
	}

	// Reject paths where the relative path contains ".." segments
	if strings.Contains(relPath, "..") {
		return errors.New("path contains directory traversal")
	}

	// Ensure the cleaned path has a .go suffix
	if !strings.HasSuffix(cleanPath, goFileExt) {
		return errors.New("not a Go file")
	}

	// A target repo may plant an in-tree symlink pointing outside the project;
	// os.ReadFile would follow it. Resolve links and re-check containment
	// (mirrors doctor.go's go.mod handling). A not-exist path keeps the lexical
	// result above.
	if !a.withinProjectRoot(cleanPath) {
		return errors.New("path resolves outside project root")
	}

	return nil
}

// typeInfoFromExpr converts an AST type expression to TypeInfo
// Handles identifiers, pointers, and qualified type names, parenthesized or
// not: (T) is T and (*T) is *T.
func (a *ProjectAnalyzer) typeInfoFromExpr(expr ast.Expr, packageName string, serverAliases map[string]struct{}) *models.TypeInfo {
	switch t := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return a.handleIdentType(t, packageName)
	case *ast.StarExpr:
		return a.handleStarExprType(t, packageName)
	case *ast.SelectorExpr:
		return a.handleSelectorExprType(t, serverAliases)
	case *ast.IndexExpr:
		// Single-type-param generic, e.g. server.Result[User].
		return a.handleResultWrapper(t.X, t.Index, packageName, serverAliases)
	case *ast.IndexListExpr:
		// Multi-type-param generic, e.g. Foo[A, B]; the response type is the first.
		if len(t.Indices) > 0 {
			return a.handleResultWrapper(t.X, t.Indices[0], packageName, serverAliases)
		}
	}

	return nil
}

// handleResultWrapper unwraps a framework result wrapper (server.Result[R] /
// server.ResultWithMeta[R]) to the inner response type R. Any other generic is
// not a known response carrier, so it returns nil rather than guessing.
func (a *ProjectAnalyzer) handleResultWrapper(x, index ast.Expr, packageName string, serverAliases map[string]struct{}) *models.TypeInfo {
	if !a.isResultWrapper(x, serverAliases) {
		return nil
	}
	return a.payloadTypeInfo(index, packageName, serverAliases)
}

// payloadTypeInfo resolves a response payload type T — the type argument of
// server.Result[T] / ResultWithMeta[T], or a handler's bare (non-wrapper) first
// result — to a TypeInfo carrying its Shape. go-bricks sends both under the
// same data key (or as the whole body with WithRawResponse()), so both must be
// documented alike: a slice or fixed-size array is an array payload, anything
// else a scalar one. A map, a nested slice, an anonymous struct and a pointer
// to a slice, array, map, interface{} or anonymous struct are carried nameless
// with their Shape, on this payload path only: a slice, map or anonymous
// struct handler PARAMETER keeps resolving to nil through typeInfoFromExpr.
// A jose-tagged anonymous struct at the root resolves to nil
// (joseLiteralPayload). A written root of any pointer depth (**T, ***T)
// resolves exactly as *T does (#120): its pointee is tested, and named,
// through singlePointer, while its Shape keeps every level. Parentheses are
// shed at the root and under every pointer level: Result[(T)] is Result[T],
// *(*T) is **T.
func (a *ProjectAnalyzer) payloadTypeInfo(expr ast.Expr, packageName string, serverAliases map[string]struct{}) *models.TypeInfo {
	expr = ast.Unparen(expr) // Result[(T)] is Result[T]
	if joseLiteralPayload(expr) {
		return nil
	}
	if s := a.typeShape(expr); firstInstantiation(&s) != "" {
		// Holding an Instantiation (Page[A], []Page[A], *Pair[K, V]), it is
		// carried nameless and resolved like a field of its type (issue 114).
		return &models.TypeInfo{Package: packageName, Shape: &s}
	}
	switch e := expr.(type) {
	case *ast.ArrayType:
		return a.slicePayloadTypeInfo(e, packageName, serverAliases)
	case *ast.MapType, *ast.StructType:
		return a.compositePayloadTypeInfo(e, packageName)
	case *ast.StarExpr:
		if isCompositePointee(ast.Unparen(singlePointer(e).X)) { // *[]T, **[N]T, *map[K]V, *interface{}, *struct{…}
			return a.compositePayloadTypeInfo(e, packageName)
		}
	}
	return a.scalarPayloadTypeInfo(expr, packageName, serverAliases)
}

// joseLiteralPayload reports whether a payload's root, every written pointer
// and parenthesis shed, is an anonymous struct with a jose tag (hasJOSETag).
// Such a payload is not documented yet (issue 176): payloadTypeInfo resolves it to no
// TypeInfo, as before anonymous struct payloads were documented, so its
// route keeps the untyped fallback under application/json, and nothing
// under it registers or warns.
func joseLiteralPayload(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = ast.Unparen(singlePointer(star).X)
	}
	lit, ok := expr.(*ast.StructType)
	return ok && hasJOSETag(lit)
}

// singlePointer peels a written pointer chain (**T, ***T, *(*T)) down to its
// last level (*T); a single pointer is returned as-is. The last level's
// operand may still be parenthesized (*(T)). The payload path names a
// multi-pointer root by it, because typeInfoFromExpr (handleStarExprType,
// shared with request extraction) names only T and *T.
func singlePointer(e *ast.StarExpr) *ast.StarExpr {
	for {
		inner, ok := ast.Unparen(e.X).(*ast.StarExpr)
		if !ok {
			return e
		}
		e = inner
	}
}

// isCompositePointee reports whether a pointer payload's pointee is a slice,
// array, map, interface{} or anonymous struct literal, which payloadTypeInfo
// carries nameless.
// A named pointee (*Item, *q.T) keeps the scalar path. payloadTypeInfo passes
// the pointee of a chain's last level, so **[]T is composite and **Item is
// not.
func isCompositePointee(x ast.Expr) bool {
	switch x.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.InterfaceType, *ast.StructType:
		return true
	default:
		return false
	}
}

// compositePayloadTypeInfo carries a composite payload (a map, a nested slice,
// an anonymous struct, a pointer to a container) nameless with its Shape, so
// populateTypeFields can resolve it like a field of its type. A literal
// unmodelled leaf (map[string]func(), a generic instantiation that reaches
// here) returns nil, keeping the pre-existing nil response.
func (a *ProjectAnalyzer) compositePayloadTypeInfo(expr ast.Expr, packageName string) *models.TypeInfo {
	shape := a.typeShape(expr)
	if hasUnknownLeaf(&shape) {
		return nil
	}
	return &models.TypeInfo{Package: packageName, Shape: &shape}
}

// hasUnknownLeaf reports whether any emitted leaf of s is unmodelled
// (ShapeUnknown, the zero Kind, or an Instantiation, resolved only through
// the payload path's own early return). An anonymous struct is modelled: it is documented inline.
func hasUnknownLeaf(s *models.TypeShape) bool {
	found := false
	walkResolvedLeaves(s, func(leaf *models.TypeShape) {
		found = found || leaf.Kind == models.ShapeUnknown || leaf.Kind == "" || leaf.Kind == models.ShapeInstantiation
	})
	return found
}

// firstInstantiation returns the Instantiation, as written, that s holds on
// its element path (through pointer, slice, array and map elements, never a
// map key), or "". The outermost one wins: an Instantiation's arguments are
// never walked.
func firstInstantiation(s *models.TypeShape) string {
	written := ""
	walkResolvedLeaves(s, func(leaf *models.TypeShape) {
		if leaf.Kind == models.ShapeInstantiation && leaf.Inst != nil {
			written = leaf.Inst.Written
		}
	})
	return written
}

// scalarPayloadTypeInfo resolves a non-slice payload (server.Result[Item],
// server.Result[time.Time], server.Result[*string], or the same type as a bare
// return) and attaches its Shape, so the generator can document a well-known or
// builtin payload inline instead of $ref'ing a component that is never emitted.
//
// A builtin (every pointer level shed) names no component, so its Name is
// cleared — the same rule slicePayloadTypeInfo applies to a primitive element.
// A multi-pointer root (**Item) is named through singlePointer, exactly as
// *Item, while its Shape keeps every level.
// A named payload that does not register as a project struct is resolved by
// populateTypeFields (resolvePayload) and typed like a field of its type.
// interface{} is resolved here too: typeInfoFromExpr has no case for it, but
// as a payload it is "any JSON value", exactly like any. If the payload later
// registers as a project struct, populateTypeFields sheds the Shape again
// (shedRegisteredPayloadShape), so it keeps the plain $ref path.
func (a *ProjectAnalyzer) scalarPayloadTypeInfo(
	index ast.Expr, packageName string, serverAliases map[string]struct{},
) *models.TypeInfo {
	shape := a.typeShape(index)
	if _, ok := ast.Unparen(index).(*ast.InterfaceType); ok {
		return &models.TypeInfo{Package: packageName, Shape: &shape}
	}
	peeled := index
	if star, ok := index.(*ast.StarExpr); ok {
		peeled = singlePointer(star)
	}
	ti := a.typeInfoFromExpr(peeled, packageName, serverAliases)
	if ti == nil {
		return nil
	}
	if payloadBaseShape(shape).Kind == models.ShapePrimitive {
		ti.Name = ""
	}
	ti.Shape = &shape
	return ti
}

// payloadBaseShape returns the shape a payload is named and screened by
// (slicePayloadTypeInfo, scalarPayloadTypeInfo, resolvePayload,
// dropUnresolvablePayloadName). The two arms differ on purpose:
//
//   - a slice or array payload's element sheds exactly one pointer level, the
//     depth typeInfoFromExpr can name, so []**Item keeps a pointer base and
//     stays on the nameless composite path;
//   - any other payload sheds every pointer level, so **int64 is a builtin,
//     **time.Time is well-known and **Missing warns by its bare name, exactly
//     as their *T forms do (#120).
func payloadBaseShape(s models.TypeShape) models.TypeShape {
	if isSequence(s.Kind) && s.Elem != nil {
		s = *s.Elem
		if s.Kind == models.ShapePointer && s.Elem != nil {
			s = *s.Elem
		}
		return s
	}
	for s.Kind == models.ShapePointer && s.Elem != nil {
		s = *s.Elem
	}
	return s
}

// slicePayloadTypeInfo resolves a slice or fixed-size array payload
// (server.Result[[]Item], server.Result[[4]byte], or the same type as a bare
// return) to a TypeInfo describing the ELEMENT plus a ShapeSlice or ShapeArray
// marker (sequenceKind), so the generator emits `type: array` with typed items
// instead of the untyped-object fallback an unresolved payload produces. The
// marker must keep an array apart: only a byte slice is a base64 string.
//
// The element pointer is kept: encoding/json writes a []*byte as a number
// array, not base64, so the Shape must keep it apart from []byte. A named
// element (one pointer level shed) names the TypeInfo after it, so []Item and
// []*Item register Item; a builtin element names nothing. Any other element
// shape ([][]T, []map[K]V, []**T, []*[]T, []struct{…}) is carried nameless
// (compositePayloadTypeInfo), and a literal unmodelled element ([]func())
// still returns nil.
//
// This lives on the payload path rather than in typeInfoFromExpr's own switch
// on purpose: only a response (a Result/ResultWithMeta type argument or a bare
// first result) is a payload. A handler PARAMETER of slice type must keep
// resolving to nil, because the request-body path has no array shape to emit
// and would otherwise $ref the element type as if the body were a single object.
func (a *ProjectAnalyzer) slicePayloadTypeInfo(
	arr *ast.ArrayType, packageName string, serverAliases map[string]struct{},
) *models.TypeInfo {
	elemShape := a.typeShape(arr.Elt)
	shape := models.TypeShape{Kind: sequenceKind(arr), Elem: &elemShape}

	switch payloadBaseShape(shape).Kind {
	case models.ShapePrimitive:
		// A builtin element names no component; the generator types the items
		// from the shape. Leaving Name empty is what keeps a $ref from dangling.
		return &models.TypeInfo{Package: packageName, Shape: &shape}
	case models.ShapeNamed:
		elem := a.typeInfoFromExpr(arr.Elt, packageName, serverAliases)
		if elem == nil {
			return nil // a framework type ([]server.IAPIError) is not a payload
		}
		elem.Shape = &shape
		return elem
	default:
		return a.compositePayloadTypeInfo(arr, packageName)
	}
}

// isResultWrapper reports whether x is server.Result or server.ResultWithMeta,
// honouring the local alias(es) the server package is imported under (serverAliases);
// an empty set falls back to the literal "server" qualifier via aliasContains.
func (a *ProjectAnalyzer) isResultWrapper(x ast.Expr, serverAliases map[string]struct{}) bool {
	sel, ok := x.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) {
		return false
	}
	return sel.Sel.Name == resultTypeName || sel.Sel.Name == resultWithMetaTypeName
}

// handleIdentType processes simple identifier types (e.g., TypeName)
func (a *ProjectAnalyzer) handleIdentType(t *ast.Ident, packageName string) *models.TypeInfo {
	if a.isFrameworkType(t.Name, "") {
		return nil
	}
	return &models.TypeInfo{
		Name:    t.Name,
		Package: packageName,
	}
}

// handleStarExprType processes pointer types (e.g., *TypeName or *pkg.TypeName).
// It needs no serverAliases: the framework-type decision flows through
// isFrameworkType (which takes pkg.Name). A single pointer to a Result wrapper
// never reaches it as a payload, because payloadExpr sheds *server.Result[T]
// to T; it has no index-expression case, so any other pointer to a generic
// (**server.Result[T] included) resolves to nil.
func (a *ProjectAnalyzer) handleStarExprType(t *ast.StarExpr, packageName string) *models.TypeInfo {
	x := ast.Unparen(t.X) // *(T) is *T
	// Handle simple pointer: *TypeName
	if ident, ok := x.(*ast.Ident); ok {
		if a.isFrameworkType(ident.Name, "") {
			return nil
		}
		return &models.TypeInfo{
			Name:    ident.Name,
			Package: packageName,
		}
	}

	// Handle qualified pointer: *pkg.TypeName
	if selExpr, ok := x.(*ast.SelectorExpr); ok {
		if pkg, ok := selExpr.X.(*ast.Ident); ok {
			if a.isFrameworkType(selExpr.Sel.Name, pkg.Name) {
				return nil
			}
			return &models.TypeInfo{
				Name:    selExpr.Sel.Name,
				Package: pkg.Name,
			}
		}
	}

	return nil
}

// handleSelectorExprType processes qualified types (e.g., pkg.TypeName)
func (a *ProjectAnalyzer) handleSelectorExprType(t *ast.SelectorExpr, serverAliases map[string]struct{}) *models.TypeInfo {
	pkg, ok := t.X.(*ast.Ident)
	if !ok {
		return nil
	}

	// server.NoContentResult is a bodyless 204 response — carry a marker (no
	// Name/Fields, so no component is generated) rather than treating it as a
	// schema-bearing response type. The "server" qualifier honours local import
	// aliases (serverAliases), falling back to the literal "server".
	if a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) && t.Sel.Name == noContentResultTypeName {
		return &models.TypeInfo{NoContent: true}
	}

	if a.isFrameworkType(t.Sel.Name, pkg.Name) {
		return nil
	}

	return &models.TypeInfo{
		Name:    t.Sel.Name,
		Package: pkg.Name,
	}
}

// extractRequestType extracts the request type from handler parameters: the
// first non-framework parameter's TypeInfo, plus its type as written and its
// type expression. A type-literal parameter that can never be a struct ([]T,
// [N]T, map, interface{}, func, chan) is the request too, but resolves to a
// nil TypeInfo — the request-body path has no shape to emit for it — with
// only its type text returned, so populateRequestType can warn about it. So
// is an anonymous struct (struct{…}, *struct{…}), which go-bricks binds but
// this tool does not document yet, and a parameter written with two or more
// pointer levels (**T), screened
// before typeInfoFromExpr so its pointers are never peeled to resolve **T as
// T, and a generic instantiation (Box[A], *Box[A]), which
// populateInstantiationRequest resolves. Returns nil, "" and nil when the handler takes no request.
func (a *ProjectAnalyzer) extractRequestType(params *ast.FieldList, packageName string, serverAliases map[string]struct{}) (request *models.TypeInfo, typeText string, typeExpr ast.Expr) {
	if params == nil {
		return nil, "", nil
	}

	// Return the first parameter that is not a framework type
	// (HandlerContext can appear in first or second position)
	for _, p := range params.List {
		if isMultiPointer(p.Type) || isInstantiation(p.Type) {
			return nil, types.ExprString(p.Type), p.Type
		}
		if ti := a.typeInfoFromExpr(p.Type, packageName, serverAliases); ti != nil {
			return ti, types.ExprString(p.Type), p.Type
		}
		if isNonStructTypeLiteral(p.Type) || isAnonymousStruct(p.Type) {
			return nil, types.ExprString(p.Type), p.Type
		}
	}

	return nil, "", nil
}

// isInstantiation reports whether expr, parentheses and one pointer level
// shed (pointee), is a generic type written with its type arguments (G[A],
// G[A, B], q.G[A]). No framework parameter is generic, so as a handler
// parameter it is the request.
func isInstantiation(expr ast.Expr) bool {
	expr = pointee(expr)
	return unwrapGenericType(expr) != expr
}

// pointee returns expr with its parentheses and one written pointer level
// shed, parentheses under that pointer included: Box[A] for (*Box[A]) and
// *(Box[A]). A parenthesized type is the same type, so every check on a
// request's written type looks through them.
func pointee(expr ast.Expr) ast.Expr {
	if star, ok := ast.Unparen(expr).(*ast.StarExpr); ok {
		expr = star.X
	}
	return ast.Unparen(expr)
}

// isNonStructTypeLiteral reports whether expr, parentheses and one pointer
// level shed (pointee), is a type literal that can never be a struct: a
// slice or array, a map, an interface, a func or a chan. None of these is a
// framework type, so as a handler parameter it is the request.
func isNonStructTypeLiteral(expr ast.Expr) bool {
	switch pointee(expr).(type) {
	case *ast.ArrayType, *ast.MapType, *ast.InterfaceType, *ast.FuncType, *ast.ChanType:
		return true
	}
	return false
}

// isAnonymousStruct reports whether expr, parentheses and one pointer level
// shed, is an anonymous struct (struct{…}, *struct{…}). No framework
// parameter is one, so as a handler parameter it is the request. Behind two
// pointers it is not: isMultiPointer screens that first.
func isAnonymousStruct(expr ast.Expr) bool {
	return anonymousStruct(expr) != nil
}

// anonymousStruct returns the struct literal expr is, parentheses and one
// pointer level shed (struct{…}, *struct{…}), or nil.
func anonymousStruct(expr ast.Expr) *ast.StructType {
	lit, _ := pointee(expr).(*ast.StructType)
	return lit
}

// isMultiPointer reports whether expr is written with two or more pointer
// levels (**T, ***T, **[]T), parenthesized or not (*(*T), (**T)). go-bricks
// binds a struct or one pointer to a struct, so whatever the pointee, such a
// handler parameter is a non-struct request, never a framework parameter.
func isMultiPointer(expr ast.Expr) bool {
	star, ok := ast.Unparen(expr).(*ast.StarExpr)
	if !ok {
		return false
	}
	_, ok = ast.Unparen(star.X).(*ast.StarExpr)
	return ok
}

// extractResponseType extracts the response payload from a handler's first
// result (the second is IAPIError or error), or nil if there is none.
//
// The server.NoContentResult marker keeps its bodyless-204 meaning. Any other
// first result's payload (payloadExpr: the T of server.Result[T] /
// ResultWithMeta[T], or the bare result itself, which go-bricks sends exactly
// as it sends server.Result[T]) takes the payload path (payloadTypeInfo) and
// is documented, warned about and classified alike. A payload holding a
// generic instantiation (Page[A], []Page[A], a bare Pair[K, V]) is carried
// nameless and resolved like a field of its type (issue 114). That routing lives here rather than in typeInfoFromExpr,
// which request extraction shares: a request type must keep resolving as it
// does today.
//
// written is the payload type as written, for payload warnings: the wrapper's
// type argument, the bare result itself (a bare generic in full), or "" for
// NoContentResult.
func (a *ProjectAnalyzer) extractResponseType(
	results *ast.FieldList, packageName string, serverAliases map[string]struct{},
) (ti *models.TypeInfo, written string) {
	if results == nil || len(results.List) == 0 {
		return nil, ""
	}

	first := results.List[0].Type
	if a.isNoContentResultType(first, serverAliases) {
		return a.typeInfoFromExpr(first, packageName, serverAliases), ""
	}
	payload := a.payloadExpr(first, serverAliases)
	return a.payloadTypeInfo(payload, packageName, serverAliases), types.ExprString(payload)
}

// payloadExpr returns the payload type of a handler's first result: the type
// argument of a result wrapper (server.Result[T], ResultWithMeta[T]) or of a
// single pointer to one (*server.Result[T]), parenthesized or not, else the
// result itself as written.
//
// go-bricks serves *Result[T] exactly as Result[T]: the wrappers' provider
// methods (ResultMeta, ResultEnvelope) have value receivers, so the pointer
// satisfies the same interfaces its response writer type-asserts. Exactly one
// written pointer is shed: **Result[T] has no methods, go-bricks encodes the
// Result struct itself under data, and it stays the result as written.
func (a *ProjectAnalyzer) payloadExpr(first ast.Expr, serverAliases map[string]struct{}) ast.Expr {
	if idx := a.resultWrapperIndex(first, serverAliases); idx != nil {
		return idx.Index
	}
	return first
}

// resultWrapperIndex returns a handler's first result as a result wrapper
// instantiation (server.Result[T], ResultWithMeta[T]), parentheses and
// exactly one written pointer shed as payloadExpr sheds them, or nil when
// it is none.
func (a *ProjectAnalyzer) resultWrapperIndex(first ast.Expr, serverAliases map[string]struct{}) *ast.IndexExpr {
	wrapper := ast.Unparen(first)
	if star, ok := wrapper.(*ast.StarExpr); ok {
		wrapper = ast.Unparen(star.X) // *(server.Result[T]) is *server.Result[T]
	}
	if idx, ok := wrapper.(*ast.IndexExpr); ok && a.isResultWrapper(idx.X, serverAliases) {
		return idx
	}
	return nil
}

// resultWrapperKind classifies a handler's declared results by the result
// wrapper its first result is (resultWrapperIndex), honouring the local
// aliases of the server import.
func (a *ProjectAnalyzer) resultWrapperKind(results *ast.FieldList, serverAliases map[string]struct{}) models.ResultWrapper {
	if results == nil || len(results.List) == 0 {
		return models.ResultWrapperNone
	}
	idx := a.resultWrapperIndex(results.List[0].Type, serverAliases)
	switch {
	case idx == nil:
		return models.ResultWrapperNone
	case idx.X.(*ast.SelectorExpr).Sel.Name == resultWithMetaTypeName:
		return models.ResultWrapperResultWithMeta
	}
	return models.ResultWrapperResult
}

// findHandlerInFile searches a single AST file for a handler method
// Returns its analysis — request/response TypeInfo, success status, and the
// error statuses inferred from its body — or the zero value if not found
func (a *ProjectAnalyzer) findHandlerInFile(
	astFile *ast.File,
	receiverType string,
	isPackageFunc bool,
	handlerName string,
) handlerAnalysis {
	for _, decl := range astFile.Decls {
		funcDecl, ok := decl.(*ast.FuncDecl)
		if !ok || funcDecl.Name.Name != handlerName {
			continue
		}

		// Check the receiver matches the resolved handler target.
		if !a.handlerReceiverMatches(funcDecl.Recv, receiverType, isPackageFunc) {
			continue
		}

		// Resolve the local alias(es) the server package is imported under in this
		// file so result-wrapper / NoContentResult / success-status detection honour
		// aliased imports (e.g. `srv "github.com/.../server"`). Empty set falls back
		// to the literal "server" via aliasContains.
		serverAliases := a.extractImportAliases(astFile, serverImportPath)

		// Extract types using helpers
		request, requestType, requestExpr := a.extractRequestType(funcDecl.Type.Params, astFile.Name.Name, serverAliases)
		response, responseType := a.extractResponseType(funcDecl.Type.Results, astFile.Name.Name, serverAliases)
		h := handlerAnalysis{
			request:       request,
			requestType:   requestType,
			requestExpr:   requestExpr,
			response:      response,
			responseType:  responseType,
			errorStatuses: a.inferErrorStatuses(funcDecl, serverAliases),
			wrapper:       a.resultWrapperKind(funcDecl.Type.Results, serverAliases),
			headers:       a.extractResponseHeaders(funcDecl, serverAliases),
		}
		h.successStatus, h.notModified = a.extractSuccessStatus(funcDecl, serverAliases)
		// Defensive, like warnGenericPayload's check: today a payload holding an
		// Instantiation never resolves to a TypeInfo.
		if response == nil {
			h.responseInst = a.payloadInstantiation(funcDecl.Type.Results, serverAliases)
		}
		return h
	}

	return handlerAnalysis{}
}

// extractSuccessStatus inspects a handler body for the result constructor used in
// its return statements and maps it to an HTTP success status: server.Created ->
// 201, Accepted -> 202, NoContent -> 204, NewResult(s, ...)/
// NewResultWithMeta(s, ...) -> s (when s is an integer literal or an http.StatusXxx
// constant). Returns 0 ("use the default" -> 200) when no recognizable server
// constructor is returned.
//
// The LAST recognized return wins: idiomatic handlers put the happy-path return
// last and any earlier server-constructor returns are typically guard branches
// (e.g. a cache-hit early return), so the terminal status is the documented one.
// The "server" qualifier honours local import aliases (serverAliases), falling
// back to the literal "server" via aliasContains — consistent with the rest of
// the type-resolution path (isResultWrapper, NoContentResult).
//
// Nested *ast.FuncLit bodies are NOT descended into: a server constructor
// returned from an inner closure (e.g. a goroutine or callback defined inside the
// handler) is not the handler's terminal return and must not override it.
//
// A return whose first result is a plain identifier is resolved through the
// bindings of a bindingCollector, so the common
// `res := server.Accepted(x); res.Headers = ...; return res, nil` shape is
// documented with its real status instead of the 200 default. A naked `return`
// resolves the first named result through the same bindings. A pointer
// handler's `return &res, nil` and `return &server.Result[T]{...}, nil` resolve
// as their value forms do (statusFromAddressOf).
//
// A 304 is conditional in practice (an ETag match), so it does not take part in
// last-wins: it is reported as notModified beside the status of the other
// returns. It is the status itself only when the handler serves nothing else,
// that is when every other return is recognizably an error's (knownError) and
// no deferred closure can rewrite a named result (outputRewritable).
// go-bricks drops the result beside a non-nil error, so such a return documents
// no success status, whatever its result.
func (a *ProjectAnalyzer) extractSuccessStatus(funcDecl *ast.FuncDecl, serverAliases map[string]struct{}) (status int, notModified bool) {
	if funcDecl.Body == nil {
		return 0, false
	}
	c := a.newBindingCollector(funcDecl, serverAliases)
	c.collect()
	servesUnknown := false
	c.walk(func(n ast.Node) {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || c.knownError(ret) {
			return
		}
		switch s := c.statusFromReturn(ret); {
		case s == http.StatusNotModified:
			notModified = true
			// A deferred write can still turn this 304 into another status.
			servesUnknown = servesUnknown || c.outputRewritable(0)
		case s != 0:
			status = s // last-wins: keep scanning, terminal return is authoritative
		default:
			servesUnknown = true
		}
	})
	if notModified && status == 0 && !servesUnknown {
		return http.StatusNotModified, false
	}
	return status, notModified
}

// resultBinding records what a local identifier was bound to inside a handler
// body. statuses are the HTTP statuses the binding, and then each later
// `<ident>.Status =` write, give it, in source order. ambiguous marks an
// identifier bound more than once: no flow analysis is attempted, so such a
// binding is unusable.
type resultBinding struct {
	statuses  []statusWrite
	ambiguous bool
	// pointer marks a binding to an address (res := &server.Result[T]{...}):
	// &res is then a **server.Result[T], which has no provider methods, so
	// go-bricks serves it with the default status, never the wrapper's.
	pointer bool
}

// statusWrite is the status a result variable holds from a position on, 0
// meaning "not resolvable".
type statusWrite struct {
	from   token.Pos
	status int
}

// statusAt returns the status the binding holds at pos, or 0 when it is
// ambiguous or not bound yet. Its writes are statements of the body's own list,
// which no goto can skip, so each one before pos has run by then.
func (b *resultBinding) statusAt(pos token.Pos) int {
	status := 0
	for _, w := range b.statuses {
		if !b.ambiguous && w.from <= pos {
			status = w.status
		}
	}
	return status
}

// bindingCollector accumulates the result bindings of one handler body, keyed
// by declaration rather than by name, so a variable of the same name declared in
// a nested block is another binding (issue 234). accepted holds the statement
// nodes the first pass understood, so the second pass can tell an
// unconditional, recognized binding apart from every other assignment to the
// same variable.
type bindingCollector struct {
	analyzer      *ProjectAnalyzer
	serverAliases map[string]struct{}
	body          *ast.BlockStmt
	// outer are the names the handler's signature declares, and namedResult its
	// first named result (an empty name when its results are unnamed), which a
	// naked return returns.
	outer       map[string]binding
	namedResult varDeclKey
	// outputs are all the named results in order, none when they are unnamed.
	outputs []varDeclKey
	// pointerResult marks a first result that is a pointer: whatever holds a
	// copy of it can change the result it points to.
	pointerResult bool
	// closures are the body's function literals, whose nodes are skipped.
	closures []ast.Node
	// scopes is the binding chain in effect at the node being visited.
	scopes constScopes
	// shadows are the body's own declarations, so a local named after a package
	// is not read as that package's qualifier.
	shadows  shadowIndex
	bindings map[varDeclKey]*resultBinding
	accepted map[ast.Node]struct{}
	// jumps marks a body with a goto, which can skip an assignment.
	jumps bool
	// rewritable are the variables a write at an unknown point can change: their
	// address is taken, a closure assigns them, or a closure hands on the named
	// pointer result.
	rewritable map[varDeclKey]struct{}
}

// knownError reports whether a return's error cannot be nil: a go-bricks error
// constructor call, or a variable an enclosing `if err != nil` checked. Any
// other call may return nil, even one handed a checked error, and a deferred
// closure may clear a named error result after the return.
func (c *bindingCollector) knownError(ret *ast.ReturnStmt) bool {
	if len(ret.Results) != 2 || c.outputRewritable(1) {
		return false
	}
	switch e := ast.Unparen(ret.Results[1]).(type) {
	case *ast.CallExpr:
		return c.constructsError(e)
	case *ast.Ident:
		return c.checkedNonNil(e, ret)
	}
	return false
}

// outputRewritable reports whether the i-th result is a named one that can be
// rewritten out of sight, so that a return statement's operand is not
// necessarily what the caller receives. Nothing can write a blank result.
func (c *bindingCollector) outputRewritable(i int) bool {
	if i >= len(c.outputs) || c.outputs[i].name == "_" {
		return false
	}
	_, ok := c.rewritable[c.outputs[i]]
	return ok
}

// constructsError reports whether call is a go-bricks error constructor, or a
// chain of WithDetails calls on one: WithDetails returns its receiver.
func (c *bindingCollector) constructsError(call *ast.CallExpr) bool {
	for {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WithDetails" {
			return c.analyzer.isErrorConstructorCall(call, c.serverAliases, c.shadows)
		}
		if call, ok = ast.Unparen(sel.X).(*ast.CallExpr); !ok {
			return false
		}
	}
}

// checkedNonNil reports whether ret, which returns the variable id, sits in the
// body of an if statement that checked that same variable against nil and does
// not assign its name again. A variable that can be rewritten out of sight is
// never known to be non-nil: one in rewritable, or a package-level one, which
// any function called in between may assign.
func (c *bindingCollector) checkedNonNil(id *ast.Ident, ret *ast.ReturnStmt) bool {
	if _, local := c.scopes.resolve(id.Name, id.Pos()); !local {
		return false
	}
	key := c.declAt(id, id.Pos())
	if _, ok := c.rewritable[key]; ok {
		return false
	}
	found := false
	ast.Inspect(c.body, func(n ast.Node) bool {
		stmt, ok := n.(*ast.IfStmt)
		if ok && withinAny([]ast.Node{stmt.Body}, ret) && c.declAt(id, stmt.Cond.Pos()) == key &&
			!c.shadowsNil(stmt.Cond.Pos()) && requiresNonNil(stmt.Cond, id.Name) && !assignsName(stmt.Body, id.Name) {
			found = true
		}
		return !found
	})
	return found
}

// shadowsNil reports whether a declaration in scope at pos hides the
// predeclared nil, so that a comparison with nil there proves nothing.
func (c *bindingCollector) shadowsNil(pos token.Pos) bool {
	_, shadowed := c.scopes.resolve("nil", pos)
	return shadowed || c.analyzer.packageDeclares(c.analyzer.fileSet.Position(pos).Filename, "nil")
}

// requiresNonNil reports whether cond holds only when name is not nil: it is
// `name != nil`, or an && with that on either side.
func requiresNonNil(cond ast.Expr, name string) bool {
	b, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok {
		return false
	}
	if b.Op == token.LAND {
		return requiresNonNil(b.X, name) || requiresNonNil(b.Y, name)
	}
	id, ok := ast.Unparen(b.X).(*ast.Ident)
	return ok && b.Op == token.NEQ && id.Name == name && isNilIdent(b.Y)
}

// assignsName reports whether body assigns or declares a variable called name.
func assignsName(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		found = found || slices.ContainsFunc(assignmentTargets(n), func(id *ast.Ident) bool { return id.Name == name })
		return !found
	})
	return found
}

// statusFromReturn resolves the success status a single return statement
// documents: a direct server-constructor call, an identifier previously bound
// to one (or to a Result composite literal), a Result composite literal returned
// with a nil error, or — for a naked `return` — the binding of the handler's
// first named result. An identifier is resolved to the declaration in scope at
// the return, and an ambiguously bound one — assigned more than once — resolves
// to 0 so the generator keeps its 200 default rather than guessing a branch.
//
// A returned literal counts only when the error result is the bare nil
// identifier: go-bricks ignores the result whenever the error is non-nil, and
// the idiomatic `return server.Result[T]{}, err` would otherwise resolve to an
// explicit 200 and, under last-wins, override the handler's real success status.
func (c *bindingCollector) statusFromReturn(ret *ast.ReturnStmt) int {
	if len(ret.Results) == 0 {
		return c.boundStatus(c.namedResult, ret.Pos())
	}
	switch res := ret.Results[0].(type) {
	case *ast.CallExpr:
		return c.analyzer.statusFromServerCall(res, c.serverAliases, c.shadows)
	case *ast.Ident:
		return c.boundStatus(c.declAt(res, res.Pos()), ret.Pos())
	case *ast.CompositeLit:
		if returnsNilError(ret) {
			return c.analyzer.statusFromResultLiteral(res, c.serverAliases, c.shadows)
		}
	case *ast.UnaryExpr:
		return c.statusFromAddressOf(ret, res)
	}
	return 0
}

// statusFromAddressOf resolves a returned &x, the success result of a handler
// returning *server.Result[T]: &server.Result[T]{...} reads the literal under
// the same nil-error gate as the value literal, and &res reads res's binding
// with no gate, like a returned identifier. A res bound to an address
// (res := &server.Result[T]{...}) makes &res a **server.Result[T], which
// go-bricks serves through its default writer with the default status, so it
// yields 0, as does any other operand.
func (c *bindingCollector) statusFromAddressOf(ret *ast.ReturnStmt, u *ast.UnaryExpr) int {
	if u.Op != token.AND {
		return 0
	}
	switch x := ast.Unparen(u.X).(type) {
	case *ast.CompositeLit:
		if returnsNilError(ret) {
			return c.analyzer.statusFromResultLiteral(x, c.serverAliases, c.shadows)
		}
	case *ast.Ident:
		key := c.declAt(x, x.Pos())
		if b, ok := c.bindings[key]; ok && b.pointer {
			return 0
		}
		return c.boundStatus(key, ret.Pos())
	}
	return 0
}

// isAddressOf reports whether expr, parenthesized or not, takes an address.
func isAddressOf(expr ast.Expr) bool {
	u, ok := ast.Unparen(expr).(*ast.UnaryExpr)
	return ok && u.Op == token.AND
}

// boundStatus returns the status an unambiguous binding of a declaration holds
// at pos, or 0 when it is unbound there or bound ambiguously.
func (c *bindingCollector) boundStatus(key varDeclKey, pos token.Pos) int {
	if b, ok := c.bindings[key]; ok {
		return b.statusAt(pos)
	}
	return 0
}

// returnsNilError reports whether a return statement's second result is the
// bare nil identifier, the only error expression known to let go-bricks serve
// the first result.
func returnsNilError(ret *ast.ReturnStmt) bool {
	if len(ret.Results) != 2 {
		return false
	}
	ident, ok := ret.Results[1].(*ast.Ident)
	return ok && ident.Name == "nil"
}

// firstNamedResult returns the name of a function's first named result, or ""
// when its results are unnamed or absent. A naked `return` returns that result.
func firstNamedResult(funcDecl *ast.FuncDecl) string {
	results := funcDecl.Type.Results
	if results == nil || len(results.List) == 0 || len(results.List[0].Names) == 0 {
		return ""
	}
	return results.List[0].Names[0].Name
}

// namedOutputs returns the declarations of a function's named results in order,
// or none when they are unnamed. The function must have a body.
func namedOutputs(funcDecl *ast.FuncDecl) []varDeclKey {
	if funcDecl.Type.Results == nil {
		return nil
	}
	var outputs []varDeclKey
	for _, field := range funcDecl.Type.Results.List {
		for _, name := range field.Names {
			outputs = append(outputs, varDeclKey{name: name.Name, from: funcDecl.Body.Pos()})
		}
	}
	return outputs
}

// returnsPointer reports whether a function's first result is a pointer.
func returnsPointer(funcDecl *ast.FuncDecl) bool {
	results := funcDecl.Type.Results
	if results == nil || len(results.List) == 0 {
		return false
	}
	_, ok := ast.Unparen(results.List[0].Type).(*ast.StarExpr)
	return ok
}

// newBindingCollector prepares a collector for a handler that has a body.
func (a *ProjectAnalyzer) newBindingCollector(funcDecl *ast.FuncDecl, serverAliases map[string]struct{}) *bindingCollector {
	body := funcDecl.Body
	return &bindingCollector{
		analyzer:      a,
		serverAliases: serverAliases,
		body:          body,
		outer:         funcTypeBindings(funcDecl.Type, receiverVarName(funcDecl.Recv), body.Pos()),
		namedResult:   varDeclKey{name: firstNamedResult(funcDecl), from: body.Pos()},
		outputs:       namedOutputs(funcDecl),
		pointerResult: returnsPointer(funcDecl),
		closures:      functionLiterals(body),
		shadows:       newShadowIndex(funcDecl),
		bindings:      make(map[varDeclKey]*resultBinding),
		accepted:      make(map[ast.Node]struct{}),
		rewritable:    make(map[varDeclKey]struct{}),
	}
}

// collect resolves the local result bindings of the handler body in two passes.
//
// Pass 1 reads the body's own statement list — and only that list — recording
// every single-identifier `:=` / `=` assignment, `var x = ...` declaration and
// `<ident>.Status = ...` write, in source order.
//
// Pass 2 marks ambiguous every binding whose variable is assigned anywhere else:
// in a branch (`if` / `for` / `switch` / `select` body), or by a top-level
// statement shape pass 1 did not understand (a multi-value assignment, say).
// Such a write is control-flow dependent — `if cond { res.Status = 202 }` does
// not mean the handler answers 202 — and the conservative 0 ("use the default")
// is the documented answer, exactly as for a double binding. No per-return-point
// flow analysis is attempted.
//
// Pass 1 skips nested closures for the same reason extractSuccessStatus does:
// their locals are not the handler's. Pass 2 reads them, since a closure can
// write a variable it captures; a variable it declares is another one.
//
// With a goto in the body, pass 1 reads declarations only: a jump can skip any
// other assignment, so pass 2 invalidates the variables those target.
func (c *bindingCollector) collect() {
	c.walk(func(n ast.Node) {
		branch, ok := n.(*ast.BranchStmt)
		c.jumps = c.jumps || (ok && branch.Tok == token.GOTO)
	})
	c.walk(func(n ast.Node) {
		if stmt, ok := n.(ast.Stmt); ok && slices.Contains(c.body.List, stmt) {
			c.recordTopLevel(stmt)
		}
	})
	walkScoped(c.body, c.outer, func(n ast.Node, scopes constScopes) {
		c.scopes = scopes
		c.markAmbiguous(n)
		c.markRewritable(n)
	})
}

// walk visits every node of the body outside its closures, in source order,
// with scopes set to the binding chain in effect there.
func (c *bindingCollector) walk(visit func(ast.Node)) {
	walkScoped(c.body, c.outer, func(n ast.Node, scopes constScopes) {
		if !withinAny(c.closures, n) {
			c.scopes = scopes
			visit(n)
		}
	})
}

// declAt returns the declaration an identifier names at position at. A name no
// block declares (a package-level variable) keys on the name alone.
func (c *bindingCollector) declAt(id *ast.Ident, at token.Pos) varDeclKey {
	b, _ := c.scopes.resolve(id.Name, at)
	return varDeclKey{name: id.Name, from: b.from}
}

// recordTopLevel records one statement of the handler body's own statement list.
func (c *bindingCollector) recordTopLevel(stmt ast.Stmt) {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		c.recordAssign(s)
	case *ast.DeclStmt:
		c.recordVarDecl(s)
	}
}

// recordAssign handles the two assignment shapes that matter: binding a single
// identifier (`res := ...` / `res = ...`) and writing the status field of an
// already-bound one (`res.Status = ...`). Multi-value assignments are ignored —
// the result of a helper call is not a shape this analyzer models — and left
// unaccepted, so pass 2 treats them as ambiguity.
func (c *bindingCollector) recordAssign(stmt *ast.AssignStmt) {
	if len(stmt.Lhs) != 1 || len(stmt.Rhs) != 1 {
		return
	}
	if stmt.Tok != token.DEFINE && (stmt.Tok != token.ASSIGN || c.jumps) {
		return
	}
	switch lhs := stmt.Lhs[0].(type) {
	case *ast.Ident:
		c.bindResult(lhs, stmt.Rhs[0], stmt.End())
		c.accepted[stmt] = struct{}{}
	case *ast.SelectorExpr:
		if c.recordStatusWrite(lhs, stmt.Rhs[0]) {
			c.accepted[stmt] = struct{}{}
		}
	}
}

// recordVarDecl handles `var res = <expr>` declarations, the long form of the
// `:=` binding. Specs with a type but no value, or with multiple names, carry no
// resolvable status.
func (c *bindingCollector) recordVarDecl(stmt *ast.DeclStmt) {
	decl, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || decl.Tok != token.VAR {
		return
	}
	for _, spec := range decl.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
			continue
		}
		c.bindResult(vs.Names[0], vs.Values[0], stmt.End())
		c.accepted[stmt] = struct{}{}
	}
}

// bindResult records a first binding of the variable id names once its statement
// ends, or marks an existing one ambiguous. The blank identifier binds nothing.
func (c *bindingCollector) bindResult(id *ast.Ident, rhs ast.Expr, end token.Pos) {
	if id.Name == "_" {
		return
	}
	key := c.declAt(id, end)
	if existing, ok := c.bindings[key]; ok {
		existing.ambiguous = true
		return
	}
	c.bindings[key] = &resultBinding{
		statuses: []statusWrite{{from: end, status: c.analyzer.statusFromBoundExpr(rhs, c.serverAliases, c.shadows)}},
		pointer:  isAddressOf(rhs),
	}
}

// recordStatusWrite applies an unconditional `<ident>.Status = <expr>` write to
// an existing binding, for the returns after it. A write whose value
// cannot be resolved (a variable, a computed expression) clears the status rather
// than leaving the stale bound one in place — the handler demonstrably overrides
// it with something this analyzer cannot read. Reports whether the write applied
// to a known binding, which is what makes it an accepted statement.
func (c *bindingCollector) recordStatusWrite(lhs *ast.SelectorExpr, rhs ast.Expr) bool {
	if lhs.Sel.Name != resultStatusFieldName {
		return false
	}
	ident, ok := lhs.X.(*ast.Ident)
	if !ok {
		return false
	}
	binding, ok := c.bindings[c.declAt(ident, ident.Pos())]
	if !ok {
		return false
	}
	binding.statuses = append(binding.statuses, statusWrite{from: rhs.End(), status: successStatusFromArg(rhs, c.shadows)})
	return true
}

// markAmbiguous is pass 2: an assignment pass 1 did not accept — because it sits
// inside a branch, or has a shape pass 1 does not model — invalidates the
// binding of each variable it targets. A target a nested block declares is
// another variable, with no binding to invalidate.
func (c *bindingCollector) markAmbiguous(n ast.Node) {
	c.markAliased(n)
	if _, ok := c.accepted[n]; ok {
		return
	}
	for _, id := range assignmentTargets(n) {
		if binding, ok := c.bindings[c.declAt(id, n.End())]; ok {
			binding.ambiguous = true
		}
	}
}

// markRewritable records the variable whose address n takes, and those n assigns
// inside a closure.
func (c *bindingCollector) markRewritable(n ast.Node) {
	if e, ok := n.(*ast.UnaryExpr); ok && e.Op == token.AND {
		if id := addressedIdent(e.X); id != nil {
			c.rewritable[c.declAt(id, id.Pos())] = struct{}{}
		}
	}
	if !withinAny(c.closures, n) {
		return
	}
	for _, id := range assignmentTargets(n) {
		c.rewritable[c.declAt(id, n.End())] = struct{}{}
	}
}

// markAliased invalidates the binding of each variable n gives another name to
// by reference, directly (`p := &res`), inside a larger value
// (`ps := []*T{&res}`) or as a call's argument (`reset(&res)`). A write through
// the alias changes the result and is not tracked.
func (c *bindingCollector) markAliased(n ast.Node) {
	for _, value := range assignedValues(n) {
		ast.Inspect(value, c.markReferences)
	}
}

// markReferences invalidates the binding whose address (`&res`, `&res.Status`)
// or whose pointer value (`res`, once bound to an address) the expression n
// yields. It reports whether n's operands can hold a reference too: reading
// through a pointer or comparing it copies none, and a call in there is visited
// as a node of its own. A literal's key counts as a
// value, since syntax alone cannot tell a named map type's key from a struct's
// field; a field named like the variable then costs only the inferred status.
func (c *bindingCollector) markReferences(n ast.Node) bool {
	switch e := n.(type) {
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			c.markIfBound(addressedIdent(e.X), false)
		}
	case *ast.Ident:
		c.markIfBound(e, true)
	case *ast.SelectorExpr:
		// res.Data reads a field, but wrap(&res).Data holds a call to look into.
		_, isIdent := ast.Unparen(e.X).(*ast.Ident)
		if !isIdent {
			ast.Inspect(e.X, c.markReferences)
		}
		return false
	case *ast.StarExpr, *ast.BinaryExpr, *ast.FuncLit:
		return false
	}
	return true
}

// markIfBound invalidates the binding id names, if it has one; with pointerOnly,
// only a binding to an address. A named pointer result is rewritable once a
// closure, which can run after the return, gives it another name.
func (c *bindingCollector) markIfBound(id *ast.Ident, pointerOnly bool) {
	if id == nil {
		return
	}
	key := c.declAt(id, id.Pos())
	if binding, ok := c.bindings[key]; ok && (binding.pointer || !pointerOnly) {
		binding.ambiguous = true
	}
	if c.pointerResult && len(c.outputs) > 0 && c.outputs[0] == key && withinAny(c.closures, id) {
		c.rewritable[key] = struct{}{}
	}
}

// addressedIdent returns the variable whose status a write to x, or through a
// pointer to x, changes: x itself, or the variable whose Status field x is, in
// either case dereferenced or not (`*res`, `(*res).Status`). It is nil for
// anything else.
func addressedIdent(x ast.Expr) *ast.Ident {
	x = pointedTo(x)
	if sel, ok := x.(*ast.SelectorExpr); ok && sel.Sel.Name == resultStatusFieldName {
		x = pointedTo(sel.X)
	}
	id, _ := x.(*ast.Ident)
	return id
}

// pointedTo strips the parentheses, dereferences and address operators around x.
func pointedTo(x ast.Expr) ast.Expr {
	for {
		switch e := x.(type) {
		case *ast.ParenExpr:
			x = e.X
		case *ast.StarExpr:
			x = e.X
		case *ast.UnaryExpr:
			if e.Op != token.AND {
				return x
			}
			x = e.X
		default:
			return x
		}
	}
}

// assignedValues returns the expressions whose values a node gives to variables,
// passes to a call, or sends to a channel, from which a variable may receive them.
// A value given only to the blank identifier is not one.
func assignedValues(n ast.Node) []ast.Expr {
	switch s := n.(type) {
	case *ast.AssignStmt:
		return namedValues(s.Lhs, s.Rhs)
	case *ast.ValueSpec:
		lhs := make([]ast.Expr, len(s.Names))
		for i, name := range s.Names {
			lhs[i] = name
		}
		return namedValues(lhs, s.Values)
	case *ast.CallExpr:
		return s.Args
	case *ast.SendStmt:
		return []ast.Expr{s.Value}
	case *ast.RangeStmt:
		// Ranging over a map or a channel gives its references to the key.
		if s.Key != nil {
			return []ast.Expr{s.X}
		}
	}
	return nil
}

// namedValues returns the values of an assignment that reach a target other than
// the blank identifier. One call assigned to several targets may reach any.
func namedValues(lhs, rhs []ast.Expr) []ast.Expr {
	if len(lhs) != len(rhs) {
		return rhs
	}
	var values []ast.Expr
	for i, target := range lhs {
		if !isBlank(target) {
			values = append(values, rhs[i])
		}
	}
	return values
}

// isBlank reports whether x is the blank identifier.
func isBlank(x ast.Expr) bool {
	id, ok := x.(*ast.Ident)
	return ok && id.Name == "_"
}

// assignmentTargets returns the identifiers a node assigns to, counting
// both a whole-identifier binding (`res = ...`, `var res = ...`) and a status
// write (`res.Status = ...`, `res.Status++`). A write to any other field
// (`res.Headers = ...`) cannot change the status, so it is not a target.
func assignmentTargets(n ast.Node) []*ast.Ident {
	switch s := n.(type) {
	case *ast.AssignStmt:
		return lhsTargets(s.Lhs...)
	case *ast.IncDecStmt:
		return lhsTargets(s.X)
	case *ast.RangeStmt:
		// With := the loop declares its variables, so it writes no existing one.
		if s.Tok == token.ASSIGN {
			return lhsTargets(s.Key, s.Value)
		}
	case *ast.DeclStmt:
		return varDeclIdents(s)
	}
	return nil
}

// lhsTargets maps assignment left-hand sides to the identifiers they touch.
func lhsTargets(lhs ...ast.Expr) []*ast.Ident {
	targets := make([]*ast.Ident, 0, len(lhs))
	for _, expr := range lhs {
		if id := addressedIdent(expr); id != nil {
			targets = append(targets, id)
		}
	}
	return targets
}

// varDeclIdents returns every identifier a `var` declaration statement declares.
func varDeclIdents(stmt *ast.DeclStmt) []*ast.Ident {
	decl, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || decl.Tok != token.VAR {
		return nil
	}
	var idents []*ast.Ident
	for _, spec := range decl.Specs {
		if vs, ok := spec.(*ast.ValueSpec); ok {
			idents = append(idents, vs.Names...)
		}
	}
	return idents
}

// statusFromBoundExpr resolves the status implied by the expression an
// identifier is bound to: a server constructor call, or a server.Result /
// server.ResultWithMeta composite literal, its address taken or not
// (res := &server.Result[T]{...}). Anything else yields 0.
func (a *ProjectAnalyzer) statusFromBoundExpr(expr ast.Expr, serverAliases map[string]struct{}, shadows shadowIndex) int {
	switch e := expr.(type) {
	case *ast.CallExpr:
		return a.statusFromServerCall(e, serverAliases, shadows)
	case *ast.CompositeLit:
		return a.statusFromResultLiteral(e, serverAliases, shadows)
	case *ast.UnaryExpr:
		if lit, ok := ast.Unparen(e.X).(*ast.CompositeLit); ok && e.Op == token.AND {
			return a.statusFromResultLiteral(lit, serverAliases, shadows)
		}
	}
	return 0
}

// statusFromServerCall maps a call expression to a status when it is a
// server-qualified result constructor, honouring local import aliases. Returns 0
// for any other call.
func (a *ProjectAnalyzer) statusFromServerCall(call *ast.CallExpr, serverAliases map[string]struct{}, shadows shadowIndex) int {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return 0
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) {
		return 0
	}
	if shadows.shadows(pkg.Name, pkg.Pos()) {
		return 0
	}
	return statusForConstructor(sel.Sel.Name, call.Args, shadows)
}

// statusFromResultLiteral resolves a hand-built server.NoContentResult{} /
// server.Result[T]{...} / server.ResultWithMeta[T]{...} literal. A
// NoContentResult carries no status field and is always 204, matching
// server.NoContent(). Otherwise an explicit Status: key wins; without
// one the framework serves the zero value as 200, so 200 is returned explicitly
// (the same wire code as the 0 default, but a resolved answer rather than a
// fallback). A Status: key this analyzer cannot read yields 0.
func (a *ProjectAnalyzer) statusFromResultLiteral(lit *ast.CompositeLit, serverAliases map[string]struct{}, shadows shadowIndex) int {
	typ := unwrapGenericType(lit.Type)
	if a.isNoContentResultType(typ, serverAliases) {
		return 204
	}
	if !a.isResultWrapper(typ, serverAliases) {
		return 0
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == resultStatusFieldName {
			return successStatusFromArg(kv.Value, shadows)
		}
	}
	return defaultSuccessStatus
}

// isNoContentResultType reports whether x is server.NoContentResult,
// parenthesized or not, honouring the local alias(es) the server package is
// imported under.
func (a *ProjectAnalyzer) isNoContentResultType(x ast.Expr, serverAliases map[string]struct{}) bool {
	sel, ok := ast.Unparen(x).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || !a.aliasContains(serverAliases, pkg.Name, frameworkPkgServer) {
		return false
	}
	return sel.Sel.Name == noContentResultTypeName
}

// unwrapGenericType strips the type arguments off a generic type expression
// (server.Result[T] -> server.Result), leaving any other expression untouched.
func unwrapGenericType(expr ast.Expr) ast.Expr {
	switch t := expr.(type) {
	case *ast.IndexExpr:
		return t.X
	case *ast.IndexListExpr:
		return t.X
	}
	return expr
}

// handlerReceiverMatches reports whether a function declaration's receiver matches
// the resolved handler target: a package-level function must have no receiver,
// otherwise the receiver type must equal receiverType.
func (a *ProjectAnalyzer) handlerReceiverMatches(recv *ast.FieldList, receiverType string, isPackageFunc bool) bool {
	if isPackageFunc {
		return recv == nil
	}
	if receiverType == "" {
		return false
	}
	return a.isMethodOnStruct(recv, receiverType)
}

// extractHandlerSignature extracts a handler method's analysis (request and
// response types, success status, inferred error statuses)
// Searches current file first, then falls back to other files in the package
// Also populates struct fields for discovered types
func (a *ProjectAnalyzer) extractHandlerSignature(
	astFile *ast.File,
	filePath string,
	receiverType string,
	isPackageFunc bool,
	handlerName string,
) (handler handlerAnalysis, err error) {
	// Try current file first
	if h := a.findHandlerInFile(astFile, receiverType, isPackageFunc, handlerName); h.found() {
		a.populateHandler(&h, astFile, filePath)
		return h, nil
	}

	// Try other files in the package
	files, err := a.parsePackage(filePath, astFile.Name.Name)
	if err == nil && files != nil {
		for path, file := range files {
			if h := a.findHandlerInFile(file, receiverType, isPackageFunc, handlerName); h.found() {
				a.populateHandler(&h, file, path)
				return h, nil
			}
		}
	}

	// Handler not found - this is not necessarily an error
	// Some routes might use inline handlers or external handlers
	return handlerAnalysis{}, fmt.Errorf("handler %s not found for receiver %q", handlerName, receiverType)
}

// populateHandler resolves a found handler's request and response in the file
// declaring it, raising their warnings. A bodiless response (markBodiless) is
// left unresolved: none of its payload reaches the wire, so it registers no
// component and raises no payload warning.
func (a *ProjectAnalyzer) populateHandler(h *handlerAnalysis, astFile *ast.File, filePath string) {
	a.populateRequestType(h, astFile, filePath)
	if markBodiless(h) {
		return
	}
	a.populateTypeFields(h.response, h.responseType, astFile, filePath)
	dropUnresolvedGenericPayload(h)
	a.warnGenericPayload(h)
}

// markBodiless marks the response of a handler whose resolved success status
// is 204 or 304 and reports true. go-bricks writes either with no body
// whatever the payload (its envelope, raw and JOSE writers all short-circuit),
// so the route is documented like server.NoContent(). The payload's Name and
// Shape are kept, so doctor still counts a named or builtin payload as typed;
// a payload that resolved to no TypeInfo (a generic instantiation) gets a bare
// NoContent marker.
func markBodiless(h *handlerAnalysis) bool {
	if h.successStatus != http.StatusNoContent && h.successStatus != http.StatusNotModified {
		return false
	}
	if h.response == nil {
		h.response = &models.TypeInfo{}
	}
	h.response.NoContent = true
	return true
}

// nonStructRequestWarning is the one warning a route raises when its request
// type is not a struct; the argument is the type as written. From v0.69.0,
// go-bricks' RegisterHandler refuses anything but a struct or one pointer to
// a struct; earlier versions register the route and panic binding a request.
const nonStructRequestWarning = "request type %s is not a struct: go-bricks binds requests by struct fields and panics on any other type, " +
	"at request time before v0.69.0 and at route registration from v0.69.0 (F26, gaborage/go-bricks#1811); no requestBody emitted"

// populateRequestType resolves a handler's request type the way
// populateTypeFields resolves a response, except for what does not register
// as a struct. go-bricks binds every request by its struct fields and panics
// on any other type — at request time before v0.69.0, at route registration
// from v0.69.0 (F26, gaborage/go-bricks#1811) — so a builtin, well-known,
// third-party, undeclared, local named non-struct, type-literal or
// multi-pointer (**T) request raises exactly one warning — the route
// documents no requestBody — and is left untyped (no name, no fields), which
// is what makes doctor count it as an untyped request. A generic
// instantiation request, or one declared as one, is left untyped the same
// way, with the generic request warning instead of F26 unless its generic
// type is a non-struct, and so is a field-less anonymous struct request
// (struct{}), with no warning (warnNonStructRequest). An anonymous struct
// request with a field is documented as a named struct of its fields is
// (anonymousRequest). A struct request's parameters that go-bricks cannot
// bind warn first (warnUnbindableParams).
func (a *ProjectAnalyzer) populateRequestType(h *handlerAnalysis, astFile *ast.File, filePath string) {
	if lit := anonymousStruct(h.requestExpr); lit != nil && lit.Fields.NumFields() > 0 {
		h.request = a.anonymousRequest(lit, h.requestType, astFile, filePath)
		return
	}
	if h.request != nil {
		a.warnUnbindableParams(h.request, astFile, filePath)
		if registered := a.registerPayloadType(h.request, astFile, filePath); registered != nil {
			adoptRegisteredType(h.request, registered)
			return
		}
		if a.populateMarshalerRequest(h, astFile, filePath) {
			return
		}
	}
	if h.requestType == "" {
		return
	}
	if a.populateInstantiationRequest(h, astFile, filePath) {
		return
	}
	a.warnNonStructRequest(h, astFile, filePath)
	if h.request != nil {
		h.request.Name = ""
		h.request.Fields = nil
	}
}

// registerPayloadType registers a request/response TypeInfo's named type and
// returns its registered TypeInfo, or nil when the name is not a resolvable
// struct. A struct Marshaler type (#111) is not registered either: it returns
// nil, after setting typeInfo.JOSE from the struct's jose tag. Nor is a type
// whose build-tagged copies disagree on an interface's marshal methods
// (interfaceCopiesFallback), even when one copy is a struct.
func (a *ProjectAnalyzer) registerPayloadType(typeInfo *models.TypeInfo, astFile *ast.File, filePath string) *models.TypeInfo {
	_, fb, isMarshaler := a.marshalerNamed(typeInfo, astFile, filePath)
	if isMarshaler {
		typeInfo.JOSE = a.structMarshalerJOSE(typeInfo, astFile, filePath)
		return nil
	}
	if fb.kind == fallbackDeclsDisagree && fb.detail == declsInterfaceCause {
		// Its copies (or a name on its chain) disagree on an interface's
		// marshal methods (#179): it registers no component, and
		// resolvePayload raises the payload form of the warning.
		return nil
	}
	registered := a.registerType(typeInfo.Name, typeInfo.Package, astFile, filePath)
	if registered == nil && typeInfo.Package != "" {
		// A qualified request/response type (e.g. server.Result[types.Money]) arrives
		// as Name="Money", Package="types" (the import alias). Resolve it
		// cross-package using that alias against the handler file's imports.
		registered = a.registerQualifiedType(typeInfo.Package+"."+typeInfo.Name, astFile)
	}
	return registered
}

// adoptRegisteredType mirrors the registered fields onto the route's TypeInfo
// (request bodies and responses read Fields directly). It adopts the final
// (collision-qualified) name too, so the response envelope's $ref points at
// the component actually emitted.
func adoptRegisteredType(typeInfo, registered *models.TypeInfo) {
	typeInfo.Name = registered.Name
	typeInfo.Fields = registered.Fields
	typeInfo.JOSE = registered.JOSE
	shedRegisteredPayloadShape(typeInfo)
}

// populateTypeFields populates a response TypeInfo's fields and registers
// every named struct type reachable from it (nested, sliced, pointed-to, or
// recursive) into the analyzer's type registry, so the generator can emit a
// component per type and $ref between them. A request goes through
// populateRequestType instead, which screens what does not register as a
// struct. written is the payload type as written, for payload warnings.
//
// A payload ends in one of four outcomes: it registers as a project struct
// (its component is $ref'd); it resolves (resolvePayload stamps its
// Resolution, and warns when it ends in a fallback); its root resolves to
// nothing (screenUnresolvedPayload clears its name with a warning); or it is a
// nameless composite whose resolution has an unmodelled leaf (map[string]Fn),
// which resolvePayload leaves unstamped and the screens pass over silently on
// its empty Name, so it is typed from its Shape like the field of its type.
func (a *ProjectAnalyzer) populateTypeFields(typeInfo *models.TypeInfo, written string, astFile *ast.File, filePath string) {
	if typeInfo == nil {
		return
	}
	if registered := a.registerPayloadType(typeInfo, astFile, filePath); registered != nil {
		adoptRegisteredType(typeInfo, registered)
		return
	}
	if a.resolvePayload(typeInfo, written, astFile, filePath) {
		return
	}
	a.screenUnresolvedPayload(typeInfo, astFile, filePath)
}

// screenUnresolvedPayload screens a payload that neither registered nor
// resolved: a local named non-struct type whose root resolves to nothing warns
// and is cleared here, and whatever is still named afterwards is screened by
// dropUnresolvablePayloadName.
func (a *ProjectAnalyzer) screenUnresolvedPayload(typeInfo *models.TypeInfo, astFile *ast.File, filePath string) {
	// Only an UNQUALIFIED (in-package) type can be a local non-struct
	// declaration. A qualified type that failed both resolution attempts is
	// stdlib/third-party — never let a coincidental same-named local type
	// here discard a legitimately-qualified type. Whatever is still named
	// afterwards is screened by dropUnresolvablePayloadName.
	//
	// An own-package Ident reference's Package is NOT "" — handleIdentType
	// stamps Package: packageName, which is always astFile.Name.Name (the
	// declaring package), never empty. A genuinely cross-package reference
	// (server.Result[q.Type]) instead carries Package = the import alias
	// used at the call site, which differs from the current file's own
	// package name. So "unqualified" is identified by Package being either
	// empty (defensive) or equal to the current package, not by Package=="".
	if typeInfo.Package == "" || typeInfo.Package == astFile.Name.Name {
		if _, _, _, local := a.resolveLocalTypeSpec(astFile, filePath, typeInfo.Name); local {
			a.addWarningf("request/response type %s is a named non-struct type — emitting an untyped schema (annotate or restructure it as a struct for a typed spec)", typeInfo.Name)
			typeInfo.Name = ""
			typeInfo.Fields = nil
		}
	}
	a.dropUnresolvablePayloadName(typeInfo)
}

// shedRegisteredPayloadShape drops the Shape of a non-slice payload that
// registered as a project struct, so the generator $refs its component exactly
// as it did before payloads carried a Shape. The Shape decoder spells a
// cross-package reference by its short qualified name, so a project struct
// uuid.UUID (or time.Time) is indistinguishable there from the well-known type:
// kept, the generator would document it inline and orphan its component. A
// slice or array payload keeps its Shape — the array wrapper is built from it —
// and the generator documents its items as a $ref to the element's component,
// so a slice of such a colliding project type is never typed as the
// well-known type.
func shedRegisteredPayloadShape(ti *models.TypeInfo) {
	if ti.Shape != nil && !isSequence(ti.Shape.Kind) {
		ti.Shape = nil
	}
}

// dropUnresolvablePayloadName screens a response payload whose root resolved to
// nothing: a third-party type (server.Result[decimal.Decimal]) or an
// undeclared name. A composite with an unresolvable leaf
// (map[string]decimal.Decimal) never reaches it: resolvePayload warns about it
// with the same text. Left named, the generator would $ref a component that is
// never emitted, so the name is cleared with a warning and the payload is
// documented as an untyped object — --strict fails instead of the document.
//
// Only a response payload (a result-wrapper type argument or a bare return)
// carries a Shape, so request bodies are never touched here. A well-known
// payload never reaches it: payloadResolves accepts every well-known root, so
// resolvePayload stamps its Resolution and keeps its name first.
func (a *ProjectAnalyzer) dropUnresolvablePayloadName(ti *models.TypeInfo) {
	if ti.Name == "" || ti.Shape == nil {
		return
	}
	base := payloadBaseShape(*ti.Shape)
	a.addWarningf(unresolvablePayloadWarning, base.Name)
	ti.Name = ""
	ti.Fields = nil
}

// registerType resolves the named type and registers it (and its struct-typed
// fields) into the type registry, returning its TypeInfo (whose Name is the final,
// possibly collision-qualified, schema name). A qualified name (pkg.Type) is
// resolved cross-package when it points at an in-module package; stdlib and
// third-party types return nil (left to the generator's well-known map / object
// fallback). Returns nil when the name is not a resolvable struct.
func (a *ProjectAnalyzer) registerType(name, pkg string, astFile *ast.File, filePath string) *models.TypeInfo {
	return a.registerTypeAt(name, pkg, astFile, filePath, 0)
}

// registerTypeAt is registerType carrying an explicit recursion depth so a
// crafted chain of DISTINCT types (which the identity cycle guard cannot stop)
// cannot exhaust the stack. depth increments once per struct level (via
// registerStructAt → registerFieldRefAt); past maxTypeRegistrationDepth the
// chain is truncated and warned about once. It mirrors registerType's control
// flow branch-for-branch — direct struct, qualified-first (dot or foreign pkg),
// and the 011 alias fallback — so EVERY route into registerStructAt carries the
// depth budget.
func (a *ProjectAnalyzer) registerTypeAt(name, pkg string, astFile *ast.File, filePath string, depth int) *models.TypeInfo {
	if depth > maxTypeRegistrationDepth {
		a.warnDepthExceeded()
		return nil
	}
	if strings.Contains(name, ".") {
		return a.registerQualifiedTypeAt(name, astFile, depth)
	}
	// A qualified reference (server.Result[q.Type]) arrives as name="Type",
	// pkg="q" (the import alias), which differs from the handler's own package
	// name. Resolve it cross-package FIRST so a same-named local type cannot
	// shadow the imported one; only fall through to local resolution for
	// genuinely in-package references (pkg empty or == the current package).
	if pkg != "" && pkg != astFile.Name.Name {
		return a.registerQualifiedTypeAt(pkg+"."+name, astFile, depth)
	}
	// Extract the struct in the file that DECLARES it, so its qualified field
	// types and embeds resolve against that file's imports, not the
	// referencing file's.
	// A struct copy whose build-tagged siblings reach another struct is no
	// component: registerViaTypeSpecAt's chain refuses the name too.
	structType, declFile, declPath, ok := a.structDeclSite(astFile, filePath, name)
	if !ok || a.localCopiesDisagree(astFile, filePath, name) {
		return a.registerViaTypeSpecAt(name, pkg, astFile, filePath, depth)
	}
	return a.registerStructAt(name, pkg, structType, declFile, declPath, depth)
}

// localCopiesDisagree is structCopiesDisagree for name's declarations in
// astFile's package.
func (a *ProjectAnalyzer) localCopiesDisagree(astFile *ast.File, filePath, name string) bool {
	_, disagree := a.structCopiesDisagree(a.localTypeDecls(name, astFile, filePath), 0)
	return disagree
}

// registerViaTypeSpecAt resolves a named non-struct declaration (alias `type X =
// Y`, defined type `type X Y`, chained `type X = Y; type Y Z`, or a qualified
// alias `type X = q.T`) to its underlying struct and registers that struct's
// fields ONCE under the original name X — the component name routes/fields
// reference. Returns nil for anything that does not bottom out at a struct
// (named slices/maps, func types, unresolvable chains), leaving the caller's
// fallback semantics intact. resolveTypeSpecChain bounds the ALIAS chain only
// (followChain's depth); the registration depth threads on into
// registerStructAt to bound the struct-FIELD recursion that runs once the chain
// bottoms out at a struct.
func (a *ProjectAnalyzer) registerViaTypeSpecAt(name, pkg string, astFile *ast.File, filePath string, depth int) *models.TypeInfo {
	spec, specFile, specPath, found := a.resolveLocalTypeSpec(astFile, filePath, name)
	if !found {
		return nil
	}
	end, ok := a.followChain(astFile, filePath, name, 0, false)
	if !ok {
		return nil
	}
	resolvedPkg, path := end.pkg, end.path
	if resolvedPkg == "" {
		resolvedPkg = pkg
	}
	// Key the component by X's OWN declaring site, so a local `type User
	// b.Record` and b's `type User RecordV2` stay two components; but extract
	// the struct's fields in the package/file where the struct is actually
	// defined so nested field refs resolve in the right context. The key is
	// taken only once the chain resolved, so a failed chain claims no name.
	keyPkg, keyDir := specFile.Name.Name, filepath.Dir(specPath)
	if isSameNamedReExport(spec) {
		// type User = d.User is d.User: the chain resolved it to d's struct
		// User, so take that struct's key, the one a direct d.User keys.
		keyPkg, keyDir = resolvedPkg, filepath.Dir(path)
	}
	key := a.schemaKey(name, keyPkg, keyDir)
	return a.registerStructKeyed(key, resolvedPkg, end.site(), depth)
}

// isSameNamedReExport reports whether spec is an alias of a qualified type of
// its own name (type User = d.User, or = (d.User)), the re-export idiom. A Go alias is the
// type it names, so such an alias shares that type's component; an alias
// under another name (type UA = d.User) keeps its own.
func isSameNamedReExport(spec *ast.TypeSpec) bool {
	sel, ok := ast.Unparen(spec.Type).(*ast.SelectorExpr)
	return ok && spec.Assign.IsValid() && sel.Sel.Name == spec.Name.Name
}

// resolveTypeSpecChain follows a chain of named types to the underlying struct,
// returning the struct plus the package/file context it is defined in. Handles:
// a local struct with this name (base case); `type X = Y`/`type X Y` where Y is
// another local named type (recurse in the same package); and `type X = q.T`
// (resolve the qualified struct in its own package). Returns ok=false when the
// chain bottoms out at a non-struct (slice/map/interface/func) or cannot be
// resolved, or when a name on it has build-tagged declarations that each
// reach a struct, but not the same one (structCopiesDisagree). A
// parenthesized right-hand side (type X (Y)) is followed as written without
// them. followChain's depth, seeded at 0, bounds pathological chains (same
// cap as maxNamedResolutionDepth).
func (a *ProjectAnalyzer) resolveTypeSpecChain(astFile *ast.File, filePath, name string) (st *ast.StructType, pkg string, file *ast.File, path string, ok bool) {
	e, ok := a.followChain(astFile, filePath, name, 0, false)
	return e.st, e.pkg, e.file, e.path, ok
}

// chainEnd is the struct a chain of named types reaches: its declaration, the
// name it is declared under, and the package/file context declaring it.
type chainEnd struct {
	st   *ast.StructType
	name string
	pkg  string
	file *ast.File
	path string
	// env binds the generic struct's type parameters when the chain reaches
	// it through a defined type over one of its Instantiations (type
	// AddrPage Page[Address]); nil otherwise.
	env typeEnv
}

// site is the struct e reaches, with the bindings its fields resolve under.
func (e chainEnd) site() structSite {
	return structSite{st: e.st, pkg: e.pkg, file: e.file, path: e.path, env: e.env}
}

// followChain is resolveTypeSpecChain, returning the chainEnd it reaches.
// deep also follows a qualified name that is no struct literal through its
// own package's declarations (followQualified); structCopiesDisagree compares
// copies that way, while resolution keeps documenting such a chain through
// the qualified type's own resolution.
func (a *ProjectAnalyzer) followChain(astFile *ast.File, filePath, name string, depth int, deep bool) (chainEnd, bool) {
	if depth > 8 {
		return chainEnd{}, false
	}
	// Build-tagged copies that each reach a struct are decided by the structs
	// they reach (followSpec, deep), so file order cannot: copies reaching two
	// stop the chain, copies reaching one are that one, even when the first
	// copy reaches it through another package's alias (type QU lx.U, with
	// type U = dw.T, beside type QU dw.T).
	if ends := a.copyEnds(a.localTypeDecls(name, astFile, filePath), depth); ends != nil {
		if _, disagree := a.structEndsCause(ends); disagree {
			return chainEnd{}, false
		}
		return ends[0], true
	}
	// Base case: a struct literally named `name` in this package, returned
	// with the file that declares it.
	if s, declFile, declPath, found := a.structDeclSite(astFile, filePath, name); found {
		return chainEnd{st: s, name: name, pkg: declFile.Name.Name, file: declFile, path: declPath}, true
	}
	ts, tsFile, tsPath, found := a.resolveLocalTypeSpec(astFile, filePath, name)
	if !found {
		return chainEnd{}, false // stdlib/third-party — caller's fallback applies
	}
	return a.followSpec(ts, tsFile, tsPath, depth, deep)
}

// followSpec follows one declaration, ts in file, to the struct it reaches:
// its own struct literal, a local named type (followChain, in the same
// package), or a qualified name, resolved through file's imports in its own
// package (followQualified). Anything else reaches no struct.
func (a *ProjectAnalyzer) followSpec(ts *ast.TypeSpec, file *ast.File, path string, depth int, deep bool) (chainEnd, bool) {
	key := chainMemoKey{spec: ts, depth: depth, deep: deep}
	if m, ok := a.chainMemo[key]; ok {
		return m.end, m.ok
	}
	end, ok := a.followSpecOnce(ts, file, path, depth, deep)
	a.chainMemo[key] = chainMemoEntry{end: end, ok: ok}
	return end, ok
}

// chainMemoKey identifies one followSpec call: a declaration (its file and
// path are the ones declaring it) at one chain depth, followed deep or not.
type chainMemoKey struct {
	spec  *ast.TypeSpec
	depth int
	deep  bool
}

// chainMemoEntry is a followSpec result.
type chainMemoEntry struct {
	end chainEnd
	ok  bool
}

// followSpecOnce is followSpec, uncached. Every build-tagged copy of every
// name on a chain is followed (copyEnds), so without the cache a chain of
// names each declared in n files would be walked n^depth times; with it,
// each declaration is followed once per depth.
func (a *ProjectAnalyzer) followSpecOnce(ts *ast.TypeSpec, file *ast.File, path string, depth int, deep bool) (chainEnd, bool) {
	switch rhs := ast.Unparen(ts.Type).(type) {
	case *ast.StructType:
		return chainEnd{st: rhs, name: ts.Name.Name, pkg: file.Name.Name, file: file, path: path}, true
	case *ast.Ident:
		// type X = Y / type X Y — follow Y in the same package (may itself be an
		// alias, a defined type, or the terminal struct).
		return a.followChain(file, path, rhs.Name, depth+1, deep)
	case *ast.SelectorExpr:
		// type X = q.T — resolve the qualified struct in its own package.
		pkgIdent, ok := rhs.X.(*ast.Ident)
		if !ok {
			return chainEnd{}, false
		}
		return a.followQualified(pkgIdent.Name+"."+rhs.Sel.Name, file, depth+1, deep)
	case *ast.IndexExpr, *ast.IndexListExpr:
		// type X G[A] is a struct of its own when G is a generic struct; an
		// alias, type X = G[A], is that Instantiation, which reaches no
		// struct here: it is resolved, and registered, as the Instantiation.
		if ts.Assign.IsValid() {
			return chainEnd{}, false
		}
		return a.followInstantiation(rhs, file, path)
	default:
		return chainEnd{}, false // slice/map/interface/func — not a struct shape
	}
}

// followQualified follows q.T, as written in file, to the struct it reaches:
// a struct literal of its package (qualifiedStructAt), or, when deep, the
// struct its own declarations reach (followChain in its package: type T =
// dw2.S, type T dw2.S). Copies are compared deep, so one reaching dw.T
// beside one reaching lx.T = dw2.S disagree in either file order.
func (a *ProjectAnalyzer) followQualified(qualified string, file *ast.File, depth int, deep bool) (chainEnd, bool) {
	if q, ok := a.qualifiedStructAt(qualified, file, depth); ok {
		return chainEnd{st: q.st, name: q.typeName, pkg: q.pkg, file: q.file, path: q.filePath}, true
	}
	if !deep {
		return chainEnd{}, false
	}
	site, name, ok := a.inModuleTypeSite(qualified, file)
	if !ok {
		return chainEnd{}, false
	}
	return a.followChain(site.file, site.path, name, depth, true)
}

// structCopiesDisagree reports whether decls, every declaration of one name,
// are build-tagged copies that each reach a struct (followSpec, deep, through
// each copy's own file's imports) but not the same struct declaration: the same
// declaring directory and the same struct name. cause is declsClashCause
// when they reach one struct name in different directories (type W dw.Item
// beside type W lx.Item), else declsShapeCause (type W dw.Item beside type W
// dw.Other). A lone declaration, or copies of which one reaches no struct
// (type M dw.Item beside type M []dw.Item), is no disagreement here: the
// first match decides, as before. Same-package struct copies (type W
// struct{...} in each file) reach one directory and one name, so they agree.
func (a *ProjectAnalyzer) structCopiesDisagree(decls []typeDecl, depth int) (cause string, disagree bool) {
	ends := a.copyEnds(decls, depth)
	if ends == nil {
		return "", false
	}
	return a.structEndsCause(ends)
}

// copyEnds returns the struct each of decls, every declaration of one name,
// reaches (followSpec, deep), in order, or nil when there is only one
// declaration or a copy reaches no struct.
func (a *ProjectAnalyzer) copyEnds(decls []typeDecl, depth int) []chainEnd {
	if len(decls) < 2 {
		return nil
	}
	ends := make([]chainEnd, 0, len(decls))
	for _, d := range decls {
		e, ok := a.followSpec(d.spec, d.file, d.path, depth, true)
		if !ok {
			return nil
		}
		ends = append(ends, e)
	}
	return ends
}

// structEndsCause reports whether ends, the structs a type's copies reach,
// are not all one declaration under one binding, and why
// (structCopiesDisagree). Copies reaching one generic struct under different
// type arguments (type W Page[A] beside type W Page[B]) disagree on shape.
func (a *ProjectAnalyzer) structEndsCause(ends []chainEnd) (cause string, disagree bool) {
	first := ends[0]
	bound := a.envIdentity(first.env)
	sameName, sameDecl, sameEnv := true, true, true
	for _, e := range ends[1:] {
		sameName = sameName && e.name == first.name
		sameDecl = sameDecl && e.name == first.name && filepath.Dir(e.path) == filepath.Dir(first.path)
		sameEnv = sameEnv && a.envIdentity(e.env) == bound
	}
	switch {
	case sameDecl && sameEnv:
		return "", false
	case sameName && !sameDecl:
		return declsClashCause, true
	default:
		return declsShapeCause, true
	}
}

// registerStructAt registers a resolved struct under its collision-qualified
// schema name and recurses into its fields. It registers BEFORE recursing so
// self- or mutually-referential types (e.g. Category{Parent *Category})
// terminate via the identity guard; depth is the additive absolute bound that
// stops a chain of DISTINCT types the identity guard cannot catch. The same
// depth seeds BOTH cycles: extractStructFields (embedded promotion, Cycle B) and
// registerFieldRefAt (field-ref registration, Cycle A, incremented here), so
// they share one budget.
func (a *ProjectAnalyzer) registerStructAt(typeName, pkg string, structType *ast.StructType, astFile *ast.File, filePath string, depth int) *models.TypeInfo {
	site := structSite{st: structType, pkg: pkg, file: astFile, path: filePath}
	return a.registerStructKeyed(a.schemaKey(typeName, pkg, filepath.Dir(filePath)), pkg, site, depth)
}

// registerStructKeyed is registerStructAt under a component name the caller
// already assigned: registerViaTypeSpecAt keys a named type over a struct by
// the named type's own declaring site, not the struct's (a same-named alias
// re-export, type User = d.User, takes the struct's key). A defined type
// over a generic struct's Instantiation (type AddrPage Page[Address])
// extracts that struct's fields under the Instantiation's bindings (s.env).
func (a *ProjectAnalyzer) registerStructKeyed(key, pkg string, s structSite, depth int) *models.TypeInfo {
	if existing, ok := a.typeRegistry[key]; ok {
		return existing
	}

	ti := &models.TypeInfo{Name: key, Package: pkg}
	a.typeRegistry[key] = ti // register before recursing (cycle guard)
	a.fillStruct(ti, s.st, pkgFile{file: s.file, path: s.path}, s.env, depth)
	return ti
}

// schemaKey returns a stable, collision-free component name for (pkg, typeName)
// declared in dir. It prefers the bare type name and falls back to
// <Pkg><TypeName> (then a numeric suffix) when that bare name is already taken
// by a different package, so two packages each defining e.g. Request get
// distinct components. Identity includes the declaring directory, not just the
// package clause: orders/model.Item and users/model.Item are two components
// (Item, ModelItem), never one. Idempotent per (dir, pkg, typeName).
//
// On a collision the bare name goes to whichever (dir, pkg, typeName) is registered
// first; which one that is follows discovery order. Discovery walks the project
// deterministically, so a given source tree yields a stable assignment, but the
// emitted spec is always valid either way — every $ref resolves to the component
// the field/response actually carries (a ShapeRef leaf's Name / TypeInfo.Name
// are the final key). A future enhancement could make the choice order-independent (e.g. always
// qualify by package), but that is a naming-policy change, not a correctness fix.
func (a *ProjectAnalyzer) schemaKey(typeName, pkg, dir string) string {
	k := dir + "\x00" + pkg + "\x00" + typeName
	if name, ok := a.nameAssign[k]; ok {
		return name
	}
	final := typeName
	if _, taken := a.usedNames[final]; taken {
		final = exportedPkgName(pkg) + typeName
		for i := 2; ; i++ {
			if _, dup := a.usedNames[final]; !dup {
				break
			}
			final = exportedPkgName(pkg) + typeName + strconv.Itoa(i)
		}
	}
	a.usedNames[final] = struct{}{}
	a.nameAssign[k] = final
	return final
}

// qualifiedStruct is a struct resolved from another in-module package, with the
// context needed to recurse into it in its own package.
type qualifiedStruct struct {
	typeName string
	pkg      string
	st       *ast.StructType
	file     *ast.File
	filePath string
}

// resolveQualifiedStruct resolves a pkg.Type reference against astFile's imports.
// It parses the in-module target package (with a per-dir cache) and finds the
// named struct among the files of its package (packageClause, inPackage).
// Returns ok=false for stdlib/third-party imports, unknown aliases, a directory
// with no importable file, names that are not a struct in the target package,
// or a struct whose build-tagged siblings in that package reach another
// struct (structCopiesDisagree: type Loc struct{...} beside type Loc dw.Item).
func (a *ProjectAnalyzer) resolveQualifiedStruct(qualified string, astFile *ast.File) (qualifiedStruct, bool) {
	return a.qualifiedStructAt(qualified, astFile, 0)
}

// qualifiedStructAt is resolveQualifiedStruct at chain depth depth, which
// bounds a cycle of build-tagged copies across packages as followChain's does.
func (a *ProjectAnalyzer) qualifiedStructAt(qualified string, astFile *ast.File, depth int) (qualifiedStruct, bool) {
	dot := strings.LastIndex(qualified, ".")
	if depth > 8 || dot < 0 {
		return qualifiedStruct{}, false
	}
	pkgAlias, typeName := qualified[:dot], qualified[dot+1:]
	importPath, ok := a.fileImports(astFile)[pkgAlias]
	if !ok {
		return qualifiedStruct{}, false // unknown alias (e.g. dot/blank import)
	}
	dir, ok := a.inModuleDir(importPath)
	if !ok {
		return qualifiedStruct{}, false // stdlib/third-party — well-known map or object
	}
	files, err := a.parsePackageDir(dir)
	if err != nil {
		return qualifiedStruct{}, false
	}
	clause, ok, sure := packageClause(files)
	if !ok {
		return qualifiedStruct{}, false // no importable file: only generators and tools
	}
	// Search only the package's files (inPackage: a package main generator's
	// struct is never the package's), in a stable order so the resolved
	// definition is deterministic even when several files in the dir could
	// match (e.g. build-tagged variants).
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		if !inPackage(path, file, clause, sure) {
			continue
		}
		if st := a.findStructInFile(file, typeName); st != nil {
			if _, disagree := a.structCopiesDisagree(a.localTypeDecls(typeName, file, path), depth); disagree {
				return qualifiedStruct{}, false
			}
			return qualifiedStruct{typeName: typeName, pkg: file.Name.Name, st: st, file: file, filePath: path}, true
		}
	}
	return qualifiedStruct{}, false // not a struct in the target package (alias/interface)
}

// registerQualifiedType resolves and registers a cross-package struct as a
// component, returning nil when it cannot be resolved in-module.
func (a *ProjectAnalyzer) registerQualifiedType(qualified string, astFile *ast.File) *models.TypeInfo {
	return a.registerQualifiedTypeAt(qualified, astFile, 0)
}

// registerQualifiedTypeAt is registerQualifiedType carrying the registration
// depth (route 2 into registerStructAt) so a distinct-type chain that re-enters
// via a cross-package reference is depth-bounded like the direct route.
func (a *ProjectAnalyzer) registerQualifiedTypeAt(qualified string, astFile *ast.File, depth int) *models.TypeInfo {
	q, ok := a.resolveQualifiedStruct(qualified, astFile)
	if !ok {
		return nil
	}
	return a.registerStructAt(q.typeName, q.pkg, q.st, q.file, q.filePath, depth)
}

// withinProjectRoot reports whether dir is inside the project root after
// resolving to absolute, cleaned, symlink-resolved paths. Cross-package
// resolution and file reads use it to avoid reading source outside the
// --project tree (a target controls its own import strings and may plant
// in-tree symlinks). A not-exist path is evaluated lexically (EvalSymlinks
// fails on it), which is fine: a nonexistent dir resolves nothing.
func (a *ProjectAnalyzer) withinProjectRoot(dir string) bool {
	absRoot, err := filepath.Abs(a.projectRoot)
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(absDir); err == nil {
		absDir = resolved
		// Normalize the root the SAME way, but ONLY when the candidate resolved,
		// so both sides match (macOS /var -> /private/var). A nonexistent
		// candidate (EvalSymlinks IsNotExist) leaves BOTH lexical — a legit
		// not-yet-created in-tree path must not be rejected, and it can't be read.
		if resolvedRoot, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
			absRoot = resolvedRoot
		}
	} else if !os.IsNotExist(err) {
		return false // a real resolution error (e.g. symlink loop) is not containable
	}
	rel, err := filepath.Rel(filepath.Clean(absRoot), filepath.Clean(absDir))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// inModuleDir translates an import path to a filesystem dir under projectRoot when
// it is within this module, else reports false.
func (a *ProjectAnalyzer) inModuleDir(importPath string) (string, bool) {
	if a.modulePath == "" {
		return "", false
	}
	if importPath == a.modulePath {
		return a.projectRoot, true
	}
	prefix := a.modulePath + "/"
	if !strings.HasPrefix(importPath, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(importPath, prefix)
	dir := filepath.Join(a.projectRoot, filepath.FromSlash(rel))
	if !a.withinProjectRoot(dir) {
		return "", false // traversing import escapes the project tree
	}
	return dir, true
}

// fileImports maps each import's local alias to its import path. An explicit alias
// (e.g. `foo "path/bar"`) is used verbatim. For an unaliased import, Go references
// the package by its DECLARED `package` clause name, which is not always the path's
// last segment (e.g. `import "transport/httpapi"` whose files say `package http`).
// unaliasedImportName resolves that name from the already-parsed in-module package
// (cached, no new parse on the hot path) and falls back to the path base for
// external/stdlib imports whose declared name is unknowable here. Blank (_) and dot
// (.) imports are skipped.
func (a *ProjectAnalyzer) fileImports(astFile *ast.File) map[string]string {
	out := make(map[string]string, len(astFile.Imports))
	for _, imp := range astFile.Imports {
		path := unquoteLiteral(imp.Path.Value)
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				continue
			}
			out[imp.Name.Name] = path
			continue
		}
		out[a.unaliasedImportName(path)] = path
	}
	return out
}

// unaliasedImportName returns the local name an unaliased import is referenced by:
// for an in-module package, the package clause of its importable files
// (importableClause), so a package main generator or a build-ignored tool that
// sorts first in the directory never renames it; else filepath.Base(path), for
// external/stdlib imports, an unreadable directory, or one with no importable
// file. Uses the same cached helpers as resolveQualifiedStruct (inModuleDir +
// parsePackageDir), so it adds no new parse cost on the hot path.
func (a *ProjectAnalyzer) unaliasedImportName(path string) string {
	dir, ok := a.inModuleDir(path)
	if !ok {
		return filepath.Base(path)
	}
	files, err := a.parsePackageDir(dir)
	if err != nil {
		return filepath.Base(path)
	}
	if clause, ok := importableClause(files); ok {
		return clause
	}
	return filepath.Base(path)
}

// parsePackageDir parses all non-test Go files in a directory, caching the result
// per directory so repeated cross-package lookups reuse one parse.
func (a *ProjectAnalyzer) parsePackageDir(dir string) (map[string]*ast.File, error) {
	if cached, ok := a.pkgCache[dir]; ok {
		return cached, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make(map[string]*ast.File)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, goFileExt) || strings.HasSuffix(name, testFileExt) {
			continue
		}
		full := filepath.Join(dir, name)
		if err := a.validateGoFilePath(full); err != nil {
			continue // skip entries that escape containment (e.g. symlinks out of tree)
		}
		f, perr := a.parseGoFile(full, nil)
		if perr != nil {
			continue
		}
		files[full] = f
	}
	a.pkgCache[dir] = files
	return files, nil
}

// exportedPkgName upper-cases the first letter of a package name for use as a
// component-name qualifier (orders -> Orders). Returns "" unchanged.
func exportedPkgName(pkg string) string {
	if pkg == "" {
		return ""
	}
	return strings.ToUpper(pkg[:1]) + pkg[1:]
}

// registerFieldRefAt registers every struct a field's Resolution references,
// at any depth, and stamps each ShapeRef leaf with its final
// (collision-qualified) component name. Fields excluded from JSON (json:"-")
// are skipped so a type reachable only through them is not registered as an
// orphan component. depth is the current registration depth, passed on to
// registerTypeAt so the field-ref cycle (Cycle A) stays bounded.
func (a *ProjectAnalyzer) registerFieldRefAt(f *models.FieldInfo, astFile *ast.File, filePath string, depth int) {
	if isJSONExcluded(f) {
		return
	}
	a.registerResolutionRefs(f, astFile, filePath, depth)
}

// registerResolutionRefs registers every ShapeRef leaf of f's Resolution in
// the file its name was written in (the site resolveField recorded),
// defaulting to astFile/filePath for a leaf with no record, and the refs of
// the fields of every anonymous struct it holds one level deeper
// (registerInlineRefs). Each Resolution is registered exactly once:
// registerStructAt returns a cached TypeInfo before re-extracting.
func (a *ProjectAnalyzer) registerResolutionRefs(f *models.FieldInfo, astFile *ast.File, filePath string, depth int) {
	sites := a.fieldSites[f.Resolution].refSites
	walkResolvedLeaves(f.Resolution, func(leaf *models.TypeShape) {
		switch leaf.Kind {
		case models.ShapeRef:
			site, ok := sites[leaf.Name]
			if !ok {
				site = pkgFile{file: astFile, path: filePath}
			}
			a.registerRefLeaf(leaf, f, site, depth)
		case models.ShapeStruct:
			if leaf.Struct != nil {
				a.registerInlineRefs(leaf.Struct.Fields, astFile, filePath, depth+1)
			}
		default:
			// A leaf that names no component.
		}
	})
}

// isJSONExcluded reports whether a field never reaches the emitted document:
// json:"-" with no param/query/header tag to carry it in as a parameter.
func isJSONExcluded(f *models.FieldInfo) bool {
	return f.JSONSkip && f.ParamType == ""
}

// knownUnderlyingBuiltins maps qualified stdlib/library types with a non-struct
// scalar underlying type to that Go builtin, so validate bounds apply to them
// and a local wrapper (type Timeout time.Duration) resolves through them.
// (time.Time is a struct handled by the generator's well-known map, so it is
// intentionally absent.)
//
// json.Number must stay absent: its underlying type is string, but
// encoding/json writes it as a number. An entry would document a direct use
// as a string (with minLength from validate). Its local defined wrappers
// (type Amount json.Number), which encoding/json does write as strings,
// resolve to string through kindBackedUnderlying instead, which applies only
// at the end of a defined chain. The generator's well-known map types a direct
// use on its own.
//
// The text types (net.IP, netip.Addr, netip.Prefix, netip.AddrPort) must
// stay absent for the same reason: an entry types by kind and ignores their
// MarshalText, so net.IP would be documented as base64 bytes. They are
// well-known leaves (models.WellKnownTypeNames), and a defined type over
// net.IP, which drops MarshalText, resolves to []byte through
// kindBackedUnderlying.
//
// os.FileMode and fs.FileMode (one type: os.FileMode = fs.FileMode) are a
// uint32 with no marshal methods, so they are here only, never in
// models.WellKnownTypeNames: the Resolution replaces the name with uint32
// before the generator looks it up, which keeps uint32's type range.
var knownUnderlyingBuiltins = map[string]string{
	models.WellKnownTimeDuration: goTypeInt64,  // encoding/json marshals it as its int64 ns count
	models.WellKnownTimeMonth:    goTypeInt,    // an int with no marshaler, written as its number
	models.WellKnownTimeWeekday:  goTypeInt,    // an int with no marshaler, written as its number
	stdOSFileMode:                goTypeUint32, // a uint32 with no marshaler, written as its number
	stdFSFileMode:                goTypeUint32,
}

// knownByteSlices holds the qualified stdlib types that are a named []byte
// with no marshal methods: net.HardwareAddr and net.IPMask. encoding/json
// writes them as base64 exactly as it does a plain []byte, so every position
// resolves them to a []byte shape (byteSliceShape) and they emit what []byte
// emits there ({type: string, format: byte}, no nullable on a pointer).
// They are not well-known leaves (models.WellKnownTypeNames, which would
// give a pointer nullable) and not in knownUnderlyingBuiltins (which maps
// only to builtin names). net.IP must stay out: it is a text type. net.IPNet
// must stay out too: it is a struct and keeps its untyped warning.
var knownByteSlices = map[string]bool{
	"net.HardwareAddr": true,
	"net.IPMask":       true,
}

// byteSliceShape is the []byte shape the knownByteSlices names resolve to.
func byteSliceShape() models.TypeShape {
	elem := models.TypeShape{Kind: models.ShapePrimitive, Name: goTypeByte}
	return models.TypeShape{Kind: models.ShapeSlice, Elem: &elem}
}

// The two spellings of the stdlib file mode type, as the Shape decoder writes
// them. They are kind-backed only (knownUnderlyingBuiltins), not well-known,
// so they live here rather than beside models.WellKnownTypeNames' names.
const (
	stdOSFileMode = "os.FileMode"
	stdFSFileMode = "fs.FileMode"
)

// wellKnownPackages maps the import path of every package that declares a
// key of the well-known tables (models.WellKnownTypeNames,
// knownUnderlyingBuiltins, knownByteSlices, wellKnownMethodSets) to the package name the keys
// are spelled with. wellKnownName reads the tables through it, so an import of
// one of these paths names their keys under an alias too (t.Time under
// t "time" is time.Time). uuid.UUID has several owners, each library's UUID
// marshalling as the canonical UUID string.
var wellKnownPackages = map[string]string{
	"time":                      "time",
	"os":                        "os",
	"io/fs":                     "fs",
	"net":                       "net",
	"net/netip":                 "netip",
	"math/big":                  "big",
	"encoding/json":             "json",
	"github.com/google/uuid":    uuidPackageName,
	"github.com/gofrs/uuid":     uuidPackageName,
	"github.com/gofrs/uuid/v5":  uuidPackageName,
	"github.com/satori/go.uuid": uuidPackageName,
}

// uuidPackageName is the package name every UUID library in
// wellKnownPackages declares.
const uuidPackageName = "uuid"

// sameBuiltin reports whether two builtin names denote one Go type. byte and
// rune are Go's predeclared aliases of uint8 and int32, so `type Word byte` in
// one build-tagged file and `type Word uint8` in another agree (and
// setBasicTypeAndFormat emits one schema for either spelling).
func sameBuiltin(x, y string) bool {
	canonical := func(name string) string {
		switch name {
		case goTypeByte:
			return goTypeUint8
		case goTypeRune:
			return goTypeInt32
		}
		return name
	}
	return canonical(x) == canonical(y)
}

// primitiveKind maps a Go builtin scalar type name to its OpenAPI kind (integer,
// number, string or boolean), or "" if it is not one of them. It reuses the constraint mapper's type classifiers
// so the integer/float/string sets live in one place.
func primitiveKind(goType string) string {
	switch {
	case isIntegerType(goType):
		return kindInteger
	case isFloatType(goType):
		return "number"
	case isStringType(goType):
		return goTypeString
	case goType == goTypeBool:
		return kindBoolean
	}
	return ""
}

// shapeBaseName unwraps pointer, slice and array layers to any depth (mirroring the
// loop the old string helper ran over "**[]*Address") and returns the terminal
// type name. Maps and unmodeled shapes return "" — a name no declaration can
// carry, so every registry lookup fails exactly as it did for the raw
// "map[string]Address" / "unknown" strings the old code passed through.
func shapeBaseName(s models.TypeShape) string {
	for {
		switch s.Kind {
		case models.ShapePointer, models.ShapeSlice, models.ShapeArray:
			if s.Elem == nil {
				return ""
			}
			s = *s.Elem
		case models.ShapeNamed, models.ShapePrimitive:
			return s.Name
		default:
			return ""
		}
	}
}

// unquoteLiteral decodes a Go string literal's source text into its value.
// go/parser hands back the literal verbatim — delimiters and escapes included —
// so trimming a delimiter character is only correct for one of the two legal
// forms and mangles escapes in the other. strconv.Unquote handles raw
// (backtick) and interpreted (double-quoted) literals identically, which is
// what the Go runtime sees via reflect.
//
// The fallback preserves the previous trim behavior for input strconv rejects
// (e.g. an unterminated literal, which go/parser would already have refused).
// It strips only the delimiter actually present: a single cutset of both
// delimiters would eat a raw struct tag's own closing quote, turning
// `json:"pan"` into json:"pan.
func unquoteLiteral(v string) string {
	if s, err := strconv.Unquote(v); err == nil {
		return s
	}
	if strings.HasPrefix(v, "`") {
		return strings.Trim(v, "`")
	}
	return strings.Trim(v, `"`)
}

// hasJOSETag reports whether the struct carries a `jose:"..."` struct tag on
// ANY field. This mirrors the framework's runtime detector jose.ScanType, which
// matches a jose tag on any field regardless of name — the blank `_` sentinel is
// only a recommended convention (see jose.SentinelFieldName's doc), not a
// requirement. A route whose type has a jose tag is JOSE-protected on the wire
// (or a runtime error), never plain application/json, so the spec must reflect
// application/jose.
//
// reflect.StructTag.Lookup is used rather than a substring match on Tag.Value
// so a value that merely contains the literal `jose:"` (e.g. a doc tag quoting
// a reference) does not false-positive.
func hasJOSETag(s *ast.StructType) bool {
	if s == nil || s.Fields == nil {
		return false
	}
	for _, field := range s.Fields.List {
		if field.Tag == nil {
			continue
		}
		raw := unquoteLiteral(field.Tag.Value)
		if _, ok := reflect.StructTag(raw).Lookup("jose"); ok {
			return true
		}
	}
	return false
}

// structDeclSite finds the struct declared as name in astFile's package (the
// current file first, then sibling files in sorted path order) and returns it
// with the file and path that DECLARE it. Extracting a struct's fields in that
// file is what lets its qualified field types resolve against the imports
// they were written under. ok is false when no struct of that name exists or
// the directory cannot be read.
func (a *ProjectAnalyzer) structDeclSite(astFile *ast.File, filePath, name string) (st *ast.StructType, file *ast.File, path string, ok bool) {
	if s := a.findStructInFile(astFile, name); s != nil {
		return s, astFile, filePath, true
	}
	files, err := a.parsePackage(filePath, astFile.Name.Name)
	if err != nil {
		return nil, nil, "", false
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if s := a.findStructInFile(files[p], name); s != nil {
			return s, files[p], p, true
		}
	}
	return nil, nil, "", false
}

// findStructInFile searches a single AST file for a struct type definition,
// parenthesized or not (type PS (struct{…})), returning the struct type or
// nil if not found.
func (a *ProjectAnalyzer) findStructInFile(astFile *ast.File, typeName string) *ast.StructType {
	for _, decl := range astFile.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}

		for _, spec := range genDecl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != typeName {
				continue
			}

			structType, ok := ast.Unparen(typeSpec.Type).(*ast.StructType)
			if !ok {
				continue
			}

			return structType
		}
	}

	return nil
}

// resolveLocalTypeSpec finds the TypeSpec declaring typeName in the file's
// package (current file first, then siblings), regardless of what its RHS is.
// Returns the spec plus the file context it was found in, or ok=false.
func (a *ProjectAnalyzer) resolveLocalTypeSpec(astFile *ast.File, filePath, typeName string) (spec *ast.TypeSpec, file *ast.File, path string, ok bool) {
	if ts := typeSpecInFile(astFile, typeName); ts != nil {
		return ts, astFile, filePath, true
	}
	files, err := a.parsePackage(filePath, astFile.Name.Name)
	if err == nil {
		for _, p := range slices.Sorted(maps.Keys(files)) {
			if ts := typeSpecInFile(files[p], typeName); ts != nil {
				return ts, files[p], p, true
			}
		}
	}
	return nil, nil, "", false
}

func typeSpecInFile(astFile *ast.File, typeName string) *ast.TypeSpec {
	for _, decl := range astFile.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == typeName {
				return ts
			}
		}
	}
	return nil
}

// extractStructFields extracts field information from a struct type including
// struct tags. astFile/filePath locate sibling files for resolving embedded
// struct types; visited is the embedded-promotion ancestor set (cycle guard),
// keyed by structIdentity.
func (a *ProjectAnalyzer) extractStructFields(structType *ast.StructType, astFile *ast.File, filePath string, visited map[string]struct{}, depth int) []models.FieldInfo {
	ranked := a.extractRankedFields(structType, astFile, filePath, visited, depth)
	if len(ranked) == 0 {
		return nil
	}
	fields := make([]models.FieldInfo, len(ranked))
	for i := range ranked {
		// Resolved only now that the field list is final: a field the
		// dominance rule or parameter deduplication drops never reaches the
		// document, so an anonymous struct in its type is never extracted.
		f := &ranked[i]
		a.resolveField(&f.FieldInfo, f.decl.field, f.decl.file, f.decl.path, f.decl.depth, f.decl.env)
		fields[i] = f.FieldInfo
	}
	return fields
}

// structIdentity is st's key in the embedded-promotion ancestor set: where
// it is declared. Every alias or defined type leading to st shares it, as
// does every parse of st's file (the handler's own parse and the package
// cache's), so it is neither st's pointer nor its token.Pos.
func (a *ProjectAnalyzer) structIdentity(st *ast.StructType) string {
	pos := a.fileSet.Position(st.Pos())
	return pos.Filename + "#" + strconv.Itoa(pos.Offset)
}

// extractRankedFields is extractStructFields keeping each field's rank.
//
// Direct named fields, json-tagged embeds (which nest at the parent's level)
// and untagged non-struct embeds (one property each) are "shallow"; fields
// flattened from an untagged struct embed are "promoted" (deeper). Every
// body key follows encoding/json's dominance rule across both lists
// (dropDominatedFields), so a parent field is never silently overridden by
// a promoted one, regardless of declaration order; parameters are then
// deduplicated by location and name (dropDuplicateParams).
func (a *ProjectAnalyzer) extractRankedFields(structType *ast.StructType, astFile *ast.File, filePath string, visited map[string]struct{}, depth int) []rankedField {
	// Absolute depth bound for the embedded-promotion cycle (Cycle B). It shares
	// the registration budget seeded by registerStructAt, so a pathological deep
	// embed chain of DISTINCT types (which the visited guard cannot stop) is
	// truncated. No type name is available here, so the name-less latch warns.
	if depth > maxTypeRegistrationDepth {
		a.warnDepthExceeded()
		return nil
	}
	if structType.Fields == nil {
		return nil
	}

	var shallow, promoted []rankedField
	for _, field := range structType.Fields.List {
		if len(field.Names) == 0 {
			fields, isPromotion := a.embeddedFields(field, astFile, filePath, visited, depth)
			if isPromotion {
				promoted = append(promoted, fields...)
			} else {
				shallow = append(shallow, fields...)
			}
			continue
		}
		shallow = append(shallow, a.namedFields(field, astFile, filePath, depth)...)
	}

	return dropDuplicateParams(dropDominatedFields(append(shallow, promoted...)))
}

// namedFields builds FieldInfo entries for a single non-anonymous AST field
// (one per exported name; unexported names are skipped). depth is the
// registration depth of the struct declaring it.
func (a *ProjectAnalyzer) namedFields(field *ast.Field, astFile *ast.File, filePath string, depth int) []rankedField {
	out := make([]rankedField, 0, len(field.Names))
	for _, fieldName := range field.Names {
		if !fieldName.IsExported() {
			continue
		}
		out = append(out, a.buildFieldInfo(fieldName.Name, field, astFile, filePath, depth))
	}
	return out
}

// embeddedFields handles an anonymous (embedded) field, mirroring
// encoding/json's rules. It returns the resulting fields and whether they were
// PROMOTED (flattened from the embed, i.e. deeper) vs at the parent level:
//   - With json:"-" it is excluded.
//   - An unexported non-struct (classifyEmbed) is skipped, json name or not:
//     encoding/json skips it before it reads the tag.
//   - With an explicit json name (Base `json:"base"`) it NESTS as a single field
//     of the embedded type (rendered as a $ref) — returned as shallow.
//   - Otherwise (classifyEmbed) a struct's exported fields are PROMOTED
//     (flattened) into the parent, one level deeper; an exported non-struct
//     type is one shallow property keyed by its type name; a well-known
//     Marshaler type is skipped unless it is an exported path, query or
//     header parameter; a generic instantiation that may be a struct, keeps
//     a non-struct Marshaler's methods, or is not read, and an unreadable
//     type, are dropped with a warning.
//
// Embedded pointers (*Base) are unwrapped. A struct reached through local or
// in-module aliases and defined types is promoted from the package declaring
// it. The visited ancestor set (add-before-recurse / delete-after
// backtracking) terminates self- and mutually-embedded cycles.
func (a *ProjectAnalyzer) embeddedFields(field *ast.Field, astFile *ast.File, filePath string, visited map[string]struct{}, depth int) (fields []rankedField, promoted bool) {
	typeName := shapeBaseName(a.typeShape(field.Type))
	if typeName == "" {
		// Preserve the pre-Shape warning text: the retired string pipeline
		// rendered an unmodeled embed (a generic instantiation like Base[T],
		// which is valid Go) as "unknown", and that name reaches the
		// malformed-struct-tag warning below. A json-tagged generic embed's
		// field is named by its generic type instead (nestedEmbedName).
		typeName = unknownTypeName
	}

	var tags parsedTags
	if field.Tag != nil {
		tagText := unquoteLiteral(field.Tag.Value)
		a.warnUnreadableTagKeys(field.Tag, typeName, tagText)
		tags = a.parseStructTags(tagText)
		if tags.jsonSkip {
			return nil, false // json:"-" — excluded
		}
	}

	target := a.classifyEmbed(field, astFile, filePath)
	if target.class == embedSkip {
		// An unexported non-struct: encoding/json skips it before it reads
		// the tag, so an explicit json name does not keep it either.
		return nil, false
	}
	// An explicit json name turns any other embed into nesting (a
	// parent-level field), with no dropped-embed warning.
	if tags.jsonName != "" {
		return []rankedField{a.buildFieldInfo(nestedEmbedName(field.Type, typeName), field, astFile, filePath, depth)}, false
	}
	switch target.class {
	case embedStruct:
		// The cycle / self-embed guard holds back only a struct embed: a
		// non-struct one never recurses, so a property named like the struct
		// being registered, or like one on the promotion chain, stays. It
		// knows the struct by its declaration, so an alias or defined type
		// leading back to an ancestor is caught on its first encounter.
		s := target.site
		id := a.structIdentity(s.st)
		if _, seen := visited[id]; seen {
			return nil, false
		}
		// Promote the struct's fields in the package and file declaring it.
		// depth+1 is the increment edge for the embedded-promotion cycle
		// (Cycle B).
		visited[id] = struct{}{}
		fields = a.promotedFields(s, visited, depth+1)
		delete(visited, id) // backtrack: keep visited scoped to the current chain
		for i := range fields {
			fields[i].depth++
		}
		return fields, true
	case embedNonStruct:
		return []rankedField{a.embedProperty(field, astFile, filePath, depth)}, false
	case embedMarshaler:
		return a.marshalerEmbedFields(field, astFile, filePath, depth, &target, tags.paramType), false
	case embedGeneric, embedUnresolvable:
		a.warnDroppedEmbed(field, &target)
	default:
		// embedOpaqueStruct: a struct with no exported field promotes nothing.
	}
	return nil, false
}

// promotedFields extracts the ranked fields of the struct an untagged embed
// promotes, at depth, under its own bindings: an Instantiation's (a generic
// struct embedded as Page[Address]), else none, so a type parameter of the
// embedding generic struct never leaks into another declaration.
func (a *ProjectAnalyzer) promotedFields(s structSite, visited map[string]struct{}, depth int) []rankedField {
	outer := a.curEnv
	a.curEnv = s.env
	defer func() { a.curEnv = outer }()
	return a.extractRankedFields(s.st, s.file, s.path, visited, depth)
}

// marshalerEmbedFields is a well-known Marshaler embed's fields (target is
// embedMarshaler). go-bricks binds an exported embed's path, query or header
// tag as that parameter. Otherwise, while requestParamFields reads a
// Marshaler request (quietEmbeds), the promoted methods own the body and the
// embed adds nothing. Any other read documents a body from the embedding
// struct's fields, so that struct is no Marshaler: the promoted methods are
// cancelled, e.g. by a sibling embed at the same depth (type U struct{
// uuid.UUID; Level }), and encoding/json writes the embed as it writes one through a defined
// type (wellKnownMarshalerEmbed): uuid.UUID, net.IP, json.RawMessage and
// json.Number as one property keyed by the type name, time.Time and the
// netip structs as nothing.
func (a *ProjectAnalyzer) marshalerEmbedFields(field *ast.Field, astFile *ast.File, filePath string, depth int, target *embedTarget, paramType string) []rankedField {
	param := paramType != "" && token.IsExported(embeddedFieldName(field.Type))
	if !param && (a.quietEmbeds || wellKnownMarshalerEmbed(target.stop, true).class != embedNonStruct) {
		return nil
	}
	return []rankedField{a.embedProperty(field, astFile, filePath, depth)}
}

// buildFieldInfo creates a field from a field name and AST field, its tags
// parsed but unresolved: extractStructFields resolves it, in astFile/filePath,
// the file that declares the field's struct, at depth, that struct's
// registration depth, once it survives. Its tags steer that resolution:
// json:"-" (the documented escape hatch) skips it and its diagnostics, and a
// param tag exempts Marshaler types.
func (a *ProjectAnalyzer) buildFieldInfo(name string, field *ast.Field, astFile *ast.File, filePath string, depth int) rankedField {
	fieldInfo := models.FieldInfo{
		Name:        name,
		Shape:       a.typeShape(field.Type),
		Constraints: make(map[string]string),
	}

	// Parse struct tags if present
	if field.Tag != nil {
		a.parseFieldTags(&fieldInfo, field.Tag)
	}
	if fieldInfo.JSONString {
		fieldInfo.PointerAlias = a.aliasesPointer(field.Type, astFile, filePath, 0)
	}

	return rankedField{FieldInfo: fieldInfo, decl: fieldDecl{field: field, file: astFile, path: filePath, depth: depth, env: a.curEnv}}
}

// aliasesPointer reports whether expr, a type written in file (at path), names
// an alias chain that ends at a *T type literal (issue 154): type PA = *int64,
// type PAA = PA, type PC = *Cents, or an in-module b.PA. The chain is followed
// through aliases only, each step in its declaring package, so a defined type
// on the way (type PA2 = PI, with type PI *int64) makes it false. Every
// declaration of a name must agree: build-tagged ones that disagree are false.
// Parentheses are transparent at every step: type PA = (*int64) and
// type PB = (PA) are such chains. depth caps a cyclic chain, which is invalid
// Go but still parses.
func (a *ProjectAnalyzer) aliasesPointer(expr ast.Expr, file *ast.File, path string, depth int) bool {
	if depth > maxNamedResolutionDepth {
		return false
	}
	decls := a.aliasCandidateDecls(expr, file, path)
	if len(decls) == 0 {
		return false
	}
	for _, d := range decls {
		if !d.spec.Assign.IsValid() {
			return false
		}
		if _, isPointer := ast.Unparen(d.spec.Type).(*ast.StarExpr); !isPointer && !a.aliasesPointer(d.spec.Type, d.file, d.path, depth+1) {
			return false
		}
	}
	return true
}

// aliasCandidateDecls returns the declarations of the named type expr writes
// in file, inside any parentheses: a local name's in its package, an in-module
// q.T's in q's package (inModuleTypeSite). Any other expression, and a name
// with no declaration in the module, yields none.
func (a *ProjectAnalyzer) aliasCandidateDecls(expr ast.Expr, file *ast.File, path string) []typeDecl {
	switch t := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return a.localTypeDecls(t.Name, file, path)
	case *ast.SelectorExpr:
		if x, ok := t.X.(*ast.Ident); ok {
			if site, name, ok := a.inModuleTypeSite(x.Name+"."+t.Sel.Name, file); ok {
				return a.localTypeDecls(name, site.file, site.path)
			}
		}
	}
	return nil
}

// warnUintptrField reports a field, declared at loc, whose type holds a
// uintptr at any depth (its caller decides, from the field's Resolution). Unlike
// every other Go integer, uintptr names a machine address: it carries no API
// contract, so the field is documented as an object rather than as a number and
// this diagnostic says why. It feeds --strict like every other warning.
// Deduped by source position so a struct reached from more than one route warns
// once. A json:"-" field never gets here: resolveField skips it, since it never
// reaches the spec, and so does a promoted field shadowed by an outer one.
func (a *ProjectAnalyzer) warnUintptrField(fieldInfo *models.FieldInfo, loc string) {
	if !a.markFieldWarning(a.uintptrWarned, loc) {
		return
	}
	a.addWarningf("field %s at %s holds a uintptr, a machine address with no meaningful API contract "+
		"— emitting an untyped schema "+
		"(use a sized integer type, or exclude the field with json:\"-\")", fieldInfo.Name, loc)
}

// parseFieldTags parses struct tags and populates the FieldInfo
func (a *ProjectAnalyzer) parseFieldTags(fieldInfo *models.FieldInfo, tag *ast.BasicLit) {
	tagValue := unquoteLiteral(tag.Value)
	a.warnUnreadableTagKeys(tag, fieldInfo.Name, tagValue)
	tags := a.parseStructTags(tagValue)

	fieldInfo.JSONName = tags.jsonName
	fieldInfo.JSONSkip = tags.jsonSkip
	fieldInfo.JSONString = tags.jsonString
	fieldInfo.ParamType = tags.paramType
	fieldInfo.ParamName = tags.paramName
	fieldInfo.Description = tags.description
	fieldInfo.Example = tags.example
	fieldInfo.RawValidation = tags.rawValidation

	// Parse validation constraints (collection-scope) plus element-scope rules
	// after a `dive`. Required is always collection-scope.
	if tags.rawValidation != "" {
		fieldInfo.Constraints, fieldInfo.ElementConstraints = a.parseValidationTag(tags.rawValidation)
		if fieldInfo.Constraints[constraintRequired] == boolTrueString {
			fieldInfo.Required = true
		}
	}
}

// isBuiltinShapeName reports whether an identifier is decoded as ShapePrimitive
// rather than ShapeNamed. It reuses the constraint mapper's classifiers for the
// string and numeric families so there is one list of builtin names, not two.
// The distinction is informational — no consumer's OUTPUT may depend on it
// (behavior keys on TypeShape.Name and on container kinds).
func isBuiltinShapeName(name string) bool {
	switch name {
	case goTypeBool, goTypeByte, goTypeAny, goTypeRune, frameworkTypeError, goTypeUintptr, goTypeComplex64, goTypeComplex128:
		return true
	}
	return isStringType(name) || isNumericType(name)
}

// sequenceKind classifies an *ast.ArrayType: a fixed-size array ([N]T) when it
// has a length expression, a slice ([]T) otherwise. It tests the presence of
// Len, never a value — [0]byte is an array, and the length of [N]byte with a
// constant N is not readable from the AST. The two must stay apart because
// encoding/json base64-encodes a byte slice but writes a byte array element by
// element (#98).
func sequenceKind(arr *ast.ArrayType) models.ShapeKind {
	if arr.Len != nil {
		return models.ShapeArray
	}
	return models.ShapeSlice
}

// isSequence reports whether kind is a slice or a fixed-size array. Every
// consumer outside the generator's two base64 rules treats the two alike.
func isSequence(kind models.ShapeKind) bool {
	return kind == models.ShapeSlice || kind == models.ShapeArray
}

// typeShape decodes an AST type expression into its structural Shape. Total:
// unmodeled nodes decode as ShapeUnknown, a func or chan type (any direction)
// with Name set to models.UnknownFunc or models.UnknownChan, so its field can
// warn (issue 158) while every other ShapeUnknown consumer is untouched; any
// other unmodeled node leaves Name empty. Parentheses are shed
// wherever they are written: (T) decodes as T, *(T) as *T. A fixed-size array
// decodes as ShapeArray, distinct from a slice (see sequenceKind); its length
// is not recorded. A generic instantiation decodes as ShapeInstantiation
// (instantiationShape). An anonymous struct decodes as ShapeStruct carrying
// its literal and nothing else: its fields are resolved later (resolveStruct).
func (a *ProjectAnalyzer) typeShape(expr ast.Expr) models.TypeShape {
	switch t := expr.(type) {
	case *ast.ParenExpr:
		return a.typeShape(t.X) // (T) is T, at any depth
	case *ast.Ident:
		if isBuiltinShapeName(t.Name) {
			return models.TypeShape{Kind: models.ShapePrimitive, Name: t.Name}
		}
		return models.TypeShape{Kind: models.ShapeNamed, Name: t.Name}

	case *ast.StarExpr:
		elem := a.typeShape(t.X)
		return models.TypeShape{Kind: models.ShapePointer, Elem: &elem}

	case *ast.ArrayType:
		elem := a.typeShape(t.Elt)
		return models.TypeShape{Kind: sequenceKind(t), Elem: &elem}

	case *ast.MapType:
		key := a.typeShape(t.Key)
		elem := a.typeShape(t.Value)
		return models.TypeShape{Kind: models.ShapeMap, Key: &key, Elem: &elem}

	case *ast.SelectorExpr:
		if pkg, ok := t.X.(*ast.Ident); ok {
			return models.TypeShape{Kind: models.ShapeNamed, Name: pkg.Name + "." + t.Sel.Name}
		}

	case *ast.InterfaceType:
		return models.TypeShape{Kind: models.ShapePrimitive, Name: goTypeInterface}

	case *ast.IndexExpr:
		return a.instantiationShape(t, t.X, []ast.Expr{t.Index})

	case *ast.IndexListExpr:
		return a.instantiationShape(t, t.X, t.Indices)

	case *ast.StructType:
		return models.TypeShape{Kind: models.ShapeStruct, Struct: &models.AnonymousStruct{Literal: t}}

	case *ast.FuncType:
		return models.TypeShape{Kind: models.ShapeUnknown, Name: models.UnknownFunc}

	case *ast.ChanType:
		return models.TypeShape{Kind: models.ShapeUnknown, Name: models.UnknownChan}
	}

	return models.TypeShape{Kind: models.ShapeUnknown}
}

// instantiationShape decodes expr, the generic type base written with the
// type arguments args (G[A], G[A, B], q.G[A]). The base must be a type name,
// bare or qualified; anything else (a builtin, pkg.sub.G, G[A][B]) is not a
// valid instantiation and decodes as ShapeUnknown. Name stays empty, so the
// base never reads as a named type.
func (a *ProjectAnalyzer) instantiationShape(expr, base ast.Expr, args []ast.Expr) models.TypeShape {
	b := a.typeShape(base)
	if b.Kind != models.ShapeNamed {
		return models.TypeShape{Kind: models.ShapeUnknown}
	}
	inst := &models.Instantiation{Base: b.Name, Args: make([]models.TypeShape, len(args)), Written: types.ExprString(expr)}
	for i, arg := range args {
		inst.Args[i] = a.typeShape(arg)
	}
	return models.TypeShape{Kind: models.ShapeInstantiation, Inst: inst}
}

// parsedTags holds the extracted information from struct field tags
type parsedTags struct {
	jsonName      string
	jsonSkip      bool
	jsonString    bool
	paramType     string
	paramName     string
	description   string
	example       string
	rawValidation string
}

// parseJSONTagName splits a json tag value into the field's name (the part
// before the first comma: "email,omitempty" -> "email") and whether
// encoding/json skips the field. skip is true only when the whole value is
// "-": `json:"-,"` and `json:"-,omitempty"` name the field "-" and keep it
// (issue 155). A bare "-" keeps the name "-" too; callers decide skipping by
// skip alone, never by the name.
func (a *ProjectAnalyzer) parseJSONTagName(jsonTag string) (name string, skip bool) {
	if jsonTag == jsonSkipValue {
		return jsonSkipValue, true
	}
	name, _, _ = strings.Cut(jsonTag, ",")
	return name, false
}

// jsonTagHasStringOption reports whether a json tag carries the ",string"
// option (#115): an element after the name equal to "string", matched exactly
// and case-sensitively, as both encoding/json engines match it. Neither trims,
// so `json:"a, string"` does not carry it, and the name never counts:
// `json:"string"` names the field "string". Whether the option takes effect
// depends on the field's type, which the generator decides.
func jsonTagHasStringOption(jsonTag string) bool {
	_, opts, _ := strings.Cut(jsonTag, ",")
	return slices.Contains(strings.Split(opts, ","), jsonStringOption)
}

// parseParameterTags extracts parameter type and name from param/query/header tags
// Precedence: header > query > param (last one wins if multiple are present)
// Returns paramType ("path", "query", "header") and paramName
func (a *ProjectAnalyzer) parseParameterTags(tag string) (paramType, paramName string) {
	// Check param tag: `param:"id"`
	if paramTag := lookupStructTag(tag, tagParam); paramTag != "" {
		paramType = paramTypePath
		paramName = paramTag
	}

	// Check query tag: `query:"page"` (overrides param)
	if queryTag := lookupStructTag(tag, tagQuery); queryTag != "" {
		paramType = paramTypeQuery
		paramName = queryTag
	}

	// Check header tag: `header:"Authorization"` (overrides query and param)
	if headerTag := lookupStructTag(tag, tagHeader); headerTag != "" {
		paramType = paramTypeHeader
		paramName = headerTag
	}

	return paramType, paramName
}

// parseStructTags extracts relevant information from struct field tags
// Returns a parsedTags struct containing JSONName, JSONSkip, JSONString, ParamType, ParamName, Description, Example, and RawValidation
func (a *ProjectAnalyzer) parseStructTags(tag string) parsedTags {
	if tag == "" {
		return parsedTags{}
	}

	var result parsedTags

	// Parse json tag: `json:"fieldName,omitempty"`
	if jsonTag := lookupStructTag(tag, tagJSON); jsonTag != "" {
		result.jsonName, result.jsonSkip = a.parseJSONTagName(jsonTag)
		result.jsonString = jsonTagHasStringOption(jsonTag)
	}

	// Parse parameter tags (param/query/header)
	result.paramType, result.paramName = a.parseParameterTags(tag)

	// Parse doc tag: `doc:"User email address"`
	result.description = lookupStructTag(tag, tagDoc)

	// Parse example tag: `example:"user@example.com"`
	result.example = lookupStructTag(tag, tagExample)

	// Parse validate tag: `validate:"required,email,min=5"`
	result.rawValidation = lookupStructTag(tag, tagValidate)

	return result
}

// lookupStructTag returns the value of tagName in a struct tag using the
// spec-conformant parser the Go runtime itself uses via reflect. It replaces a
// hand-rolled substring scanner whose key search matched any tag key ENDING IN
// the target name (so `queryparam:"x"` hijacked `param:`) and whose value ended
// at the first quote byte (so an escaped quote truncated the value). `go vet`
// defines tag correctness as exactly reflect.StructTag compatibility.
//
// The presence bit is deliberately discarded: callers gate on a non-empty
// value, and `json:""` / `param:""` must keep meaning "no explicit value"
// rather than "present but empty" — `json:""` in particular is the sentinel
// that keeps an embedded struct promoted rather than nested.
func lookupStructTag(tagStr, tagName string) string {
	value, _ := reflect.StructTag(tagStr).Lookup(tagName)
	return value
}

// parseValidationTag parses a validation tag string into a constraints map
// Example: "required,email,min=5,max=100" -> {"required": "true", "email": "true", "min": "5", "max": "100"}
// parseValidationTag parses a validate tag into collection-scope constraints and
// (when a `dive` token is present) element-scope constraints. Rules before `dive`
// apply to the field/collection; rules after apply to each slice element. The
// `dive` token itself is not stored. elementConstraints is nil when there is no
// `dive`. A second (nested) `dive` is ignored — element scope is kept flat.
func (a *ProjectAnalyzer) parseValidationTag(validateTag string) (constraints, elementConstraints map[string]string) {
	constraints = make(map[string]string)
	if validateTag == "" {
		return constraints, nil
	}

	inElement := false
	for _, rule := range strings.Split(validateTag, ",") {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		if rule == "dive" {
			if !inElement {
				inElement = true
				elementConstraints = make(map[string]string)
			}
			continue
		}

		key, value := rule, boolTrueString
		if equalIdx := strings.IndexByte(rule, '='); equalIdx != -1 {
			key, value = rule[:equalIdx], rule[equalIdx+1:]
		}
		// `required` is always collection-scope (field presence), even after `dive`
		// — OpenAPI has no per-element required, and Required must not be silently
		// dropped onto the element map.
		target := constraints
		if inElement && key != constraintRequired {
			target = elementConstraints
		}
		target[key] = value
	}

	return constraints, elementConstraints
}
