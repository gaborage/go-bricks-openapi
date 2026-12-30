package analyzer

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handlerPreamble is the file header every success-status fixture body is
// wrapped in: a handler whose signature matches the framework's shape. The
// source is only parsed, never type-checked, so the unresolved Req/Resp names
// and the unused net/http import are fine.
const handlerPreamble = `package mod

import (
	"net/http"

	"github.com/gaborage/go-bricks/server"
)

func handle(req Req, ctx server.HandlerContext) (server.Result[Resp], server.IAPIError) {
`

// statusForSource parses a whole file and runs extractSuccessStatus over its
// first function declaration under the given server import aliases.
func statusForSource(t *testing.T, src string, aliases map[string]struct{}) int {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "handler.go", src, parser.ParseComments)
	require.NoError(t, err)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			status, _ := New(t.TempDir()).extractSuccessStatus(fn, aliases)
			return status
		}
	}
	require.Fail(t, "source declares no function")
	return 0
}

// statusForHandlerBody wraps a handler body in the standard preamble and
// resolves its success status with no explicit import aliases (the literal
// "server" qualifier).
func statusForHandlerBody(t *testing.T, body string) int {
	t.Helper()
	return statusForSource(t, handlerPreamble+body+"\n}\n", nil)
}

// TestExtractSuccessStatusDirectReturn locks the pre-existing behaviour: a
// return whose first result is the constructor call itself.
func TestExtractSuccessStatusDirectReturn(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"accepted", "\treturn server.Accepted(req), nil", 202},
		{"created", "\treturn server.Created(req), nil", 201},
		{"no_content", "\treturn server.NoContent(), nil", 204},
		{"new_result_const", "\treturn server.NewResult(http.StatusAccepted, req), nil", 202},
		{"new_result_literal", "\treturn server.NewResult(201, req), nil", 201},
		{"unrecognized", "\treturn buildIt(req), nil", 0},
		{"bare_return", "\treturn", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusBoundToConstructor covers a returned identifier that
// was bound to a recognised constructor earlier in the same body — the defect
// this change fixes (issue #67).
func TestExtractSuccessStatusBoundToConstructor(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			"define",
			"\tres := server.Created(req)\n\treturn res, nil",
			201,
		},
		{
			"define_then_mutated_headers",
			"\tres := server.Accepted(req)\n\tres.Headers = http.Header{}\n\treturn res, nil",
			202,
		},
		{
			"var_decl",
			"\tvar res = server.Accepted(req)\n\treturn res, nil",
			202,
		},
		{
			"new_result",
			"\tres := server.NewResult(http.StatusAccepted, req)\n\treturn res, nil",
			202,
		},
		{
			// A const declaration and a value-less var spec are both skipped; the
			// `var res = ...` binding between them still resolves.
			"var_block_with_noise",
			"\tconst c = 1\n\tvar res = server.Accepted(req)\n\tvar unused server.Result[Resp]\n\t_ = unused\n\treturn res, nil",
			202,
		},
		{
			// A compound assignment is not a binding, so the `:=` above still stands.
			"compound_assignment_is_not_a_binding",
			"\tres := server.Created(req)\n\tcount := 0\n\tcount += 1\n\t_ = count\n\treturn res, nil",
			201,
		},
		{
			"non_server_call",
			"\tres := buildIt(req)\n\treturn res, nil",
			0,
		},
		{
			"unbound_ident",
			"\treturn res, nil",
			0,
		},
		{
			"multi_value_binding",
			"\tres, err := build(req)\n\treturn res, err",
			0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusCompositeLiteral covers a result built by hand. A
// literal without a Status key is an explicit 200 (the framework's own zero
// behaviour), distinguishable in-process from the 0 "unknown" fallback even
// though both emit "200".
func TestExtractSuccessStatusCompositeLiteral(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			"no_status_key",
			"\tres := server.Result[Resp]{Data: req}\n\treturn res, nil",
			200,
		},
		{
			"status_key_const",
			"\tres := server.Result[Resp]{Status: http.StatusCreated, Data: req}\n\treturn res, nil",
			201,
		},
		{
			"status_key_literal",
			"\tres := server.Result[Resp]{Status: 202, Data: req}\n\treturn res, nil",
			202,
		},
		{
			"status_key_unresolvable",
			"\tres := server.Result[Resp]{Status: code, Data: req}\n\treturn res, nil",
			0,
		},
		{
			"result_with_meta",
			"\tres := server.ResultWithMeta[Resp]{Status: http.StatusCreated}\n\treturn res, nil",
			201,
		},
		{
			// Defensive: a multi-type-argument generic parses as *ast.IndexListExpr,
			// the sibling of the single-argument *ast.IndexExpr.
			"multi_type_argument_generic",
			"\tres := server.ResultWithMeta[Resp, Meta]{Status: http.StatusCreated}\n\treturn res, nil",
			201,
		},
		{
			"positional_literal",
			"\tres := server.Result[Resp]{req}\n\treturn res, nil",
			200,
		},
		{
			"non_server_literal",
			"\tres := Envelope[Resp]{Status: http.StatusCreated}\n\treturn res, nil",
			0,
		},
		{
			// NoContentResult has no Status field; it is 204 by construction, the
			// same as server.NoContent().
			"no_content_result_literal",
			"\tres := server.NoContentResult{}\n\treturn res, nil",
			204,
		},
		{
			"non_server_no_content_literal",
			"\tres := NoContentResult{}\n\treturn res, nil",
			0,
		},
		{
			// A doubly-qualified type is not a package-level server reference.
			"nested_selector_no_content_literal",
			"\tres := pkg.server.NoContentResult{}\n\treturn res, nil",
			0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusFieldWrite covers a later `<ident>.Status = ...`
// write, which overrides the status implied by the binding.
func TestExtractSuccessStatusFieldWrite(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			"literal_then_write",
			"\tres := server.Result[Resp]{Data: req}\n\tres.Status = http.StatusCreated\n\treturn res, nil",
			201,
		},
		{
			"constructor_then_write",
			"\tres := server.Created(req)\n\tres.Status = http.StatusAccepted\n\treturn res, nil",
			202,
		},
		{
			"last_write_wins",
			"\tres := server.Result[Resp]{Data: req}\n\tres.Status = 201\n\tres.Status = 202\n\treturn res, nil",
			202,
		},
		{
			"unresolvable_write_clears_status",
			"\tres := server.Created(req)\n\tres.Status = code\n\treturn res, nil",
			0,
		},
		{
			"write_to_other_field_ignored",
			"\tres := server.Created(req)\n\tres.Data = req\n\treturn res, nil",
			201,
		},
		{
			"write_to_unbound_ident_ignored",
			"\tother.Status = 202\n\tres := server.Created(req)\n\treturn res, nil",
			201,
		},
		{
			"write_through_nested_selector_ignored",
			"\tres := server.Created(req)\n\tm.res.Status = 202\n\treturn res, nil",
			201,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusControlFlowDependent pins the conservative fallback
// for control-flow-dependent bindings and writes: only assignments that are
// statements of the handler body's own statement list are honoured. A write or
// binding nested in an if/for/switch body may or may not execute, so documenting
// its status would be a guess — the binding is invalidated instead.
func TestExtractSuccessStatusControlFlowDependent(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			"conditional_status_write",
			"\tres := server.Accepted(req)\n\tif req.Name == \"\" {\n\t\tres.Status = http.StatusCreated\n\t}\n\treturn res, nil",
			0,
		},
		{
			// The branch declares a variable of its own, not the returned one.
			"conditional_binding",
			"\tif req.Name == \"\" {\n\t\tres := server.Created(req)\n\t\t_ = res\n\t}\n\tres := server.Accepted(req)\n\treturn res, nil",
			202,
		},
		{
			"status_write_inside_loop",
			"\tres := server.Accepted(req)\n\tfor range req.Items {\n\t\tres.Status = 201\n\t}\n\treturn res, nil",
			0,
		},
		{
			"status_write_inside_switch_case",
			"\tres := server.Accepted(req)\n\tswitch req.Name {\n\tcase \"\":\n\t\tres.Status = 201\n\t}\n\treturn res, nil",
			0,
		},
		{
			"multi_value_reassignment_invalidates",
			"\tres := server.Accepted(req)\n\tres, err = build(req)\n\treturn res, err",
			0,
		},
		{
			// Top-level binding plus top-level write still resolves — the guard must
			// not swallow the unconditional shape this feature exists for.
			"top_level_binding_and_write",
			"\tres := server.Accepted(req)\n\tres.Status = http.StatusCreated\n\treturn res, nil",
			201,
		},
		{
			// A nested const declaration is not a binding and must not invalidate.
			"nested_const_decl_survives",
			"\tres := server.Accepted(req)\n\tif req.Name == \"\" {\n\t\tconst c = 1\n\t\t_ = c\n\t}\n\treturn res, nil",
			202,
		},
		{
			// A conditional write to a field other than Status cannot change the
			// status, so the binding survives.
			"conditional_header_write_survives",
			"\tres := server.Accepted(req)\n\tif req.Name == \"\" {\n\t\tres.Headers = http.Header{}\n\t}\n\treturn res, nil",
			202,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusAmbiguousBinding pins the conservative fallback: an
// identifier bound more than once yields 0 and the generator's default 200. No
// branch-sensitive flow analysis is attempted.
func TestExtractSuccessStatusAmbiguousBinding(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{
			"reassigned_in_branch",
			"\tres := server.Created(req)\n\tif req.Name == \"\" {\n\t\tres = server.Accepted(req)\n\t}\n\treturn res, nil",
			0,
		},
		{
			// Two variables sharing a name: the last return's is unambiguous.
			"defined_twice_in_branches",
			"\tif req.Name == \"\" {\n\t\tres := server.Created(req)\n\t\treturn res, nil\n\t}\n\tres := server.Accepted(req)\n\treturn res, nil",
			202,
		},
		{
			"status_write_after_ambiguity_ignored",
			"\tres := server.Created(req)\n\tres = server.Accepted(req)\n\tres.Status = 201\n\treturn res, nil",
			0,
		},
		{
			"blank_identifier_binding",
			"\t_ = server.Created(req)\n\t_ = server.Accepted(req)\n\treturn server.Accepted(req), nil",
			202,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusShadowedResult pins that a binding belongs to a
// declaration, not to a name (issue 234): a same-named variable of a nested
// block neither invalidates the outer one nor borrows its status, while a plain
// assignment there still targets the outer one.
func TestExtractSuccessStatusShadowedResult(t *testing.T) {
	const branch = "\tres := server.Created(req)\n\tif req.Dry {\n\t\t%s\n\t}\n\treturn res, nil"
	const pointer = "\tres := &server.Result[Resp]{Status: 201}\n\tif req.Dry {\n\t\t%s\n\t}\n\treturn res, nil"
	tests := []struct {
		name string
		body string
		want int
	}{
		{"short_decl", fmt.Sprintf(branch, "res := server.Result[Resp]{}\n\t\t_ = res"), 201},
		{"var_decl", fmt.Sprintf(branch, "var res server.Result[Resp]\n\t\t_ = res"), 201},
		{"multi_value_decl", fmt.Sprintf(branch, "res, err := build(req)\n\t\t_, _ = res, err"), 201},
		{"write_to_shadow", fmt.Sprintf(branch, "res := server.Accepted(req)\n\t\tres.Status = 202\n\t\t_ = res"), 201},
		{"reassigned_shadow", fmt.Sprintf(branch, "res := server.Accepted(req)\n\t\tres = server.Accepted(req)\n\t\t_ = res"), 201},
		{"if_initializer", "\tres := server.Created(req)\n\tif res := check(req); res != nil {\n\t\tlog(res)\n\t}\n\treturn res, nil", 201},
		{"write_before_shadow", fmt.Sprintf(branch, "res.Status = 202\n\t\tres := server.Accepted(req)\n\t\t_ = res"), 0},
		{"assignment_not_shadow", fmt.Sprintf(branch, "res = server.Accepted(req)"), 0},
		{"write_through_address_shadow", fmt.Sprintf(branch, "res := &res\n\t\tres.Status = 202"), 0},
		{"write_through_address_var", fmt.Sprintf(branch, "var p = &(res)\n\t\tp.Status = 202"), 0},
		{"write_through_address_in_a_multi_assign", fmt.Sprintf(branch, "n, p := 1, &res\n\t\tp.Status = 200 + n"), 0},
		{"write_through_address_in_a_slice", fmt.Sprintf(branch, "res := []*server.Result[Resp]{&res}\n\t\tres[0].Status = 202"), 0},
		{"write_through_address_in_a_field", fmt.Sprintf(branch, "res := holder{r: &res}\n\t\tres.r.Status = 202"), 0},
		{"write_through_address_from_a_call", fmt.Sprintf(branch, "res, ok := wrap(&res)\n\t\tres.Status = 202\n\t\t_ = ok"), 0},
		{"write_through_ranged_address", fmt.Sprintf(branch, "for _, res := range []*server.Result[Resp]{&res} {\n\t\t\tres.Status = 202\n\t\t}"), 0},
		{"write_through_address_in_a_map_key", fmt.Sprintf(branch, "res := map[*server.Result[Resp]]bool{&res: true}\n\t\tfor p := range res {\n\t\t\tp.Status = 202\n\t\t}"), 0},
		{"write_through_ranged_map_key", fmt.Sprintf(branch, "for res := range map[*server.Result[Resp]]bool{&res: true} {\n\t\t\tres.Status = 202\n\t\t}"), 0},
		{"write_through_pointer_in_a_map_key", "\tres := &server.Result[Resp]{Status: 201}\n\tif req.Dry {\n\t\tfor res := range map[*server.Result[Resp]]bool{res: true} {" +
			"\n\t\t\tres.Status = 202\n\t\t}\n\t}\n\treturn res, nil", 0},
		{"write_through_received_address", fmt.Sprintf(branch, "ch <- &res\n\t\tres := <-ch\n\t\tres.Status = 202"), 0},
		{"write_through_status_address", fmt.Sprintf(branch, "res := &res.Status\n\t\t*res = 202"), 0},
		{"write_through_address_in_a_selected_call", fmt.Sprintf(branch, "res := wrap(&res).r\n\t\tres.Status = 202"), 0},
		{"address_of_shadow_in_a_slice", fmt.Sprintf(branch, "res := server.Accepted(req)\n\t\tps := []*server.Result[Resp]{&res}\n\t\tps[0].Status = 202"), 201},
		{"address_of_another_field", fmt.Sprintf(branch, "data := &res.Data\n\t\tdata.ID = 1"), 201},
		{"write_through_pointer_in_a_named_map_key", "\tres := &server.Result[Resp]{Status: 201}\n\tfor p := range (keys{res: true}) {\n\t\tp.Status = 202\n\t}\n\treturn res, nil", 0},
		{"field_named_like_the_result_is_read_as_a_key", "\tres := &server.Result[Resp]{Status: 201}\n\tif req.Dry {\n\t\th := holder{res: nil}\n\t\t_ = h\n\t}\n\treturn res, nil", 0},
		{"pointer_read_without_a_copy", "\tres := &server.Result[Resp]{Status: 201}\n\tok, v, d := res != nil, *res, res.Data\n\t_, _, _ = ok, v, d\n\treturn res, nil", 201},
		{"write_through_dereferenced_status_address", fmt.Sprintf(pointer, "res := &(*res).Status\n\t\t*res = 202"), 0},
		{"write_through_dereference", fmt.Sprintf(pointer, "(*res).Status = 202"), 0},
		{"assignment_through_dereference", fmt.Sprintf(pointer, "*res = server.Accepted(req)"), 0},
		{"write_through_inline_address", fmt.Sprintf(branch, "(&res).Status = 202"), 0},
		{"incremented_status", fmt.Sprintf(branch, "res.Status++"), 0},
		{"status_as_a_range_target", fmt.Sprintf(branch, "for _, res.Status = range codes {\n\t\t}"), 0},
		{"range_shadow", fmt.Sprintf(branch, "for _, res := range all {\n\t\t\t_ = res\n\t\t}"), 201},
		{"pointer_in_a_compared_call", fmt.Sprintf(pointer, "ok := reset(res) != nil\n\t\t_ = ok"), 0},
		{"pointer_in_a_condition_call", fmt.Sprintf(pointer, "if reset(res) {\n\t\t\treturn nil, fail\n\t\t}"), 0},
		{"pointer_in_a_discarded_call", fmt.Sprintf(pointer, "_ = reset(res)"), 0},
		{"pointer_in_a_bare_call", fmt.Sprintf(pointer, "reset(res)"), 0},
		{"address_in_a_deferred_call", fmt.Sprintf(branch, "defer reset(&res)"), 0},
		{"value_in_a_call", fmt.Sprintf(branch, "log(res)"), 201},
		{"field_in_a_call", fmt.Sprintf(pointer, "log(res.Data, res.Status)"), 201},
		{"shadow_in_a_call", fmt.Sprintf(branch, "res := &server.Result[Resp]{}\n\t\treset(res)"), 201},
		{"captured_write", fmt.Sprintf(branch, "func() { res.Status = 202 }()"), 0},
		{"captured_address_in_a_call", fmt.Sprintf(branch, "func() { reset(&res) }()"), 0},
		{"closure_local_write", fmt.Sprintf(branch, "func() {\n\t\t\tres := server.Accepted(req)\n\t\t\tres.Status = 202\n\t\t}()"), 201},
		{"closure_parameter_write", fmt.Sprintf(branch, "f := func(res *server.Result[Resp]) { res.Status = 202 }\n\t\t_ = f"), 201},
		{"address_to_blank", fmt.Sprintf(branch, "_ = &res"), 201},
		{"address_of_shadow", fmt.Sprintf(branch, "res := server.Accepted(req)\n\t\tp := &res\n\t\tp.Status = 202"), 201},
		{"copy_of_a_value", fmt.Sprintf(branch, "p := res\n\t\tp.Status = 202\n\t\t_ = p"), 201},
		{"write_through_pointer_copy", "\tres := &server.Result[Resp]{Status: 201}\n\tif req.Dry {\n\t\tres := res\n\t\tres.Status = 202\n\t}\n\treturn res, nil", 0},
		{"pointer_to_blank", "\tres := &server.Result[Resp]{Status: 201}\n\t_ = res\n\treturn res, nil", 201},
		{"assignment_in_a_multi_value_decl", "\tres := server.Created(req)\n\tres, err := build(req)\n\treturn res, err", 0},
		{"returned_shadow_is_not_the_outer", "\tres := server.Created(req)\n\t_ = res\n\t{\n\t\tres := build(req)\n\t\treturn res, nil\n\t}", 0},
		{"returned_address_of_shadow", "\tres := server.Created(req)\n\t_ = res\n\t{\n\t\tres := build(req)\n\t\treturn &res, nil\n\t}", 0},
		{"package_variable", "\tcached = server.Created(req)\n\treturn cached, nil", 201},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusIgnoresClosures verifies bindings and returns inside
// a nested func literal belong to the closure, not the handler.
func TestExtractSuccessStatusIgnoresClosures(t *testing.T) {
	body := "\tgo func() {\n\t\tinner := server.Created(req)\n\t\t_ = inner\n\t}()\n\treturn res, nil"
	assert.Equal(t, 0, statusForHandlerBody(t, body),
		"a binding made inside a closure must not resolve the handler's returned identifier")
}

// TestExtractSuccessStatusHonoursImportAlias verifies the binding path uses the
// same alias resolution as the direct-return path.
func TestExtractSuccessStatusHonoursImportAlias(t *testing.T) {
	src := `package mod

import srv "github.com/gaborage/go-bricks/server"

func handle(req Req, ctx srv.HandlerContext) (srv.Result[Resp], srv.IAPIError) {
	res := srv.Accepted(req)
	return res, nil
}
`
	aliases := map[string]struct{}{"srv": {}}
	assert.Equal(t, 202, statusForSource(t, src, aliases), "aliased server import resolves through the binding")
	assert.Equal(t, 0, statusForSource(t, src, map[string]struct{}{"other": {}}),
		"an unrelated alias set must not match the srv qualifier")
}

// TestExtractSuccessStatusNoBody covers a declaration without a body (an
// assembly or external stub), which must not panic.
func TestExtractSuccessStatusNoBody(t *testing.T) {
	src := "package mod\n\nfunc handle(req Req) (Resp, error)\n"
	assert.Equal(t, 0, statusForSource(t, src, nil))
}

// TestExtractSuccessStatusNotModified pins how a 304 is reported (issue 202):
// beside the status of the other returns in either order, and as the status
// itself only when every other return is recognizably an error's.
func TestExtractSuccessStatusNotModified(t *testing.T) {
	const last = "\treturn server.NewResult(http.StatusNotModified, Resp{}), nil"
	const match = "\tif req.Match {\n\t\treturn server.NewResult(http.StatusNotModified, Resp{}), nil\n\t}\n"
	const check = "\terr := m.check(req)\n"
	tests := []struct {
		name        string
		body        string
		want        int
		notModified bool
	}{
		{"only", "\treturn server.NewResult(http.StatusNotModified, Resp{}), nil", 304, false},
		{"only_literal", "\treturn server.Result[Resp]{Status: 304}, nil", 304, false},
		{"only_bound", "\tres := server.Result[Resp]{}\n\tres.Status = http.StatusNotModified\n\treturn res, nil", 304, false},
		{"only_beside_error_literal", match + "\treturn server.Result[Resp]{}, server.NewNotFoundError(\"item\")", 304, false},
		{"only_beside_nil_and_checked_error", check + "\tif err != nil {\n\t\treturn nil, err\n\t}\n" + last, 304, false},
		{"only_beside_address_and_checked_error", check + "\tif req.Strict && err != nil {\n\t\treturn &server.Result[Resp]{}, err\n\t}\n" + last, 304, false},
		{"beside_converted_checked_error", check + "\tif err != nil {\n\t\treturn nil, toAPIError(err)\n\t}\n" + last, 0, true},
		{"beside_unchecked_error", match + "\tvar err server.IAPIError\n\treturn server.Result[Resp]{Data: Resp{}}, err", 0, true},
		{"beside_error_checked_in_either", check + "\tif err != nil || req.Fresh {\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"beside_error_checked_nil", check + "\tif err == nil {\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"beside_error_reassigned_after_check", check + "\tif err != nil {\n\t\terr = m.retry()\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"only_beside_bound_result_with_an_error", "\tres := server.Result[Resp]{}\n\tif req.Fail {\n\t\treturn res, server.NewNotFoundError(\"item\")\n\t}\n\tres.Status = 304\n\treturn res, nil", 304, false},
		{"only_beside_constructor_with_a_checked_error", check + "\tif err != nil {\n\t\treturn server.Created(Resp{}), err\n\t}\n" + last, 304, false},
		{"beside_bound_result_with_an_unchecked_error", "\tres := server.Result[Resp]{}\n\tif req.Fail {\n\t\treturn res, m.check(req)\n\t}\n\tres.Status = 304\n\treturn res, nil", 200, true},
		{"created_before_bound_result_with_an_error", "\tif req.Ok {\n\t\treturn server.Created(Resp{}), nil\n\t}\n\tres := server.Result[Resp]{}\n\treturn res, server.NewNotFoundError(\"item\")", 201, false},
		{"only_beside_error_with_details", match + "\treturn server.Result[Resp]{}, server.NewNotFoundError(\"item\").WithDetails(\"id\", 1).WithDetails(\"kind\", 2)", 304, false},
		{"only_beside_error_checked_in_its_own_if", "\tif err := m.check(req); err != nil {\n\t\treturn nil, err\n\t}\n" + last, 304, false},
		{"only_beside_error_checked_past_a_closure_with_its_own", check + "\trun(func() {\n\t\terr := m.check(req)\n\t\tlog(err)\n\t})\n\tif err != nil {\n\t\treturn nil, err\n\t}\n" + last, 304, false},
		{"beside_unknown_call_with_details", match + "\treturn nil, m.fail().WithDetails(\"id\", 1)", 0, true},
		{"beside_unknown_value_with_details", match + "\treturn nil, failure.WithDetails(\"id\", 1)", 0, true},
		{"beside_range_variable_named_like_checked_error", check + "\tif err != nil {\n\t\tfor _, err := range errs {\n\t\t\treturn nil, err\n\t\t}\n\t}\n" + last, 0, true},
		{"beside_error_cleared_through_its_address", check + "\tif err != nil {\n\t\tclearError(&err)\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"beside_error_cleared_through_an_earlier_pointer", "\tvar err server.IAPIError = m.check(req)\n\tp := &err\n\tif err != nil {\n\t\t*p = nil\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"beside_error_cleared_by_a_closure", "\tvar err server.IAPIError = m.check(req)\n\treset := func() { err = nil }\n\tif err != nil {\n\t\treset()\n\t\treturn nil, err\n\t}\n" + last, 0, true},
		{"beside_checked_package_variable", "\tif lastError != nil {\n\t\tclearLastError()\n\t\treturn nil, lastError\n\t}\n" + last, 0, true},
		{"beside_error_compared_with_a_shadowed_nil", "\tvar err server.IAPIError\n\tif nil := server.NewNotFoundError(\"sentinel\"); err != nil {\n\t\treturn server.Result[Resp]{}, err\n\t}\n" + last, 0, true},
		{"only_beside_checked_error_before_a_shadowed_nil", check + "\tif err != nil {\n\t\tnil := server.Result[Resp]{}\n\t\treturn nil, err\n\t}\n" + last, 304, false},
		{"status_write_a_goto_can_skip", "\tres := server.NewResult(200, Resp{})\n\tif req.Skip {\n\t\tgoto done\n\t}\n\tres.Status = 304\ndone:\n\treturn res, nil", 0, false},
		{"goto_keeps_a_declared_status", "\tres := server.NewResult(201, Resp{})\n\tif req.Skip {\n\t\tgoto done\n\t}\n\tlog(res)\ndone:\n\treturn res, nil", 201, false},
		{"beside_unchecked_converted_error", match + "\treturn nil, m.validate(req)", 0, true},
		{"beside_earlier_return_of_the_variable", "\tres := server.NewResult(200, Resp{})\n\tif req.Fresh {\n\t\treturn res, nil\n\t}\n\tres.Status = 304\n\treturn res, nil", 200, true},
		{"before_ok", match + "\treturn server.NewResult(http.StatusOK, Resp{}), nil", 200, true},
		{"before_created", match + "\treturn server.Created(Resp{}), nil", 201, true},
		{"after_ok", "\tif req.Fresh {\n\t\treturn server.NewResult(200, Resp{}), nil\n\t}\n\treturn server.NewResult(304, Resp{}), nil", 200, true},
		{"beside_unknown_call", match + "\treturn m.build(req), nil", 0, true},
		{"beside_unknown_variable", match + "\tres, err := m.build(req)\n\treturn res, err", 0, true},
		{"beside_naked_return", match + "\treturn", 0, true},
		{"none", "\treturn server.Created(Resp{}), nil", 201, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "handler.go", handlerPreamble+tt.body+"\n}\n", 0)
			require.NoError(t, err)
			fn, ok := file.Decls[len(file.Decls)-1].(*ast.FuncDecl)
			require.True(t, ok)
			status, notModified := New(t.TempDir()).extractSuccessStatus(fn, nil)
			assert.Equal(t, tt.want, status)
			assert.Equal(t, tt.notModified, notModified)
		})
	}
}

// TestExtractSuccessStatusRejectsNonSuccessCodes pins the success path to the
// 2xx range and 304: a handler returning a 4xx/5xx as a non-error Result is a misuse
// this analyzer does not model as a success response. Stamping it would replace
// the operation's baseline 400 (or an inferred error response of that code)
// with a success entry, since the generator assigns the success entry last.
func TestExtractSuccessStatusRejectsNonSuccessCodes(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"NewResult with an http 4xx constant", "\treturn server.NewResult(http.StatusNotFound, Resp{}), nil"},
		{"NewResult with a 4xx literal", "\treturn server.NewResult(404, Resp{}), nil"},
		{"NewResult with an http 5xx constant", "\treturn server.NewResult(http.StatusServiceUnavailable, Resp{}), nil"},
		{"Result literal with an http 4xx constant", "\treturn server.Result[Resp]{Status: http.StatusConflict}, nil"},
		{"Result literal with a 5xx literal", "\treturn server.Result[Resp]{Status: 503}, nil"},
		{"status write of an http 4xx constant", "\tres := server.Accepted(req)\n\tres.Status = http.StatusGone\n\treturn res, nil"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, 0, statusForHandlerBody(t, tt.body), "non-2xx status -> 0, the generator's 200 default")
		})
	}
}

// TestExtractSuccessStatusShadowedQualifier verifies the success path reads a
// package qualifier the body shadows as the local it names: the constructor
// call and the status constant both stop resolving, and the generator keeps its
// 200 default. A declaration positioned after the call shadows nothing there.
func TestExtractSuccessStatusShadowedQualifier(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"server shadowed by a short declaration", "\tserver := fake()\n\treturn server.Created(req), nil", 0},
		{"http shadowed by a short declaration", "\thttp := fake()\n\treturn server.NewResult(http.StatusCreated, Resp{}), nil", 0},
		{"http shadowed on a Result literal Status field", "\thttp := fake()\n\treturn server.Result[Resp]{Status: http.StatusAccepted}, nil", 0},
		// An unresolvable status write clears the bound status rather than leaving
		// the stale one, so a shadowed write drops to the 200 default.
		{"http shadowed on a status write", "\thttp := fake()\n\tres := server.Created(req)\n\tres.Status = http.StatusAccepted\n\treturn res, nil", 0},
		{"shadow declared after the constructor call", "\tres := server.Created(req)\n\tserver := fake()\n\t_ = server\n\treturn res, nil", 201},
		{"unshadowed control case", "\treturn server.NewResult(http.StatusAccepted, Resp{}), nil", 202},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusShadowParameter verifies a parameter named after the
// server package shadows it for the whole body.
func TestExtractSuccessStatusShadowParameter(t *testing.T) {
	src := `package api

import "github.com/gaborage/go-bricks/server"

func handle(server *fake, ctx Ctx) (Result, Err) {
	return server.Created(nil), nil
}
`
	assert.Equal(t, 0, statusForSource(t, src, nil))
}

// TestExtractSuccessStatusReturnedLiteral covers a Result / ResultWithMeta
// composite literal returned directly (issue 142). The literal counts only when
// the error result is the bare nil identifier: go-bricks ignores the result
// whenever the error is non-nil, so a zero-value literal on an error path must
// not override an earlier success status.
func TestExtractSuccessStatusReturnedLiteral(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"result_status_created", "\treturn server.Result[Resp]{Status: http.StatusCreated, Data: req}, nil", 201},
		{"result_with_meta_status_accepted", "\treturn server.ResultWithMeta[Resp]{Status: http.StatusAccepted}, nil", 202},
		{"no_status_key", "\treturn server.Result[Resp]{Data: req}, nil", 200},
		{"unreadable_status", "\treturn server.Result[Resp]{Status: code}, nil", 0},
		{
			"zero_literal_with_error_constructor_after_created",
			"\tif req.Name != \"\" {\n\t\treturn server.Created(req), nil\n\t}\n\treturn server.Result[Resp]{}, server.NewNotFoundError(\"item\")",
			201,
		},
		{
			"status_literal_with_error_variable_after_created",
			"\tif req.Name != \"\" {\n\t\treturn server.Created(req), nil\n\t}\n\treturn server.Result[Resp]{Status: http.StatusAccepted}, apiErr",
			201,
		},
		{
			"no_status_literal_with_nil_after_created",
			"\tif req.Name == \"new\" {\n\t\treturn server.Created(req), nil\n\t}\n\treturn server.Result[Resp]{Data: req}, nil",
			200,
		},
		{
			"literal_inside_closure_ignored",
			"\tf := func() (server.Result[Resp], server.IAPIError) {\n\t\treturn server.Result[Resp]{Status: http.StatusAccepted}, nil\n\t}\n\t_ = f\n\treturn server.Created(req), nil",
			201,
		},
		{"non_server_literal", "\treturn Envelope[Resp]{Status: http.StatusCreated}, nil", 0},
		// Parsed only, never type-checked: a lone literal has no nil error result.
		{"literal_without_error_result", "\treturn server.Result[Resp]{Status: http.StatusCreated}", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForHandlerBody(t, tt.body))
		})
	}
}

// TestExtractSuccessStatusReturnedLiteralAlias verifies a returned literal
// honours a local alias of the server import.
func TestExtractSuccessStatusReturnedLiteralAlias(t *testing.T) {
	src := `package mod

import (
	"net/http"

	srv "github.com/gaborage/go-bricks/server"
)

func handle(req Req, ctx srv.HandlerContext) (srv.Result[Resp], srv.IAPIError) {
	return srv.Result[Resp]{Status: http.StatusCreated}, nil
}
`
	assert.Equal(t, 201, statusForSource(t, src, map[string]struct{}{"srv": {}}))
	assert.Equal(t, 0, statusForSource(t, src, map[string]struct{}{"other": {}}),
		"an unrelated alias set must not match the srv qualifier")
}

// TestExtractSuccessStatusNakedReturn covers a return with no results in a
// handler with named results: it returns the first named result as bound.
func TestExtractSuccessStatusNakedReturn(t *testing.T) {
	const signature = `package mod

import "github.com/gaborage/go-bricks/server"

func handle(req Req, ctx server.HandlerContext) (res server.Result[Resp], apiErr server.IAPIError) {
`
	tests := []struct {
		name string
		body string
		want int
	}{
		{"bound_named_result", "\tres = server.Created(req)\n\treturn", 201},
		{"unbound_named_result", "\treturn", 0},
		{
			"ambiguous_binding",
			"\tres = server.Created(req)\n\tif req.Name == \"\" {\n\t\tres = server.Accepted(req)\n\t}\n\treturn",
			0,
		},
		{"declared_beside_another", "\tres, n := server.Created(req), 1\n\t_ = n\n\treturn", 0},
		{"shadowed", "\tres = server.Created(req)\n\tif req.Dry {\n\t\tres := server.Accepted(req)\n\t\t_ = res\n\t}\n\treturn", 201},
		{"other_identifier_bound", "\tout := server.Created(req)\n\t_ = out\n\treturn", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusForSource(t, signature+tt.body+"\n}\n", nil))
		})
	}
}

// TestFirstNamedResult covers the signature shapes the naked-return path reads
// its result name from.
func TestFirstNamedResult(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"named", "package p\nfunc f() (res R, err E) { return }\n", "res"},
		{"grouped", "package p\nfunc f() (a, b R) { return }\n", "a"},
		{"unnamed", "package p\nfunc f() (R, E) { return nil, nil }\n", ""},
		{"no_results", "package p\nfunc f() {}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "f.go", tt.src, 0)
			require.NoError(t, err)
			fn, ok := file.Decls[0].(*ast.FuncDecl)
			require.True(t, ok)
			assert.Equal(t, tt.want, firstNamedResult(fn))
		})
	}
}

// TestExtractSuccessStatusRewrittenNamedResult pins that a 304 does not count as
// the only status when a deferred closure can clear the named error, or change
// the named result, after the return.
func TestExtractSuccessStatusRewrittenNamedResult(t *testing.T) {
	const named = "(res server.Result[Resp], err server.IAPIError)"
	const pointer = "(res *server.Result[Resp], err server.IAPIError)"
	const lastPointer = "\treturn &server.Result[Resp]{Status: 304}, nil"
	const fail = "\tif req.Fail {\n\t\treturn server.NewResult(200, Resp{}), server.NewNotFoundError(\"item\")\n\t}\n"
	const checked = "\tif bad := m.check(req); bad != nil {\n\t\treturn server.Result[Resp]{}, bad\n\t}\n"
	const last = "\treturn server.NewResult(304, Resp{}), nil"
	tests := []struct {
		name        string
		results     string
		body        string
		want        int
		notModified bool
	}{
		{"no_closure", named, fail + last, 304, false},
		{"error_cleared", named, "\tdefer func() { err = nil }()\n" + fail + last, 200, true},
		{"checked_error_cleared", named, "\tdefer func() { err = nil }()\n" + checked + last, 0, true},
		{"error_cleared_through_its_address", named, "\tdefer clearError(&err)\n" + fail + last, 200, true},
		{"status_changed", named, "\tdefer func() { res.Status = 200 }()\n" + last, 0, true},
		{"result_replaced", named, "\tdefer func() { res = server.Created(Resp{}) }()\n" + last, 0, true},
		{"created_with_status_changed", named, "\tdefer func() { res.Status = 200 }()\n\treturn server.Created(Resp{}), nil", 201, false},
		{"headers_changed", named, "\tdefer func() { res.Headers = etag }()\n" + fail + last, 304, false},
		{"results_read", named, "\tdefer func() { log(res, err) }()\n" + fail + last, 304, false},
		{"other_variable_of_the_closure", named, "\tdefer func() {\n\t\terr := m.close()\n\t\tlog(err)\n\t}()\n" + fail + last, 304, false},
		{"pointer_passed_to_a_call", pointer, "\tdefer func() { reset(res) }()\n" + lastPointer, 0, true},
		{"pointer_copied", pointer, "\tdefer func() {\n\t\tp := res\n\t\tp.Status = 200\n\t}()\n" + lastPointer, 0, true},
		{"pointer_status_changed", pointer, "\tdefer func() { res.Status = 200 }()\n" + lastPointer, 0, true},
		{"pointer_field_read", pointer, "\tdefer func() { log(res.Status, res == nil) }()\n" + lastPointer, 304, false},
		{"pointer_passed_before_the_return", pointer, "\tlog(res)\n" + lastPointer, 304, false},
		{"unnamed_pointer_result", "(*server.Result[Resp], server.IAPIError)", "\tvar res *server.Result[Resp]\n\tdefer func() { reset(res) }()\n" + lastPointer, 304, false},
		{"blank_results", "(_ server.Result[Resp], _ server.IAPIError)", "\tdefer func() { _ = m.close() }()\n" + fail + last, 304, false},
		{"unnamed_results", "(server.Result[Resp], server.IAPIError)", "\tvar err error\n\tdefer func() { err = nil }()\n" + fail + last, 304, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package mod\n\nfunc handle(req Req) " + tt.results + " {\n" + tt.body + "\n}\n"
			file, err := parser.ParseFile(token.NewFileSet(), "handler.go", src, 0)
			require.NoError(t, err)
			fn, ok := file.Decls[0].(*ast.FuncDecl)
			require.True(t, ok)
			status, notModified := New(t.TempDir()).extractSuccessStatus(fn, nil)
			assert.Equal(t, tt.want, status)
			assert.Equal(t, tt.notModified, notModified)
		})
	}
}

// TestPackageLevelNilProvesNothing pins that a package declaring its own nil,
// in any file a build compiles, gets no error excluded by a comparison with it.
func TestPackageLevelNilProvesNothing(t *testing.T) {
	const module = `package mod

import (
	"github.com/gaborage/go-bricks/app"
	"github.com/gaborage/go-bricks/server"
)

type Module struct{}

type Req struct{}

type Resp struct{ ID string }

func (m *Module) Name() string                   { return "mod" }
func (m *Module) Init(deps *app.ModuleDeps) error { return failure }
func (m *Module) Shutdown() error                 { return failure }

func (m *Module) RegisterRoutes(hr *server.HandlerRegistry, r server.RouteRegistrar) {
	server.GET(hr, r, "/item", m.get)
}

func (m *Module) get(req Req, ctx server.HandlerContext) (server.Result[Resp], server.IAPIError) {
	err := m.check(req)
	if err != nil {
		return server.Result[Resp]{}, err
	}
	return server.NewResult(304, Resp{}), err
}
`
	for _, tt := range []struct {
		name        string
		other       string
		want        int
		notModified bool
	}{
		{"predeclared", "package mod\n\nvar failure error\n", 304, false},
		{"redeclared_in_another_file", "package mod\n\nvar failure, nil error\n", 0, true},
		{"redeclared_in_another_package", "package main\n\nvar failure, nil error\n", 304, false},
		{"redeclared_in_an_ignored_file", "//go:build ignore\n\npackage mod\n\nvar failure, nil error\n", 304, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, routes := analyzeProjectRoutes(t, map[string]string{"module.go": module, "other.go": tt.other})
			require.Len(t, routes, 1)
			assert.Equal(t, tt.want, routes[0].SuccessStatus)
			assert.Equal(t, tt.notModified, routes[0].NotModified)
		})
	}
}
