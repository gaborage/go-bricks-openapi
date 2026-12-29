package analyzer

import (
	"go/ast"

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
// statuses its body refuses with.
func (w *routeWalker) webSocketOpen(open ast.Expr) (name string, errorStatuses []int) {
	name, receiver, isPackageFunc, ok := w.a.resolveHandler(open, w.structName, w.astFile, w.filePath)
	if !ok {
		return "", nil
	}
	var decl *ast.FuncDecl
	var file *ast.File
	if isPackageFunc {
		decl, file, _ = w.a.findPackageFuncDecl(w.astFile, w.filePath, name)
	} else if receiver != "" {
		decl, file, _ = w.a.findMethodDecl(w.astFile, w.filePath, receiver, name)
	}
	if decl == nil {
		return name, nil
	}
	return name, w.a.inferErrorStatuses(decl, w.a.extractImportAliases(file, serverImportPath))
}
