package analyzer

import (
	"go/ast"
	"maps"
	"slices"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

const (
	websocketImportPath = "github.com/gaborage/go-bricks/websocket"
	httpMethodGet       = "GET"
)

// The arguments of websocket.Handle(hr, r, path, opts, open).
const (
	webSocketPathIdx = 2
	webSocketOpenIdx = 4
	webSocketArgs    = 5
)

// routeFromWebSocketCall builds the GET route a websocket.Handle(hr, r, path,
// opts, open) call registers (go-bricks v0.77.0+, ADR-203), or nil if the call
// is not one. The route has no payload types: go-bricks carries the messages
// as text the module encodes itself. Only the error statuses open's own body
// refuses with are inferred.
func (w *routeWalker) routeFromWebSocketCall(call *ast.CallExpr, view bindingView) *models.Route {
	if !w.isWebSocketHandle(call) {
		return nil
	}
	route := w.registeredRoute(call, "websocket.Handle", httpMethodGet, webSocketPathIdx, view)
	if route == nil {
		return nil
	}
	w.nodes.claim(route.NodeKey)
	route.WebSocket = true
	route.HandlerName, route.ErrorStatuses = w.webSocketOpen(call.Args[webSocketOpenIdx])
	w.a.applyRouteDirectives(route, call.Pos())
	return route
}

// isWebSocketHandle reports whether call is go-bricks' websocket.Handle. The
// file must import that package: other WebSocket libraries share its name.
func (w *routeWalker) isWebSocketHandle(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Handle" || len(call.Args) != webSocketArgs || w.astFile == nil {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || w.shadows.shadows(pkg.Name, pkg.Pos()) {
		return false
	}
	_, imported := w.a.extractImportAliases(w.astFile, websocketImportPath)[pkg.Name]
	return imported
}

// webSocketOpen returns the name of a route's Open function and the error
// statuses its body refuses with: none when open is not declared in the walked
// package, on the walked struct or in another package of the module.
func (w *routeWalker) webSocketOpen(open ast.Expr) (name string, errorStatuses []int) {
	name, receiver, isPackageFunc, ok := w.a.resolveHandler(open, w.structName, w.astFile, w.filePath)
	if !ok {
		return "", nil
	}
	var decl *ast.FuncDecl
	var file *ast.File
	switch {
	case !w.namesOwnFunc(open):
		decl, file = w.importedFunc(open)
	case isPackageFunc:
		decl, file, _ = w.a.findPackageFuncDecl(w.astFile, w.filePath, name)
	case receiver != "":
		decl, file, _ = w.a.findMethodDecl(w.astFile, w.filePath, receiver, name)
	}
	if decl == nil {
		return name, nil
	}
	return name, w.a.inferErrorStatuses(decl, w.a.extractImportAliases(file, serverImportPath))
}

// importedFunc returns the declaration of a pkg.Func handler in another
// package of the module, with its file, or nil when handler is anything else.
func (w *routeWalker) importedFunc(handler ast.Expr) (*ast.FuncDecl, *ast.File) {
	sel, ok := handler.(*ast.SelectorExpr)
	if !ok {
		return nil, nil
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || w.shadows.shadows(pkg.Name, pkg.Pos()) {
		return nil, nil
	}
	dir, ok := w.a.inModuleDir(w.a.fileImports(w.astFile)[pkg.Name])
	if !ok {
		return nil, nil
	}
	files, err := w.a.parsePackageDir(dir)
	if err != nil {
		return nil, nil
	}
	clause, _, sure := packageClause(files)
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if !inPackage(path, files[path], clause, sure) {
			continue
		}
		if decl := findFuncInFile(files[path], sel.Sel.Name); decl != nil {
			return decl, files[path]
		}
	}
	return nil, nil
}

// namesOwnFunc reports whether handler can only mean a function of the walked
// package (open) or a method reached from the walked receiver (m.open,
// m.field.open). A local, a parameter or an imported package can carry the name
// of either, and reading that declaration would document another function.
func (w *routeWalker) namesOwnFunc(handler ast.Expr) bool {
	if fn, ok := handler.(*ast.Ident); ok {
		return !w.shadows.shadows(fn.Name, fn.Pos())
	}
	for {
		sel, ok := handler.(*ast.SelectorExpr)
		if !ok {
			break
		}
		handler = sel.X
	}
	root, ok := handler.(*ast.Ident)
	// The receiver is itself one declaration in scope; a second one hides it.
	return ok && root.Name == w.recvVar && w.shadows.inScope(root.Name, root.Pos()) == 1
}
