package analyzer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tagWalkDecls declares the types the tag walk rows reach.
const tagWalkDecls = `
type page struct { Limit int ` + "`query:\"limit\"`" + ` }
type Page struct { Limit int ` + "`query:\"limit\"`" + ` }
type Plain struct { Limit int }
type BadPage struct { Size []int ` + "`query:\"size\"`" + ` }
type Pages []Page
type PA = *Page
type pa = *page
type Deep struct { Page }
type Mid struct { *Deep }
type Box[T any] struct { V T ` + "`query:\"v\"`" + ` }
type Wrap[T any] struct { In T ` + "`json:\"in\"`" + ` }
type List[T any] []T
type sealed struct { Deep }
type Limits []struct { Limit int }
type T struct { Limit int ` + "`query:\"limit\"`" + ` }
type Ts []T
type GenT[T any] struct { V T }
type GenTs[T any] struct { V Ts }
type Rec struct { Next *Rec; ID string }
type RecTag struct { Next *RecTag; ID string ` + "`query:\"id\"`" + ` }
type RecEmbed struct { *RecEmbed; ID string ` + "`query:\"id\"`" + ` }
type GRec[T any] struct { Next *GRec[T]; V T }
type Txt struct { N int ` + "`query:\"n\"`" + ` }

func (t *Txt) UnmarshalText(b []byte) error { return nil }
`

// tagWalkOther is another package of the module.
const tagWalkOther = `package other

type Page struct { Limit int ` + "`query:\"limit\"`" + ` }
type Pages []Page
type hidden struct { Q string ` + "`query:\"q\"`" + ` }
type Hidden struct { hidden }
type HiddenPtr struct { *hidden }
`

// analyzeTagWalk returns the warnings of a project with one route, whose
// request type Req has the given fields.
func analyzeTagWalk(t *testing.T, fields string) []string {
	t.Helper()
	head := strings.Replace(resolveModuleHead, "import (", "import (\n\t\"github.com/example/app/other\"", 1)
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod":         resolveGoMod,
		"other/other.go": tagWalkOther,
		"mod/types.go":   "package mod\n" + tagWalkDecls,
		"mod/module.go": head + "\ntype Req struct {\n" + fields + `
}

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.POST(hr, r, "/a", m.a)
}
`,
	})
	return matching(a.Warnings(), "which go-bricks cannot bind")
}

// TestParamTagWalk pins which parameter tags are refused where. Every verdict
// is go-bricks v0.75.0's own: server.WrapHandler panics on each row with a
// path, at that path for that reason, and accepts the rest.
func TestParamTagWalk(t *testing.T) {
	const q = "`query:\"q\"`"
	tests := []struct {
		name, fields string
		path         string // "" when go-bricks binds every tag
		reason       string
	}{
		{"value embed", "Page", "", ""},
		{"pointer embed", "*Page", "", ""},
		{"alias of a pointer embed", "PA", "", ""},
		{"unexported value embed", "page", "", ""},
		{"embed through embeds", "*Mid", "", ""},
		{"json-tagged embed", "Page `json:\"page\"`", "", ""},
		{"generic embed", "Box[int]", "", ""},
		{"embed of another package", "other.Page", "", ""},
		{"unexported embed of another package", "other.Hidden", "", ""},
		{"text struct embed", "Txt " + q, "", ""},
		{"recursive body", "R Rec", "", ""},
		{"recursive generic body", "R GRec[int]", "", ""},
		{"recursive embed", "RecEmbed", "", ""},
		{"map key is not reached", "F map[Page]string", "", ""},
		{"func is not reached", "F func(Page)", "", ""},
		{"embedded slice's elements hide nothing", "Page\nLimits", "", ""},
		{"type parameter named like a type", "F GenT[int]", "", ""},
		{"empty tag", "f int `query:\"\"`", "", ""},

		{"unexported pointer embed", "*page", "page.Limit", reasonUnexportedEmbed},
		{"unexported alias of a pointer embed", "pa", "pa.Limit", reasonUnexportedEmbed},
		{"unexported pointer embed of another package", "other.HiddenPtr", "HiddenPtr.hidden.Q", reasonUnexportedEmbed},
		{"embeds below an unexported pointer embed", "*sealed", "sealed.Deep.Page.Limit", reasonUnexportedEmbed},
		{"type named like the enclosing type parameter", "F GenTs[int]", "F.V[].Limit", reasonNested},
		{"second instantiation of one generic type", "A Wrap[int]\nB Wrap[Page]", "B.In.Limit", reasonNested},
		{"tagged struct embed", "Plain " + q, "Plain", reasonStruct},
		{"promoted unbindable type", "BadPage", "BadPage.Size", reasonSliceElem},
		{"promoted type argument", "Box[[]int]", "Box.V", reasonSliceElem},
		{"nested struct", "F Page", "F.Limit", reasonNested},
		{"nested behind two pointers", "F **Page", "F[].Limit", reasonNested},
		{"slice element", "F []Page", "F[].Limit", reasonNested},
		{"map element", "F map[string]*Page", "F[].Limit", reasonNested},
		{"named slice", "F Pages", "F[].Limit", reasonNested},
		{"named slice of another package", "F other.Pages", "F[].Limit", reasonNested},
		{"embedded named slice", "Pages", "Pages[].Limit", reasonNested},
		{"generic slice", "F Wrap[List[Page]]", "F.In[].Limit", reasonNested},
		{"json-excluded field", "F Page `json:\"-\"`", "F.Limit", reasonNested},
		{"unexported field's struct", "f Page", "f.Limit", reasonNested},
		{"anonymous struct", "F struct{ L int " + q + " }", "F.L", reasonNested},
		{"nested embed", "F Deep", "F.Page.Limit", reasonNested},
		{"text struct's own fields", "F Txt", "F.N", reasonNested},
		{"recursive tag", "R RecTag", "R.ID", reasonNested},
		{"unexported field", "limit int " + q, "limit", reasonUnexported},
		{"unexported name of two", "A, b int " + q, "b", reasonUnexported},
		{"hidden by a top-level field", "Page\nLimit string `json:\"limit\"`", "Page.Limit", reasonHidden},
		{"ambiguous at one depth", "Page\nPlain", "Page.Limit", reasonHidden},
		{"hidden by a shallower embed", "Deep\nPlain", "Deep.Page.Limit", reasonHidden},
		{"slice with a param tag too", "S []string `param:\"s\" query:\"s\"`", "S", reasonPathSlice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := analyzeTagWalk(t, tt.fields)
			if tt.path == "" {
				assert.Empty(t, ws)
				return
			}
			require.Len(t, ws, 1, "%v", ws)
			head := "field " + tt.path + " at "
			if strings.Contains(tt.path, ".") {
				head = "field " + tt.path + " of request type Req at "
				assert.True(t, strings.HasSuffix(ws[0], "and earlier versions bind it on some requests at most"), ws[0])
			}
			assert.True(t, strings.HasPrefix(ws[0], head), ws[0])
			assert.Contains(t, ws[0], "cannot bind ("+tt.reason+")")
		})
	}
}

// TestParamTagWalkBuildTaggedDecls pins that a container type declared twice
// under build tags is not followed: which declaration a build takes is not
// known.
func TestParamTagWalkBuildTaggedDecls(t *testing.T) {
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod":       resolveGoMod,
		"mod/types.go": "package mod\n" + tagWalkDecls,
		"mod/x.go":     "//go:build linux\n\npackage mod\n\ntype Alt []Page\n",
		"mod/y.go":     "//go:build !linux\n\npackage mod\n\ntype Alt []int\n",
		"mod/module.go": resolveModuleHead + `
type Req struct { F Alt }

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.POST(hr, r, "/a", m.a)
}
`,
	})
	assert.Empty(t, matching(a.Warnings(), "which go-bricks cannot bind"))
}
