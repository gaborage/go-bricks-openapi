package analyzer

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// bindDecls declares the named types the binding rows use, in a file of
// their own.
const bindDecls = `package mod

import (
	"encoding/json"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

var (
	_ json.Number
	_ fs.FileMode
	_ net.IP
	_ netip.Addr
	_ os.FileMode
	_ time.Time
	_ uuid.UUID
	_ decimal.Decimal
)

type Cents int64
type Scope string
type Tags []string
type TimeA = time.Time
type Stamp time.Time
type ID uuid.UUID
type MyAddr netip.Addr

type Level string

func (l Level) MarshalText() ([]byte, error) { return []byte(l), nil }
func (l *Level) UnmarshalText(b []byte) error { *l = Level(b); return nil }

type Hash [4]byte

func (h *Hash) UnmarshalText(b []byte) error { return nil }

type HashA = Hash
type HashD Hash

type Joined []int

func (j *Joined) UnmarshalText(b []byte) error { return nil }

type WrapAddr struct{ netip.Addr }

type GenText[T any] struct{ V T }

func (g *GenText[T]) UnmarshalText(b []byte) error { return nil }

type OddText struct{ N int }

func (o *OddText) UnmarshalText(s string) error { return nil }

type TwoText struct {
	Hash   ` + "`json:\"-\"`" + `
	Joined ` + "`json:\"-\"`" + `
}

type TextI interface{ UnmarshalText(b []byte) error }

type Address struct {
	City string ` + "`json:\"city\"`" + `
}

type Money struct {
	Amount int64 ` + "`json:\"amount\"`" + `
}

func (m Money) MarshalJSON() ([]byte, error) { return nil, nil }

type Price Money

type Box[T any] struct {
	V T ` + "`json:\"v\"`" + `
}

type Paging struct {
	Page int   ` + "`query:\"page\"`" + `
	Size []string ` + "`query:\"size\"`" + `
}

type key [4]byte
`

// bindRow is one parameter field of Req: its Go name, type and tag, and the
// reason go-bricks cannot bind it ("" when it can).
type bindRow struct {
	field, goType, tag, reason string
}

func pathTag(name string) string   { return fmt.Sprintf("param:%q", name) }
func queryTag(name string) string  { return fmt.Sprintf("query:%q", name) }
func headerTag(name string) string { return fmt.Sprintf("header:%q", name) }

// bindRows are the binding rule's rows, each on the source it names.
var bindRows = []bindRow{
	// Binds: kindSetters kinds, named types over them, time.Time, pointers.
	{"S", "string", queryTag("s"), ""},
	{"B", "bool", queryTag("b"), ""},
	{"I", "int", pathTag("i"), ""},
	{"I8", "int8", headerTag("X-I8"), ""},
	{"U64", "uint64", queryTag("u64"), ""},
	{"Byte", "byte", queryTag("byte"), ""},
	{"Rune", "rune", queryTag("rune"), ""},
	{"F32", "float32", queryTag("f32"), ""},
	{"F64", "float64", queryTag("f64"), ""},
	{"Cents", "Cents", pathTag("cents"), ""},
	{"Scope", "Scope", headerTag("X-Scope"), ""},
	{"When", "time.Time", queryTag("when"), ""},
	{"PathWhen", "time.Time", pathTag("pathWhen"), ""},
	{"HeaderWhen", "time.Time", headerTag("X-When"), ""},
	{"WhenA", "TimeA", queryTag("whenA"), ""},
	{"PWhen", "*time.Time", queryTag("pWhen"), ""},
	{"PInt", "*int", queryTag("pInt"), ""},
	{"PPInt", "**int64", queryTag("ppInt"), ""},
	{"Lvl", "Level", queryTag("lvl"), ""},
	{"Dur", "time.Duration", queryTag("dur"), ""},
	{"Month", "time.Month", queryTag("month"), ""},
	{"Day", "time.Weekday", queryTag("day"), ""},
	{"Mode", "os.FileMode", queryTag("mode"), ""},
	{"FSMode", "fs.FileMode", queryTag("fsMode"), ""},
	{"Num", "json.Number", queryTag("num"), ""},
	{"Paren", "(int)", queryTag("paren"), ""},
	{"PParen", "*(string)", queryTag("pParen"), ""},
	// Binds through UnmarshalText (go-bricks v0.73.0+), declared, promoted or
	// well-known, on any source and at any pointer depth.
	{"Hash", "Hash", pathTag("hash"), ""},
	{"PPHash", "**Hash", queryTag("ppHash"), ""},
	{"HashA", "HashA", headerTag("X-Hash"), ""},
	{"Joined", "Joined", pathTag("joined"), ""},
	{"PJoined", "*Joined", queryTag("pJoined"), ""},
	{"WrapA", "WrapAddr", queryTag("wrapA"), ""},
	{"AnonText", "struct{ netip.Addr }", queryTag("anonText"), ""},
	{"GenText", "GenText[int]", queryTag("genText"), ""},
	// Its method set lacks the interface's UnmarshalText.
	{"HashD", "HashD", queryTag("hashD"), reasonArray},
	{"Odd", "OddText", queryTag("odd"), reasonStruct},
	{"TwoText", "TwoText", queryTag("twoText"), reasonStruct},
	{"Hashes", "[]Hash", queryTag("hashes"), reasonSliceElem},
	{"TextI", "TextI", queryTag("textI"), reasonInterface},
	// Binds on query and header only: a slice of a string kind.
	{"Strs", "[]string", queryTag("strs"), ""},
	{"HStrs", "[]string", headerTag("X-Strs"), ""},
	{"Scopes", "[]Scope", queryTag("scopes"), ""},
	{"HScopes", "[]Scope", headerTag("X-Scopes"), ""},
	{"TagList", "Tags", queryTag("tagList"), ""},
	{"HTagList", "Tags", headerTag("X-Tags"), ""},
	{"Nums", "[]json.Number", queryTag("nums"), ""},
	{"SParen", "[](string)", queryTag("sParen"), ""},
	// An array.
	{"UUIDPath", "uuid.UUID", pathTag("uuidPath"), ""},
	{"UUIDQuery", "uuid.UUID", queryTag("uuidQuery"), ""},
	{"UUIDHeader", "uuid.UUID", headerTag("X-UUID"), ""},
	{"PUUID", "*uuid.UUID", queryTag("pUUID"), ""},
	{"MyID", "ID", queryTag("myID"), reasonArray},
	{"Key", "[4]byte", queryTag("key"), reasonArray},
	{"Pair", "[2]string", queryTag("pair"), reasonArray},
	{"HPair", "[2]string", headerTag("X-Pair"), reasonArray},
	{"Triple", "[3]int", queryTag("triple"), reasonArray},
	// A struct other than time.Time.
	{"Addr", "Address", pathTag("addr"), reasonStruct},
	{"QAddr", "Address", queryTag("qAddr"), reasonStruct},
	{"PAddr", "*Address", queryTag("pAddr"), reasonStruct},
	{"Cash", "Money", queryTag("cash"), reasonStruct},
	{"Cost", "Price", queryTag("cost"), reasonStruct},
	{"Stamped", "Stamp", queryTag("stamped"), reasonStruct},
	{"Anon", "struct{A int}", queryTag("anon"), reasonStruct},
	{"IPAddr", "netip.Addr", queryTag("ipAddr"), ""},
	{"IPPrefix", "netip.Prefix", queryTag("ipPrefix"), ""},
	{"IPAddrPort", "netip.AddrPort", queryTag("ipAddrPort"), ""},
	{"MyIPAddr", "MyAddr", queryTag("myIPAddr"), reasonStruct},
	// A slice in a path parameter.
	{"PathStrs", "[]string", pathTag("pathStrs"), reasonPathSlice},
	{"PathTags", "Tags", pathTag("pathTags"), reasonPathSlice},
	{"PathIP", "net.IP", pathTag("pathIP"), ""},
	// A query or header slice whose element is not a string.
	{"Ints", "[]int", queryTag("ints"), reasonSliceElem},
	{"HInts", "[]int", headerTag("X-Ints"), reasonSliceElem},
	{"Bytes", "[]byte", queryTag("bytes"), reasonSliceElem},
	{"HBytes", "[]byte", headerTag("X-Bytes"), reasonSliceElem},
	{"Runes", "[]rune", queryTag("runes"), reasonSliceElem},
	{"PStrs", "[]*string", queryTag("pStrs"), reasonSliceElem},
	{"Raw", "json.RawMessage", queryTag("raw"), reasonSliceElem},
	{"IP", "net.IP", queryTag("ip"), ""},
	{"HW", "net.HardwareAddr", queryTag("hw"), reasonSliceElem},
	{"Mask", "net.IPMask", headerTag("X-Mask"), reasonSliceElem},
	{"Times", "[]time.Time", queryTag("times"), reasonSliceElem},
	// A pointer to a slice.
	{"PStrSlice", "*[]string", queryTag("pStrSlice"), reasonPointerSlice},
	{"PTags", "*Tags", queryTag("pTags"), reasonPointerSlice},
	{"PRaw", "*json.RawMessage", queryTag("pRaw"), reasonPointerSlice},
	// A map, an interface, a complex number, a uintptr, a func, a chan.
	{"Attrs", "map[string]string", queryTag("attrs"), reasonMap},
	{"Any", "any", queryTag("any"), reasonInterface},
	{"Err", "error", queryTag("err"), reasonInterface},
	{"C64", "complex64", queryTag("c64"), reasonComplex},
	{"C128", "complex128", queryTag("c128"), reasonComplex},
	{"Ptr", "uintptr", queryTag("ptr"), reasonUintptr},
	{"Fn", "func()", queryTag("fn"), reasonFuncOrChan},
	{"Ch", "chan int", queryTag("ch"), reasonFuncOrChan},
}

// bindModuleHead is resolveModuleHead with the imports Req's qualified field
// types are written under.
const bindModuleHead = `package mod

import (
	"encoding/json"
	"io/fs"
	"math/big"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type Module struct{}

func (m *Module) Name() string                    { return "mod" }
func (m *Module) Init(deps *app.ModuleDeps) error { return nil }
func (m *Module) Shutdown() error                 { return nil }
`

// bindModule builds a module whose /a and /b routes both take Req, with the
// given fields, and whose /embed-* routes take the embed requests.
func bindModule(fields string) string {
	return bindModuleHead + "\ntype Req struct {\n" + fields + `}

type EmbedValue struct {
	Paging
}

type EmbedPtr struct {
	*Paging
}

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }
func (m *Module) b(req *Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }
func (m *Module) ev(req EmbedValue, ctx server.HandlerContext) (server.Result[int], server.IAPIError) {
	return server.Result[int]{}, nil
}
func (m *Module) ep(req EmbedPtr, ctx server.HandlerContext) (server.Result[int], server.IAPIError) {
	return server.Result[int]{}, nil
}

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/a", m.a)
	server.GET(hr, r, "/b", m.b)
	server.GET(hr, r, "/embed-value", m.ev)
	server.GET(hr, r, "/embed-ptr", m.ep)
}
`
}

// namePathParams gives the two routes of bindModule's source a path parameter
// for each param tag, so that none is unrouted (warnUnroutedPathParams).
func namePathParams(src string) string {
	var params strings.Builder
	for _, m := range paramTagRe.FindAllStringSubmatch(src, -1) {
		params.WriteString("/:" + m[1])
	}
	return strings.NewReplacer(`"/a"`, `"/a`+params.String()+`"`, `"/b"`, `"/b`+params.String()+`"`).Replace(src)
}

var paramTagRe = regexp.MustCompile("`param:\"([^\"]+)\"")

// analyzeBindRows analyzes a project whose Req holds rows plus extra field
// lines, and returns its warnings.
func analyzeBindRows(t *testing.T, rows []bindRow, extra string) []string {
	t.Helper()
	var fields strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&fields, "\t%s %s `%s`\n", r.field, r.goType, r.tag)
	}
	fields.WriteString(extra)
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod":        resolveGoMod,
		"mod/types.go":  bindDecls,
		"mod/module.go": namePathParams(bindModule(fields.String())),
	})
	return a.Warnings()
}

// warningsAbout returns the warnings about the field named name.
func warningsAbout(ws []string, name string) []string {
	return matching(ws, "field "+name+" at ")
}

// TestUnbindableParamRows pins every row of the binding rule end to end: a
// parameter go-bricks cannot bind raises exactly one warning, naming its
// source, name, type and reason, once although two routes take Req, and one
// that binds raises none.
func TestUnbindableParamRows(t *testing.T) {
	ws := analyzeBindRows(t, bindRows, "")
	warned := 0
	for _, r := range bindRows {
		got := warningsAbout(ws, r.field)
		if r.reason == "" {
			assert.Empty(t, got, "%s %s", r.goType, r.tag)
			continue
		}
		warned++
		if !assert.Len(t, got, 1, "%s %s", r.goType, r.tag) {
			continue
		}
		source, param, _ := strings.Cut(r.tag, ":")
		if source == tagParam {
			source = paramTypePath
		}
		want := fmt.Sprintf("is the %s parameter %s of type %s, which go-bricks cannot bind (%s), so go-bricks v0.73.0+ refuses to start the service, "+
			"and earlier versions answer 400 to a request that sends it",
			source, param, r.goType, r.reason)
		assert.True(t, strings.HasSuffix(got[0], want), "%s: %s", r.field, got[0])
	}
	assert.Len(t, ws, warned, "no other warning: %v", ws)
}

// TestUnbindableParamOneWarning pins decision 6: a parameter whose kind the
// analyzer knows gets the binding warning as its one warning, replacing the
// uintptr or schema fallback warning it raises as a field, while one whose
// type the analyzer cannot resolve keeps that warning and gets no binding
// warning: an unresolvable name, a slice of one in a query, and a generic
// instantiation.
func TestUnbindableParamOneWarning(t *testing.T) {
	rows := []bindRow{
		{"Ptr", "uintptr", queryTag("ptr"), reasonUintptr},
		{"C128", "complex128", queryTag("c128"), reasonComplex},
		{"Err", "error", queryTag("err"), reasonInterface},
		{"Stamped", "Stamp", queryTag("stamped"), reasonStruct},
		{"Ptrs", "[]uintptr", pathTag("ptrs"), reasonPathSlice},
		{"Decs", "[]decimal.Decimal", pathTag("decs"), reasonPathSlice},
		// Issue 114: an Instantiation is substituted, so the binding rule
		// applies to the struct Box[int] is.
		{"Boxed", "Box[int]", queryTag("boxed"), reasonStruct},
	}
	extra := "\tDec decimal.Decimal `query:\"dec\"`\n\tQDecs []decimal.Decimal `query:\"qDecs\"`\n" +
		"\tPDec *decimal.Decimal `query:\"pDec\"`\n\tGoneP Gone[int] `query:\"gone\"`\n"
	ws := analyzeBindRows(t, rows, extra)
	for _, r := range rows {
		got := warningsAbout(ws, r.field)
		if assert.Len(t, got, 1, r.field) {
			assert.Contains(t, got[0], "which go-bricks cannot bind ("+r.reason+")", r.field)
		}
	}
	for field, want := range map[string]string{
		"Dec":   "decimal.Decimal resolves to no schema",
		"QDecs": "decimal.Decimal resolves to no schema",
		"PDec":  "decimal.Decimal resolves to no schema",
		"GoneP": "Gone[int] is a generic type instantiation",
	} {
		got := warningsAbout(ws, field)
		if assert.Len(t, got, 1, field) {
			assert.Contains(t, got[0], want, field)
			assert.NotContains(t, got[0], "go-bricks cannot bind", field)
		}
	}
	assert.Len(t, ws, len(rows)+4, "%v", ws)
}

// TestUnbindableParamScope pins what raises no binding warning (nor any
// other): a bindable parameter promoted from a value or pointer embed, and a
// body field of an unbindable type.
func TestUnbindableParamScope(t *testing.T) {
	ws := analyzeBindRows(t, nil, "\tBody map[string]int `json:\"body\"`\n")
	assert.Empty(t, ws)
}

// TestUnbindableParamAfterNestedRegistration pins that the binding warning
// is a field's one warning whichever route reaches the request struct first.
// When another route's response holds the struct as a field and registers it
// first, the uintptr and schema fallback warnings its fields raise there are
// replaced in place once a route takes it as its request, so both route
// orders yield the same warnings.
func TestUnbindableParamAfterNestedRegistration(t *testing.T) {
	var got [2][]string
	for i, order := range [2][2]string{{"a", "b"}, {"b", "a"}} {
		a, _ := analyzeProjectRoutes(t, map[string]string{
			"go.mod":       resolveGoMod,
			"mod/types.go": "package mod\n\nimport \"time\"\n\ntype Stamp time.Time\n",
			"mod/module.go": resolveModuleHead + `
type Req struct {
	Ptr     uintptr ` + "`query:\"ptr\"`" + `
	Stamped Stamp   ` + "`query:\"stamped\"`" + `
	Ints    []int   ` + "`query:\"ints\"`" + `
}

type Resp struct {
	R Req ` + "`json:\"r\"`" + `
}

func (m *Module) a(ctx server.HandlerContext) (server.Result[Resp], server.IAPIError) { return server.Result[Resp]{}, nil }
func (m *Module) b(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/` + order[0] + `", m.` + order[0] + `)
	server.GET(hr, r, "/` + order[1] + `", m.` + order[1] + `)
}
`,
		})
		got[i] = a.Warnings()
	}
	reasons := []string{reasonUintptr, reasonStruct, reasonSliceElem}
	require.Len(t, got[0], len(reasons), "%v", got[0])
	for i, field := range []string{"Ptr", "Stamped", "Ints"} {
		assert.Contains(t, got[0][i], "field "+field+" at ")
		assert.Contains(t, got[0][i], "go-bricks cannot bind ("+reasons[i]+")")
	}
	assert.Equal(t, got[0], got[1])
}

// TestUnbindableParamTaggedEmbed pins that a tagged embed, which go-bricks
// binds as one field named for its type, is judged like a named field: a
// struct with no UnmarshalText cannot bind, behind a pointer or not, and
// neither can an embed of an unexported type.
func TestUnbindableParamTaggedEmbed(t *testing.T) {
	extra := "\tuuid.UUID `query:\"id\"`\n\tHashD `query:\"raw\"`\n\tScope `query:\"scope\"`\n\t*Cents `header:\"X-Cents\"`\n" +
		"\t*Address `query:\"addr\"`\n\tStamp `query:\"stamp\"`\n\tkey `query:\"key\"`\n"
	ws := analyzeBindRows(t, nil, extra)
	require.Len(t, ws, 4, "%v", ws)
	for i, want := range [][2]string{
		{"HashD", reasonArray}, {"Address", reasonStruct}, {"Stamp", reasonStruct}, {"key", reasonUnexported},
	} {
		assert.Contains(t, ws[i], "field "+want[0]+" at ")
		assert.Contains(t, ws[i], "which go-bricks cannot bind ("+want[1]+")")
	}
}

// TestUnbindableParamMarshalerRequest pins that a struct Marshaler request
// (#111), whose parameters are read without registering it, is checked
// too, with the binding warning as a field's one warning.
func TestUnbindableParamMarshalerRequest(t *testing.T) {
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod": resolveGoMod,
		"mod/module.go": resolveModuleHead + `
type Cmd struct {
	Ptr  uintptr ` + "`query:\"ptr\"`" + `
	Name string  ` + "`query:\"name\"`" + `
	Body string  ` + "`json:\"body\"`" + `
}

func (c *Cmd) UnmarshalJSON(b []byte) error { return nil }

func (m *Module) a(req Cmd, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.POST(hr, r, "/a", m.a)
}
`,
	})
	ws := a.Warnings()
	require.Len(t, ws, 2, "%v", ws)
	assert.Contains(t, ws[0], "field Ptr at ")
	assert.Contains(t, ws[0], "go-bricks cannot bind ("+reasonUintptr+")")
	assert.Contains(t, ws[1], "request type Cmd: Cmd has its own UnmarshalJSON method")
}

// TestWellKnownBinderKinds pins issue 121's table of well-known type names
// and their binder kinds: every row is a well-known name, math/big's three
// structs included, and a pointer to one is judged by what it points to.
func TestWellKnownBinderKinds(t *testing.T) {
	assert.Equal(t, map[string]binderKind{
		models.WellKnownTimeTime:      kindTime,
		models.WellKnownJSONNumber:    kindString,
		models.WellKnownUUID:          kindArray,
		models.WellKnownRawMessage:    kindByteSlice,
		models.WellKnownNetIP:         kindByteSlice,
		models.WellKnownNetipAddr:     kindStruct,
		models.WellKnownNetipPrefix:   kindStruct,
		models.WellKnownNetipAddrPort: kindStruct,
		models.WellKnownBigInt:        kindStruct,
		models.WellKnownBigFloat:      kindStruct,
		models.WellKnownBigRat:        kindStruct,
	}, wellKnownBinderKinds)
	for name := range wellKnownBinderKinds {
		assert.True(t, models.WellKnownTypeNames[name], "%s is well-known", name)
	}
	for _, name := range bigTypes {
		leaf := models.TypeShape{Kind: models.ShapeNamed, Name: name}
		reason, known := paramBindReason(&models.TypeShape{Kind: models.ShapePointer, Elem: &leaf}, paramTypeQuery, fieldFallback{})
		assert.True(t, known, name)
		assert.Equal(t, reasonStruct, reason, name)
	}
}

// TestParamBindReasonEdges pins the classifier's rows no source position
// reaches end to end: a build-tagged scalar's kind, a defined type over a
// well-known type by fallback detail, and the shapes that get no verdict.
func TestParamBindReasonEdges(t *testing.T) {
	str := models.TypeShape{Kind: models.ShapeKindOnly, Name: goTypeString}
	integer := models.TypeShape{Kind: models.ShapeKindOnly, Name: kindInteger}
	named := models.TypeShape{Kind: models.ShapeNamed, Name: "D"}
	over := func(detail string) fieldFallback {
		return fieldFallback{kind: fallbackDefinedOverQualified, typeName: "D", detail: detail}
	}
	cases := []struct {
		name   string
		s      models.TypeShape
		fb     fieldFallback
		reason string
		known  bool
	}{
		{"kind-only string", str, fieldFallback{}, "", true},
		{"kind-only integer", integer, fieldFallback{}, "", true},
		{"slice of kind-only string", models.TypeShape{Kind: models.ShapeSlice, Elem: &str}, fieldFallback{}, "", true},
		{"slice of kind-only integer", models.TypeShape{Kind: models.ShapeSlice, Elem: &integer}, fieldFallback{}, reasonSliceElem, true},
		{"defined over time.Time", named, over(models.WellKnownTimeTime), reasonStruct, true},
		{"defined over uuid.UUID", named, over(models.WellKnownUUID), reasonArray, true},
		{"defined over netip.Prefix", named, over(models.WellKnownNetipPrefix), reasonStruct, true},
		{"defined over decimal.Decimal", named, over("decimal.Decimal"), "", false},
		// A well-known spelling whose resolution noted it unresolvable is
		// judged by what the analyzer resolved, not by its spelling.
		{"well-known spelling noted unresolvable", models.TypeShape{Kind: models.ShapeNamed, Name: models.WellKnownUUID},
			fieldFallback{kind: fallbackUnresolvable, typeName: models.WellKnownUUID}, "", false},
		{"declarations disagree", named, fieldFallback{kind: fallbackDeclsDisagree, typeName: "D"}, "", false},
		{"recursion cut", models.TypeShape{Kind: models.ShapeRecursive, Name: "T"}, fieldFallback{kind: fallbackRecursive}, "", false},
		{"slice of a recursion cut", models.TypeShape{Kind: models.ShapeSlice, Elem: &models.TypeShape{Kind: models.ShapeRecursive, Name: "T"}},
			fieldFallback{kind: fallbackRecursive}, "", false},
		{"text leaf", models.TypeShape{Kind: models.ShapeText, Name: "T"}, fieldFallback{}, "", false},
		{"pointer without element", models.TypeShape{Kind: models.ShapePointer}, fieldFallback{}, "", false},
		{"slice without element", models.TypeShape{Kind: models.ShapeSlice}, fieldFallback{}, "", false},
		{"unknown builtin", models.TypeShape{Kind: models.ShapePrimitive, Name: "T"}, fieldFallback{}, "", false},
		{"zero shape", models.TypeShape{}, fieldFallback{}, reasonFuncOrChan, true},
	}
	for _, c := range cases {
		reason, known := paramBindReason(&c.s, paramTypeQuery, c.fb)
		assert.Equal(t, c.reason, reason, c.name)
		assert.Equal(t, c.known, known, c.name)
	}
}

// TestTextParamSchemas pins what a parameter bound through UnmarshalText is
// documented as: a string, registering nothing it is made of, unless it is a
// well-known type, which keeps its own schema's leaf.
func TestTextParamSchemas(t *testing.T) {
	decls := `
type Joined []Part

type Part struct{ N int }

func (j *Joined) UnmarshalText(b []byte) error { return nil }

type Amount struct{ P Part }

func (a *Amount) UnmarshalText(b []byte) error { return nil }

type Decs []decimal.Decimal

func (d *Decs) UnmarshalText(b []byte) error { return nil }

type GReq[T any] struct {
	V T ` + "`query:\"v\"`" + `
}

type Req struct {
	J Joined     ` + "`query:\"j\"`" + `
	A *Amount    ` + "`param:\"a\"`" + `
	B big.Int    ` + "`query:\"b\"`" + `
	U *uuid.UUID ` + "`query:\"u\"`" + `
	D Decs       ` + "`param:\"d\"`" + `
}

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }
func (m *Module) g(req GReq[Amount], ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/a/:a/:d", m.a)
	server.GET(hr, r, "/g", m.g)
}
`
	a, _ := analyzeProjectRoutes(t, map[string]string{"go.mod": resolveGoMod, "mod/module.go": bindModuleHead + decls})
	assert.Empty(t, a.Warnings())
	assert.Equal(t, map[string]string{"J": "text:", "A": "text:", "B": "*big.Int", "U": "*uuid.UUID", "D": "text:"}, renders(t, a.typeRegistry["Req"]))
	generic := 0
	for name, ti := range a.typeRegistry {
		assert.NotContains(t, []string{"Joined", "Part", "Amount"}, name)
		if strings.HasPrefix(name, "GReq") {
			generic++
			assert.Equal(t, map[string]string{"V": "text:"}, renders(t, ti))
		}
	}
	assert.Equal(t, 1, generic, "GReq[Amount] is registered")
}

// TestTextParamShadowedBuiltins pins that a method counts as UnmarshalText
// only in Go's own byte and error: in a package declaring another type of
// either name the signature is another one, so the parameter cannot bind,
// whether the type declares the method or an embedded interface promotes it.
// An alias of the builtin is the builtin.
func TestTextParamShadowedBuiltins(t *testing.T) {
	for _, tt := range []struct {
		decl  string
		binds bool
	}{
		{"", true},
		{"type (\n\tbyte = a0\n\ta0 = a1\n\ta1 = a2\n\ta2 = a3\n\ta3 = a4\n\ta4 = a5\n\ta5 = a6\n\ta6 = a7\n\ta7 = a8\n\ta8 = uint8\n)", true},
		{"type byte = narrow", true}, // narrow is a uint8 alias in one of its build-tagged files
		{"type byte = uint8", true},
		{"type (\n\tbyte = octet\n\toctet = uint8\n)", true},
		{"import \"github.com/example/app/compat\"\n\ntype byte = compat.Octet", true},
		{"import \"github.com/example/app/compat\"\n\ntype error = compat.Failure", true},
		{"import \"github.com/example/app/compat\"\n\ntype byte = compat.Wide", false},
		{"import \"example.com/elsewhere\"\n\ntype byte = elsewhere.Octet", true},
		{"type byte uint16", false},
		{"type byte = uint16", false},
		{"type byte = struct{}", false},
		{"type error interface{ Code() int }", false},
	} {
		t.Run(tt.decl, func(t *testing.T) {
			a, _ := analyzeProjectRoutes(t, map[string]string{
				"go.mod":           resolveGoMod,
				"mod/types.go":     "package mod\n\n" + tt.decl + "\n",
				"mod/narrow_a.go":  "//go:build windows\n\npackage mod\n\ntype narrow = uint16\n",
				"mod/narrow_b.go":  "//go:build !windows\n\npackage mod\n\ntype narrow = uint8\n",
				"compat/compat.go": "package compat\n\ntype (\n\tOctet = uint8\n\tFailure = error\n\tWide uint16\n)\n",
				"mod/module.go": resolveModuleHead + `
type Direct struct{ N int }

func (d *Direct) UnmarshalText(p []byte) error { return nil }

type Texter interface{ UnmarshalText(p []byte) error }

type Embeds struct{ Texter }

type Req struct {
	D Direct ` + "`query:\"d\"`" + `
	E Embeds ` + "`query:\"e\"`" + `
}

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/a", m.a)
}
`,
			})
			if tt.binds {
				assert.Empty(t, a.Warnings())
				return
			}
			require.Len(t, a.Warnings(), 2)
			for _, w := range a.Warnings() {
				assert.Contains(t, w, "which go-bricks cannot bind ("+reasonStruct+")")
			}
		})
	}
}

// TestTextParamThroughPointerNames pins that a parameter whose type is a name
// for a pointer binds as what it points to does, while a defined type over a
// type with UnmarshalText, which drops the method, does not, and neither does
// an alias cycle, invalid Go that still parses.
func TestTextParamThroughPointerNames(t *testing.T) {
	decls := `
type Hash [4]byte

func (h *Hash) UnmarshalText(p []byte) error { return nil }

type (
	Alias   = *Hash
	Chain   = Alias
	Defined *Hash
	Dropped Hash
	Plain   = *Dropped
	Loop    = *Loop
)

type Req struct {
	A Alias   ` + "`query:\"a\"`" + `
	C Chain   ` + "`param:\"c\"`" + `
	D Defined ` + "`header:\"d\"`" + `
	X Dropped ` + "`query:\"x\"`" + `
	P Plain   ` + "`query:\"p\"`" + `
	L Loop    ` + "`query:\"l\"`" + `
}

func (m *Module) a(req Req, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/a/:c", m.a)
}
`
	a, _ := analyzeProjectRoutes(t, map[string]string{"go.mod": resolveGoMod, "mod/module.go": resolveModuleHead + decls})
	got := renders(t, a.typeRegistry["Req"])
	for _, name := range []string{"A", "C", "D"} {
		assert.Equal(t, "text:", got[name], name)
	}
	unbindable := 0
	for _, w := range a.Warnings() {
		if strings.Contains(w, "which go-bricks cannot bind") {
			unbindable++
			assert.Contains(t, w, reasonArray)
		}
	}
	assert.Equal(t, 2, unbindable, "X and P: %v", a.Warnings())
}

// TestTextParamTypeArgument pins that a generic request's parameter is judged
// by its type argument, not by a package type named like the type parameter.
func TestTextParamTypeArgument(t *testing.T) {
	for _, tt := range []struct {
		req   string
		binds bool
	}{
		{"GReq[Bad]", false}, {"GReq[T]", true},
		{"GReq[Same[Bad]]", false}, {"GReq[Same[T]]", true},
		{"GReq[Ptr[Bad]]", false}, {"GReq[Ptr[T]]", true},
		{"GReq[Box[Bad]]", true},
		{"BadAlias", false}, {"GoodAlias", true},
	} {
		t.Run(tt.req, func(t *testing.T) {
			a, _ := analyzeProjectRoutes(t, map[string]string{"go.mod": resolveGoMod, "mod/module.go": resolveModuleHead + `
type T struct{ N int }

func (t *T) UnmarshalText(p []byte) error { return nil }

type Bad struct{ N int }

type Same[T any] = T

type Ptr[T any] *T

type Box[T any] struct{ V T }

func (b *Box[T]) UnmarshalText(p []byte) error { return nil }

type BadAlias struct {
	V Same[Bad] ` + "`query:\"v\"`" + `
}

type GoodAlias struct {
	V Same[T] ` + "`query:\"v\"`" + `
}

type GReq[T any] struct {
	V T ` + "`query:\"v\"`" + `
}

func (m *Module) a(req ` + tt.req + `, ctx server.HandlerContext) (server.Result[int], server.IAPIError) { return server.Result[int]{}, nil }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/a", m.a)
}
`})
			if tt.binds {
				assert.Empty(t, a.Warnings())
				return
			}
			require.Len(t, a.Warnings(), 1)
			assert.Contains(t, a.Warnings()[0], "which go-bricks cannot bind ("+reasonStruct+")")
		})
	}
}

// TestUnroutedPathParamWarns pins the warning for a path parameter the route's
// path does not name: once per route, and never for a route that names it, a
// group prefix included.
func TestUnroutedPathParamWarns(t *testing.T) {
	src := bindModule("\tID int `param:\"id\"`\n\tQ string `query:\"q\"`\n")
	src = strings.NewReplacer(`"/a"`, `"/a/:userId"`, `server.GET(hr, r, "/b"`, `server.GET(hr, r.Group("/u/:id"), "/b"`).Replace(src)
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod":        resolveGoMod,
		"mod/types.go":  bindDecls,
		"mod/module.go": src,
	})
	ws := a.Warnings()
	require.Len(t, ws, 1)
	assert.Regexp(t, `^route GET /a/:userId at \S+ has no path parameter "id", which field ID of its request is tagged with`, ws[0])
}

// TestWildcardPathParamWarns pins the wording for param:"*": go-bricks binds it
// on a wildcard path, and the spec cannot say so.
func TestWildcardPathParamWarns(t *testing.T) {
	src := strings.Replace(bindModule("\tRest string `param:\"*\"`\n"), `"/a"`, `"/a/*"`, 1)
	a, _ := analyzeProjectRoutes(t, map[string]string{
		"go.mod":        resolveGoMod,
		"mod/types.go":  bindDecls,
		"mod/module.go": src,
	})
	ws := a.Warnings()
	require.Len(t, ws, 2)
	assert.Regexp(t, `^route GET /a/\* at \S+ binds its wildcard to field Rest of its request`, ws[0])
	assert.Regexp(t, `^route GET /b at \S+ has no path parameter "\*"`, ws[1])
}
