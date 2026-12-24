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
			name: "chained and parenthesized groups",
			body: `server.GET(hr, r.Group("/a").Group("/b"), "/chain", m.h)
	adm := server.TenantOwnedGroup(r, "/fam", server.TenantPolicy{}).Group("/admin")
	server.GET(hr, adm, "/x", m.h)
	server.GET(hr, (server.TenantOwnedGroup((r), "/paren", server.TenantPolicy{})), "/y", m.h)`,
			wantPaths: []string{"/a/b/chain", "/fam/admin/x", "/paren/y"},
		},
		{
			name: "raw Add on an inline group",
			body: `server.TenantOwnedGroup(r, "/fam", server.TenantPolicy{}).Add("GET", "/raw", m.raw)
	r.Group("/g").Group("/h").Add("GET", "/raw", m.raw)
	set.Group("/no").Add("GET", "/raw", m.raw)`,
			wantPaths: []string{"/fam/raw", "/g/h/raw"},
		},
		{
			name: "raw Add on an inline group with an unresolvable prefix",
			body: `r.Group(m.prefix()).Add("GET", "/raw", m.raw)`,
			wantUnresolved: []string{
				`group prefix on registrar "r.Group" is not a string literal or a resolvable constant`,
			},
		},
		{
			name: "Group method of something else",
			body: `rows := m.db().Group("/no")
	server.GET(hr, rows, "/x", m.h)`,
			wantPaths: []string{"/x"},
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

// TestTenantOwnedGroupShadowedImport pins that a local, type or parameter named
// like the server import is not the package: its TenantOwnedGroup method opens
// no family, while the package's own call outside that scope still does.
func TestTenantOwnedGroupShadowedImport(t *testing.T) {
	decls := `type fake struct{}

func (fake) TenantOwnedGroup(r server.RouteRegistrar, prefix string, p any) server.RouteRegistrar { return r }

type bound struct{ r server.RouteRegistrar }

func (b bound) TenantOwnedGroup(prefix string, p any) server.RouteRegistrar { return b.r }

func (m *Module) four(hr *server.HandlerRegistry, fam server.RouteRegistrar) { server.GET(hr, fam, "/four", m.h) }
func (m *Module) one(hr *server.HandlerRegistry, fam server.RouteRegistrar) { server.GET(hr, fam, "/one", m.h) }
func (m *Module) two(hr *server.HandlerRegistry, fam server.RouteRegistrar) { server.GET(hr, fam, "/two", m.h) }
func (m *Module) three(hr *server.HandlerRegistry, fam server.RouteRegistrar) { server.GET(hr, fam, "/three", m.h) }

func (m *Module) param(hr *server.HandlerRegistry, r server.RouteRegistrar, server fake) {
	m.two(hr, server.TenantOwnedGroup(r, "/fake", nil))
}`
	_, routes := analyzeSingleModule(t, scopedModuleSrc(decls, `{
		server := fake{}
		m.one(hr, server.TenantOwnedGroup(r, "/fake", nil))
	}
	m.param(hr, r, fake{})
	{
		type server = bound
		m.four(hr, server.TenantOwnedGroup(bound{r}, "/fake", nil))
	}
	m.three(hr, server.TenantOwnedGroup(r, "/real", server.TenantPolicy{}))`))
	assert.Equal(t, []string{"/one", "/two", "/four", "/real/three"}, orderedRoutePaths(routes))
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

// TestInlineGroupOnUnresolvedRegistrar pins that a raw route on a group opened
// inline on a surely known registrar is still reported once the registrar's
// prefix depends on the path taken.
func TestInlineGroupOnUnresolvedRegistrar(t *testing.T) {
	a, routes := analyzeSingleModule(t, scopedModuleSrc("", `v := r.Group("/a")
	if m.on {
		v = r.Group("/b")
	}
	v.Group("/in").Add("GET", "/raw", m.raw)`))
	assert.Empty(t, routes)
	require.Len(t, a.Warnings(), 1)
	assert.Contains(t, a.Warnings()[0], "whose group prefix depends on control flow")
}

// TestInlineGroupOnTypedRegistrar pins that a variable declared as
// server.RouteRegistrar is surely one, so a raw route on a group opened inline
// on it counts: a closure's parameter, also one that hides the module's
// registrar and so has an unknown prefix, and a var declaration.
func TestInlineGroupOnTypedRegistrar(t *testing.T) {
	a, routes := analyzeSingleModule(t, scopedModuleSrc("", `var late server.RouteRegistrar
	late = r
	late.Group("/late").Add("GET", "/raw", m.raw)
	each(func(p server.RouteRegistrar) { p.Group("/in").Add("GET", "/raw", m.raw) })
	v := r.Group("/v1")
	each(func(v server.RouteRegistrar) { v.Group("/hid").Add("GET", "/raw", m.raw) })
	v.Group("/own").Add("GET", "/raw", m.raw)`))
	assert.Equal(t, []string{"/late/raw", "/in/raw", "/v1/own/raw"}, orderedRoutePaths(routes))
	require.Len(t, a.Warnings(), 1)
	assert.Contains(t, a.Warnings()[0], "v.Group.Add")
}

// TestGroupCallThatIsNoRegistrar pins that a Group(...) argument counts as a
// passed registrar only when it is opened on one: slog.Group("http") handed to
// a call the walk cannot follow raises nothing, and an inline group does.
func TestGroupCallThatIsNoRegistrar(t *testing.T) {
	a, _ := analyzeSingleModule(t, scopedModuleSrc("", `m.log.Info("registering", slog.Group("http", "n", 1))
	logAttr(slog.Group("http"))
	m.log.Info("registering", slog.Group("http").Group("x"))
	tags := labels.Group("a")
	tags.Group("b").Add(1)
	tags.Group("b").Group("c").Add(1)
	logAttr(tags.Group("b"))
	if m.on {
		tags = labels.Group("c")
	}
	tags.Group("d").Add(1)
	{
		r := collection{}
		r.Group("metadata").Add(1)
	}
	alias := tags
	alias.Group("e").Add(1)
	server.GET(hr, r, "/x", m.h)`))
	assert.Empty(t, a.Warnings())

	a, routes := analyzeSingleModule(t, scopedModuleSrc("", `fam := server.TenantOwnedGroup(shared, "/fam", server.TenantPolicy{})
	fam.Group("/in").Add("GET", "/raw", m.raw)
	v1 := r.Group("/v1")
	v1.Group("/in").Add("GET", "/raw", m.raw)`))
	assert.Empty(t, a.Warnings())
	assert.Equal(t, []string{"/fam/in/raw", "/v1/in/raw"}, orderedRoutePaths(routes))

	a, _ = analyzeSingleModule(t, scopedModuleSrc("", `registerElsewhere(hr, r.Group("/a").Group("/b"))`))
	require.Len(t, a.Warnings(), 1)
	assert.Contains(t, a.Warnings()[0], "skipping registerElsewhere(...): it receives a route registrar")
}
