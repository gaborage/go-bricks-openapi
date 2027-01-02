package spectest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"
)

// fuzzFieldTypes are the types the fuzzed struct tag lands on, chosen so that
// every schema shape (scalar, string format, array, map, $ref) meets it.
var fuzzFieldTypes = []string{
	"string", "int8", "int64", "uint64", "float64", "bool", "*string",
	"[]string", "[]int", "map[string]int", "[2]string", "Child", "[]Child",
	"time.Time", "[]byte", "any",
}

// unjudgedPath matches a literal brace, which an OpenAPI path cannot escape, and
// a parameter name holding ":" or "*", which kin-openapi reads as the {name:x}
// and {name*} patterns of its own routers.
var unjudgedPath = regexp.MustCompile(`[{}]|:[^/]*[:*]`)

// fuzzModuleSource is a module with one POST route: path, the comment line
// above the registration and the tag of one field of the request and response
// come from the fuzzer.
func fuzzModuleSource(fieldType, tag, path, directive string) string {
	return fmt.Sprintf(`package fuzzed

import (
	"time"

	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
)

var _ time.Time

type Module struct{}

func (m *Module) Name() string                    { return "fuzzed" }
func (m *Module) Init(deps *app.ModuleDeps) error { return nil }
func (m *Module) Shutdown() error                 { return nil }

type Child struct {
	N int `+"`json:\"n\"`"+`
}

type Payload struct {
	F %s %s
	Z int `+"`json:\"z\"`"+`
}

func (m *Module) post(req Payload, ctx server.HandlerContext) (server.Result[Payload], server.IAPIError) {
	return server.Result[Payload]{}, nil
}

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	//openapi:%s
	server.POST(hr, r, %s, m.post)
}
`, fieldType, strconv.Quote(tag), directive, strconv.Quote(path))
}

// writeFuzzModule writes src as the one file of a new project and returns its root.
func writeFuzzModule(t testing.TB, src string) string {
	t.Helper()
	dir := t.TempDir()
	goMod := "module github.com/example/fuzzed\n\ngo 1.25\n\nrequire github.com/gaborage/go-bricks v0.53.0\n"
	for name, content := range map[string]string{"go.mod": goMod, "module.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// FuzzGenerateEmitsAValidSpec runs the whole pipeline over a module whose
// struct tag, route path and directive are arbitrary text: every spec written
// without an error is valid OpenAPI, and a second run writes the same bytes.
func FuzzGenerateEmitsAValidSpec(f *testing.F) {
	for i, seed := range []struct{ tag, path, directive string }{
		{`json:"f" validate:"required,min=1,max=9"`, "/things", "public"},
		{`json:"f,omitempty" validate:"oneof=a b" example:"a"`, "/things/:id", "errors 404,409"},
		{`param:"id"`, "/things/:id", "meta Child"},
		{`query:"q" validate:"gte=-1,lt=1e3" doc:"d: #x"`, "things/", "schema string decimal"},
		{`header:"X-Trace" validate:"uuid"`, "/a/:b/*", "errors 404 // why"},
		{`json:"f" validate:"min=1,dive,max=3"`, "", "unknown"},
		{`json:"-"`, "//a//", ""},
		{`json:"f,string" example:"5" validate:"len=2"`, "/é/x", "errors\t404"},
		{`json:"f" validate:"datetime=2006-01-02" example:"2026-01-02"`, "/a:b", "public x"},
		{`json:"f";validate:"c"`, "/:a/a", "errors 999"},
	} {
		f.Add(uint8(i), seed.tag, seed.path, seed.directive)
	}
	requireBaselineSpec(f)
	f.Fuzz(func(t *testing.T, typeIndex uint8, tag, path, directive string) {
		if strings.ContainsAny(directive, "\r\n") {
			t.Skip("a directive is one comment line")
		}
		if !utf8.ValidString(path) || unjudgedPath.MatchString(path) {
			t.Skip("a path with no OpenAPI spelling the validator can judge")
		}
		fieldType := fuzzFieldTypes[int(typeIndex)%len(fuzzFieldTypes)]
		requireValidRepeatableSpec(t, fuzzModuleSource(fieldType, tag, path, directive))
	})
}

// requireBaselineSpec fails when a plain module gives no spec for its route. A
// fuzzed input may be refused, so without this a module that never loads would
// pass every input.
func requireBaselineSpec(f *testing.F) {
	f.Helper()
	dir := writeFuzzModule(f, fuzzModuleSource("string", `json:"f"`, "/things", "public"))
	if spec, err := Generate(f.Context(), dir); err != nil || !strings.Contains(spec, "/things:") {
		f.Fatalf("the baseline module gives no spec for its route (%v):\n%s", err, spec)
	}
}

// requireValidRepeatableSpec fails when the module src gives an invalid spec, or
// a second run gives another one. A refused module passes.
func requireValidRepeatableSpec(t *testing.T, src string) {
	t.Helper()
	dir := writeFuzzModule(t, src)
	spec, err := Generate(t.Context(), dir)
	if err != nil {
		return
	}
	if err := validateWithoutExamples(t, spec); err != nil {
		t.Fatalf("invalid spec: %v\n%s\nfrom:\n%s", err, spec, src)
	}
	again, err := Generate(t.Context(), dir)
	if err != nil || again != spec {
		t.Fatalf("the second run differs (%v), from:\n%s", err, src)
	}
}

// validateWithoutExamples is Validate less the examples: a kept example may
// break a length, enum or pattern keyword (an accepted limit, CLAUDE.md), and
// validation stops at its first error, so one would hide any error behind it.
func validateWithoutExamples(t *testing.T, spec string) error {
	t.Helper()
	loader := openapi3.NewLoader()
	loader.Context = t.Context()
	doc, err := loader.LoadFromData([]byte(spec))
	if err != nil {
		return err
	}
	return doc.Validate(t.Context(), openapi3.DisableExamplesValidation())
}
