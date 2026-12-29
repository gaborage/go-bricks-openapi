package analyzer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

const websocketImportLine = `"github.com/gaborage/go-bricks/websocket"`

// webSocketModuleSrc is scopedModuleSrc with importLine added.
func webSocketModuleSrc(importLine, pkgDecls, body string) string {
	serverLine := `"github.com/gaborage/go-bricks/server"`
	return strings.Replace(scopedModuleSrc(pkgDecls, body), serverLine, serverLine+"\n\t"+importLine, 1)
}

// soleRoute analyzes src, which must raise no warning, and returns its route.
func soleRoute(t *testing.T, src string) models.Route {
	t.Helper()
	a, routes := analyzeSingleModule(t, src)
	assert.Empty(t, a.Warnings())
	require.Len(t, routes, 1)
	return routes[0]
}

// TestWebSocketRoute pins what a websocket.Handle call contributes: a GET
// under its group's prefix, with the statuses its open function refuses with
// and the route directives above it.
func TestWebSocketRoute(t *testing.T) {
	route := soleRoute(t, webSocketModuleSrc(websocketImportLine,
		`func (m *Module) open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) {
	return nil, server.NewUnauthorizedError("no")
}`, `v1 := r.Group("/v1")
	//openapi:public
	//openapi:errors 409
	websocket.Handle(hr, v1, "/live/:id", websocket.Options{}, m.open)`))
	assert.True(t, route.WebSocket)
	assert.Equal(t, "GET", route.Method)
	assert.Equal(t, "/v1/live/{id}", route.Path)
	assert.Equal(t, "open", route.HandlerName)
	assert.Equal(t, []int{401, 409}, route.ErrorStatuses)
	assert.True(t, route.Public)
	assert.Nil(t, route.Request)
	assert.Nil(t, route.Response)
}

// TestWebSocketRouteOpenForms pins the open arguments whose name and refusals
// are read, and that any other still documents the route.
func TestWebSocketRouteOpenForms(t *testing.T) {
	tests := []struct {
		name         string
		decls        string
		open         string
		wantName     string
		wantStatuses []int
	}{
		{
			name:         "package function",
			decls:        `func open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, server.NewNotFoundError("x") }`,
			open:         "open",
			wantName:     "open",
			wantStatuses: []int{404},
		},
		{name: "undeclared method", open: "m.missing", wantName: "missing"},
		{name: "undeclared field", open: "m.missing.open", wantName: "open"},
		{
			name: "function literal",
			open: `func(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, nil }`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route := soleRoute(t, webSocketModuleSrc(websocketImportLine, tt.decls,
				`websocket.Handle(hr, r, "/live", websocket.Options{}, `+tt.open+`)`))
			assert.True(t, route.WebSocket)
			assert.Equal(t, tt.wantName, route.HandlerName)
			assert.Equal(t, tt.wantStatuses, route.ErrorStatuses)
		})
	}
}

// TestWebSocketRouteAliasedImport pins that the call is recognized through the
// file's own name for the package.
func TestWebSocketRouteAliasedImport(t *testing.T) {
	route := soleRoute(t, webSocketModuleSrc("ws "+websocketImportLine, "", `ws.Handle(hr, r, "/live", ws.Options{}, m.open)`))
	assert.True(t, route.WebSocket)
}

// TestWebSocketHandleOfAnotherPackage pins that only go-bricks' package counts.
func TestWebSocketHandleOfAnotherPackage(t *testing.T) {
	tests := []struct {
		name       string
		importLine string
		body       string
	}{
		{"another library", `"github.com/coder/websocket"`, `websocket.Handle(a, b, "/live", c, d)`},
		{"no import", "", `websocket.Handle(a, b, "/live", c, d)`},
		{"a local hides the import", websocketImportLine, `websocket := newFake()
	websocket.Handle(a, b, "/live", c, d)`},
		{"another function", websocketImportLine, `websocket.Other(a, b, "/live", c, d)`},
		{"another argument count", websocketImportLine, `websocket.Handle(a, b, "/live")`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, routes := analyzeSingleModule(t, webSocketModuleSrc(tt.importLine, "", tt.body))
			assert.Empty(t, routes)
		})
	}
}

// TestWebSocketRouteUnresolved pins that a path or prefix that cannot be read
// drops the route loudly.
func TestWebSocketRouteUnresolved(t *testing.T) {
	a, routes := analyzeSingleModule(t, webSocketModuleSrc(websocketImportLine, "",
		`websocket.Handle(hr, r, livePath(), websocket.Options{}, m.open)
	websocket.Handle(hr, r.Group(prefix()), "/live", websocket.Options{}, m.open)`))
	assert.Empty(t, routes)
	unresolved := a.UnresolvedRoutes()
	require.Len(t, unresolved, 2)
	for _, u := range unresolved {
		assert.Equal(t, "websocket.Handle", u.Form)
	}
}

// TestWebSocketRouteHelperInSiblingFile pins that a registration helper is
// read with the imports of the file declaring it, not of the caller's file:
// only the sibling imports websocket, and it renames server.
func TestWebSocketRouteHelperInSiblingFile(t *testing.T) {
	tests := []struct {
		name string
		recv string
		call string
	}{
		{name: "same receiver", recv: "(m *Module) ", call: "m.registerLive(hr, r)"},
		{name: "handler field", recv: "(h *Handler) ", call: "m.handler.registerLive(hr, r)"},
		{name: "package function", call: "registerLive(hr, r)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			module := strings.Replace(scopedModuleSrc("type Handler struct{}", tt.call),
				"type Module struct{}", "type Module struct{ handler *Handler }", 1)
			live := `package mod
import (
	srv "github.com/gaborage/go-bricks/server"
	` + websocketImportLine + `
)
func ` + tt.recv + `registerLive(hr *srv.HandlerRegistry, r srv.RouteRegistrar) {
	websocket.Handle(hr, r, "/live", websocket.Options{}, open)
}
func open(ctx srv.HandlerContext) (websocket.Session, srv.IAPIError) { return nil, srv.NewNotFoundError("x") }
`
			for name, src := range map[string]string{"go.mod": "module example.com/app\n\ngo 1.25\n", "module.go": module, "live.go": live} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
			}
			a := New(dir)
			project, err := a.AnalyzeProject()
			require.NoError(t, err)
			assert.Empty(t, a.Warnings())
			require.Len(t, project.Modules, 1)
			require.Len(t, project.Modules[0].Routes, 1)
			route := project.Modules[0].Routes[0]
			assert.True(t, route.WebSocket)
			assert.Equal(t, "/live", route.Path)
			assert.Equal(t, []int{404}, route.ErrorStatuses)
		})
	}
}

// TestWebSocketRouteOpenHiddenName pins that an open argument sharing its name
// with a function of the package or a method of the module does not borrow that
// declaration's refusals.
func TestWebSocketRouteOpenHiddenName(t *testing.T) {
	const decls = `func open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, server.NewNotFoundError("x") }
func (m *Module) Open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, server.NewNotFoundError("x") }`
	tests := []struct {
		name  string
		local string
		open  string
	}{
		{"local hides the function", `open := func(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, server.NewUnauthorizedError("x") }`, "open"},
		{"function of an imported package", "", "live.Open"},
		{"method of a local", "live := newLive()", "live.Open"},
		{"method of a field of a local", "live := newLive()", "live.handler.Open"},
		{"local hides the receiver", "m := newLive()", "m.Open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route := soleRoute(t, webSocketModuleSrc(websocketImportLine+"\n\t"+`"example.com/other/live"`, decls,
				tt.local+"\n\t"+`websocket.Handle(hr, r, "/live", websocket.Options{}, `+tt.open+`)`))
			assert.True(t, route.WebSocket)
			assert.Empty(t, route.ErrorStatuses)
		})
	}
}

// TestWebSocketRouteOpenInAnotherPackage pins that an open function of another
// package of the module is read there, not looked up on the module's struct.
func TestWebSocketRouteOpenInAnotherPackage(t *testing.T) {
	const (
		openSrc = `
import srv "github.com/gaborage/go-bricks/server"
func Open(ctx srv.HandlerContext) (any, srv.IAPIError) { return nil, srv.NewNotFoundError("x") }
`
		toolSrc = `package main
import "github.com/gaborage/go-bricks/server"
func Open(ctx server.HandlerContext) (any, server.IAPIError) { return nil, server.NewConflictError("x") }
func main() {}
`
	)
	tests := []struct {
		name  string
		imp   string
		local string
		open  string
		want  []int
	}{
		{name: "imported", imp: `"example.com/app/live"`, open: "live.Open", want: []int{404}},
		{name: "aliased import", imp: `ws "example.com/app/live"`, open: "ws.Open", want: []int{404}},
		{name: "local hides the import", imp: `"example.com/app/live"`, local: "live := newLive()", open: "live.Open"},
		{name: "no such function", imp: `"example.com/app/live"`, open: "live.Missing"},
		{name: "missing directory", imp: `"example.com/app/gone"`, open: "gone.Open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "live"), 0o750))
			files := map[string]string{
				"go.mod": "module example.com/app\n\ngo 1.25\n",
				"module.go": webSocketModuleSrc(websocketImportLine+"\n\t"+tt.imp,
					`func (m *Module) Open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) { return nil, server.NewUnauthorizedError("x") }`,
					tt.local+"\n\t"+`websocket.Handle(hr, r, "/live", websocket.Options{}, `+tt.open+`)`),
				"live/gen.go":  toolSrc,
				"live/live.go": "package live\n" + openSrc,
			}
			for name, src := range files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
			}
			project, err := New(dir).AnalyzeProject()
			require.NoError(t, err)
			require.Len(t, project.Modules, 1)
			require.Len(t, project.Modules[0].Routes, 1)
			route := project.Modules[0].Routes[0]
			assert.True(t, route.WebSocket)
			assert.Equal(t, tt.want, route.ErrorStatuses)
		})
	}
}
