package analyzer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTenantOwnedGroupPrefix pins that server.TenantOwnedGroup opens a group
// registrar as Group(...) does: its routes carry the parent's prefix plus its
// own, and a prefix that cannot be resolved drops them loudly.
func TestTenantOwnedGroupPrefix(t *testing.T) {
	tests := []struct {
		name           string
		pkgDecls       string
		body           string
		wantPaths      []string
		wantUnresolved []string
	}{
		{
			name: "assigned family",
			body: `fam := server.TenantOwnedGroup(r, "/partner/v2", server.TenantPolicy{})
	server.GET(hr, fam, "/orders", m.h)
	server.GET(hr, r, "/plain", m.h)`,
			wantPaths: []string{"/partner/v2/orders", "/plain"},
		},
		{
			name:     "constant prefix and var declaration",
			pkgDecls: `const FamilyPrefix = "/partner"`,
			body: `var fam server.RouteRegistrar = server.TenantOwnedGroup(r, FamilyPrefix, m.policy())
	server.GET(hr, fam, "/whoami", m.h)`,
			wantPaths: []string{"/partner/whoami"},
		},
		{
			name: "under a group, with a group below it",
			body: `v1 := r.Group("/v1")
	fam := server.TenantOwnedGroup(v1, "partner/", server.TenantPolicy{})
	sub := fam.Group("/orders")
	server.GET(hr, sub, "/:id", m.h)
	sub.Add("GET", "/raw", m.raw)`,
			wantPaths: []string{"/v1/partner/orders/{id}", "/v1/partner/orders/raw"},
		},
		{
			name: "on an inline group",
			body: `fam := server.TenantOwnedGroup(r.Group("/v1"), "/partner", server.TenantPolicy{})
	server.GET(hr, fam, "/x", m.h)`,
			wantPaths: []string{"/v1/partner/x"},
		},
		{
			name: "inline registrar arguments",
			body: `server.GET(hr, server.TenantOwnedGroup(r, "/partner", server.TenantPolicy{}), "/x", m.h)
	server.GET(hr, r.Group("/v1"), "/y", m.h)`,
			wantPaths: []string{"/partner/x", "/v1/y"},
		},
		{
			name: "inline registrar passed to a helper",
			pkgDecls: `func (m *Module) family(hr *server.HandlerRegistry, fam server.RouteRegistrar) {
	server.GET(hr, fam, "/x", m.h)
}`,
			body:      `m.family(hr, server.TenantOwnedGroup(r, "/partner", server.TenantPolicy{}))`,
			wantPaths: []string{"/partner/x"},
		},
		{
			name: "unresolvable prefixes",
			body: `fam := server.TenantOwnedGroup(r, m.prefix(), server.TenantPolicy{})
	server.GET(hr, fam, "/x", m.h)
	server.GET(hr, server.TenantOwnedGroup(r, m.prefix(), server.TenantPolicy{}), "/y", m.h)
	lost := server.TenantOwnedGroup(m.registrar(), "/partner", server.TenantPolicy{})
	server.GET(hr, lost, "/z", m.h)`,
			wantUnresolved: []string{
				`group prefix on registrar "fam" is not a string literal or a resolvable constant`,
				`group prefix on registrar "server.TenantOwnedGroup" is not a string literal or a resolvable constant`,
				ut("lost")[0],
			},
		},
		{
			name: "another package's TenantOwnedGroup is not a family",
			body: `fam := other.TenantOwnedGroup(r, "/partner", nil)
	server.GET(hr, fam, "/x", m.h)`,
			wantPaths: []string{"/x"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, routes := analyzeSingleModule(t, scopedModuleSrc(tt.pkgDecls, tt.body))
			assert.ElementsMatch(t, tt.wantPaths, orderedRoutePaths(routes))
			var reasons []string
			for _, u := range a.UnresolvedRoutes() {
				reasons = append(reasons, u.Reason)
			}
			assert.Equal(t, tt.wantUnresolved, reasons)
		})
	}
}

// TestTenantOwnedGroupAliasedServerImport pins that the call is recognized
// through the file's own alias for the server package.
func TestTenantOwnedGroupAliasedServerImport(t *testing.T) {
	src := scopedModuleSrc("", `fam := server.TenantOwnedGroup(r, "/partner", server.TenantPolicy{})
	server.GET(hr, fam, "/x", m.h)`)
	src = strings.ReplaceAll(src, "server.", "gbs.")
	src = strings.Replace(src, `"github.com/gaborage/go-bricks/server"`, `gbs "github.com/gaborage/go-bricks/server"`, 1)
	_, routes := analyzeSingleModule(t, src)
	assert.Equal(t, []string{"/partner/x"}, orderedRoutePaths(routes))
}

// TestTenantOwnedGroupPassedToUnfollowedCall pins that a family handed inline
// to a call the walk cannot follow raises the dropped-registrations warning.
func TestTenantOwnedGroupPassedToUnfollowedCall(t *testing.T) {
	a, routes := analyzeSingleModule(t, scopedModuleSrc("",
		`registerElsewhere(hr, server.TenantOwnedGroup(r, "/partner", server.TenantPolicy{}))`))
	assert.Empty(t, routes)
	require.Len(t, a.Warnings(), 1)
	assert.Contains(t, a.Warnings()[0], "skipping registerElsewhere(...): it receives a route registrar")
}
