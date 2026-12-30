package models

import "go/ast"

// Project represents a simplified project structure for OpenAPI generation
type Project struct {
	Name        string
	Description string
	Version     string
	Modules     []Module
	// Types is the registry of every named struct type reachable from a route's
	// request or response (including nested and recursively-referenced types),
	// keyed by schema name. The generator emits one component schema per entry.
	Types map[string]*TypeInfo
}

// Module represents a go-bricks module
type Module struct {
	Name        string
	Package     string
	Description string
	Routes      []Route
}

// Route represents a discovered HTTP route
type Route struct {
	Method      string
	Path        string
	HandlerName string
	// OperationID is an explicit operationId set via server.WithHandlerName(...).
	// When set it is used verbatim (not module-qualified); otherwise the generator
	// derives a module-qualified, de-duplicated id from Module + HandlerName.
	OperationID string
	Summary     string
	Description string
	Tags        []string
	Request     *TypeInfo
	Response    *TypeInfo
	// Module and Package identify the owning go-bricks module, stamped at
	// discovery time. They survive the module->route flattening in the generator
	// (getAllRoutes) so later passes can namespace operationIds and disambiguate
	// component names across modules.
	Module  string
	Package string
	// SuccessStatus is the HTTP status of the success response, derived from the
	// handler's result constructor (server.Created -> 201, Accepted -> 202,
	// NewResult(n) -> n). Zero means "use the default" (200); 304 that the
	// handler serves nothing else.
	SuccessStatus int
	// NotModified is true when the handler also serves a 304 beside
	// SuccessStatus, such as on an ETag match (issue 202). go-bricks writes it
	// with no body.
	NotModified bool
	// RawResponse is true when the route is registered WithRawResponse(): the
	// handler bypasses the standard data/meta envelope and returns its payload
	// directly (Strangler-Fig migration).
	RawResponse bool
	// WebSocket is true when the route is registered with websocket.Handle: a
	// GET that answers 101 and carries text messages. Such a route has no
	// Request or Response; ErrorStatuses are those its Open function returns.
	WebSocket bool
	// Public is true when the registration is annotated with an
	// `//openapi:public` comment directive on the line(s) directly above it:
	// the generator emits operation-level `security: []` so liveness probes and
	// other tenant-agnostic endpoints (/health, /login, webhooks) are
	// documented as requiring no auth. (go-bricks itself has no per-route
	// tenant opt-out API as of v0.45.)
	Public bool
	// ErrorStatuses are extra error status codes the operation can return,
	// declared on the registration with an `//openapi:errors 404,409` comment
	// Directive, deduplicated and sorted ascending by the analyzer so the
	// stamped list is deterministic. The generator unions them with its unconditional 400/500
	// baseline (plus the JOSE 401/415 additions), deduplicating silently; each
	// added response reuses the route's error-envelope $ref and is described
	// with the canonical HTTP status text.
	ErrorStatuses []int
	// SourcePath is the route's full path as go-bricks joins it, before Path's
	// OpenAPI templating (":id" stays ":id"). NodeKey is the echo route node
	// that Method and SourcePath land on: two routes with one NodeKey are one
	// route, and the analyzer keeps only the first. Site is the registration's
	// project-relative file:line:col. The analyzer's duplicate-route pass reads
	// all three; the generator reads none.
	SourcePath string
	NodeKey    string
	Site       string
	// ResultWrapper is the framework result wrapper the handler's declared
	// first result is, written by value or behind one pointer:
	// server.Result[T], server.ResultWithMeta[T], or neither (a bare payload,
	// server.NoContentResult, a raw Add route, or a handler the analyzer could
	// not resolve). It lives on the route, not on Response, which is nil for
	// an unresolved payload.
	ResultWrapper ResultWrapper
	// Meta is the struct an `//openapi:meta <Type>` Directive documents the
	// handler-supplied meta keys with, registered as a component; nil unless
	// the directive applied. The generator adds it to the success envelope's
	// meta beside the framework's timestamp and traceId.
	Meta *TypeInfo
	// ResponseHeaders are the header names the handler writes to its result's
	// Headers field (Result.Headers, ResultWithMeta.Headers) with a
	// string-literal key in its own body, canonicalized, deduplicated and
	// sorted, Content-Type excluded. The analyzer stamps them; the generator
	// documents each on the success response only. nil when there are none.
	ResponseHeaders []string
}

// ResultWrapper names the framework result wrapper a handler returns.
type ResultWrapper int

// The framework result wrappers a handler's first result can be.
const (
	// ResultWrapperNone is any first result that is not a Result wrapper.
	ResultWrapperNone ResultWrapper = iota
	// ResultWrapperResult is server.Result[T].
	ResultWrapperResult
	// ResultWrapperResultWithMeta is server.ResultWithMeta[T].
	ResultWrapperResultWithMeta
)

// UnresolvedRoute is one route registration the analysis found but could not
// reduce to a path — see CONTEXT.md, "Unresolved route". It is a diagnostic
// record, counted on its own and never folded into the typed/untyped ratio;
// the route itself never reaches the emitted document.
type UnresolvedRoute struct {
	// Form is the registration form as written, e.g. "server.GET" for a
	// server verb or "api.Add" for a raw registration on a group.
	Form string
	// File is the source file the registration lives in, relative to the
	// analyzed project root when that can be computed (absolute otherwise).
	File string
	// Line and Col are the 1-based source position of the registration call,
	// rendered as file:line:col like every other located analyzer diagnostic.
	Line int
	Col  int
	// Reason says what could not be resolved — the path argument itself, or
	// the group prefix of the registrar it was registered on.
	Reason string
}

// TypeInfo represents type metadata for requests and responses
type TypeInfo struct {
	Name    string
	Package string
	Fields  []FieldInfo
	// JOSE is true when the struct carries a `jose:"..."` tag on any field — typically
	// a sentinel `_ struct{}` field. Routes whose request or response type is JOSE-tagged
	// emit Content-Type: application/jose in the OpenAPI spec while keeping the documented
	// plaintext schema as the source of truth (the on-the-wire compact JOSE serialization
	// wraps that plaintext after decrypt-and-verify). It is also set for a struct
	// Marshaler payload whose struct carries a jose: tag, although that struct is
	// not registered (#111): the route stays application/jose, and its plaintext
	// goes undocumented.
	JOSE bool
	// NoContent is true when the response type is server.NoContentResult, or
	// when the handler's resolved success status is 204 (issue 144) or 304
	// (issue 202) — the route returns that status with no body. The NoContentResult marker carries no
	// Name/Fields; such a payload keeps its Name and Shape as written (so doctor
	// still counts it typed) but is neither registered nor resolved. Either
	// way no component schema is generated and nothing is marked referenced;
	// the generator emits a bodiless response instead of one with a body.
	NoContent bool
	// Shape is the decoded type of a response payload — the T of
	// server.Result[T] / server.ResultWithMeta[T], or of a bare handler return
	// T, which is documented exactly alike — using the same vocabulary
	// FieldInfo.Shape uses for struct fields. Nil for request types, for the
	// NoContentResult marker, and for a non-slice payload that registered as a
	// project struct (the analyzer sheds it, so the payload is $ref'd even when
	// its short name collides with a well-known type).
	//
	// For a slice payload ([]Item, []string) Kind is ShapeSlice — ShapeArray for
	// a fixed-size array payload ([4]byte, [2]Item) — and Elem is the
	// element's shape; Name keeps describing the ELEMENT (empty for a primitive
	// element), so type registration, schemaName and referencedSchemaNames need
	// no slice awareness: the component emitted for []Item is Item, and the
	// payload schema wraps a $ref to it in an array.
	//
	// For any other payload Shape is the argument as written (a pointer kept).
	// A payload that does not register as a project struct is resolved by the
	// analyzer (Resolution) and typed from it exactly as a struct field of its
	// type, never $ref'd itself; a builtin carries no Name, a well-known type
	// (time.Time, uuid.UUID, json.Number, ...: WellKnownTypeNames) keeps its
	// Name, any other name is cleared, and an anonymous struct, carried
	// nameless like a map, is documented inline. Only a root that resolves to nothing
	// (an unresolvable or undeclared name, a defined type over a well-known
	// struct, disagreeing build-tagged declarations, or an unmodelled leaf such
	// as func()) keeps the name-cleared, warned, untyped-object fallback. A
	// nameless composite over a named func or chan type (map[string]Fn) gets no
	// Resolution and is typed from its Shape, a container of untyped objects,
	// with no per-type warning, exactly as a field of its type.
	Shape *TypeShape
	// Resolution is the payload's Shape with every named non-struct type of the
	// module substituted by what it stands for and every struct leaf a ShapeRef,
	// except a struct Marshaler type, which is a ShapeText or ShapeMarshaler leaf
	// (CONTEXT.md, "Resolution"). Stamped by the analyzer on a payload that does
	// not register as a struct; nil for a request, except one whose type is a
	// struct Marshaler type (#111) with a body (not params-only, or JOSE): its
	// Resolution is its text or Marshaler leaf, its Name is cleared and its
	// Fields are only its parameters. A params-only (at least one field, every
	// one a parameter), non-JOSE one keeps its Name and parameter Fields and has
	// no Resolution; a zero-field one is not params-only. A request of
	// anonymous struct type (issue 171) has no Name and keeps its parameter
	// Fields; its Resolution is the struct itself, set when it has a body
	// field or a jose tag. Also nil for a registered struct payload,
	// the NoContentResult marker, a payload whose root resolves to nothing, and
	// a nameless composite whose resolution has an unmodelled leaf
	// (map[string]Fn), which is typed from its Shape like the field of its type.
	// Read it through ResolvedShape.
	Resolution *TypeShape
}

// ResolvedShape returns the payload's Resolution, else its Shape (nil when it
// has neither).
func (t *TypeInfo) ResolvedShape() *TypeShape {
	if t.Resolution != nil {
		return t.Resolution
	}
	return t.Shape
}

// Qualified names of the well-known stdlib/library types, spelled with the
// name of the package declaring them. A Shape spells a type with the
// qualifier its file uses; the analyzer maps that qualifier through the
// file's imports and writes this spelling into a Resolution, so t.Time under
// import t "time" is time.Time there, and a project package named time is
// never one. A qualifier no owning import binds keeps its spelling.
const (
	WellKnownTimeTime     = "time.Time"
	WellKnownTimeDuration = "time.Duration"
	WellKnownUUID         = "uuid.UUID"
	WellKnownRawMessage   = "json.RawMessage"
	WellKnownJSONNumber   = "json.Number"
	WellKnownTimeMonth    = "time.Month"
	WellKnownTimeWeekday  = "time.Weekday"
	// The text types: value MarshalText and AppendText, pointer
	// UnmarshalText, so encoding/json writes each as a JSON string.
	WellKnownNetIP         = "net.IP"
	WellKnownNetipAddr     = "netip.Addr"
	WellKnownNetipPrefix   = "netip.Prefix"
	WellKnownNetipAddrPort = "netip.AddrPort"
	// math/big's three types: every marshal method on the pointer, so only
	// an explicit pointer (*big.Int, a JSON number; *big.Float and *big.Rat,
	// JSON strings) is a well-known leaf. The analyzer resolves a value one
	// in a body position to a Marshaler leaf ({}).
	WellKnownBigInt   = "big.Int"
	WellKnownBigFloat = "big.Float"
	WellKnownBigRat   = "big.Rat"
)

// WellKnownTypeNames is the set of named types the generator documents inline
// from their Shape rather than as a component. It is the single list the
// analyzer screens response payload names against; a generator test pins the
// keys of the generator's wellKnownFormats equal to it, so the two cannot
// drift. A name the generator lacked would $ref a component that is never
// emitted; a name this set lacked would be warned about and left untyped.
// os.FileMode and fs.FileMode are deliberately absent: the analyzer resolves
// both to uint32 before the generator looks a name up, and a generator entry
// could only lose the type range uint32 carries.
var WellKnownTypeNames = map[string]bool{
	WellKnownTimeTime:      true,
	WellKnownTimeDuration:  true,
	WellKnownUUID:          true,
	WellKnownRawMessage:    true,
	WellKnownJSONNumber:    true,
	WellKnownTimeMonth:     true,
	WellKnownTimeWeekday:   true,
	WellKnownNetIP:         true,
	WellKnownNetipAddr:     true,
	WellKnownNetipPrefix:   true,
	WellKnownNetipAddrPort: true,
	WellKnownBigInt:        true,
	WellKnownBigFloat:      true,
	WellKnownBigRat:        true,
}

// UntypedBuiltinNames are the Go builtins with no JSON Schema form: the
// generator types them as a bare object (setBasicTypeAndFormat's default),
// and the analyzer warns on any field leaf that is one. uintptr is not here:
// it has its own warning.
var UntypedBuiltinNames = map[string]bool{"error": true, "complex64": true, "complex128": true}

// ShapeKind classifies one level of a TypeShape. See CONTEXT.md: "Shape".
type ShapeKind string

const (
	ShapePointer ShapeKind = "pointer"
	ShapeSlice   ShapeKind = "slice"
	// ShapeArray is a fixed-size array ([N]T, any N — 0 and a constant name
	// included; the length is not recorded). It is kept apart from ShapeSlice
	// only because encoding/json base64-encodes a byte SLICE but writes a byte
	// array element by element; every other consumer treats it as a slice.
	ShapeArray     ShapeKind = "array"
	ShapeMap       ShapeKind = "map"
	ShapeNamed     ShapeKind = "named"     // a declared or qualified type name (Address, time.Time)
	ShapePrimitive ShapeKind = "primitive" // a builtin (string, int64, byte, any, interface{})
	// ShapeStruct is an anonymous struct (struct{ X int }, at any depth).
	// Struct carries its literal; in a Shape that is all it carries, and only
	// a Resolution adds the fields. It names no component: it is documented
	// inline (CONTEXT.md, "Resolution").
	ShapeStruct  ShapeKind = "struct"
	ShapeUnknown ShapeKind = "unknown" // an AST shape the decoder does not model (chan, func: Name UnknownChan, UnknownFunc)
	// ShapeInstantiation is a generic type written with its type arguments
	// (G[A], G[A, B], q.G[A]): CONTEXT.md, "Instantiation". Inst carries the
	// generic type and the arguments; Name stays empty, so no consumer that
	// reads a leaf's Name ever sees the bare generic type G. The analyzer's
	// resolver substitutes the arguments into G's declaration; one whose
	// declaration it cannot read stays unmodelled and emits an untyped object.
	ShapeInstantiation ShapeKind = "instantiation"

	// Resolution-only kinds. The analyzer's resolver writes them into a
	// Resolution; the Shape decoder never produces them, so a Shape stays
	// purely syntactic.

	// ShapeRef is a named struct that registers as a component. Name is its
	// component name: the declared name until registerFieldRefAt stamps the
	// final, collision-qualified one.
	ShapeRef ShapeKind = "ref"
	// ShapeKindOnly is a named scalar whose build-tagged declarations disagree
	// on width (#92). Name is the OpenAPI kind: integer, number, string or boolean.
	ShapeKindOnly ShapeKind = "kind-only"
	// ShapeMarshaler is a Marshaler type (CONTEXT.md) in a body position. Name
	// is the type as named at that position (an alias, or a struct promoting
	// the method); its warning names the declaring type or the embed. Elem is
	// the quietly resolved underlying form of a non-struct Marshaler type, kept
	// for diagnostics and tests only (the byte-slice decision reads it before
	// the leaf is built); a struct Marshaler leaf has no Elem. Nothing emits,
	// registers or otherwise reads what is under Elem.
	ShapeMarshaler ShapeKind = "marshaler"
	// ShapeRecursive is a named type met again inside its own resolution, or
	// past maxNamedResolutionDepth. Name is that type. It is also an anonymous
	// struct that closes a cycle of anonymous structs, or past
	// maxTypeRegistrationDepth or maxLiteralExtractions, whose Name is
	// "struct{…}". The cut point emits {}.
	ShapeRecursive ShapeKind = "recursive"
	// ShapeText is a Marshaler type encoding/json writes and reads as a JSON
	// string on every toolchain and in every position (#111): MarshalText in
	// the value method set with no MarshalJSON or MarshalJSONTo, and
	// UnmarshalText with no UnmarshalJSON or UnmarshalJSONFrom, declared or
	// promoted. Name is the type. It is also a path, query or header parameter
	// go-bricks binds through UnmarshalText, with no Name. It emits
	// {type: string} and takes no validate keyword.
	ShapeText ShapeKind = "text"
)

// The Names a ShapeUnknown leaf carries for a func or chan type, literal
// (func(), chan int, <-chan T) or reached through a named type. encoding/json
// cannot marshal either, so a field holding one warns. Any other unmodelled
// node leaves Name empty.
const (
	UnknownFunc = "func"
	UnknownChan = "chan"
)

// StatedSchema is a Stated schema (CONTEXT.md): the scalar wire schema the
// project states for a Marshaler type it declares, with an
// `//openapi:schema <type> [<format>]` type directive. Type is string,
// integer, number or boolean; Format is copied verbatim and may be empty.
// A plain value, so another source (a project-level mapping) can feed the
// same Resolution.
type StatedSchema struct {
	Type   string
	Format string
}

// TypeShape is the syntactic container structure of a field's declared type,
// decoded once from the AST at extraction. Purely syntactic — it carries no
// registry knowledge, and an Instantiation's arguments are decoded but never
// substituted. The registry outcome lives in FieldInfo.Resolution and
// TypeInfo.Resolution, which reuse this vocabulary plus the five
// Resolution-only kinds (ShapeRef, ShapeKindOnly, ShapeMarshaler,
// ShapeRecursive, ShapeText), and the Fields of a ShapeStruct node, which
// only a Resolution carries.
// The zero value (Kind "") is treated everywhere as ShapeUnknown.
type TypeShape struct {
	Kind ShapeKind
	// Name is set for ShapeNamed and ShapePrimitive: the identifier as written,
	// qualified for selector types ("time.Time"), including "interface{}" and "any".
	// A ShapeUnknown func or chan type carries UnknownFunc or UnknownChan.
	Name string
	// Key is the map key shape (ShapeMap only).
	Key *TypeShape
	// Elem is the pointed-to / element / map-value shape (ShapePointer, ShapeSlice,
	// ShapeArray, ShapeMap).
	Elem *TypeShape
	// Inst is the instantiation a ShapeInstantiation carries; nil for every
	// other kind. It hangs off one pointer so TypeShape stays small enough to
	// pass by value.
	Inst *Instantiation
	// Struct is the anonymous struct a ShapeStruct carries; nil for every
	// other kind. One pointer, like Inst, for the same reason.
	Struct *AnonymousStruct
	// Stated is the Stated schema of a ShapeMarshaler or ShapeText leaf
	// whose type carries an applicable `//openapi:schema` directive; nil
	// otherwise, and for every other kind. A stated leaf keeps its Kind (so
	// every Marshaler-type rule, such as dropping validate keywords, still
	// applies to it) but emits exactly the stated type and format in place
	// of {} or a bare string, raises no Marshaler warning, and is not a
	// fallback leaf. One pointer, like Inst.
	Stated *StatedSchema
}

// AnonymousStruct is what a ShapeStruct node carries. A Shape's carries only
// Literal; a Resolution's is a fresh value that adds Fields, so resolving
// never writes registry knowledge into a Shape. A Resolution whose literal
// was not extracted (a parameter, or a resolution that only classifies a
// type) shares the Shape's value, so nothing may write into it.
//
// Never deep-compare or serialize a TypeShape that holds one: an AST can be
// cyclic (ast.Ident.Obj.Decl points back at its declaration), and its
// positions differ per parse.
type AnonymousStruct struct {
	// Literal is the struct type as written; only the analyzer reads it.
	Literal *ast.StructType
	// Fields are the literal's fields, each resolved as a named struct's
	// field is (tags, validate constraints, embedded promotion). Nil in a
	// Shape and in an unextracted Resolution; non-nil, possibly empty, once
	// extracted.
	Fields []FieldInfo
}

// Instantiation is a generic type with its type arguments, as written
// (CONTEXT.md, "Instantiation"). Purely syntactic, like the Shape holding it.
type Instantiation struct {
	// Base is the generic type as written, qualified for a selector
	// ("Page", "pg.Page").
	Base string
	// Args are the type arguments' Shapes, in order.
	Args []TypeShape
	// Written is the whole instantiation as written, its type arguments
	// separated by ", " ("Pair[string, int]", "pg.Page[Address]").
	Written string
}

// FieldInfo represents a struct field with validation metadata
type FieldInfo struct {
	Name string
	// Shape is the field's decoded type structure. Stamped by the analyzer at
	// extraction; hand-built test Projects must stamp it too — the generator
	// has NO string-parsing fallback.
	Shape         TypeShape
	JSONName      string            // Parsed from `json:"name"` tag; "-" for `json:"-,"` too
	JSONSkip      bool              // Only a bare `json:"-"`: encoding/json skips the field. Never decide skipping by JSONName
	JSONString    bool              // The json tag carries the ",string" option (`json:"id,string"`)
	PointerAlias  bool              // Set only with JSONString: the field's type is an alias chain, through aliases only, ending at a *T literal (type PA = *int64); unlike type PI *int64, both json engines quote it
	ParamType     string            // "path", "query", "header", or "" for body fields
	ParamName     string            // Parsed from `param:"name"`, `query:"name"`, or `header:"name"` tags
	Required      bool              // Parsed from `validate:"required"` tag
	Description   string            // Parsed from `doc:"..."` tag
	Example       string            // Parsed from `example:"..."` tag
	RawValidation string            // Raw validation tag string (e.g., "required,email,min=5")
	Constraints   map[string]string // Parsed validation constraints for OpenAPI mapping
	// ElementConstraints holds validate rules that appear AFTER a `dive` token, so
	// they apply to each ELEMENT of a slice/array (e.g. `min=1,dive,email` puts min=1
	// on the array and email on each element). Nil when the field has no `dive`.
	ElementConstraints map[string]string
	// Resolution is the field's type with every local named non-struct type
	// substituted by what it stands for, at every depth, and every struct leaf
	// marked ShapeRef (CONTEXT.md, "Resolution"). Stamped by the analyzer for
	// every field that reaches the document (never for a json:"-" body field).
	// Read it only through ResolvedShape.
	Resolution *TypeShape
}

// ResolvedShape returns the field's Resolution, or its syntactic Shape when
// the field has none (a hand-built FieldInfo, or a json:"-" field).
func (f *FieldInfo) ResolvedShape() TypeShape {
	if f.Resolution != nil {
		return *f.Resolution
	}
	return f.Shape
}
