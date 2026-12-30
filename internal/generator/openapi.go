package generator

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gaborage/go-bricks-openapi/internal/models"
	"go.yaml.in/yaml/v3"
)

// OpenAPI type constants
const (
	typeInteger    = "integer"
	typeObject     = "object"
	typeString     = "string"
	typeNumber     = "number"
	typeBoolean    = "boolean"
	typeArray      = "array"
	formatInt32    = "int32"
	formatInt64    = "int64"
	formatFloat    = "float"
	formatDouble   = "double"
	formatDateTime = "date-time"
	formatUUID     = "uuid"
)

// Schema component names referenced in multiple emitter sites.
const (
	schemaErrorResponse     = "ErrorResponse"
	schemaJOSEErrorEnvelope = "JOSEErrorEnvelope"
	schemaRawErrorResponse  = "RawErrorResponse"
	schemaSuccessResponse   = "SuccessResponse"
)

// responseDataDescription annotates an untyped success payload (data).
const responseDataDescription = "Response data"

// maxValidationErrorItems bounds the documented validationErrors array
// (SAST hygiene, CKV_OPENAPI_21): validators emit one entry per failed
// field/rule, so this is a generous ceiling for any real request struct.
const maxValidationErrorItems = 100

// intPtr returns a pointer to v, for optional numeric schema fields.
func intPtr(v int) *int { return &v }

// joseAuthFailureCodes is the pre-trust 401 catalog (decrypt/verify/kid
// failures), single-sourced so the 401 response description and the
// JOSEErrorEnvelope code-field description cannot drift apart.
const joseAuthFailureCodes = "JOSE_DECRYPT_FAILED, JOSE_SIGNATURE_INVALID, JOSE_KID_UNKNOWN, JOSE_KID_MISSING"

// joseBodyTooLargeCode is the pre-trust 413 code of a JOSE route.
const joseBodyTooLargeCode = "JOSE_BODY_TOO_LARGE"

// HTTP method names used in switch discriminants and operation generation.
const (
	httpMethodGet     = "GET"
	httpMethodPut     = "PUT"
	httpMethodPost    = "POST"
	httpMethodDelete  = "DELETE"
	httpMethodPatch   = "PATCH"
	httpMethodHead    = "HEAD"
	httpMethodOptions = "OPTIONS"
)

// Go primitive type names matched against Go type identifiers when mapping to
// OpenAPI types/formats.
const (
	goTypeString    = "string"
	goTypeFloat32   = "float32"
	goTypeFloat64   = "float64"
	goTypeInt       = "int"
	goTypeInt8      = "int8"
	goTypeInt16     = "int16"
	goTypeInt32     = "int32"
	goTypeInt64     = "int64"
	goTypeBool      = "bool"
	goTypeUint      = "uint"
	goTypeUint16    = "uint16"
	goTypeUint32    = "uint32"
	goTypeUint64    = "uint64"
	goTypeAny       = "any"
	goTypeInterface = "interface{}"

	// Qualified/composite Go types with a well-known OpenAPI representation.
	goTypeTimeTime     = "time.Time"
	goTypeTimeDuration = "time.Duration"
	goTypeByte         = "byte"
	goTypeRune         = "rune"
	goTypeUint8        = "uint8"
	// goTypeUintptr names a machine address: it has no API contract, so it
	// stays the object fallback and the analyzer diagnoses the field instead.
	goTypeUintptr     = "uintptr"
	goTypeUUID        = "uuid.UUID"
	goTypeRawMessage  = "json.RawMessage"
	goTypeJSONNumber  = "json.Number"
	goTypeTimeMonth   = "time.Month"
	goTypeTimeWeekday = "time.Weekday"
	// The text types, written as JSON strings through their MarshalText.
	goTypeNetIP         = "net.IP"
	goTypeNetipAddr     = "netip.Addr"
	goTypeNetipPrefix   = "netip.Prefix"
	goTypeNetipAddrPort = "netip.AddrPort"
	// math/big's types, written through methods all on the pointer.
	goTypeBigInt   = "big.Int"
	goTypeBigFloat = "big.Float"
	goTypeBigRat   = "big.Rat"
)

// Response/parameter description text reused across operations.
const (
	respDescSuccess = "Successful response"
	respDescCreated = "Resource created successfully"
	paramTypePath   = "path"
	paramTypeHeader = "header"
	propNameError   = "error"
	propNameData    = "data"
	propNameMeta    = "meta"
	propNameCode    = "code"
	propNameMessage = "message"
)

// Media type constants for the OpenAPI content map. Centralized so a future rename
// (e.g., to application/jose+json) is a one-line edit and so call sites in the spec
// emitter can be statically searched by const reference, not by string literal.
const (
	mediaJSON = "application/json"
	mediaJOSE = "application/jose"
	mediaText = "text/plain"
)

// License is the optional info.license block.
type License struct {
	Name string
	URL  string
}

// Config configures a generator's document-level metadata. Zero values fall back
// to sensible defaults (title/version from the analyzer or the built-in default,
// a relative-root server, tenant security on).
type Config struct {
	Title       string
	Version     string
	Description string
	Servers     []string // server URLs; empty -> a single relative-root "/"
	License     *License
	// DisableTenantSecurity omits the X-Tenant-ID security scheme + root security
	// (for single-tenant services).
	DisableTenantSecurity bool
	// TenantHeader overrides the header name in the tenant security scheme
	// (default X-Tenant-ID; go-bricks header resolvers are configurable).
	TenantHeader string
}

// OpenAPIGenerator creates OpenAPI specifications from project models
type OpenAPIGenerator struct {
	title        string
	version      string
	description  string
	servers      []string
	license      *License
	tenantAuth   bool
	tenantHeader string
}

// openAPILicense is the emitted info.license object.
type openAPILicense struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url,omitempty"`
}

// OpenAPIInfo represents the info section of an OpenAPI specification
type OpenAPIInfo struct {
	Title       string          `yaml:"title"`
	Version     string          `yaml:"version"`
	Description string          `yaml:"description"`
	License     *openAPILicense `yaml:"license,omitempty"`
}

// OpenAPISchema represents a schema definition
type OpenAPISchema struct {
	Type        string                      `yaml:"type"`
	Properties  map[string]*OpenAPIProperty `yaml:"properties,omitempty"`
	Required    []string                    `yaml:"required,omitempty"`
	Description string                      `yaml:"description,omitempty"`
}

// OpenAPIProperty represents a schema property
type OpenAPIProperty struct {
	Type string `yaml:"type,omitempty"`
	// AllOf wraps a $ref that must also carry sibling keywords (e.g. nullable):
	// in OpenAPI 3.0 a $ref ignores its siblings, so `allOf: [{$ref}]` plus the
	// sibling keyword is the encoding that actually applies.
	AllOf                []*OpenAPIProperty          `yaml:"allOf,omitempty"`
	AnyOf                []*OpenAPIProperty          `yaml:"anyOf,omitempty"`                // For a 413 sent in one of two envelopes
	Properties           map[string]*OpenAPIProperty `yaml:"properties,omitempty"`           // For inline objects (e.g. the data/meta envelope)
	Required             []string                    `yaml:"required,omitempty"`             // For inline objects: an anonymous struct's required properties
	AdditionalProperties *OpenAPIProperty            `yaml:"additionalProperties,omitempty"` // For maps (the value schema)
	Format               string                      `yaml:"format,omitempty"`
	Description          string                      `yaml:"description,omitempty"`
	Example              any                         `yaml:"example,omitempty"`
	Ref                  string                      `yaml:"$ref,omitempty"`
	Items                *OpenAPIProperty            `yaml:"items,omitempty"` // For arrays
	MinLength            *int                        `yaml:"minLength,omitempty"`
	MaxLength            *int                        `yaml:"maxLength,omitempty"`
	MinItems             *int                        `yaml:"minItems,omitempty"` // For arrays (slice cardinality)
	MaxItems             *int                        `yaml:"maxItems,omitempty"`
	MinProperties        *int                        `yaml:"minProperties,omitempty"` // For maps (entry-count cardinality)
	MaxProperties        *int                        `yaml:"maxProperties,omitempty"`
	Minimum              *Number                     `yaml:"minimum,omitempty"` // exact: an integer bound keeps every digit
	Maximum              *Number                     `yaml:"maximum,omitempty"`
	ExclusiveMinimum     *bool                       `yaml:"exclusiveMinimum,omitempty"`
	ExclusiveMaximum     *bool                       `yaml:"exclusiveMaximum,omitempty"`
	Pattern              string                      `yaml:"pattern,omitempty"`
	Enum                 []any                       `yaml:"enum,omitempty"`
	Nullable             bool                        `yaml:"nullable,omitempty"`
}

// The types below model the paths/operations half of an OpenAPI document as a
// struct graph. The whole document — info, paths, and components — is emitted
// through a single yaml.Marshal path (see marshalYAMLSection), so $ref, items,
// and future schema fields serialize correctly whether inline (in an operation)
// or under components, with no hand-rolled text writers to keep in sync.

// OpenAPIPathItem holds the operations registered under one path. Method fields
// are declared in canonical order so yaml.Marshal emits them deterministically;
// omitempty drops the methods a path does not use.
type OpenAPIPathItem struct {
	Get     *OpenAPIOperation `yaml:"get,omitempty"`
	Put     *OpenAPIOperation `yaml:"put,omitempty"`
	Post    *OpenAPIOperation `yaml:"post,omitempty"`
	Delete  *OpenAPIOperation `yaml:"delete,omitempty"`
	Patch   *OpenAPIOperation `yaml:"patch,omitempty"`
	Head    *OpenAPIOperation `yaml:"head,omitempty"`
	Options *OpenAPIOperation `yaml:"options,omitempty"`
}

// OpenAPIOperation is a single HTTP operation. Field order matches the emitted
// document: operationId, summary, description, tags, parameters, requestBody,
// responses.
type OpenAPIOperation struct {
	OperationID string                      `yaml:"operationId"`
	Summary     string                      `yaml:"summary"`
	Description string                      `yaml:"description,omitempty"`
	Tags        []string                    `yaml:"tags,omitempty"`
	Parameters  []Parameter                 `yaml:"parameters,omitempty"`
	RequestBody *OpenAPIRequestBody         `yaml:"requestBody,omitempty"`
	Responses   map[string]*OpenAPIResponse `yaml:"responses"`
	// Security overrides the root security requirement for this operation.
	// nil => inherit the document-level security; a non-nil empty slice =>
	// emit `security: []` (no auth), used for tenant-agnostic routes.
	Security *[]map[string][]string `yaml:"security,omitempty"`
}

// OpenAPIRequestBody is a Request Body Object. Description carries the JOSE
// compact-serialization note when the request type is jose-tagged.
type OpenAPIRequestBody struct {
	Required    bool                         `yaml:"required"`
	Description string                       `yaml:"description,omitempty"`
	Content     map[string]*OpenAPIMediaType `yaml:"content"`
}

// OpenAPIResponse is a Response Object.
type OpenAPIResponse struct {
	Description string `yaml:"description"`
	// Headers documents the response header names a handler writes to its
	// result (models.Route.ResponseHeaders); set on the success response only.
	Headers map[string]*OpenAPIHeader    `yaml:"headers,omitempty"`
	Content map[string]*OpenAPIMediaType `yaml:"content,omitempty"`
}

// OpenAPIHeader is a Header Object. It carries only schema: kin-openapi
// rejects a header with name or in, and one with both or neither of schema
// and content.
type OpenAPIHeader struct {
	Schema *OpenAPIProperty `yaml:"schema"`
}

// OpenAPIMediaType is a Media Type Object (the value under a content-type key).
type OpenAPIMediaType struct {
	Schema *OpenAPIProperty `yaml:"schema"`
}

// New creates a new OpenAPI generator with default servers/security (tenant auth
// on). Retained for callers that only need title/version/description.
func New(title, version, description string) *OpenAPIGenerator {
	return NewWithConfig(&Config{Title: title, Version: version, Description: description})
}

// NewWithConfig creates a generator from a full Config (CLI-driven metadata). A
// nil cfg is treated as the zero Config. Reference-typed fields (Servers,
// License) are copied so the generator is immutable after construction: a caller
// mutating its Config later cannot alter output or race with a concurrent
// Generate.
func NewWithConfig(cfg *Config) *OpenAPIGenerator {
	if cfg == nil {
		cfg = &Config{}
	}
	var servers []string
	if len(cfg.Servers) > 0 {
		servers = append([]string(nil), cfg.Servers...)
	}
	var license *License
	if cfg.License != nil {
		copied := *cfg.License
		license = &copied
	}
	tenantHeader := strings.TrimSpace(cfg.TenantHeader)
	if tenantHeader == "" {
		tenantHeader = defaultTenantHeader
	}
	return &OpenAPIGenerator{
		title:        cfg.Title,
		version:      cfg.Version,
		description:  cfg.Description,
		servers:      servers,
		license:      license,
		tenantAuth:   !cfg.DisableTenantSecurity,
		tenantHeader: tenantHeader,
	}
}

// Generate creates an OpenAPI YAML specification from a project
func (g *OpenAPIGenerator) Generate(project *models.Project) (string, error) {
	var sb strings.Builder

	if project == nil {
		project = &models.Project{}
	}

	// Header with proper YAML marshaling
	sb.WriteString("openapi: 3.0.1\n")

	// Marshal info section safely
	info := OpenAPIInfo{
		Title:       g.getTitle(project),
		Version:     g.getVersion(project),
		Description: g.getDescription(project),
	}
	if g.license != nil && g.license.Name != "" {
		info.License = &openAPILicense{Name: g.license.Name, URL: g.license.URL}
	}

	infoYAML, err := g.marshalYAMLSection("info", info)
	if err != nil {
		return "", fmt.Errorf("failed to marshal info section: %w", err)
	}
	sb.WriteString(infoYAML)

	// Reduce to the EMITTED route set (first-wins per method+path, matching
	// assignOperation), then drive operationIds, schema gating, and path building
	// from that one set so the gate, refs, and paths can never disagree. opIDs is
	// request-scoped (threaded, not stored) so Generate is reentrant.
	allRoutes := g.getAllRoutes(project)
	emitted := emittedRoutes(allRoutes)
	opIDs := g.assignOperationIDs(emitted)

	// Servers: configured --server URLs, or a relative-root default so the document
	// is self-describing and passes the no-empty-servers gate.
	serversYAML, err := g.marshalYAMLSection("servers", g.configuredServers())
	if err != nil {
		return "", fmt.Errorf("failed to marshal servers section: %w", err)
	}
	sb.WriteString(serversYAML)

	// Paths — built as a struct graph and emitted through the same yaml.Marshal
	// path as info/components (an empty project marshals to "paths: {}").
	pathsYAML, err := g.marshalYAMLSection("paths", g.buildPaths(emitted, opIDs))
	if err != nil {
		return "", fmt.Errorf("failed to marshal paths section: %w", err)
	}
	sb.WriteString(pathsYAML)

	// Components with proper YAML marshaling. Prefer the analyzer-built type
	// registry (which includes nested/recursive types); fall back to a flat
	// registry of route request/response types for projects assembled without it.
	types := project.Types
	if types == nil {
		types = routeTypeRegistry(project)
	}
	// Standard schemas are gated to those actually referenced (so no-unused-components
	// holds): ErrorResponse always; SuccessResponse/JOSEErrorEnvelope only for JOSE
	// routes; RawErrorResponse only for raw routes.
	standardSchemas := g.createStandardSchemas(emitted)
	generatedSchemas := g.generateSchemasFromTypes(types, referencedSchemaNames(emitted, types))

	// Merge schemas (generated schemas override standard if there's a conflict)
	schemas := make(map[string]*OpenAPISchema)
	maps.Copy(schemas, standardSchemas)
	maps.Copy(schemas, generatedSchemas)

	components := map[string]any{
		"schemas": schemas,
	}
	// Tenant security is opt-out (single-tenant services). When on, the scheme must
	// be declared (security-defined) and referenced at the root.
	if g.tenantAuth {
		components["securitySchemes"] = g.securitySchemes()
	}

	componentsYAML, err := g.marshalYAMLSection("components", components)
	if err != nil {
		return "", fmt.Errorf("failed to marshal components section: %w", err)
	}
	sb.WriteString(componentsYAML)

	// Root-level security: the framework resolves tenancy from the X-Tenant-ID
	// header, modeled as an apiKey scheme. Emitted last so security-defined sees
	// the scheme already declared.
	if g.tenantAuth {
		securityYAML, err := g.marshalYAMLSection("security", rootSecurity())
		if err != nil {
			return "", fmt.Errorf("failed to marshal security section: %w", err)
		}
		sb.WriteString(securityYAML)
	}

	return sb.String(), nil
}

// configuredServers returns the configured server URLs as Server Objects,
// skipping blank or whitespace-only entries, and falling back to the
// relative-root default when none remain. Filtering on content (not just slice
// length) keeps a stray `--server ""` from emitting an invalid empty-URL Server
// Object and bypassing the no-empty-servers default.
func (g *OpenAPIGenerator) configuredServers() []openAPIServer {
	out := make([]openAPIServer, 0, len(g.servers))
	for _, url := range g.servers {
		if trimmed := strings.TrimSpace(url); trimmed != "" {
			out = append(out, openAPIServer{URL: trimmed})
		}
	}
	if len(out) == 0 {
		return defaultServers()
	}
	return out
}

// tenantSecurityScheme is the component name for the tenant apiKey scheme.
const tenantSecurityScheme = "TenantID"

// defaultTenantHeader is the header name used when Config.TenantHeader is
// unset. go-bricks' default header-based tenant resolver reads this header.
const defaultTenantHeader = "X-Tenant-ID"

// tenantSchemeDescription is deliberately honest about v0.45 semantics: the
// header is enforced only for multi-tenant deployments using a header
// resolver, the failure mode is 400 (not the 401 an apiKey scheme usually
// implies), and subdomain/path resolvers never read it.
const tenantSchemeDescription = "Tenant identifier. Enforced only when the service runs with " +
	"multitenancy enabled and a header-based tenant resolver; a missing or invalid tenant yields " +
	"HTTP 400. Deployments resolving the tenant from the subdomain or URL path do not read this header."

// openAPIServer is a Server Object.
type openAPIServer struct {
	URL         string `yaml:"url"`
	Description string `yaml:"description,omitempty"`
}

// securityScheme is a Security Scheme Object (apiKey form).
type securityScheme struct {
	Type        string `yaml:"type"`
	In          string `yaml:"in,omitempty"`
	Name        string `yaml:"name,omitempty"`
	Description string `yaml:"description,omitempty"`
}

// defaultServers returns the default servers block: a single relative-root entry.
// (A concrete --server URL is a PR11 flag.)
func defaultServers() []openAPIServer {
	return []openAPIServer{{URL: "/", Description: "Relative to the deployment host"}}
}

// securitySchemes returns the components.securitySchemes map. The framework
// resolves the tenant from a request header (apiKey-in-header, default
// X-Tenant-ID, overridable via Config.TenantHeader); bearer/oauth schemes can
// be added here later without restructuring.
func (g *OpenAPIGenerator) securitySchemes() map[string]securityScheme {
	return map[string]securityScheme{
		tenantSecurityScheme: {Type: "apiKey", In: paramTypeHeader, Name: g.tenantHeader, Description: tenantSchemeDescription},
	}
}

// rootSecurity returns the document-level security requirement referencing the
// tenant apiKey scheme.
func rootSecurity() []map[string][]string {
	return []map[string][]string{{tenantSecurityScheme: {}}}
}

// getTitle returns the project title or default
// Built-in document defaults, the lowest-precedence fallback (used only when both
// the explicit config value and the analyzer-derived project value are empty).
const (
	defaultDocTitle       = "Go-Bricks API"
	defaultDocVersion     = "1.0.0"
	defaultDocDescription = "Generated API specification"
)

// getTitle resolves info.title with precedence: explicit config (CLI --title) >
// analyzer-derived project name (go.mod) > built-in default.
func (g *OpenAPIGenerator) getTitle(project *models.Project) string {
	if g.title != "" {
		return g.title
	}
	if project.Name != "" {
		return project.Name
	}
	return defaultDocTitle
}

// getVersion returns the project version or default
func (g *OpenAPIGenerator) getVersion(project *models.Project) string {
	if g.version != "" {
		return g.version
	}
	if project.Version != "" {
		return project.Version
	}
	return defaultDocVersion
}

// getDescription returns the project description or default
func (g *OpenAPIGenerator) getDescription(project *models.Project) string {
	if g.description != "" {
		return g.description
	}
	if project.Description != "" {
		return project.Description
	}
	return defaultDocDescription
}

// getAllRoutes flattens routes from all modules, preserving each route's owning
// module identity (stamping it when the analyzer did not — e.g. hand-built
// projects in tests) so later passes can namespace by module.
func (g *OpenAPIGenerator) getAllRoutes(project *models.Project) []models.Route {
	totalRoutes := 0
	for i := range project.Modules {
		totalRoutes += len(project.Modules[i].Routes)
	}
	routes := make([]models.Route, 0, totalRoutes)
	for mi := range project.Modules {
		module := &project.Modules[mi]
		for ri := range module.Routes {
			route := module.Routes[ri]
			if route.Module == "" {
				route.Module = module.Name
			}
			if route.Package == "" {
				route.Package = module.Package
			}
			routes = append(routes, route)
		}
	}
	return routes
}

// groupRoutesByPath groups routes by their path to avoid duplicate path keys in OpenAPI spec
func (g *OpenAPIGenerator) groupRoutesByPath(routes []models.Route) map[string][]models.Route {
	pathGroups := make(map[string][]models.Route)
	for i := range routes {
		path := routes[i].Path
		pathGroups[path] = append(pathGroups[path], routes[i])
	}
	return pathGroups
}

// buildPaths builds the paths object as a struct graph keyed by path. yaml.Marshal
// sorts map keys, giving the same deterministic path ordering the previous
// hand-rolled writer produced via sort.Strings.
func (g *OpenAPIGenerator) buildPaths(routes []models.Route, opIDs map[string]string) map[string]*OpenAPIPathItem {
	pathGroups := g.groupRoutesByPath(routes)
	paths := make(map[string]*OpenAPIPathItem, len(pathGroups))
	for path := range pathGroups {
		// Defensive guard: a valid OpenAPI path template must start with "/".
		// The analyzer already drops unresolvable paths; this rejects anything
		// that still slipped through rather than emitting an invalid document.
		if !strings.HasPrefix(path, "/") {
			continue
		}
		group := pathGroups[path]
		item := &OpenAPIPathItem{}
		for i := range group {
			g.assignOperation(item, &group[i], opIDs)
		}
		paths[path] = item
	}
	return paths
}

// emittedRoutes reduces routes to the set actually emitted: the first route per
// (method, path), in discovery order, mirroring assignOperation's first-wins
// de-dup. Schema gating, ref collection, and operationId assignment all run over
// this set so they agree with the emitted paths.
func emittedRoutes(routes []models.Route) []models.Route {
	seen := make(map[string]struct{}, len(routes))
	out := make([]models.Route, 0, len(routes))
	for i := range routes {
		k := routeKey(&routes[i])
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, routes[i])
	}
	return out
}

// assignOperation builds the operation for a route and attaches it to the path
// item under the matching HTTP method. The analyzer only emits the standard
// methods (analyzer.isHTTPMethod), so an unrecognized method is a no-op. A
// (method, path) already populated is left untouched (first-wins de-dup).
func (g *OpenAPIGenerator) assignOperation(item *OpenAPIPathItem, route *models.Route, opIDs map[string]string) {
	slot := item.methodSlot(strings.ToUpper(route.Method))
	if slot == nil || *slot != nil {
		return
	}
	*slot = g.buildOperation(route, opIDs)
}

// methodSlot returns a pointer to the operation field for an HTTP method, or nil
// for an unrecognized method.
func (item *OpenAPIPathItem) methodSlot(method string) **OpenAPIOperation {
	switch method {
	case httpMethodGet:
		return &item.Get
	case httpMethodPut:
		return &item.Put
	case httpMethodPost:
		return &item.Post
	case httpMethodDelete:
		return &item.Delete
	case httpMethodPatch:
		return &item.Patch
	case httpMethodHead:
		return &item.Head
	case httpMethodOptions:
		return &item.Options
	}
	return nil
}

// Parameter represents an OpenAPI parameter (path, query, or header). Field
// order matches the emitted document; Schema is always present, description and
// example are omitted when empty.
type Parameter struct {
	Name        string           `yaml:"name"`
	In          string           `yaml:"in"` // "path", "query", "header"
	Required    bool             `yaml:"required"`
	Description string           `yaml:"description,omitempty"`
	Schema      *OpenAPIProperty `yaml:"schema"`
	Example     any              `yaml:"example,omitempty"`
}

// buildOperation builds the Operation Object for a route. Empty tags/parameters
// and an absent request body are dropped by the struct's omitempty tags, matching
// the previous conditional text emission.
func (g *OpenAPIGenerator) buildOperation(route *models.Route, opIDs map[string]string) *OpenAPIOperation {
	op := &OpenAPIOperation{
		OperationID: g.getOperationID(route, opIDs),
		Summary:     g.getSummary(route),
		Description: route.Description,
		Tags:        route.Tags,
		Responses:   g.buildResponses(route),
	}

	// Parameters (path, query, header) plus the remaining body fields.
	params, _ := g.extractParameters(route)
	op.Parameters = appendMissingPathParams(params, route.Path)

	if g.documentsBody(route) {
		op.RequestBody = g.buildRequestBody(route.Request)
	}

	// Public routes opt out of the document-level tenant requirement by emitting
	// operation-level `security: []`. Only override when there IS a root tenant
	// requirement to override — with tenant security off, `security: []` would be
	// redundant noise.
	if route.Public && g.tenantAuth {
		empty := []map[string][]string{}
		op.Security = &empty
	}

	return op
}

// refComponentPrefix is the JSON-pointer prefix for component-schema $refs.
const refComponentPrefix = "#/components/schemas/"

// refPath returns the $ref pointer for a named component schema.
func refPath(name string) string {
	return refComponentPrefix + name
}

// joseTokenSchema is the Media Type schema for an application/jose payload. Per
// OpenAPI 3.0.1 the Media Type schema describes the on-the-wire shape — a
// base64url JOSE compact-serialization string token — NOT the decrypted
// plaintext shape. The plaintext component schema is referenced from the parent
// RequestBody/Response description instead.
func joseTokenSchema() *OpenAPIProperty {
	return &OpenAPIProperty{Type: typeString, Format: "jose"}
}

// joseDescription is the canonical RequestBody/Response description for a JOSE
// route. RequestBody and Response objects allow a description field (Media Type
// objects do not), so this is attached at the parent level. It names the
// plaintext component schema the decrypted payload conforms to.
func joseDescription(plaintextSchema string) string {
	if plaintextSchema == "" {
		return joseUndocumentedDescription
	}
	return fmt.Sprintf(
		"JOSE compact serialization (signed-then-encrypted). The wire payload\n"+
			"is a base64url-encoded JWE compact form whose plaintext, after\n"+
			"decrypt+verify, conforms to the %s schema —\n"+
			"see %s.\n",
		plaintextSchema, refPath(plaintextSchema))
}

// joseUndocumentedDescription is joseDescription for a JOSE request or
// response whose plaintext type is a struct Marshaler type (#111): it names
// no component, not even the generic SuccessResponse, whose object data its
// plaintext need not match.
const joseUndocumentedDescription = "JOSE compact serialization (signed-then-encrypted). The wire payload\n" +
	"is a base64url-encoded JWE compact form whose plaintext, after\n" +
	"decrypt+verify, is its type's own JSON encoding, which is not documented.\n"

// joseEnvelopeDescription is joseDescription for a server.ResultWithMeta[T]
// response (issue 145): go-bricks seals its {data, meta} envelope, where a
// server.Result[T] or bare payload is sealed alone. plaintextSchema is the
// component data conforms to, or "" for an undocumented payload.
func joseEnvelopeDescription(plaintextSchema string) string {
	data := "data is its type's own JSON encoding, which is not documented;\n"
	if plaintextSchema != "" {
		data = fmt.Sprintf("data conforms to the %s schema — see\n%s;\n", plaintextSchema, refPath(plaintextSchema))
	}
	return "JOSE compact serialization (signed-then-encrypted). The wire payload\n" +
		"is a base64url-encoded JWE compact form whose plaintext, after\n" +
		"decrypt+verify, is a {data, meta} envelope:\n" + data +
		"meta holds timestamp, traceId and any keys the handler adds.\n"
}

// joseSuccessDescription is a JOSE route's success description. An untyped
// payload falls back to the SuccessResponse component, which is the whole
// envelope already, so only a typed or undocumented one is described inside it.
func (g *OpenAPIGenerator) joseSuccessDescription(route *models.Route) string {
	plaintext := g.successPlaintextSchema(route)
	if route.ResultWrapper == models.ResultWrapperResultWithMeta && !untypedPayload(route.Response) {
		return joseEnvelopeDescription(plaintext)
	}
	return joseDescription(plaintext)
}

// joseAnonymousDescription is joseDescription for a JOSE request of anonymous
// struct type (issue 171): its plaintext is that struct, which has no
// component to name.
const joseAnonymousDescription = "JOSE compact serialization (signed-then-encrypted). The wire payload\n" +
	"is a base64url-encoded JWE compact form whose plaintext, after\n" +
	"decrypt+verify, is the JSON encoding of the handler's anonymous\n" +
	"request struct, which has no schema component.\n"

// joseRequestDescription is a JOSE request's RequestBody description: an
// anonymous struct request's, whose Resolution is the struct itself, names
// no component (joseAnonymousDescription); any other's is joseDescription of
// its Name.
func joseRequestDescription(req *models.TypeInfo) string {
	if req.Name == "" && req.Resolution != nil && req.Resolution.Kind == models.ShapeStruct {
		return joseAnonymousDescription
	}
	return joseDescription(req.Name)
}

// jsonMediaRef builds a single-entry application/json content map whose schema is
// a $ref to the named component.
func jsonMediaRef(name string) map[string]*OpenAPIMediaType {
	return map[string]*OpenAPIMediaType{mediaJSON: {Schema: &OpenAPIProperty{Ref: refPath(name)}}}
}

// buildResponses builds the responses object for a route.
//
// Success response: the status code is the one the handler's result constructor
// implies (server.Created -> 201, Accepted -> 202, NewResult(n) -> n,
// NoContentResult -> 204), defaulting to 200. The body shape depends on the
// route flavour:
//   - NoContent       -> no body (204, or 304 when nothing else is served).
//   - JOSE response    -> a single application/jose string token; the Response
//     description names the plaintext component the decrypted payload conforms to.
//   - RawResponse      -> the bare payload schema ($ref to the response component),
//     bypassing the data/meta envelope (Strangler-Fig migration).
//   - default          -> the standard envelope {data: <$ref to response>, meta},
//     which is what finally references the response component the analyzer
//     discovered (closing the "orphan component" window).
//
// Error responses: 400 and 500 are always present. 400 covers binding AND
// validation failures — go-bricks (v0.45 through v0.75) returns 400 with
// details.validationErrors for both; 422 only arises from handler-level
// BusinessLogicError, which is invisible to static analysis, so it is never
// emitted here. A route that documents a request body, and every JOSE route, also
// answers 413 to a body over the size limit. The error schema
// is JOSEErrorEnvelope for JOSE routes' pre-trust failures (they leak nothing
// beyond {code,message}; later ones are sealed, see addSealedError),
// RawErrorResponse for raw routes, and ErrorResponse otherwise.
//
// JOSE 4xx schema selection is driven by EITHER side carrying jose tags. The
// runtime enforces bidirectional symmetry at registration, but the analyzer runs
// statically against source so we can encounter asymmetric setups; in any such
// case the pre-trust failure path is still routed through the JOSE
// plaintext-minimal envelope by the runtime, so the OpenAPI spec must reflect that.
func (g *OpenAPIGenerator) buildResponses(route *models.Route) map[string]*OpenAPIResponse {
	if route.WebSocket {
		return webSocketResponses(route)
	}
	joseResponse := route.Response != nil && route.Response.JOSE
	noContent := route.Response != nil && route.Response.NoContent

	successCode := successStatusCode(route, noContent)
	success := &OpenAPIResponse{Description: g.successDescription(route, successCode, noContent)}
	switch {
	case noContent:
		// 204 or 304: no response body.
	case joseResponse:
		// Description on the Response Object names the plaintext schema; the Media
		// Type schema describes the wire shape (a string token).
		success.Description = g.joseSuccessDescription(route)
		success.Content = map[string]*OpenAPIMediaType{mediaJOSE: {Schema: joseTokenSchema()}}
	case route.RawResponse:
		success.Content = map[string]*OpenAPIMediaType{mediaJSON: {Schema: responsePayloadSchema(route.Response)}}
	default:
		success.Content = map[string]*OpenAPIMediaType{mediaJSON: {Schema: successEnvelopeSchema(route.Response, route.Meta)}}
	}
	success.Headers = responseHeaders(route.ResponseHeaders)

	// Pre-trust failures on JOSE routes are plaintext minimal envelopes per the
	// security model: when decrypt/verify fails the peer is unauthenticated and
	// the server leaks nothing beyond {code,message}. errorSchemaName is shared with
	// the standard-schema gating so the two can never disagree.
	errorSchema := errorSchemaName(route)

	responses := map[string]*OpenAPIResponse{
		"400": {Description: "Bad Request — malformed request or failed validation", Content: jsonMediaRef(errorSchema)},
		"500": {Description: "Internal Server Error", Content: jsonMediaRef(errorSchema)},
	}
	// JOSE routes carry the full pre-trust failure catalog: 401 for
	// decrypt/verify/kid failures (the primary class), 415 for a plaintext
	// request on a sealed route. Pre-trust failures are never sealed (no
	// established keys); every failure after inbound verify is. A 400
	// (malformed token, or failed validation) and a 500 can be either, so they
	// carry both media types; the framework's own 401, 413 and 415 only
	// happen before verify.
	if g.answersBodyTooLarge(route) {
		responses["413"] = bodyTooLargeResponse(errorSchema)
	}
	if errorSchema == schemaJOSEErrorEnvelope {
		responses["401"] = &OpenAPIResponse{
			Description: "Unauthorized — JOSE decrypt/verify failure (" + joseAuthFailureCodes + ")",
			Content:     jsonMediaRef(errorSchema),
		}
		responses["415"] = &OpenAPIResponse{
			Description: "Unsupported Media Type — plaintext request on a JOSE route (JOSE_PLAINTEXT_REJECTED)",
			Content:     jsonMediaRef(errorSchema),
		}
		addSealedError(responses["400"])
		addSealedError(responses["500"])
	}
	addDeclaredErrorResponses(responses, route, errorSchema)
	if route.NotModified {
		// go-bricks copies the result's headers onto a 304 too, and an ETag
		// belongs on both answers.
		responses[statusNotModified] = &OpenAPIResponse{Description: descNotModified, Headers: responseHeaders(route.ResponseHeaders)}
	}
	// Assign the success entry LAST so a success status that overlaps an error code
	// (e.g. a handler that returns NewResult(400, ...) as a non-error Result) keeps
	// the documented success response rather than being clobbered by the 400 entry.
	responses[successCode] = success
	return responses
}

// webSocketResponses are the answers of a websocket.Handle route (go-bricks
// v0.77.0+, ADR-203). Its messages are text the module encodes itself, so they
// have no schema. A refusal by the framework or the route's Open function is
// the standard error envelope; one by the handshake check, which runs after
// Open, is plain text: 400 and 426 for a bad handshake, 403 for a browser page
// from another origin.
func webSocketResponses(route *models.Route) map[string]*OpenAPIResponse {
	envelope := errorSchemaName(route)
	plainText := func() *OpenAPIMediaType {
		return &OpenAPIMediaType{Schema: &OpenAPIProperty{Type: typeString}}
	}
	either := func() map[string]*OpenAPIMediaType {
		content := jsonMediaRef(envelope)
		content[mediaText] = plainText()
		return content
	}
	responses := map[string]*OpenAPIResponse{
		"101": {Description: "Switching Protocols — the connection becomes a WebSocket carrying text messages"},
		"400": {Description: "Bad Request — malformed request or WebSocket handshake", Content: either()},
		"403": {Description: "Forbidden — connection refused, or opened by a browser page from another origin", Content: either()},
		"426": {
			Description: "Upgrade Required — the request is not a WebSocket handshake",
			Content:     map[string]*OpenAPIMediaType{mediaText: plainText()},
		},
		"429": {Description: "Too Many Requests — the tenant has too many open connections", Content: jsonMediaRef(envelope)},
		"500": {Description: "Internal Server Error", Content: jsonMediaRef(envelope)},
		"503": {Description: "Service Unavailable — too many open connections, or the server is shutting down", Content: jsonMediaRef(envelope)},
	}
	if slices.Contains(route.ErrorStatuses, http.StatusUpgradeRequired) {
		responses["426"].Content = either() // Open answers it too, in the envelope
	}
	addDeclaredErrorResponses(responses, route, envelope)
	return responses
}

// bodyTooLargeResponse is the 413 of a route that reads a body: go-bricks
// v0.73.0+ answers it with code BODY_TOO_LARGE when the body is over
// server.bodylimit, and a JOSE route with JOSE_BODY_TOO_LARGE (v0.56.0+) when
// it meets the limit itself. A Content-Length over the limit is refused before
// the route is reached, in the standard envelope, so a raw or JOSE route
// answers in that one or its own.
func bodyTooLargeResponse(errorSchema string) *OpenAPIResponse {
	response := &OpenAPIResponse{
		Description: "Request Entity Too Large — request body over the server's size limit (BODY_TOO_LARGE)",
		Content:     jsonMediaRef(errorSchema),
	}
	if errorSchema == schemaErrorResponse {
		return response
	}
	if errorSchema == schemaJOSEErrorEnvelope {
		response.Description = "Request Entity Too Large — request body over the server's size limit (BODY_TOO_LARGE) or the JOSE one (" + joseBodyTooLargeCode + ")"
	}
	response.Content[mediaJSON].Schema = &OpenAPIProperty{AnyOf: []*OpenAPIProperty{
		{Ref: refPath(schemaErrorResponse)}, {Ref: refPath(errorSchema)},
	}}
	return response
}

// answersBodyTooLarge reports whether route documents a 413: when it has a
// request body, and on every JOSE route. Shared by buildResponses (emit) and
// createStandardSchemas (gate) so they cannot diverge.
func (g *OpenAPIGenerator) answersBodyTooLarge(route *models.Route) bool {
	return errorSchemaName(route) == schemaJOSEErrorEnvelope || g.documentsBody(route)
}

// documentsBody reports whether route's operation has a request body: when
// there are body fields, OR when the route is JOSE-tagged (a JOSE request type
// may have only the sentinel field, with all "plaintext" fields filtered into
// header/path/query params or absent — but the route still expects an
// application/jose payload on the wire), OR when the request carries a
// Resolution: a struct Marshaler request (#111) keeps only its parameters in
// Fields, and a text one may have no exported field.
func (g *OpenAPIGenerator) documentsBody(route *models.Route) bool {
	if route.Request == nil {
		return false
	}
	_, bodyFields := g.extractParameters(route)
	return len(bodyFields) > 0 || route.Request.JOSE || route.Request.Resolution != nil
}

// responseHeaders documents each header name as a string-typed Header Object
// with no description, example or required, or returns nil for none so the
// response carries no headers key. go-bricks copies Result.Headers onto every
// success flavor, a bodiless 204 or 304 included, and never onto an error response.
func responseHeaders(names []string) map[string]*OpenAPIHeader {
	if len(names) == 0 {
		return nil
	}
	headers := make(map[string]*OpenAPIHeader, len(names))
	for _, name := range names {
		headers[name] = &OpenAPIHeader{Schema: &OpenAPIProperty{Type: typeString}}
	}
	return headers
}

// addSealedError documents that a JOSE route also answers response sealed: an
// application/jose token whose plaintext, named in the description since the
// media type's schema is the token, is the standard ErrorResponse envelope and
// not the pre-trust one. It does nothing to a response that has it already.
func addSealedError(response *OpenAPIResponse) {
	if _, sealed := response.Content[mediaJOSE]; sealed {
		return
	}
	if response.Content == nil {
		response.Content = make(map[string]*OpenAPIMediaType, 1)
	}
	response.Content[mediaJOSE] = &OpenAPIMediaType{Schema: joseTokenSchema()}
	response.Description += ". The application/jose body decrypts to the " + schemaErrorResponse +
		" schema — see " + refPath(schemaErrorResponse) + "."
}

// addDeclaredErrorResponses adds one response per status the handler can
// return, declared by the route's `//openapi:errors` Directive or inferred,
// reusing the route's error-envelope $ref and describing each with the
// canonical HTTP status text. A code already present — the 400/500 baseline,
// or a repeat in the directive itself — is skipped silently, so the baseline
// is never rewritten by a declaration.
//
// A JOSE route's handler runs after inbound verify, so its errors are sealed
// (addSealedError): a new code is application/jose only, and one the framework
// also answers before verify (401, 413, 415) gains it beside its own body.
func addDeclaredErrorResponses(responses map[string]*OpenAPIResponse, route *models.Route, errorSchema string) {
	sealed := errorSchema == schemaJOSEErrorEnvelope
	for _, code := range route.ErrorStatuses {
		key := strconv.Itoa(code)
		response, exists := responses[key]
		if !exists {
			response = &OpenAPIResponse{Description: errorStatusDescription(code)}
			responses[key] = response
		}
		switch {
		case sealed:
			addSealedError(response)
		case !exists:
			response.Content = jsonMediaRef(errorSchema)
		}
	}
}

// errorStatusDescription is the canonical HTTP status text for code, falling
// back to a generic phrase for a code net/http does not name — a response
// object must carry a non-empty description to be a valid OpenAPI document.
func errorStatusDescription(code int) string {
	if text := http.StatusText(code); text != "" {
		return text
	}
	return "HTTP " + strconv.Itoa(code)
}

// The response a 304 documents, alone or beside the success response.
const (
	statusNotModified = "304"
	descNotModified   = "Not Modified"
)

// successStatusCode resolves the success response code as a string key. A
// bodiless response (NoContent) is a 204, or a 304 when that is the status;
// otherwise the constructor-derived SuccessStatus is used when set, defaulting
// to 200.
func successStatusCode(route *models.Route, noContent bool) string {
	if noContent && route.SuccessStatus != http.StatusNotModified {
		return "204"
	}
	if route.SuccessStatus != 0 {
		return strconv.Itoa(route.SuccessStatus)
	}
	return "200"
}

// successDescription returns a human description for the success response,
// preferring a status-specific phrase over the method-derived default.
func (g *OpenAPIGenerator) successDescription(route *models.Route, code string, noContent bool) string {
	switch {
	case code == statusNotModified:
		return descNotModified
	case noContent:
		return "No Content"
	case code == "201":
		return respDescCreated
	case code == "202":
		return "Request accepted for processing"
	default:
		return g.getResponseDescription(route.Method)
	}
}

// successPlaintextSchema names the plaintext component a JOSE response decrypts
// to, falling back to the generic SuccessResponse envelope when the handler
// declares no typed response. A struct Marshaler payload (#111), which carries
// a Resolution instead of a Name, names none: "" (joseUndocumentedDescription).
func (g *OpenAPIGenerator) successPlaintextSchema(route *models.Route) string {
	resp := route.Response
	switch {
	case untypedPayload(resp):
		return schemaSuccessResponse
	case resp.Name != "":
		return schemaName(resp)
	default:
		return ""
	}
}

// untypedPayload reports whether resp carries no type to document. It reads
// resp rather than a schema name, which a project's own SuccessResponse type
// can share with the generic fallback.
func untypedPayload(resp *models.TypeInfo) bool {
	return resp == nil || (resp.Name == "" && resp.Resolution == nil)
}

// successEnvelopeSchema builds the inline {data, meta} success envelope. data is
// the payload's schema (responsePayloadSchema); a bare untyped object (the
// handler returned an untyped or unresolved payload) is annotated. meta is the
// framework block, joined by the route's `//openapi:meta` type when it has one
// (routeMetaSchema).
func successEnvelopeSchema(response, meta *models.TypeInfo) *OpenAPIProperty {
	data := responsePayloadSchema(response)
	if data.Ref == "" && data.Type == typeObject && data.AdditionalProperties == nil && !inlineStructPayload(response) {
		// Only the bare untyped object is the fallback — annotate it for
		// readers. A map or array schema (Result[map[string]int64], or the
		// recursion-cut map of Result[Tree], which still counts as an untyped
		// payload) is not that bare object and takes no such annotation, nor
		// is an anonymous struct's inline object, even an empty one.
		data.Description = responseDataDescription
	}
	return &OpenAPIProperty{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			propNameData: data,
			propNameMeta: routeMetaSchema(meta),
		},
	}
}

// routeMetaSchema is a success envelope's meta: the framework block alone, or,
// for a route whose `//openapi:meta` Directive applied (issue 69),
// allOf: [<the framework block, unchanged>, {$ref: <the meta type>}]. go-bricks
// merges the handler's meta map into the block it writes, so the document
// promises both.
func routeMetaSchema(meta *models.TypeInfo) *OpenAPIProperty {
	if meta == nil {
		return metaEnvelopeSchema()
	}
	return &OpenAPIProperty{AllOf: []*OpenAPIProperty{metaEnvelopeSchema(), {Ref: refPath(schemaName(meta))}}}
}

// inlineStructPayload reports whether a payload is an anonymous struct
// (issue 118): its Resolution, every pointer shed, is documented inline as an
// object. It is typed, like a registered struct's $ref, so it is not the
// untyped fallback whatever its properties; keyed on the Resolution, since an
// empty struct{} emits the same bare object the fallback does.
func inlineStructPayload(ti *models.TypeInfo) bool {
	return ti != nil && ti.Resolution != nil && stripPointers(*ti.Resolution).Kind == models.ShapeStruct
}

// metaEnvelopeSchema is the framework-authoritative envelope metadata block.
// timestamp and traceId are always populated by the response writer.
func metaEnvelopeSchema() *OpenAPIProperty {
	return &OpenAPIProperty{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			"timestamp": {Type: typeString, Format: formatDateTime, Description: "RFC3339 response timestamp"},
			"traceId":   {Type: typeString, Description: "W3C trace identifier for the request"},
		},
	}
}

// responsePayloadSchema returns the bare schema of a response payload. A
// payload the analyzer resolved (Resolution) is typed exactly as a struct
// field of its type is, every pointer level shed and never nullable. A
// registered project struct is a $ref to its component, an array of them for
// a registered struct slice ([]Item). Anything else, meaning no payload or
// the warned fallback whose name the analyzer cleared, is typed from its Shape,
// which for a name that resolved to nothing is the untyped object.
func responsePayloadSchema(response *models.TypeInfo) *OpenAPIProperty {
	switch {
	case response == nil:
		return &OpenAPIProperty{Type: typeObject}
	case response.Resolution != nil:
		return payloadShapeSchema(*response.Resolution)
	case response.Name == "" && response.Shape != nil:
		return payloadShapeSchema(*response.Shape)
	case response.Name == "":
		return &OpenAPIProperty{Type: typeObject}
	case response.Shape != nil && isSequence(*response.Shape):
		return structSlicePayloadSchema(response)
	default:
		return &OpenAPIProperty{Ref: refPath(schemaName(response))}
	}
}

// payloadShapeSchema types a payload shape as setTypeAndFormat types a field.
func payloadShapeSchema(s models.TypeShape) *OpenAPIProperty {
	prop := &OpenAPIProperty{}
	setTypeAndFormat(prop, s)
	return prop
}

// structSlicePayloadSchema documents a slice or array payload of a registered
// project struct ([]Item, []*Item, [2]Address): Name is the element's
// component, so items is always its $ref. Only a registered project struct
// reaches here (the analyzer's shedRegisteredPayloadShape); a genuine
// well-known element ([]time.Time, []uuid.UUID from google/uuid) carries a
// Resolution and is typed inline by payloadShapeSchema, so a project struct
// spelled like one (a local uuid.UUID) still gets its own component.
func structSlicePayloadSchema(response *models.TypeInfo) *OpenAPIProperty {
	return &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Ref: refPath(schemaName(response))}}
}

// setWellKnown stamps a resolved well-known type onto prop. The format is
// written only when the entry has one; json.RawMessage has neither, so its
// schema stays untyped ({}).
func setWellKnown(prop *OpenAPIProperty, wk wellKnownType) {
	prop.Type = wk.typ
	if wk.format != "" {
		prop.Format = wk.format
	}
}

// getOperationID generates an operation ID for a route
func (g *OpenAPIGenerator) getOperationID(route *models.Route, opIDs map[string]string) string {
	if id, ok := opIDs[routeKey(route)]; ok {
		return id
	}
	return g.baseOperationID(route) // defensive fallback (route not in the pre-pass)
}

// routeKey identifies a route by its emitted slot (method + path); unique because
// assignOperation de-dups duplicate (method, path) pairs first-wins.
func routeKey(route *models.Route) string {
	return strings.ToUpper(route.Method) + " " + route.Path
}

// assignOperationIDs assigns a deterministic, collision-free operationId to every
// route: an explicit WithHandlerName id verbatim, else a module-qualified handler
// name (usersGetUser), with a numeric suffix on any remaining collision. Routes
// are processed in sorted key order so the assignment is stable across runs.
func (g *OpenAPIGenerator) assignOperationIDs(routes []models.Route) map[string]string {
	keys := make([]string, 0, len(routes))
	byKey := make(map[string]*models.Route, len(routes))
	for i := range routes {
		k := routeKey(&routes[i])
		// First-wins, mirroring assignOperation: the FIRST route for a (method,
		// path) is the one emitted, so its handler must drive the operationId.
		if _, seen := byKey[k]; seen {
			continue
		}
		byKey[k] = &routes[i]
		keys = append(keys, k)
	}
	sort.Strings(keys)

	used := make(map[string]struct{}, len(routes))
	out := make(map[string]string, len(routes))
	for _, k := range keys {
		if _, done := out[k]; done {
			continue // duplicate (method, path) — one operation emitted
		}
		base := g.baseOperationID(byKey[k])
		id := base
		for n := 2; ; n++ {
			if _, taken := used[id]; !taken {
				break
			}
			id = base + strconv.Itoa(n)
		}
		used[id] = struct{}{}
		out[k] = id
	}
	return out
}

// baseOperationID derives a route's un-deduplicated operationId: an explicit
// WithHandlerName id is used as-is; otherwise the handler method name is
// module-qualified (module "users" + "getUser" -> "usersGetUser"), falling back
// to method+path when no handler name was resolved. The caller may still append a
// numeric suffix if two routes produce the same base — operationIds must be
// unique, so even an explicit id is suffixed on the (rare) explicit collision.
func (g *OpenAPIGenerator) baseOperationID(route *models.Route) string {
	if route.OperationID != "" {
		return route.OperationID
	}
	name := route.HandlerName
	if name == "" {
		cleanPath := strings.ReplaceAll(route.Path, "/", "_")
		cleanPath = strings.ReplaceAll(cleanPath, ":", "")
		return strings.ToLower(route.Method) + cleanPath
	}
	if route.Module != "" {
		return lowerFirst(route.Module) + upperFirst(name)
	}
	return name
}

// lowerFirst / upperFirst adjust the first rune's case for camelCase joining.
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// getSummary returns the route summary or generates one
func (g *OpenAPIGenerator) getSummary(route *models.Route) string {
	if route.Summary != "" {
		return route.Summary
	}
	return fmt.Sprintf("%s %s", route.Method, route.Path)
}

// getResponseDescription returns a description based on HTTP method, used for the
// 200 success case. The method is normalized to upper-case (consistent with
// assignOperation) so a lowercase/mixed-case input still maps to the right
// description rather than silently falling through to the generic default.
//
// POST maps to the generic "Successful response", NOT "Resource created": a 201
// is described as created by successDescription's status branch, so a POST that
// returns 200 (e.g. a query-by-POST endpoint) is not mislabeled as a creation.
func (g *OpenAPIGenerator) getResponseDescription(method string) string {
	switch strings.ToUpper(method) {
	case httpMethodGet, httpMethodPost:
		return respDescSuccess
	case httpMethodPut:
		return "Resource updated successfully"
	case httpMethodDelete:
		return "Resource deleted successfully"
	case httpMethodPatch:
		return "Resource partially updated"
	default:
		return respDescSuccess
	}
}

// marshalYAMLSection marshals a section with proper indentation
func (g *OpenAPIGenerator) marshalYAMLSection(sectionName string, data any) (string, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)

	// Create a map with the section name as key
	section := map[string]any{
		sectionName: data,
	}

	err := encoder.Encode(section)
	if err != nil {
		return "", err
	}

	if err := encoder.Close(); err != nil {
		return "", fmt.Errorf("failed to close YAML encoder: %w", err)
	}

	return buf.String(), nil
}

// errorSchemaName returns the error-component name a route's 4xx/5xx responses
// reference: JOSEErrorEnvelope for JOSE routes (request or response tagged),
// RawErrorResponse for raw-response routes, else ErrorResponse. Shared by
// buildResponses (emit) and createStandardSchemas (gate) so they cannot diverge.
func errorSchemaName(route *models.Route) string {
	joseRoute := (route.Response != nil && route.Response.JOSE) ||
		(route.Request != nil && route.Request.JOSE)
	switch {
	case joseRoute:
		return schemaJOSEErrorEnvelope
	case route.RawResponse:
		return schemaRawErrorResponse
	default:
		return schemaErrorResponse
	}
}

// createStandardSchemas returns only the common schemas actually referenced by
// the given routes, so the document carries no unused components. The error
// schema per route is selected by errorSchemaName (shared with buildResponses),
// and a 413 always refers to ErrorResponse too (bodyTooLargeResponse);
// SuccessResponse is added only when a JOSE route falls back to the generic
// envelope (an untyped JOSE response, mirroring successPlaintextSchema).
func (g *OpenAPIGenerator) createStandardSchemas(routes []models.Route) map[string]*OpenAPISchema {
	builders := map[string]func() *OpenAPISchema{
		schemaErrorResponse:     errorResponseSchema,
		schemaJOSEErrorEnvelope: joseErrorEnvelopeSchema,
		schemaRawErrorResponse:  rawErrorResponseSchema,
		schemaSuccessResponse:   successResponseSchema,
	}
	used := make(map[string]bool, len(builders))
	for i := range routes {
		r := &routes[i]
		used[errorSchemaName(r)] = true
		if g.answersBodyTooLarge(r) {
			used[schemaErrorResponse] = true
		}
		if r.Response != nil && r.Response.JOSE && untypedPayload(r.Response) {
			used[schemaSuccessResponse] = true
		}
	}

	out := make(map[string]*OpenAPISchema, len(used))
	for name := range used {
		out[name] = builders[name]()
	}
	return out
}

// successResponseSchema is the generic data/meta envelope used as the JOSE
// plaintext-schema fallback (a typed route emits an inline envelope instead). Its
// meta reuses metaEnvelopeSchema so the documented shape never diverges.
func successResponseSchema() *OpenAPISchema {
	return &OpenAPISchema{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			propNameData: {Type: typeObject, Description: responseDataDescription},
			propNameMeta: metaEnvelopeSchema(),
		},
	}
}

// errorResponseSchema mirrors go-bricks' error envelope:
// {error:{code,message,details?}, meta:{timestamp,traceId}}. details carries
// contextual payloads — a 400 validation failure holds
// validationErrors: [{field,message}] — and go-bricks sends it only when
// app.debug is on in a development environment, so it is documented but not
// required. The shape follows go-bricks v0.61.0+: v0.45.0 through v0.60.x also
// sent a value key per entry and gated details on the environment alone.
func errorResponseSchema() *OpenAPISchema {
	return &OpenAPISchema{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			propNameError: {
				Type:        typeObject,
				Description: "Error details",
				Properties: map[string]*OpenAPIProperty{
					propNameCode:    {Type: typeString, Description: "Machine-readable error code (e.g. BAD_REQUEST, NOT_FOUND, INTERNAL_ERROR, or a custom business code)"},
					propNameMessage: {Type: typeString, Description: "Human-readable error message"},
					"details": {
						Type:        typeObject,
						Description: "Contextual error payload, sent only when app.debug is enabled in a development environment",
						Properties: map[string]*OpenAPIProperty{
							"validationErrors": {
								Type: typeArray,
								// Bounded for SAST hygiene (CKV_OPENAPI_21): validators
								// emit one entry per failed field/rule; 100 is a
								// generous ceiling for any real request struct.
								MaxItems:    intPtr(maxValidationErrorItems),
								Description: "Per-field validation failures (400 validation errors)",
								Items: &OpenAPIProperty{
									Type: typeObject,
									Properties: map[string]*OpenAPIProperty{
										"field":   {Type: typeString, Description: "Field that failed validation"},
										"message": {Type: typeString, Description: "Violated validation rule"},
									},
								},
							},
						},
					},
				},
			},
			propNameMeta: metaEnvelopeSchema(),
		},
		Required: []string{propNameError},
	}
}

// joseErrorEnvelopeSchema is the minimal plaintext error envelope for pre-trust
// JOSE failures — it intentionally omits traceId/timestamp/framework metadata (the
// peer is unauthenticated and must learn nothing beyond {code,message}).
func joseErrorEnvelopeSchema() *OpenAPISchema {
	return &OpenAPISchema{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			propNameCode:    {Type: typeString, Description: "Machine-readable JOSE error code (e.g., " + joseAuthFailureCodes + ", JOSE_PLAINTEXT_REJECTED, " + joseBodyTooLargeCode + ")"},
			propNameMessage: {Type: typeString, Description: "Constant-time generic message — never reveals which key was tried or which library detected the failure"},
		},
		Required: []string{propNameCode, propNameMessage},
	}
}

// rawErrorResponseSchema is the bare {code,message} payload for WithRawResponse()
// routes (no data/meta envelope), mirroring the framework's formatRawErrorResponse.
func rawErrorResponseSchema() *OpenAPISchema {
	return &OpenAPISchema{
		Type: typeObject,
		Properties: map[string]*OpenAPIProperty{
			propNameCode:    {Type: typeString, Description: "Machine-readable error code"},
			propNameMessage: {Type: typeString, Description: "Human-readable error message"},
		},
		Required: []string{propNameCode, propNameMessage},
	}
}

// generateSchemasFromTypes creates OpenAPI schemas from discovered type information
// generateSchemasFromTypes emits one component schema per registered type. The
// registry already contains every named struct reachable from a route's request
// or response (including nested, sliced, and recursive types), so iterating it
// produces a self-contained set of components with all $refs resolvable.
func (g *OpenAPIGenerator) generateSchemasFromTypes(types map[string]*models.TypeInfo, referenced map[string]bool) map[string]*OpenAPISchema {
	schemas := make(map[string]*OpenAPISchema, len(types))
	for _, ti := range types {
		// A params-only request type (every field a path/query/header param, no JSON
		// body) is represented purely as OpenAPI parameters; it has no requestBody
		// $ref, so emitting a component would leave an unused orphan — UNLESS it is
		// also referenced elsewhere (e.g. reused as a response), in which case the
		// $ref must resolve to an emitted component.
		if isParamsOnlyType(ti) && !referenced[schemaName(ti)] {
			continue
		}
		schema := g.typeInfoToSchema(ti)
		if schema == nil {
			// A nil entry, or a registered type with no serializable properties
			// (empty struct, all-unexported, or all json:"-"). If something
			// $refs the latter (a response payload or a field ref), emit an
			// empty object so the reference resolves; otherwise skip it (no
			// orphan component). schemaName has no nil guard, so nil is
			// screened out before it is reached.
			if ti == nil || !referenced[schemaName(ti)] {
				continue
			}
			schema = &OpenAPISchema{Type: typeObject}
		}
		schemas[schemaName(ti)] = schema
	}
	return schemas
}

// referencedSchemaNames collects every component name a document points at:
// typed (non-JOSE) response payloads, field/map-value refs across all types,
// the plaintext types of JOSE routes, and applied `//openapi:meta` types. Used
// so a type that is referenced is not skipped (which would leave the reference
// pointing at nothing). A response's
// Resolution is walked for $ref leaves exactly as a field's is; a request's own
// name still is not marked (unless JOSE), but the $ref targets of its Fields
// are (addRequestFieldRefs).
//
// Non-JOSE REQUEST types are deliberately NOT scanned, and that is safe: a
// request $ref is emitted only by buildRequestBody's non-JOSE jsonMediaRef
// branch, which is reachable only when len(bodyFields) > 0, which implies
// len(Fields) > 0, which implies typeInfoToSchema returns non-nil — and a
// non-nil schema is emitted unconditionally. So a request $ref can never dangle.
// Scanning request types here would instead force ORPHAN components for every
// params-only request type by flipping the guard in generateSchemasFromTypes
// (redocly's no-unused-components). Do not add them.
//
// A request's Fields are walked, though (addRequestFieldRefs): that marks only
// the components its fields' $ref leaves name, never the request itself. For a
// registered request it repeats what addFieldSchemaRefs marks. A struct
// Marshaler request (#111) is not in the registry and keeps only its
// parameters; its body, if any, comes from its Resolution, so its own name is
// never a $ref. This walk is the only marking its struct parameters get, and
// without it their $refs would dangle. A request's Resolution is walked too:
// an anonymous struct request (issue 171) has no name at all, and its inline
// requestBody $refs the structs its body fields name, which only that walk
// marks.
//
// The other half of that invariant lives in generateSchemasFromTypes: a type with
// non-empty Fields but ZERO serializable properties (e.g. every field json:"-")
// still gets a non-nil schema from typeInfoToSchema and MUST keep being emitted
// unconditionally — a requestBody $ref points at it (extractParameters keys on
// param tags, not json tags, so such fields are body fields), and that type is
// not in this set. Do not "optimize" the `schema == nil` check there into a
// zero-properties check: it would drop the component and dangle that $ref. The
// json_excluded_request golden fixture locks this.
func referencedSchemaNames(routes []models.Route, types map[string]*models.TypeInfo) map[string]bool {
	out := make(map[string]bool)
	for i := range routes {
		r := &routes[i]
		// A response is referenced when its payload names a component (see
		// payloadNamesComponent). A non-JOSE one is emitted as a real data.$ref
		// (or a raw $ref) unless its payload is well-known or builtin and typed
		// inline. A JOSE response's wire schema is a string token rather than a
		// $ref, but joseDescription names the plaintext component in prose ("see
		// #/components/schemas/<Name>") whenever Name is set, so a named JOSE
		// payload is always referenced.
		// A bodiless (NoContent) response documents no body, so it marks
		// nothing: neither its Name nor its Resolution's refs.
		resp := bodyPayload(r.Response)
		if resp != nil && payloadNamesComponent(resp) {
			out[schemaName(resp)] = true
		}
		// A resolved payload names no component itself; the structs its
		// Resolution reaches are $ref'd from its schema.
		if resp != nil && resp.Resolution != nil {
			addRefNames(out, *resp.Resolution)
		}
		// Requests, by contrast, are referenced ONLY when JOSE — for the same
		// joseDescription prose reason. See the note above on why non-JOSE request
		// types must not be added here.
		if r.Request != nil && r.Request.JOSE && r.Request.Name != "" {
			out[schemaName(r.Request)] = true
		}
		addRequestFieldRefs(out, r.Request)
		// An applied `//openapi:meta` type is $ref'd from its route's envelope
		// meta, so it is emitted even with no property ({type: object}); its
		// nested refs are its registry entry's, marked by addFieldSchemaRefs.
		if r.Meta != nil {
			out[schemaName(r.Meta)] = true
		}
	}
	addFieldSchemaRefs(out, types)
	return out
}

// bodyPayload returns a response payload that documents a body, or nil for
// none: a nil response or a bodiless (NoContent) one, whose payload a 204
// route keeps (issue 144) but never puts on the wire.
func bodyPayload(resp *models.TypeInfo) *models.TypeInfo {
	if resp == nil || resp.NoContent {
		return nil
	}
	return resp
}

// addRequestFieldRefs marks the $ref leaves of a request's own Fields and of
// its Resolution. A registered request's Fields are its registry entry's, so
// this repeats what addFieldSchemaRefs marks; a struct Marshaler request
// (#111) is not in the registry and keeps only parameters, whose struct
// targets would otherwise go unmarked. An anonymous struct request (issue
// 171) is not in the registry either: its body fields live only in its
// Resolution, whose $ref targets its inline requestBody names. It never marks
// the request's own name.
func addRequestFieldRefs(out map[string]bool, req *models.TypeInfo) {
	if req == nil {
		return
	}
	for j := range req.Fields {
		addRefNames(out, req.Fields[j].ResolvedShape())
	}
	if req.Resolution != nil {
		addRefNames(out, *req.Resolution)
	}
}

// payloadNamesComponent reports whether a response payload points at the
// component its Name names. A JOSE payload always does: buildResponses' JOSE
// branch never inlines it, and successPlaintextSchema names the component in
// prose whenever Name is set. Otherwise it mirrors responsePayloadSchema's
// branches: a resolved payload names no component itself (a well-known one,
// time.Time, keeps its Name but is typed inline, so it must not mark that name
// referenced — a coincidental project struct of the same short name that
// nothing else references would be emitted as an orphan component); a
// registered struct slice always names its element; and a registered struct
// (no Shape) always does.
func payloadNamesComponent(ti *models.TypeInfo) bool {
	switch {
	case ti.Name == "":
		return false
	case ti.JOSE:
		return true
	case ti.Resolution != nil:
		return false
	default:
		return true
	}
}

// addFieldSchemaRefs marks every component named by a $ref leaf of a field's
// Resolution, at any depth, across all registered types, so a type reachable
// only from another type's field (rather than from a route) is still emitted.
//
// Nil entries are skipped. This guard is load-bearing: referencedSchemaNames is
// evaluated as an ARGUMENT to generateSchemasFromTypes, so this scan runs first
// and a nil entry would panic here before that function's own nil guard is ever
// reached.
func addFieldSchemaRefs(out map[string]bool, types map[string]*models.TypeInfo) {
	for _, ti := range types {
		if ti == nil {
			continue
		}
		for j := range ti.Fields {
			addRefNames(out, ti.Fields[j].ResolvedShape())
		}
	}
}

// addRefNames records every ShapeRef leaf of s, descending through pointer,
// slice, array and map elements, and through the fields of an anonymous
// struct, whose inline object $refs what they reference. A Marshaler leaf's
// Elem is never descended: nothing under it is emitted, so its refs would
// orphan components.
func addRefNames(out map[string]bool, s models.TypeShape) {
	switch s.Kind {
	case models.ShapePointer, models.ShapeSlice, models.ShapeArray, models.ShapeMap:
		if s.Elem != nil {
			addRefNames(out, *s.Elem)
		}
	case models.ShapeRef:
		out[s.Name] = true
	case models.ShapeStruct:
		addInlineRefNames(out, s.Struct)
	default:
		// Leaves that reference no component, Marshaler and recursive ones included.
	}
}

// addInlineRefNames records the ShapeRef leaves of an anonymous struct's
// fields, at any depth (addRefNames). An unextracted one has no fields.
func addInlineRefNames(out map[string]bool, st *models.AnonymousStruct) {
	if st == nil {
		return
	}
	for i := range st.Fields {
		addRefNames(out, st.Fields[i].ResolvedShape())
	}
}

// isParamsOnlyType reports whether a type's every field is a path/query/header
// param (no JSON body field) and it is not JOSE-tagged — i.e. it is referenced
// only as parameters, never as a body schema.
func isParamsOnlyType(ti *models.TypeInfo) bool {
	if ti == nil || ti.JOSE || len(ti.Fields) == 0 {
		return false
	}
	for i := range ti.Fields {
		if ti.Fields[i].ParamType == "" {
			return false // a body field — needs a component schema
		}
	}
	return true
}

// schemaName is the single source for a type's component-schema name (and the
// $ref that points at it). Centralized so name disambiguation across packages
// can be added in one place later.
func schemaName(ti *models.TypeInfo) string {
	return ti.Name
}

// routeTypeRegistry builds a flat type registry from the request/response types
// of a project's routes. It is the fallback used when project.Types is unset
// (e.g. a Project assembled directly rather than via the analyzer); it does not
// resolve nested types, which the analyzer's registry already includes.
func routeTypeRegistry(project *models.Project) map[string]*models.TypeInfo {
	types := make(map[string]*models.TypeInfo)
	add := func(ti *models.TypeInfo) {
		if ti == nil || ti.Name == "" {
			return
		}
		if _, ok := types[ti.Name]; !ok {
			types[ti.Name] = ti
		}
	}
	for mi := range project.Modules {
		for ri := range project.Modules[mi].Routes {
			route := &project.Modules[mi].Routes[ri]
			add(route.Request)
			add(bodyPayload(route.Response))
			add(route.Meta)
		}
	}
	return types
}

// typeInfoToSchema converts a TypeInfo to an OpenAPI schema: an object with
// the properties and required list objectProperties builds from its Fields.
func (g *OpenAPIGenerator) typeInfoToSchema(typeInfo *models.TypeInfo) *OpenAPISchema {
	if typeInfo == nil || len(typeInfo.Fields) == 0 {
		return nil
	}
	props, required := objectProperties(typeInfo.Fields)
	return &OpenAPISchema{Type: typeObject, Properties: props, Required: required}
}

// objectProperties builds an object's properties, keyed by propertyName, and
// its required list, sorted for consistent output, from its fields. A
// component (typeInfoToSchema) and an anonymous struct's inline object
// (setInlineObject) share it, so the two cannot drift. Both results are
// non-nil.
func objectProperties(fields []models.FieldInfo) (props map[string]*OpenAPIProperty, required []string) {
	props = make(map[string]*OpenAPIProperty)
	required = []string{}
	for i := range fields {
		field := &fields[i]
		name, ok := propertyName(field)
		if !ok {
			continue
		}
		props[name] = fieldProperty(field)
		if field.Required {
			required = append(required, name)
		}
	}
	sort.Strings(required)
	return props, required
}

// propertyName is a field's property key: its JSON name, else its Go name
// verbatim (URL, ID), as encoding/json writes a field with no tag or one
// whose tag names no key (json:",omitempty"). ok is false for a path, query
// or header param, emitted as an OpenAPI parameter (extractParameters), never
// as a property; for a bare json:"-" field (JSONSkip: json:"-," is keyed
// "-"); and for a field with neither a JSON name nor a Go name, which no JSON
// document can address (keyed "", it would also put "" in required).
func propertyName(field *models.FieldInfo) (string, bool) {
	if field.ParamType != "" || field.JSONSkip {
		return "", false
	}
	if field.JSONName != "" {
		return field.JSONName, true
	}
	if field.Name == "" {
		return "", false
	}
	return field.Name, true
}

// fieldInfoToProperty builds a field's schema and then applies its example:
// it is fieldProperty, as a method.
func (g *OpenAPIGenerator) fieldInfoToProperty(field *models.FieldInfo) *OpenAPIProperty {
	return fieldProperty(field)
}

// fieldProperty builds a field's schema and then applies its example. The
// example is applied here, after the property is fully built, because
// coercion needs the RESOLVED type — and bareFieldProperty's $ref path
// (refProperty) returns early without ever reaching setTypeAndFormat. It is
// the one place example coercion runs: the fieldInfoToProperty method wraps
// it, and an anonymous struct's inline object builds each of its fields'
// properties with it (objectProperties).
func fieldProperty(field *models.FieldInfo) *OpenAPIProperty {
	prop := bareFieldProperty(field)
	applyExample(prop, quotedScalarExample(field), isUnsignedLeaf(stripPointers(field.ResolvedShape())))
	return prop
}

// isUnsignedLeaf reports whether s is a builtin unsigned integer that the
// schema emits as format int64: uint and uint64, the two widths whose values
// can exceed math.MaxInt64 (#104). The schema alone cannot say so — a signed
// int64 with validate:"min=0" emits the same minimum: 0, format: int64.
func isUnsignedLeaf(s models.TypeShape) bool {
	return s.Kind == models.ShapePrimitive && (s.Name == goTypeUint || s.Name == goTypeUint64)
}

// quotedScalarExample returns the example text for applyExample: the field's
// own, except on a json ",string" scalar (#115). Its property is a string, but
// encoding/json decodes the quoted text as the Go scalar, so the example is
// kept only when the field without the option keeps it (coerced against the
// unquoted property: type, int32 range, uint floor, validate bounds), and
// then as the coerced value's text ("+05" becomes "5", "t" becomes "true"),
// which encoding/json reads back. It only filters; applyExample still
// coerces and stamps the example, once.
func quotedScalarExample(field *models.FieldInfo) string {
	if !field.JSONString || field.Example == "" {
		return field.Example
	}
	scalar := &OpenAPIProperty{}
	setTypeAndFormat(scalar, field.ResolvedShape())
	if !isQuotedScalar(field, scalar) {
		return field.Example
	}
	applyValidationConstraints(scalar, field)
	v := coerceExample(field.Example, scalar, isUnsignedLeaf(stripPointers(field.ResolvedShape())))
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// bareFieldProperty converts a FieldInfo to an OpenAPI property, without
// applying its example — see fieldProperty, which does, and which the
// fieldInfoToProperty method wraps. It types the field's Resolution
// (ResolvedShape): every named type already substituted, every struct leaf a
// ShapeRef, every anonymous struct an inline object (*struct{…} nullable).
func bareFieldProperty(field *models.FieldInfo) *OpenAPIProperty {
	resolved := field.ResolvedShape()
	target := stripPointers(resolved)
	// A struct field is a $ref. A $ref must stand alone — it carries no
	// sibling type/format or constraint keywords — so return early.
	if target.Kind == models.ShapeRef {
		return refProperty(field, target.Name)
	}

	prop := &OpenAPIProperty{Description: field.Description}
	setTypeAndFormat(prop, resolved)

	if isQuotedScalar(field, prop) {
		// json ",string": a fresh string property, so the scalar's format and
		// its type-derived bounds go with the discarded one, and no
		// validate keyword applies (#115, as for a text leaf, #111).
		prop = &OpenAPIProperty{Type: typeString, Description: field.Description}
	} else {
		// Apply the field's validate-tag constraints: collection/scalar rules
		// onto prop (incl. minItems/maxItems for slices), element-scope (dive)
		// rules onto the array's items.
		applyValidationConstraints(prop, field)
	}

	// JSON null only for a pointer to a scalar / well-known type: never to a
	// slice or map (out of scope), and never on a typeless ({}) schema, where
	// it would have nothing to extend (any/interface{}, Marshaler and
	// recursive leaves).
	if isPointerField(field) && !isSequence(target) && target.Kind != models.ShapeMap && prop.Type != "" {
		prop.Nullable = true
	}

	return prop
}

// refProperty builds the property for a field whose type (after every
// pointer) is a registered struct: a bare $ref, or, for a body pointer, the
// $ref wrapped in allOf so `nullable` has a declared type to extend. A $ref
// must stand alone — it carries no sibling type/format or constraint keywords
// — which is why this is a distinct path. A slice or map of structs takes the
// generic path; its $ref items stand alone there through
// applyValidationConstraints' Items.Ref guard.
func refProperty(field *models.FieldInfo, name string) *OpenAPIProperty {
	ref := &OpenAPIProperty{Ref: refPath(name)}
	if isPointerField(field) {
		// *Struct: `nullable` beside a bare $ref is ignored in OpenAPI 3.0, so
		// wrap the $ref in allOf. `type: object` is required for `nullable` to
		// have a declared type to extend — do not omit it.
		return &OpenAPIProperty{
			Type:        typeObject,
			AllOf:       []*OpenAPIProperty{ref},
			Nullable:    true,
			Description: field.Description,
		}
	}
	return ref
}

// isPointerField reports whether a field serializes JSON null (a Go pointer),
// which OpenAPI 3.0 models with `nullable: true`. It reads the Resolution, so
// a named pointer type (type PC *int64) counts.
//
// Parameters are excluded deliberately: extractParameters builds
// Parameter.Schema through fieldInfoToProperty too, and a path/query/header
// parameter carries URL or header text — never a JSON null. The two callers
// partition exactly on ParamType: the body-side caller is objectProperties,
// which builds both a component (typeInfoToSchema) and an anonymous struct's
// inline object (setInlineObject) and skips every field with ParamType != ""
// through propertyName. So this guard suppresses the parameter caller and
// nothing else.
func isPointerField(field *models.FieldInfo) bool {
	return field.ParamType == "" && field.ResolvedShape().Kind == models.ShapePointer
}

// stripPointers sheds every pointer level: JSON has no pointer, and the
// retired named-scalar path and shapeBaseName's $ref lookup both ignored
// pointer depth, so **Cents and **Address keep their schema (and **int64 is
// typed as *int64 is: #120's field rows).
func stripPointers(s models.TypeShape) models.TypeShape {
	for s.Kind == models.ShapePointer && s.Elem != nil {
		s = *s.Elem
	}
	return s
}

// isSequence reports whether s is a slice or a fixed-size array level. Every
// rule here treats the two alike except the base64 rules (wellKnownShape's
// []byte arm and constraintsFor's byteSlice test), which match a slice only:
// encoding/json base64-encodes a byte slice but writes a byte array element by
// element (#98).
func isSequence(s models.TypeShape) bool {
	return s.Kind == models.ShapeSlice || s.Kind == models.ShapeArray
}

// wellKnownType holds the OpenAPI type/format for a recognized stdlib/library
// type. ptrOnly marks a type encoding/json writes through methods that are
// all on the pointer: the entry types only a pointer to it (setTypeAndFormat).
type wellKnownType struct {
	typ     string
	format  string
	ptrOnly bool
}

// wellKnownFormats maps qualified Go types to their idiomatic OpenAPI schema.
// These types are NOT local structs (so the registry never refs them), and the
// default object fallback would lose their real wire shape:
//   - time.Time      -> RFC3339 string
//   - time.Duration  -> integer (int64): encoding/json (which go-bricks uses)
//     marshals a Duration as its underlying int64 nanosecond count — a JSON
//     number, NOT a string.
//   - uuid.UUID      -> uuid-formatted string
//   - json.RawMessage-> untyped schema ({}): it holds ANY JSON value (string,
//     number, array, boolean, null or object), exactly like any/interface{}.
//     The entry is empty but must stay. Without it the name falls to the
//     object fallback in setBasicTypeAndFormat, and a []json.RawMessage
//     payload's items to a dangling element $ref. A defined type over it
//     (type Raw json.RawMessage) is resolved by the analyzer to []byte; the
//     alias and direct uses keep this entry.
//   - json.Number    -> number, with no format: encoding/json writes the number
//     literal it holds, at any precision. Its Go kind is string, so it must
//     stay out of the analyzer's knownUnderlyingBuiltins — a string kind would
//     document it as a string. A local wrapper (type Amount json.Number) is
//     written as a string and is not matched here.
//   - time.Month / time.Weekday -> integer (int64): ints with no marshaler,
//     written as their number, unclamped (a zero Month is 0), so no range
//     bound is stamped. The analyzer also maps both to int in
//     knownUnderlyingBuiltins, so validate bounds and local wrappers resolve;
//     this entry types the positions that classification skips (registered
//     struct slice elements; fields and payloads resolve through
//     knownUnderlyingBuiltins at every depth).
//   - net.IP, netip.Addr, netip.Prefix, netip.AddrPort -> string, with no
//     format: each has a value MarshalText and a pointer UnmarshalText, so
//     encoding/json writes it as text (an IP of either family, a prefix, an
//     address with a port), never as its kind. They stay out of the
//     analyzer's knownUnderlyingBuiltins, which types by kind and ignores
//     methods. A defined type over net.IP drops MarshalText and is resolved
//     by the analyzer to []byte (base64); the alias and direct uses keep
//     this entry. os.FileMode and fs.FileMode are not here: the analyzer
//     resolves both to uint32 first, which keeps the uint32 type range an
//     entry here would lose.
//   - big.Int -> integer, big.Float and big.Rat -> string, each with no
//     format (they hold arbitrary precision), and only behind a pointer
//     (ptrOnly). Every marshal method of the three is on the pointer, so a
//     *big.Int, always addressable, is written through MarshalJSON as a JSON
//     number, and a *big.Float or *big.Rat through MarshalText as a string
//     ("1.5", "1/3"). A value one is written through them only where it
//     happens to be addressable, and as {} elsewhere (a map value, a payload
//     returned by value), so the analyzer resolves a value one in a body
//     position to a Marshaler leaf, and a value shape that still reaches here
//     is {} (ADR 0002).
//
// Matching is by name, spelled with the declaring package's name. The analyzer
// reads a field's or payload's qualifier through its file's imports and
// writes that spelling into the Resolution (t.Time under import t "time" is
// time.Time).
var wellKnownFormats = map[string]wellKnownType{
	goTypeTimeTime:      {typ: typeString, format: formatDateTime},
	goTypeTimeDuration:  {typ: typeInteger, format: formatInt64},
	goTypeUUID:          {typ: typeString, format: formatUUID},
	goTypeRawMessage:    {},
	goTypeJSONNumber:    {typ: typeNumber},
	goTypeTimeMonth:     {typ: typeInteger, format: formatInt64},
	goTypeTimeWeekday:   {typ: typeInteger, format: formatInt64},
	goTypeNetIP:         {typ: typeString},
	goTypeNetipAddr:     {typ: typeString},
	goTypeNetipPrefix:   {typ: typeString},
	goTypeNetipAddrPort: {typ: typeString},
	goTypeBigInt:        {typ: typeInteger, ptrOnly: true},
	goTypeBigFloat:      {typ: typeString, ptrOnly: true},
	goTypeBigRat:        {typ: typeString, ptrOnly: true},
}

// wellKnownShape resolves the well-known stdlib/library schemas by shape:
// []byte / []uint8 (matched on the element name so a []pkg.uint8 selector
// correctly misses), and the qualified names in wellKnownFormats (time.Time,
// time.Duration, uuid.UUID, json.RawMessage, json.Number, time.Month,
// time.Weekday, net.IP, netip.Addr, netip.Prefix, netip.AddrPort, big.Int,
// big.Float, big.Rat).
//
// encoding/json marshals a []byte as base64 text, which OpenAPI 3.0 spells
// `format: byte`; `binary` means raw octets, which no JSON or JOSE body carries.
// The rule matches a SLICE only: encoding/json writes a [N]byte array element
// by element, so an array (ShapeArray) falls through to the integer-array path.
func wellKnownShape(s models.TypeShape) (wellKnownType, bool) {
	if s.Kind == models.ShapeSlice && s.Elem != nil &&
		(s.Elem.Name == goTypeByte || s.Elem.Name == goTypeUint8) {
		return wellKnownType{typ: typeString, format: formatByte}, true
	}
	if s.Kind == models.ShapeNamed {
		wk, ok := wellKnownFormats[s.Name]
		return wk, ok
	}
	return wellKnownType{}, false
}

// setTypeAndFormat maps a field's resolved shape to OpenAPI type and format,
// recursing through slice, array and map elements. Every pointer level is
// shed first (stripPointers); a ptrOnly well-known type (big.Int) is typed
// only when shape is a pointer to it, and is {} otherwise. The Resolution-only leaves type as: a ref, a
// $ref; a kind-only scalar, its kind alone (#92: no format, no type-derived
// bounds); a text Marshaler leaf, a string (#111); a Marshaler or recursive
// leaf, {} (any JSON value), never descending into a Marshaler's Elem; a
// text or Marshaler leaf with a Stated schema, exactly that (#117). An
// anonymous struct is an inline object (setInlineObject).
func setTypeAndFormat(prop *OpenAPIProperty, shape models.TypeShape) {
	s := stripPointers(shape)

	// Well-known types first: []byte must win over the generic []T array branch,
	// and time.Time/uuid.UUID over the qualified-type object fallback.
	if wk, ok := wellKnownShape(s); ok {
		if !wk.ptrOnly || shape.Kind == models.ShapePointer {
			setWellKnown(prop, wk)
		}
		return
	}

	switch s.Kind {
	case models.ShapeSlice, models.ShapeArray:
		prop.Type = typeArray
		prop.Items = &OpenAPIProperty{}
		if s.Elem != nil {
			setTypeAndFormat(prop.Items, *s.Elem)
		}
	case models.ShapeMap:
		// Maps are objects with a typed additionalProperties (string-keyed).
		prop.Type = typeObject
		prop.AdditionalProperties = &OpenAPIProperty{}
		if s.Elem != nil {
			setTypeAndFormat(prop.AdditionalProperties, *s.Elem)
		}
	case models.ShapeRef:
		prop.Ref = refPath(s.Name)
	case models.ShapeKindOnly:
		prop.Type = s.Name
	case models.ShapeText, models.ShapeMarshaler:
		setMarshalerLeaf(prop, s)
	case models.ShapeRecursive:
		return // {}: any JSON value
	case models.ShapeStruct:
		setInlineObject(prop, s.Struct)
	default:
		setBasicTypeAndFormat(prop, s.Name)
	}
}

// setMarshalerLeaf types a Marshaler leaf: exactly its Stated schema's type
// and format when it has one (#117: no implied format, no unsigned floor),
// else a string for a text leaf (#111) and {} (any JSON value) for any other.
func setMarshalerLeaf(prop *OpenAPIProperty, s models.TypeShape) {
	switch {
	case s.Stated != nil:
		prop.Type, prop.Format = s.Stated.Type, s.Stated.Format
	case s.Kind == models.ShapeText:
		prop.Type = typeString
	default:
		// {}: any JSON value
	}
}

// setInlineObject types an anonymous struct: an object with the properties
// and required list a component of the same fields gets (objectProperties),
// written inline, since it has no name to be a component under. An
// unextracted one (a parameter's) has no fields and stays a bare object, as
// does an empty struct{}.
func setInlineObject(prop *OpenAPIProperty, st *models.AnonymousStruct) {
	prop.Type = typeObject
	if st == nil || len(st.Fields) == 0 {
		return
	}
	prop.Properties, prop.Required = objectProperties(st.Fields)
}

// setBasicTypeAndFormat maps a leaf type NAME to its OpenAPI type and format.
// A container's Name is "", and an unmodeled shape's is too, so both fall to
// the object default exactly as the "unknown" string did.
//
// It also writes the type-range pre-stamp: minimum: 0 on every unsigned width,
// and inclusive minimum/maximum on the widths narrower than their emitted
// format (narrowIntRanges). applyValidationConstraints runs afterwards and
// overwrites a stamped keyword only when the validate tag sets it, even with a
// looser bound (#107).
func setBasicTypeAndFormat(prop *OpenAPIProperty, name string) {
	switch name {
	case goTypeString:
		prop.Type = typeString
	// rune is Go's predeclared alias for int32.
	case goTypeInt8, goTypeInt16, goTypeInt32, goTypeRune:
		prop.Type = typeInteger
		prop.Format = formatInt32
	// byte is Go's predeclared alias for uint8. A bare byte reaches here; a
	// []byte is intercepted upstream by wellKnownShape as a base64 string.
	case goTypeUint8, goTypeUint16, goTypeByte:
		prop.Type = typeInteger
		prop.Format = formatInt32
		prop.Minimum = numberPtr(intNumber(0)) // unsigned: never negative
	// int is 64-bit on every 64-bit target, so it is documented as int64.
	case goTypeInt, goTypeInt64:
		prop.Type = typeInteger
		prop.Format = formatInt64
	// uint32 overflows int32, and uint is 64-bit on 64-bit targets. uint64
	// keeps int64 too, though values of 2^63 and above exceed it: no signed
	// format holds its whole range, and dropping the format would narrow
	// generated clients further.
	case goTypeUint, goTypeUint32, goTypeUint64:
		prop.Type = typeInteger
		prop.Format = formatInt64
		prop.Minimum = numberPtr(intNumber(0)) // unsigned: never negative
	case goTypeFloat32:
		prop.Type = typeNumber
		prop.Format = formatFloat
	case goTypeFloat64:
		prop.Type = typeNumber
		prop.Format = formatDouble
	case goTypeBool:
		prop.Type = typeBoolean
	case goTypeAny, goTypeInterface:
		// "any JSON value" — an empty schema permits scalars, arrays, objects,
		// and null, which `type: object` wrongly forbids. Leave prop untyped.
		return
	default:
		// Complex types (structs, maps, etc.) - use object or reference
		// Both maps and structs are represented as "object" in OpenAPI
		prop.Type = typeObject
	}
	stampNarrowIntRange(prop, name)
}

// intRange is a Go integer type's inclusive value range.
type intRange struct{ min, max int64 }

// narrowIntRanges holds the integer widths whose range is narrower than the
// format they are emitted with, so the format alone would admit values the Go
// type cannot hold (encoding/json and go-bricks param binding reject them).
var narrowIntRanges = map[string]intRange{
	goTypeInt8:   {math.MinInt8, math.MaxInt8},
	goTypeInt16:  {math.MinInt16, math.MaxInt16},
	goTypeUint8:  {0, math.MaxUint8},
	goTypeByte:   {0, math.MaxUint8},
	goTypeUint16: {0, math.MaxUint16},
	goTypeUint32: {0, math.MaxUint32},
}

// stampNarrowIntRange pre-stamps a narrow width's inclusive range onto prop;
// any other name is left alone. It never sets exclusiveMinimum/Maximum.
func stampNarrowIntRange(prop *OpenAPIProperty, name string) {
	r, ok := narrowIntRanges[name]
	if !ok {
		return
	}
	prop.Minimum = numberPtr(intNumber(r.min))
	prop.Maximum = numberPtr(intNumber(r.max))
}

// applyExample stamps a coerced `example` onto prop, or omits it entirely.
//
// OpenAPI 3.0 requires the example to match the schema's declared type, but the
// analyzer can only hand us the tag's raw string. Coercion therefore has to run
// AFTER the property's type is resolved — which is why its one production
// caller is fieldProperty, which applies it to the property bareFieldProperty
// has finished building. Parameter schemas (extractParameters, through the
// fieldInfoToProperty method) and objectProperties (a component's properties
// and an anonymous struct's inline object's) both reach it that way.
//
// A value that cannot be represented in the declared type is DROPPED rather than
// emitted: a missing example costs the reader one hint, an ill-typed one makes
// the whole document invalid.
func applyExample(prop *OpenAPIProperty, raw string, unsigned bool) {
	if prop == nil || raw == "" {
		return
	}
	// A sibling of $ref is invalid OpenAPI ("extra sibling fields: [example]").
	if prop.Ref != "" {
		return
	}
	if v := coerceExample(raw, prop, unsigned); v != nil {
		prop.Example = v
	}
}

// coerceExample converts the raw tag text to a value valid for prop's type, or
// returns nil when no valid representation exists. unsigned marks a uint/uint64
// field, whose integer example is parsed unsigned (see coerceIntegerExample).
func coerceExample(raw string, prop *OpenAPIProperty, unsigned bool) any {
	switch prop.Type {
	case typeString, "":
		// "" is the untyped schema emitted for any/interface{} — a string is
		// valid there because there is no type to violate.
		return coerceStringExample(raw, prop)
	case typeInteger:
		return coerceIntegerExample(raw, prop, unsigned)
	case typeNumber:
		return coerceNumberExample(raw, prop)
	case typeBoolean:
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
		return nil
	default:
		// array and object cannot be expressed by a scalar tag value.
		return nil
	}
}

// coerceStringExample keeps raw verbatim, except under the three string
// formats kin-openapi (v0.149.0) checks by default, where a value that fails
// the format is dropped: `byte` (see isBase64Text), `date` (see isDateText) and
// `date-time` (see isDateTimeText). The format is the property's FINAL one — a
// []byte field's and a validate:"base64" string's alike, a time.Time field's
// and the string format a full-date or RFC 3339 validate:"datetime=<layout>"
// stamps alike (any other layout stamps no format, see datetimeFormat).
// Examples under any other format (uuid, email, …), or under none, are not
// checked by the validator and stay verbatim.
func coerceStringExample(raw string, prop *OpenAPIProperty) any {
	if !stringFitsFormat(raw, prop.Format) {
		return nil
	}
	return raw
}

// stringFitsFormat reports whether raw passes the check for format, or true
// for a format the validator does not check.
func stringFitsFormat(raw, format string) bool {
	switch format {
	case formatByte:
		return isBase64Text(raw)
	case formatDate:
		return isDateText(raw)
	case formatDateTime:
		return isDateTimeText(raw)
	default:
		return true
	}
}

// kinDatePattern and kinDateTimePattern compile kin-openapi's own date /
// date-time format patterns.
var (
	kinDatePattern     = regexp.MustCompile(formatOfStringDate) //nolint:gocritic // regexpSimplify: kept verbatim so TestDateFormatPatternsContract can compare it to kin's string
	kinDateTimePattern = regexp.MustCompile(formatOfStringDateTime)
)

// isDateText reports whether raw is an RFC 3339 full-date that both kin's
// `format: date` pattern and Go's time.DateOnly parser accept. The pattern
// alone passes impossible days such as 2024-02-31, which a go-bricks server
// would answer with a 400.
func isDateText(raw string) bool {
	if !kinDatePattern.MatchString(raw) {
		return false
	}
	_, err := time.Parse(time.DateOnly, raw)
	return err == nil
}

// isDateTimeText reports whether raw is an RFC 3339 date-time that both kin's
// `format: date-time` pattern and Go's time.RFC3339 parser accept. Neither
// alone is enough: the pattern passes impossible days and a :60 second, which
// Go rejects; Go passes a comma fraction separator, which the pattern (and
// therefore document validation) rejects.
func isDateTimeText(raw string) bool {
	if !kinDateTimePattern.MatchString(raw) {
		return false
	}
	_, err := time.Parse(time.RFC3339, raw)
	return err == nil
}

// formatOfStringDate and formatOfStringDateTime are kin-openapi's `format:
// date` / `format: date-time` patterns, verbatim (openapi3.FormatOfStringDate /
// FormatOfStringDateTime). The generator does not import openapi3, so they are
// held here; TestDateFormatPatternsContract pins them to kin's.
const (
	formatOfStringDate     = `^[0-9]{4}-(0[1-9]|10|11|12)-(0[1-9]|[12][0-9]|3[01])$`
	formatOfStringDateTime = `^[0-9]{4}-(0[1-9]|10|11|12)-(0[1-9]|[12][0-9]|3[01])T([0-1][0-9]|2[0-3]):[0-5][0-9]:([0-5][0-9]|60)(\.[0-9]+)?(Z|(\+|-)[0-9]{2}:[0-9]{2})$`
)

// isBase64Text reports whether raw is standard, padded base64 (RFC 4648 §4):
// what encoding/json decodes into a []byte, and the form go-playground's base64
// rule requires. kin-openapi's `format: byte` pattern is looser — it also passes
// unpadded and URL-safe text — so everything kept here passes that format
// check, but an example a go-bricks server would answer with a 400 is dropped. The decoder
// silently skips '\r' and '\n', which that pattern rejects, so both are refused
// up front. TestIsBase64TextContract pins the rule to both decoders.
func isBase64Text(raw string) bool {
	if strings.ContainsAny(raw, "\r\n") {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(raw)
	return err == nil
}

// coerceIntegerExample parses raw as an integer and rejects it unless it also
// fits the declared format and any minimum/maximum already applied. An unsigned
// field parses with ParseUint, so a value from 2^63 up to MaxUint64 is kept as
// a uint64 (kin-openapi accepts it under format int64); ParseUint's range, not
// kin's, decides what is dropped. The int32 format check never needs the
// unsigned path's value to be signed: such a value is far above its range.
func coerceIntegerExample(raw string, prop *OpenAPIProperty, unsigned bool) any {
	if unsigned {
		return coerceUnsignedExample(raw, prop)
	}
	i, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	if !intFitsFormat(i, prop.Format) {
		return nil
	}
	if !integerInBounds(intNumber(i), prop) {
		return nil
	}
	return i
}

// coerceUnsignedExample is coerceIntegerExample for a uint/uint64 field.
func coerceUnsignedExample(raw string, prop *OpenAPIProperty) any {
	u, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil
	}
	if prop.Format == formatInt32 && u > math.MaxInt32 {
		return nil
	}
	if !integerInBounds(uintNumber(u), prop) {
		return nil
	}
	return u
}

// integerInBounds keeps an integer example only if it satisfies minimum and
// maximum both exactly and as float64. The exact check is what go-bricks
// enforces: float64 rounds above 2^53, so it alone would keep 2^63+1 under
// maximum 2^63. The float64 check is what kin-openapi enforces: it alone
// rejects MaxUint64-1 under an exclusive maximum of MaxUint64, as both round
// to 2^64. Either check alone would let a kept example contradict the document.
func integerInBounds(n Number, prop *OpenAPIProperty) bool {
	return exactInBounds(n, prop) && exampleInBounds(n.Float64(), prop)
}

// exactInBounds is exampleInBounds with an exact comparison.
func exactInBounds(n Number, prop *OpenAPIProperty) bool {
	if prop.Minimum != nil {
		c := n.Cmp(*prop.Minimum)
		if c < 0 || (c == 0 && isTrue(prop.ExclusiveMinimum)) {
			return false
		}
	}
	if prop.Maximum != nil {
		c := n.Cmp(*prop.Maximum)
		if c > 0 || (c == 0 && isTrue(prop.ExclusiveMaximum)) {
			return false
		}
	}
	return true
}

func isTrue(b *bool) bool { return b != nil && *b }

// coerceNumberExample parses raw as a float, rejecting the non-finite values
// strconv accepts — yaml would write .nan/.inf, which fails at the PARSE stage.
func coerceNumberExample(raw string, prop *OpenAPIProperty) any {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	if !exampleInBounds(f, prop) {
		return nil
	}
	return f
}

// intFitsFormat enforces the int32 range kin-openapi checks. format int64 and an
// absent format are unchecked by the validator, so they pass through.
func intFitsFormat(i int64, format string) bool {
	if format == formatInt32 {
		return i >= math.MinInt32 && i <= math.MaxInt32
	}
	return true
}

// exampleInBounds honours minimum/maximum, which the validator applies to the
// example as well as to request values. The exclusive flags matter: `validate:"gt=10"`
// emits minimum: 10 with exclusiveMinimum: true, and an example of exactly 10 is
// then rejected ("number must be more than 10").
func exampleInBounds(n float64, prop *OpenAPIProperty) bool {
	if prop.Minimum != nil {
		lo := prop.Minimum.Float64()
		if n < lo || (isTrue(prop.ExclusiveMinimum) && n == lo) {
			return false
		}
	}
	if prop.Maximum != nil {
		hi := prop.Maximum.Float64()
		if n > hi || (isTrue(prop.ExclusiveMaximum) && n == hi) {
			return false
		}
	}
	return true
}

// extractParameters separates parameters (path, query, header) from body fields
// Returns parameters array and body fields (non-parameter fields)
func (g *OpenAPIGenerator) extractParameters(route *models.Route) ([]Parameter, []models.FieldInfo) {
	var params []Parameter
	var bodyFields []models.FieldInfo

	if route.Request == nil || len(route.Request.Fields) == 0 {
		return params, bodyFields
	}

	for i := range route.Request.Fields {
		field := &route.Request.Fields[i]
		// Check if this field is a parameter (path, query, or header)
		if field.ParamType != "" {
			param := Parameter{
				Name:        field.ParamName,
				In:          field.ParamType,
				Required:    field.Required || field.ParamType == paramTypePath, // Path params always required
				Description: field.Description,
				Schema:      g.fieldInfoToProperty(field),
			}
			// Mirror the schema's coerced example; both are validated
			// independently, so they must not diverge.
			if param.Schema != nil && param.Schema.Example != nil {
				param.Example = param.Schema.Example
			}
			params = append(params, param)
		} else {
			// Not a parameter, add to body fields
			bodyFields = append(bodyFields, *field)
		}
	}

	return params, bodyFields
}

// pathTemplateVars returns the {var} names of a path template, in order of
// appearance. A {var} may sit anywhere in a segment ("/m/a{x}"), as kin's own
// path normalization reads it. Literal text (including Echo catch-all "*"
// remnants), an empty "{}" and an unclosed "{" are ignored.
func pathTemplateVars(path string) []string {
	var vars []string
	for {
		_, rest, ok := strings.Cut(path, "{")
		if !ok {
			return vars
		}
		name, after, closed := strings.Cut(rest, "}")
		if !closed {
			return vars
		}
		if name != "" {
			vars = append(vars, name)
		}
		path = after
	}
}

// appendMissingPathParams appends a required string path parameter for every
// template variable the declared parameters do not cover. OpenAPI 3.0 requires
// each {var} to be declared; a handler that reads the variable via
// ctx.Param(...) (no param-tagged struct field) would otherwise produce an
// invalid document.
func appendMissingPathParams(params []Parameter, path string) []Parameter {
	declared := make(map[string]struct{}, len(params))
	for i := range params {
		if params[i].In == paramTypePath {
			declared[params[i].Name] = struct{}{}
		}
	}
	for _, v := range pathTemplateVars(path) {
		if _, ok := declared[v]; ok {
			continue
		}
		declared[v] = struct{}{} // a template var appearing twice is declared once
		params = append(params, Parameter{
			Name:     v,
			In:       paramTypePath,
			Required: true,
			Schema:   &OpenAPIProperty{Type: typeString},
		})
	}
	return params
}

// buildRequestBody builds the Request Body Object for a request type. When the
// request carries a jose: tag the Content-Type is application/jose with a
// string-token wire schema and the plaintext shape is named in the description
// (a JOSE request with no Name gets a nameless one: joseRequestDescription);
// a request with a Resolution (a struct Marshaler request, #111, {} or a
// string, or an anonymous struct request, issue 171, an inline object) is
// typed from it; otherwise the schema is a
// $ref to the documented plaintext component. Takes the
// full TypeInfo (rather than a positional bool) so future flags compose without
// signature churn.
func (g *OpenAPIGenerator) buildRequestBody(reqType *models.TypeInfo) *OpenAPIRequestBody {
	schemaName := ""
	isJOSE := false
	if reqType != nil {
		schemaName = reqType.Name
		isJOSE = reqType.JOSE
	}

	rb := &OpenAPIRequestBody{Required: true}
	switch {
	case isJOSE:
		// Description on the RequestBody Object (spec-compliant) names the plaintext
		// schema; the Media Type schema describes the JOSE string-token wire shape.
		rb.Description = joseRequestDescription(reqType)
		rb.Content = map[string]*OpenAPIMediaType{mediaJOSE: {Schema: joseTokenSchema()}}
	case reqType != nil && reqType.Resolution != nil:
		rb.Content = map[string]*OpenAPIMediaType{mediaJSON: {Schema: payloadShapeSchema(*reqType.Resolution)}}
	case schemaName != "":
		rb.Content = jsonMediaRef(schemaName)
	default:
		// Inline fallback — shouldn't happen with proper type extraction.
		rb.Content = map[string]*OpenAPIMediaType{mediaJSON: {Schema: &OpenAPIProperty{Type: typeObject}}}
	}
	return rb
}
