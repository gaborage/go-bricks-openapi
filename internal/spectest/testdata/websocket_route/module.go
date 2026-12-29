// Package websocketroute pins that a websocket.Handle route is documented as
// the GET that opens the connection, beside an ordinary typed route.
package websocketroute

import (
	"net/http"
	"time"

	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
	"github.com/gaborage/go-bricks/websocket"
)

const livePath = "/devices/:deviceId/live"

// Module is the websocketroute module.
type Module struct{}

func (m *Module) Name() string                    { return "alerts" }
func (m *Module) Init(deps *app.ModuleDeps) error { return nil }
func (m *Module) Shutdown() error                 { return nil }

// Device is the response payload.
type Device struct {
	ID string `json:"id"`
}

// GetReq binds the device's path parameter.
type GetReq struct {
	DeviceID string `param:"deviceId"`
}

// RegisterRoutes registers the module's HTTP routes.
func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	v1 := r.Group("/v1")
	websocket.Handle(hr, v1, livePath, websocket.Options{PollInterval: 5 * time.Second}, m.open)
	server.GET(hr, v1, "/devices/:deviceId", m.get)
}

func (m *Module) open(ctx server.HandlerContext) (websocket.Session, server.IAPIError) {
	switch ctx.Param("deviceId") {
	case "":
		return nil, server.NewNotFoundError("Device")
	case "blocked":
		return nil, server.NewForbiddenError("Unknown device")
	}
	return nil, nil
}

func (m *Module) get(req GetReq, ctx server.HandlerContext) (server.Result[Device], server.IAPIError) {
	return server.NewResult(http.StatusOK, Device{ID: req.DeviceID}), nil
}
