// Package tenantfamily pins that a tenant-owned route family
// (server.TenantOwnedGroup) documents its routes under the family prefix,
// however the family registrar reaches the registration.
package tenantfamily

import (
	"net/http"

	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
)

const partnerPrefix = "/partner/v2"

// Module is the tenantfamily module.
type Module struct{}

func (m *Module) Name() string                    { return "tenantfamily" }
func (m *Module) Init(deps *app.ModuleDeps) error { return nil }
func (m *Module) Shutdown() error                 { return nil }

// GetReq binds the order's path parameter.
type GetReq struct {
	ID string `param:"id"`
}

// Order is the response payload.
type Order struct {
	ID string `json:"id"`
}

// RegisterRoutes registers the module's HTTP routes.
func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/orders/:id", m.get)

	family := server.TenantOwnedGroup(r, partnerPrefix, m.policy())
	server.GET(hr, family, "/orders/:id", m.get)

	admin := family.Group("/admin")
	server.GET(hr, admin, "/orders/:id", m.get)

	m.registerReseller(hr, server.TenantOwnedGroup(r, "/reseller", m.policy()))
}

func (m *Module) registerReseller(hr *server.HandlerRegistry, family server.RouteRegistrar) {
	server.GET(hr, family, "/orders/:id", m.get)
}

func (m *Module) policy() server.TenantPolicy {
	return server.TenantPolicy{Tenant: m.tenant}
}

func (m *Module) tenant(c server.HandlerContext) (string, error) {
	return "acme", nil
}

func (m *Module) get(req GetReq, ctx server.HandlerContext) (server.Result[Order], server.IAPIError) {
	return server.NewResult(http.StatusOK, Order{}), nil
}
