package generator

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gaborage/go-bricks-openapi/internal/models"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	defaultTitle              = "Test API"
	defaultVersion            = "1.0.0"
	defaultDescription        = "Test description"
	usersAPIPath              = "/users"
	usersIDAPIPath            = "/users/:id"
	listAllUsersSummary       = "List all users"
	generateFailedErrorMsg    = "Generate() failed: %v"
	resultNotExpectedErrorMsg = "Expected %q, got %q"
	yamlParsingFailedMsg      = "Failed to parse generated YAML: %v"
	getUserByIDSummary        = "Get user by ID"
	createNewUserSummary      = "Create a new user"
	expectedTypeErrorMsg      = "Expected type %q, got %q"
	pageNumberDescription     = "Page number"
	parametersHeader          = "parameters:"
	IDHeader                  = "- name: id"
	requestBodyHeader         = "requestBody:"
)

// OpenAPISpec represents the structure of an OpenAPI specification for validation
type OpenAPISpec struct {
	OpenAPI    string         `yaml:"openapi"`
	Info       OpenAPIInfo    `yaml:"info"`
	Paths      map[string]any `yaml:"paths"`
	Components map[string]any `yaml:"components"`
}

// validateBasicOpenAPIStructure parses and validates basic OpenAPI structure
func validateBasicOpenAPIStructure(t *testing.T, spec, expectedTitle, expectedVersion string) OpenAPISpec {
	t.Helper()

	var parsed OpenAPISpec
	err := yaml.Unmarshal([]byte(spec), &parsed)
	if err != nil {
		t.Fatalf(yamlParsingFailedMsg, err)
	}

	// Validate basic structure
	if parsed.OpenAPI != "3.0.1" {
		t.Errorf("Expected OpenAPI version '3.0.1', got '%s'", parsed.OpenAPI)
	}

	if parsed.Info.Title != expectedTitle {
		t.Errorf("Expected title '%s', got '%s'", expectedTitle, parsed.Info.Title)
	}

	if parsed.Info.Version != expectedVersion {
		t.Errorf("Expected version '%s', got '%s'", expectedVersion, parsed.Info.Version)
	}

	if parsed.Paths == nil {
		t.Error("Missing paths section")
	}

	if parsed.Components == nil {
		t.Error("Missing components section")
	}

	return parsed
}

func TestNew(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)

	if gen == nil {
		t.Fatal("New() returned nil")
	}

	if gen.title != defaultTitle {
		t.Errorf("Expected title 'Test API', got '%s'", gen.title)
	}
	if gen.version != "1.0.0" {
		t.Errorf("Expected version '1.0.0', got '%s'", gen.version)
	}
	if gen.description != defaultDescription {
		t.Errorf("Expected description 'Test description', got '%s'", gen.description)
	}
}

func TestGenerateEmptyProject(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{}

	spec, err := gen.Generate(project)

	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Validate basic OpenAPI structure using YAML parsing
	parsed := validateBasicOpenAPIStructure(t, spec, defaultTitle, defaultVersion)

	// For empty project, paths should be empty
	if len(parsed.Paths) != 0 {
		t.Errorf("Expected empty paths for no routes, got %d paths", len(parsed.Paths))
	}
}

func TestGenerateWithProjectMetadata(t *testing.T) {
	// No explicit document overrides, so analyzer-derived project metadata wins
	// (precedence: explicit override > project metadata > built-in default).
	gen := New("", "", "")
	project := &models.Project{
		Name:        "Custom API",
		Version:     "2.0.0",
		Description: "Custom description",
		Modules:     []models.Module{},
	}

	spec, err := gen.Generate(project)

	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Validate that project metadata is used over defaults
	parsed := validateBasicOpenAPIStructure(t, spec, "Custom API", "2.0.0")

	// Validate custom description
	if parsed.Info.Description != "Custom description" {
		t.Errorf("Expected description 'Custom description', got '%s'", parsed.Info.Description)
	}
}

func TestGenerateWithRoutes(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{
		Modules: []models.Module{
			{
				Name: "users",
				Routes: []models.Route{
					{
						Method:      "GET",
						Path:        usersIDAPIPath,
						HandlerName: "getUser",
						Summary:     getUserByIDSummary,
						Description: "Retrieves a user by their unique identifier",
						Tags:        []string{"users"},
					},
					{
						Method: "POST",
						Path:   usersAPIPath,
						Tags:   []string{"users", "creation"},
					},
				},
			},
		},
	}

	spec, err := gen.Generate(project)

	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Check routes are present
	if !strings.Contains(spec, "/users/:id:") {
		t.Error("Missing GET /users/:id route")
	}
	if !strings.Contains(spec, "/users:") {
		t.Error("Missing POST /users route")
	}
	if !strings.Contains(spec, "get:") {
		t.Error("Missing GET method")
	}
	if !strings.Contains(spec, "post:") {
		t.Error("Missing POST method")
	}

	// Check operation details: operationId is module-qualified (users + GetUser).
	if !strings.Contains(spec, "operationId: usersGetUser") {
		t.Error("Missing module-qualified operation ID")
	}
	if !strings.Contains(spec, "summary: Get user by ID") {
		t.Error("Missing summary")
	}
	if !strings.Contains(spec, "description: Retrieves a user") {
		t.Error("Missing description")
	}
	if !strings.Contains(spec, "- users") {
		t.Error("Missing tags")
	}

	// Check standard responses (status keys are quoted strings in the emitted YAML)
	if !strings.Contains(spec, `"200":`) {
		t.Error("Missing 200 response")
	}
	if !strings.Contains(spec, `"400":`) {
		t.Error("Missing 400 response")
	}
	// Non-JOSE routes use the inline data/meta envelope (SuccessResponse is gated
	// to JOSE-untyped fallbacks now), so assert the inline envelope + ErrorResponse.
	if !strings.Contains(spec, "data:") {
		t.Error("Missing inline data/meta success envelope")
	}
	if !strings.Contains(spec, "ErrorResponse") {
		t.Error("Missing error response schema")
	}
	// Conformance additions: servers + tenant security.
	if !strings.Contains(spec, "servers:") {
		t.Error("Missing servers block")
	}
	if !strings.Contains(spec, "X-Tenant-ID") {
		t.Error("Missing X-Tenant-ID security scheme")
	}
}

func TestGetOperationID(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name     string
		route    *models.Route
		expected string
	}{
		{
			name: "with handler name",
			route: &models.Route{
				Method:      "GET",
				Path:        usersIDAPIPath,
				HandlerName: "getUser",
			},
			expected: "getUser",
		},
		{
			name: "without handler name",
			route: &models.Route{
				Method: "POST",
				Path:   usersAPIPath,
			},
			expected: "post_users",
		},
		{
			name: "complex path",
			route: &models.Route{
				Method: "GET",
				Path:   "/users/:id/posts/:postId",
			},
			expected: "get_users_id_posts_postId",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gen.getOperationID(tt.route, nil)
			if result != tt.expected {
				t.Errorf(resultNotExpectedErrorMsg, tt.expected, result)
			}
		})
	}
}

func TestGetSummary(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name     string
		route    *models.Route
		expected string
	}{
		{
			name: "with summary",
			route: &models.Route{
				Method:  "GET",
				Path:    usersAPIPath,
				Summary: listAllUsersSummary,
			},
			expected: listAllUsersSummary,
		},
		{
			name: "without summary",
			route: &models.Route{
				Method: "POST",
				Path:   usersAPIPath,
			},
			expected: "POST /users",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gen.getSummary(tt.route)
			if result != tt.expected {
				t.Errorf(resultNotExpectedErrorMsg, tt.expected, result)
			}
		})
	}
}

func TestGetResponseDescription(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		method   string
		expected string
	}{
		{"GET", "Successful response"},
		// POST maps to the generic phrase, NOT "created": a 201 is described as
		// created by successDescription's status branch, so a POST returning 200 is
		// not mislabeled as a creation.
		{"POST", "Successful response"},
		{"PUT", "Resource updated successfully"},
		{"DELETE", "Resource deleted successfully"},
		{"PATCH", "Resource partially updated"},
		{"UNKNOWN", "Successful response"},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			result := gen.getResponseDescription(tt.method)
			if result != tt.expected {
				t.Errorf(resultNotExpectedErrorMsg, tt.expected, result)
			}
		})
	}
}

// TestGetAllRoutesStampsModuleIdentity verifies that flattening stamps each
// route's owning module identity when absent, and preserves it when already set
// (acceptance criterion: Module/Package survive the module->route flatten).
func TestGetAllRoutesStampsModuleIdentity(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{
		Modules: []models.Module{
			{
				Name:    "users",
				Package: "users",
				Routes: []models.Route{
					{Method: "GET", Path: "/a"},                                         // unset -> stamped
					{Method: "GET", Path: "/b", Module: "custom", Package: "custompkg"}, // preserved
				},
			},
		},
	}

	routes := gen.getAllRoutes(project)
	require.Len(t, routes, 2)
	assert.Equal(t, "users", routes[0].Module)
	assert.Equal(t, "users", routes[0].Package)
	assert.Equal(t, "custom", routes[1].Module, "explicit Module must not be overwritten")
	assert.Equal(t, "custompkg", routes[1].Package, "explicit Package must not be overwritten")

	// The flatten must not mutate the originals (route values are copied).
	assert.Empty(t, project.Modules[0].Routes[0].Module, "original route must remain unstamped")
}

func TestBuildPathsDropsNonRootedPath(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	paths := gen.buildPaths([]models.Route{
		{Method: "GET", Path: "/ok"},
		{Method: "GET", Path: "broken"}, // no leading slash
	}, nil)
	_, hasOK := paths["/ok"]
	_, hasBroken := paths["broken"]
	assert.True(t, hasOK)
	assert.False(t, hasBroken, "a path key without a leading slash must be dropped")
}

func TestBuildPathsDedupesSameMethodAndPath(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	paths := gen.buildPaths([]models.Route{
		{Method: "GET", Path: "/x", HandlerName: "first"},
		{Method: "GET", Path: "/x", HandlerName: "second"}, // same (method,path)
	}, nil)
	require.NotNil(t, paths["/x"])
	require.NotNil(t, paths["/x"].Get)
	assert.Equal(t, "first", paths["/x"].Get.OperationID, "first registration wins on a duplicate (method,path)")
}

func TestGetAllRoutes(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	project := &models.Project{
		Modules: []models.Module{
			{
				Name: "users",
				Routes: []models.Route{
					{Method: "GET", Path: usersAPIPath},
					{Method: "POST", Path: usersAPIPath},
				},
			},
			{
				Name: "posts",
				Routes: []models.Route{
					{Method: "GET", Path: "/posts"},
				},
			},
		},
	}

	routes := gen.getAllRoutes(project)

	if len(routes) != 3 {
		t.Errorf("Expected 3 routes, got %d", len(routes))
	}

	// Check that all routes are included
	methods := make(map[string]bool)
	for _, route := range routes {
		key := route.Method + " " + route.Path
		methods[key] = true
	}

	expected := []string{"GET /users", "POST /users", "GET /posts"}
	for _, exp := range expected {
		if !methods[exp] {
			t.Errorf("Missing route: %s", exp)
		}
	}
}

// validatePathExists checks if a path exists in the parsed OpenAPI spec
func validatePathExists(t *testing.T, parsed *OpenAPISpec, path string) {
	t.Helper()
	if _, exists := parsed.Paths[path]; !exists {
		t.Errorf("Missing %s path", path)
	}
}

// validatePathMethods checks if expected HTTP methods exist for a given path
func validatePathMethods(t *testing.T, parsed *OpenAPISpec, path string, expectedMethods []string) {
	t.Helper()
	pathMethods, ok := parsed.Paths[path].(map[string]any)
	if !ok {
		t.Errorf("Path %s should be a map of methods", path)
		return
	}

	for _, method := range expectedMethods {
		if _, hasMethod := pathMethods[method]; !hasMethod {
			t.Errorf("Missing %s method for %s path", method, path)
		}
	}
}

// createTestProjectWithMultipleMethods creates a test project with multiple HTTP methods per path
func createTestProjectWithMultipleMethods() *models.Project {
	return &models.Project{
		Modules: []models.Module{
			{
				Name: "users",
				Routes: []models.Route{
					{
						Method:      "GET",
						Path:        usersAPIPath,
						HandlerName: "listUsers",
						Summary:     listAllUsersSummary,
						Tags:        []string{"users"},
					},
					{
						Method:      "POST",
						Path:        usersAPIPath,
						HandlerName: "createUser",
						Summary:     createNewUserSummary,
						Tags:        []string{"users", "creation"},
					},
					{
						Method:      "GET",
						Path:        usersIDAPIPath,
						HandlerName: "getUser",
						Summary:     getUserByIDSummary,
						Tags:        []string{"users"},
					},
					{
						Method:      "PUT",
						Path:        usersIDAPIPath,
						HandlerName: "updateUser",
						Summary:     "Update user",
						Tags:        []string{"users"},
					},
				},
			},
		},
	}
}

// TestGenerateWithMultipleMethodsPerPath verifies proper path grouping and no duplicate path keys
func TestGenerateWithMultipleMethodsPerPath(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := createTestProjectWithMultipleMethods()

	spec, err := gen.Generate(project)
	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Parse and validate the structure
	parsed := validateBasicOpenAPIStructure(t, spec, defaultTitle, "1.0.0")

	// Verify we have exactly 2 paths (not 4 duplicate paths)
	if len(parsed.Paths) != 2 {
		t.Errorf("Expected 2 unique paths, got %d", len(parsed.Paths))
	}

	// Verify the paths contain the expected keys
	validatePathExists(t, &parsed, usersAPIPath)
	validatePathExists(t, &parsed, usersIDAPIPath)

	// Verify each path has the expected HTTP methods
	validatePathMethods(t, &parsed, usersAPIPath, []string{"get", "post"})
	validatePathMethods(t, &parsed, usersIDAPIPath, []string{"get", "put"})

	// Verify no duplicate path keys by checking the raw YAML doesn't have repeated path declarations
	pathOccurrences := strings.Count(spec, usersAPIPath+":")
	if pathOccurrences != 1 {
		t.Errorf("Path %s should appear exactly once as a key, found %d occurrences", usersAPIPath, pathOccurrences)
	}
}

// TestGenerateWithProblematicValues verifies proper YAML escaping for special characters
func TestGenerateWithProblematicValues(t *testing.T) {
	// Test with values that could break manual YAML concatenation. No explicit
	// overrides, so the problematic project-derived metadata flows through the
	// escape path under test.
	gen := New("", "", "")

	project := &models.Project{
		Name:        "Project: With Colons & Special \"Characters\"", // Problematic title
		Version:     "true",                                          // YAML boolean
		Description: "Description with:\n- YAML list syntax\n- More items\n# And comments",
	}

	spec, err := gen.Generate(project)
	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Parse the generated YAML to ensure it's valid
	parsed := validateBasicOpenAPIStructure(t, spec, project.Name, project.Version)

	// Verify the problematic values were properly handled
	if parsed.Info.Title != project.Name {
		t.Errorf("Title with special characters not preserved: expected %q, got %q",
			project.Name, parsed.Info.Title)
	}

	if parsed.Info.Version != project.Version {
		t.Errorf("Version that looks like boolean not preserved: expected %q, got %q",
			project.Version, parsed.Info.Version)
	}

	if parsed.Info.Description != project.Description {
		t.Errorf("Multiline description not preserved: expected %q, got %q",
			project.Description, parsed.Info.Description)
	}

	// Verify the YAML doesn't contain unescaped problematic patterns
	if strings.Contains(spec, "Project: With Colons & Special \"Characters\"\n") {
		t.Error("Title with special characters should be properly quoted/escaped")
	}

	// Verify the spec is still valid YAML by parsing it
	var yamlCheck map[string]any
	err = yaml.Unmarshal([]byte(spec), &yamlCheck)
	if err != nil {
		t.Fatalf("Generated YAML is invalid: %v", err)
	}
}

// Test that the generated YAML is valid and parseable
func TestGenerateValidYAML(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{
		Modules: []models.Module{
			{
				Name: "test",
				Routes: []models.Route{
					{
						Method:      "GET",
						Path:        "/test",
						HandlerName: "testHandler",
						Summary:     "Test endpoint",
						Tags:        []string{"test"},
					},
				},
			},
		},
	}

	spec, err := gen.Generate(project)

	if err != nil {
		t.Fatalf(generateFailedErrorMsg, err)
	}

	// Basic YAML structure validation
	lines := strings.Split(spec, "\n")
	if len(lines) < 10 {
		t.Error("Generated spec seems too short")
	}

	// Check for proper YAML indentation (basic check)
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, "\t") {
			t.Errorf("Line %d uses tabs instead of spaces: %q", i+1, line)
		}
	}
}

func TestGenerateNilProject(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	// Test with nil project to cover the nil check branch
	spec, err := gen.Generate(nil)
	if err != nil {
		t.Fatalf("Generate() with nil project failed: %v", err)
	}

	// Should still produce valid spec with defaults
	parsed := validateBasicOpenAPIStructure(t, spec, defaultTitle, "1.0.0")

	// Should have empty paths
	if len(parsed.Paths) != 0 {
		t.Errorf("Expected empty paths for nil project, got %d paths", len(parsed.Paths))
	}
}

func TestMarshalYAMLSectionErrorCases(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	// Test marshaling of complex nested structures to ensure proper error handling
	complexData := map[string]any{
		"nested": map[string]any{
			"level1": map[string]any{
				"level2": "value",
			},
		},
	}

	result, err := gen.marshalYAMLSection("test", complexData)
	if err != nil {
		t.Errorf("marshalYAMLSection should handle complex data, got error: %v", err)
	}

	if !strings.Contains(result, "test:") {
		t.Error("Result should contain section name")
	}
	if !strings.Contains(result, "nested:") {
		t.Error("Result should contain nested structure")
	}
}

func TestGettersWithEmptyValues(t *testing.T) {
	gen := New("", "", "")

	tests := []struct {
		name     string
		project  *models.Project
		testFunc func(*models.Project) string
		expected string
	}{
		{
			name:     "empty title with empty project",
			project:  &models.Project{},
			testFunc: func(p *models.Project) string { return gen.getTitle(p) },
			expected: defaultDocTitle, // no override, no project name -> built-in default
		},
		{
			name:     "empty version with empty project",
			project:  &models.Project{},
			testFunc: func(p *models.Project) string { return gen.getVersion(p) },
			expected: defaultDocVersion, // no override, no project version -> built-in default
		},
		{
			name:     "empty description with empty project",
			project:  &models.Project{},
			testFunc: func(p *models.Project) string { return gen.getDescription(p) },
			expected: defaultDocDescription, // no override, no project description -> built-in default
		},
		{
			name:     "project overrides empty generator title",
			project:  &models.Project{Name: "Project Title"},
			testFunc: func(p *models.Project) string { return gen.getTitle(p) },
			expected: "Project Title",
		},
		{
			name:     "project overrides empty generator version",
			project:  &models.Project{Version: "2.0.0"},
			testFunc: func(p *models.Project) string { return gen.getVersion(p) },
			expected: "2.0.0",
		},
		{
			name:     "project overrides empty generator description",
			project:  &models.Project{Description: "Project Description"},
			testFunc: func(p *models.Project) string { return gen.getDescription(p) },
			expected: "Project Description",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.testFunc(tt.project)
			if result != tt.expected {
				t.Errorf("Expected %q, got %q", tt.expected, result)
			}
		})
	}
}

// TestGetterPrecedenceExplicitOverride pins the top of the precedence chain:
// an explicit document override (from --title/--api-version/--description)
// wins over analyzer-derived project metadata.
func TestGetterPrecedenceExplicitOverride(t *testing.T) {
	gen := New("Override Title", "9.9.9", "Override description")
	project := &models.Project{
		Name:        "Project Title",
		Version:     "2.0.0",
		Description: "Project description",
	}

	if got := gen.getTitle(project); got != "Override Title" {
		t.Errorf("title: explicit override should win, got %q", got)
	}
	if got := gen.getVersion(project); got != "9.9.9" {
		t.Errorf("version: explicit override should win, got %q", got)
	}
	if got := gen.getDescription(project); got != "Override description" {
		t.Errorf("description: explicit override should win, got %q", got)
	}
}

func TestCreateStandardSchemas(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	// Routes that, between them, reference all four standard schemas: a normal
	// route (ErrorResponse), a JOSE route with an untyped response (SuccessResponse
	// + JOSEErrorEnvelope), and a raw route (RawErrorResponse).
	routes := []models.Route{
		{Method: "GET", Path: "/a", Response: &models.TypeInfo{Name: "Thing"}},
		{Method: "POST", Path: "/j", Response: &models.TypeInfo{JOSE: true}},
		{Method: "GET", Path: "/r", RawResponse: true, Response: &models.TypeInfo{Name: "Legacy"}},
	}
	schemas := gen.createStandardSchemas(routes)

	if len(schemas) != 4 {
		t.Errorf("Expected 4 schemas, got %d", len(schemas))
	}

	t.Run("SuccessResponse schema", func(t *testing.T) {
		validateSuccessResponseSchema(t, schemas)
	})
	t.Run("ErrorResponse schema", func(t *testing.T) {
		validateErrorResponseSchema(t, schemas)
	})
	// JOSEErrorEnvelope (pre-trust JOSE failures) and RawErrorResponse (raw-mode
	// routes) are both minimal {code,message} envelopes that MUST NOT leak meta.
	t.Run("JOSEErrorEnvelope schema", func(t *testing.T) {
		validateMinimalErrorEnvelope(t, schemas, schemaJOSEErrorEnvelope)
	})
	t.Run("RawErrorResponse schema", func(t *testing.T) {
		validateMinimalErrorEnvelope(t, schemas, schemaRawErrorResponse)
	})
}

func TestCreateStandardSchemasGating(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("normal routes only -> just ErrorResponse", func(t *testing.T) {
		s := gen.createStandardSchemas([]models.Route{{Method: "GET", Path: "/a", Response: &models.TypeInfo{Name: "Thing"}}})
		assert.Contains(t, s, schemaErrorResponse)
		assert.NotContains(t, s, schemaJOSEErrorEnvelope, "no JOSE route -> no JOSEErrorEnvelope")
		assert.NotContains(t, s, schemaRawErrorResponse, "no raw route -> no RawErrorResponse")
		assert.NotContains(t, s, schemaSuccessResponse, "typed responses use inline envelopes")
	})

	t.Run("empty project -> no standard schemas", func(t *testing.T) {
		assert.Empty(t, gen.createStandardSchemas(nil))
	})
}

// validateMinimalErrorEnvelope asserts a {code,message}-only error schema: the
// named component exists, carries no meta (leaking nothing beyond code/message),
// and includes both required properties.
func validateMinimalErrorEnvelope(t *testing.T, schemas map[string]*OpenAPISchema, name string) {
	t.Helper()
	schema, ok := schemas[name]
	if !ok {
		t.Fatalf("%s schema missing — a minimal {code,message} error envelope is required", name)
	}
	if _, hasMeta := schema.Properties[propNameMeta]; hasMeta {
		t.Errorf("%s must NOT carry meta — the minimal envelope leaks nothing beyond code/message", name)
	}
	for _, p := range []string{propNameCode, propNameMessage} {
		if _, ok := schema.Properties[p]; !ok {
			t.Errorf("%s must include %q property", name, p)
		}
	}
}

// TestGenerateSchemasFromTypesPropertyLessType covers a registered type with no
// serializable properties (e.g. an empty ack struct). typeInfoToSchema returns
// nil for it; generateSchemasFromTypes must still emit an empty-object
// component when something $refs it (so the $ref resolves), and must skip it
// when nothing references it (so no orphan component is emitted). A nil map
// entry hits the same branch and must be skipped, not dereferenced.
func TestGenerateSchemasFromTypesPropertyLessType(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	deleteAck := &models.TypeInfo{Name: "DeleteAck", Package: "items"}

	t.Run("referenced empty type emits empty object schema", func(t *testing.T) {
		types := map[string]*models.TypeInfo{"DeleteAck": deleteAck}
		referenced := map[string]bool{"DeleteAck": true}

		schemas := gen.generateSchemasFromTypes(types, referenced)

		schema, exists := schemas["DeleteAck"]
		assert.True(t, exists, "expected DeleteAck to be emitted when referenced")
		if exists {
			assert.Equal(t, typeObject, schema.Type)
			assert.Empty(t, schema.Properties)
		}
	})

	t.Run("unreferenced empty type is skipped", func(t *testing.T) {
		types := map[string]*models.TypeInfo{"DeleteAck": deleteAck}
		referenced := map[string]bool{}

		schemas := gen.generateSchemasFromTypes(types, referenced)

		_, exists := schemas["DeleteAck"]
		assert.False(t, exists, "expected unreferenced DeleteAck to be skipped (no orphan component)")
	})

	// A nil map entry reaches the same nil-schema branch (typeInfoToSchema and
	// isParamsOnlyType both nil-guard and fall through to it). It must be
	// skipped rather than dereferenced by schemaName, which has no nil guard.
	t.Run("nil type entry is skipped without panicking", func(t *testing.T) {
		types := map[string]*models.TypeInfo{"X": nil}
		referenced := map[string]bool{}

		var schemas map[string]*OpenAPISchema
		assert.NotPanics(t, func() {
			schemas = gen.generateSchemasFromTypes(types, referenced)
		})

		assert.Empty(t, schemas, "expected a nil type entry to be skipped")
		_, exists := schemas["X"]
		assert.False(t, exists, "expected no component for a nil type entry")
	})

	// Same as above but with the name REFERENCED, so the `ti == nil ||` guard is
	// what short-circuits rather than the `!referenced[...]` lookup. Without the
	// nil check first, this would sail past the referenced lookup and panic on
	// the trailing schemas[schemaName(ti)] assignment.
	t.Run("referenced nil type entry is skipped without panicking", func(t *testing.T) {
		types := map[string]*models.TypeInfo{"X": nil}
		referenced := map[string]bool{"X": true}

		var schemas map[string]*OpenAPISchema
		assert.NotPanics(t, func() {
			schemas = gen.generateSchemasFromTypes(types, referenced)
		})

		assert.Empty(t, schemas, "expected a referenced nil type entry to be skipped")
		_, exists := schemas["X"]
		assert.False(t, exists, "expected no component for a referenced nil type entry")
	})

	// A JOSE plaintext type with only the sentinel field has no serializable
	// properties, but joseDescription names its component in prose. It is marked
	// referenced by referencedSchemaNames, so it must be emitted as an empty
	// object rather than dropped (which would leave a dead cross-reference).
	t.Run("referenced property-less JOSE type emits empty object schema", func(t *testing.T) {
		joseAck := &models.TypeInfo{Name: "AttestAck", Package: "attest", JOSE: true}
		types := map[string]*models.TypeInfo{"AttestAck": joseAck}
		referenced := map[string]bool{"AttestAck": true}

		schemas := gen.generateSchemasFromTypes(types, referenced)

		schema, exists := schemas["AttestAck"]
		assert.True(t, exists, "expected a property-less JOSE type to be emitted when referenced")
		if exists {
			assert.Equal(t, typeObject, schema.Type)
			assert.Empty(t, schema.Properties)
		}
	})
}

// TestReferencedSchemaNamesJOSE pins which route types referencedSchemaNames
// treats as referenced. JOSE plaintext types (request AND response) are named in
// prose by joseDescription, so their components must exist. Non-JOSE REQUEST
// types are deliberately excluded: a request $ref cannot dangle (it is only
// emitted when the type has body fields, which guarantees a component), and
// including them would force orphan components for params-only request types.
func TestReferencedSchemaNamesJOSE(t *testing.T) {
	joseReq := &models.TypeInfo{Name: "AttestRequest", Package: "attest", JOSE: true}
	joseResp := &models.TypeInfo{Name: "AttestAck", Package: "attest", JOSE: true}
	plainReq := &models.TypeInfo{
		Name: "CreateUserReq", Package: "users",
		Fields: []models.FieldInfo{{Name: "Name", Shape: prim("string"), JSONName: "name"}},
	}
	plainResp := &models.TypeInfo{
		Name: "User", Package: "users",
		Fields: []models.FieldInfo{{Name: "ID", Shape: prim("int64"), JSONName: "id"}},
	}

	routes := []models.Route{
		{Method: "POST", Path: "/v1/attestations", Request: joseReq, Response: joseResp},
		{Method: "POST", Path: "/users", Request: plainReq, Response: plainResp},
	}

	got := referencedSchemaNames(routes, map[string]*models.TypeInfo{})

	assert.True(t, got["AttestRequest"], "JOSE request type must be referenced (named in joseDescription prose)")
	assert.True(t, got["AttestAck"], "JOSE response type must be referenced (named in joseDescription prose)")
	assert.True(t, got["User"], "non-JOSE response type must be referenced (emitted as data.$ref)")
	assert.False(t, got["CreateUserReq"], "non-JOSE request type must NOT be referenced (would force orphan params-only components)")
}

// TestReferencedSchemaNamesNilTypeEntry pins that a nil entry in the types map
// does not panic the field/map-ref scan. This runs BEFORE generateSchemasFromTypes
// in the real pipeline (referencedSchemaNames is evaluated as its argument), so
// the nil guard in generateSchemasFromTypes cannot protect this path — the guard
// in addFieldSchemaRefs is the only thing standing between a nil entry and a
// panic during a real Generate call.
func TestReferencedSchemaNamesNilTypeEntry(t *testing.T) {
	withRef := &models.TypeInfo{
		Name: "Order", Package: "orders",
		Fields: []models.FieldInfo{*resolvedTo(&models.FieldInfo{Name: "Customer", Shape: named("Customer")}, refTo("Customer"))},
	}
	types := map[string]*models.TypeInfo{
		"X":     nil,
		"Order": withRef,
	}

	var got map[string]bool
	assert.NotPanics(t, func() {
		got = referencedSchemaNames(nil, types)
	})

	assert.True(t, got["Customer"], "a field $ref alongside a nil entry must still be collected")
	assert.False(t, got["X"], "a nil entry must not be marked referenced")
}

func validateSuccessResponseSchema(t *testing.T, schemas map[string]*OpenAPISchema) {
	t.Helper()
	successSchema, exists := schemas["SuccessResponse"]
	if !exists {
		t.Error("Missing SuccessResponse schema")
		return
	}

	if successSchema.Type != typeObject {
		t.Errorf("Expected SuccessResponse type 'object', got %s", successSchema.Type)
	}
	if len(successSchema.Properties) != 2 {
		t.Errorf("Expected SuccessResponse to have 2 properties, got %d", len(successSchema.Properties))
	}
	if _, hasData := successSchema.Properties["data"]; !hasData {
		t.Error("SuccessResponse should have 'data' property")
	}
	if _, hasMeta := successSchema.Properties["meta"]; !hasMeta {
		t.Error("SuccessResponse should have 'meta' property")
	}
}

func validateErrorResponseSchema(t *testing.T, schemas map[string]*OpenAPISchema) {
	t.Helper()
	errorSchema, exists := schemas["ErrorResponse"]
	if !exists {
		t.Error("Missing ErrorResponse schema")
		return
	}

	if errorSchema.Type != typeObject {
		t.Errorf("Expected ErrorResponse type 'object', got %s", errorSchema.Type)
	}
	if len(errorSchema.Properties) != 2 {
		t.Errorf("Expected ErrorResponse to have 2 properties, got %d", len(errorSchema.Properties))
	}
	if len(errorSchema.Required) != 1 || errorSchema.Required[0] != "error" {
		t.Errorf("Expected ErrorResponse to have 'error' as required field, got %v", errorSchema.Required)
	}
}

// Changeset 5: Schema Generation Tests

func TestGenerateSchemasFromTypes(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	createUserReq := &models.TypeInfo{
		Name: "CreateUserReq", Package: "users",
		Fields: []models.FieldInfo{{Name: "Name", Shape: prim("string"), JSONName: "name"}},
	}
	user := &models.TypeInfo{
		Name: "User", Package: "users",
		Fields: []models.FieldInfo{
			{Name: "ID", Shape: prim("int64"), JSONName: "id"},
			{Name: "Name", Shape: prim("string"), JSONName: "name"},
		},
	}

	tests := []struct {
		name            string
		types           map[string]*models.TypeInfo
		expectedCount   int
		expectedSchemas []string
	}{
		{
			name:          "no types",
			types:         map[string]*models.TypeInfo{},
			expectedCount: 0,
		},
		{
			name:            "single type",
			types:           map[string]*models.TypeInfo{"CreateUserReq": createUserReq},
			expectedCount:   1,
			expectedSchemas: []string{"CreateUserReq"},
		},
		{
			name:            "request and response types",
			types:           map[string]*models.TypeInfo{"CreateUserReq": createUserReq, "User": user},
			expectedCount:   2,
			expectedSchemas: []string{"CreateUserReq", "User"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schemas := gen.generateSchemasFromTypes(tt.types, nil)
			assert.Len(t, schemas, tt.expectedCount)
			for _, name := range tt.expectedSchemas {
				_, exists := schemas[name]
				assert.True(t, exists, "expected schema %q", name)
			}
		})
	}
}

func TestTypeInfoToSchema(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name          string
		typeInfo      *models.TypeInfo
		expectNil     bool
		expectedType  string
		expectedProps int
		expectedReq   []string
	}{
		{
			name:      "nil type info",
			typeInfo:  nil,
			expectNil: true,
		},
		{
			name: "empty fields",
			typeInfo: &models.TypeInfo{
				Name:   "Empty",
				Fields: []models.FieldInfo{},
			},
			expectNil: true,
		},
		{
			name: "simple struct",
			typeInfo: &models.TypeInfo{
				Name:    "User",
				Package: "users",
				Fields: []models.FieldInfo{
					{Name: "ID", Shape: prim("int64"), JSONName: "id", Required: true},
					{Name: "Name", Shape: prim("string"), JSONName: "name", Required: true},
					{Name: "Email", Shape: prim("string"), JSONName: "email"},
				},
			},
			expectNil:     false,
			expectedType:  typeObject,
			expectedProps: 3,
			expectedReq:   []string{"id", "name"}, // Sorted
		},
		{
			name: "struct with pointer field",
			typeInfo: &models.TypeInfo{
				Name:    "UpdateReq",
				Package: "users",
				Fields: []models.FieldInfo{
					{Name: "Name", Shape: ptrOf(prim("string")), JSONName: "name"},
				},
			},
			expectNil:     false,
			expectedType:  typeObject,
			expectedProps: 1,
			expectedReq:   []string{},
		},
		{
			// Path/query/header params must be excluded from the request-body
			// component schema — they are emitted as OpenAPI `parameters` by
			// extractParameters instead. See plan 002.
			name: "mixed param and body fields",
			typeInfo: &models.TypeInfo{
				Name:    "UpdateUserReq",
				Package: "users",
				Fields: []models.FieldInfo{
					{Name: "ID", Shape: prim("string"), ParamType: "path", ParamName: "id", Required: true},
					{Name: "Token", Shape: prim("string"), ParamType: "header", ParamName: "X-Api-Token"},
					{Name: "Name", Shape: prim("string"), JSONName: "name", Required: true},
					{Name: "Email", Shape: prim("string"), JSONName: "email", Required: true},
				},
			},
			expectNil:     false,
			expectedType:  typeObject,
			expectedProps: 2,
			expectedReq:   []string{"email", "name"}, // Sorted; no param fields
		},
		{
			// A field with neither a JSON name nor a Go name has no representable
			// property key. Before the fix this panicked at field.Name[:1] on an
			// empty string; now it must be skipped entirely — including from
			// `required`, since "" cannot appear there either. See plan 017.
			name: "nameless field is skipped, not emitted as \"\"",
			typeInfo: &models.TypeInfo{
				Name: "Weird",
				Fields: []models.FieldInfo{
					{Name: "", JSONName: "", Required: true},
				},
			},
			expectNil:     false,
			expectedType:  typeObject,
			expectedProps: 0,
			expectedReq:   []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := gen.typeInfoToSchema(tt.typeInfo)

			if tt.expectNil {
				if schema != nil {
					t.Error("Expected nil schema")
				}
				return
			}
			assertSchemaShape(t, tt.expectedType, tt.expectedProps, tt.expectedReq, schema)
		})
	}
}

// assertSchemaShape validates that an emitted *OpenAPISchema has the expected
// type, property count, and required-field list (compared in order).
func assertSchemaShape(t *testing.T, expectedType string, expectedProps int, expectedReq []string, schema *OpenAPISchema) {
	t.Helper()
	if schema == nil {
		t.Fatal("Expected non-nil schema")
	}
	if schema.Type != expectedType {
		t.Errorf(expectedTypeErrorMsg, expectedType, schema.Type)
	}
	if len(schema.Properties) != expectedProps {
		t.Errorf("Expected %d properties, got %d", expectedProps, len(schema.Properties))
	}
	if len(schema.Required) != len(expectedReq) {
		t.Errorf("Expected %d required fields, got %d", len(expectedReq), len(schema.Required))
		return
	}
	for i, req := range expectedReq {
		if schema.Required[i] != req {
			t.Errorf("Expected required[%d] = %q, got %q", i, req, schema.Required[i])
		}
	}
}

// TestTypeInfoToSchemaNamelessFieldSkipIsNarrow proves the nameless-field skip
// added for plan 017 only fires when BOTH JSONName and Name are empty: a field
// that merely lacks a JSON tag must still fall back to its Go name and be
// emitted normally. Without this check, an over-broad skip condition could pass
// the "nameless field is skipped" row above while silently dropping every field
// that relies on the name-fallback path.
func TestTypeInfoToSchemaNamelessFieldSkipIsNarrow(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	schema := gen.typeInfoToSchema(&models.TypeInfo{
		Name: "Report",
		Fields: []models.FieldInfo{
			{Name: "Total", Shape: prim("int"), JSONName: ""},
		},
	})
	require.NotNil(t, schema)
	_, ok := schema.Properties["Total"]
	assert.True(t, ok, `expected fallback-named property "Total" to be present, got %v`, schema.Properties)
}

func TestFieldInfoToPropertyRef(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("struct_field_is_ref", func(t *testing.T) {
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Name: "Addr", Shape: named("Address")}, refTo("Address")))
		assert.Equal(t, refPath("Address"), prop.Ref)
		assert.Empty(t, prop.Type, "a $ref must not carry a sibling type")
		assert.Nil(t, prop.Items)
	})
	t.Run("slice_of_struct_is_items_ref", func(t *testing.T) {
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Name: "Addrs", Shape: sliceOf(named("Address"))}, refTo("Address")))
		assert.Equal(t, typeArray, prop.Type)
		require.NotNil(t, prop.Items)
		assert.Equal(t, refPath("Address"), prop.Items.Ref)
		assert.Empty(t, prop.Ref)
	})
	t.Run("slice_of_pointer_struct_is_items_ref", func(t *testing.T) {
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Name: "Reports", Shape: sliceOf(ptrOf(named("User")))}, refTo("User")))
		assert.Equal(t, typeArray, prop.Type)
		require.NotNil(t, prop.Items)
		assert.Equal(t, refPath("User"), prop.Items.Ref)
	})
	t.Run("slice_of_ref_keeps_array_level_docs", func(t *testing.T) {
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Name: "Addrs", Shape: sliceOf(named("Address")),
			Description: "the user's addresses", Example: "n/a",
		}, refTo("Address")))
		assert.Equal(t, typeArray, prop.Type)
		assert.Equal(t, "the user's addresses", prop.Description, "array wrapper keeps the field description")
		assert.Nil(t, prop.Example, "a scalar tag value is not a valid array example")
		require.NotNil(t, prop.Items)
		assert.Equal(t, refPath("Address"), prop.Items.Ref)
		assert.Empty(t, prop.Items.Description, "the inner $ref must stand alone")
	})
	t.Run("non_ref_field_keeps_type_and_constraints", func(t *testing.T) {
		prop := gen.fieldInfoToProperty(&models.FieldInfo{
			Name: "Name", Shape: prim("string"),
			Constraints: map[string]string{"min": "2"},
		})
		assert.Equal(t, typeString, prop.Type)
		assert.Empty(t, prop.Ref)
		require.NotNil(t, prop.MinLength)
		assert.Equal(t, 2, *prop.MinLength)
	})
}

func TestFieldInfoToProperty(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name            string
		field           *models.FieldInfo
		expectedType    string
		expectedFormat  string
		expectedDesc    string
		expectedExample any
		hasMinLength    bool
		minLengthValue  int
	}{
		{
			name: "string field",
			field: &models.FieldInfo{
				Name:     "Name",
				Shape:    prim("string"),
				JSONName: "name",
			},
			expectedType: "string",
		},
		{
			name: "string with description and example",
			field: &models.FieldInfo{
				Name:        "Email",
				Shape:       prim("string"),
				JSONName:    "email",
				Description: "User email address",
				Example:     "user@example.com",
			},
			expectedType:    "string",
			expectedDesc:    "User email address",
			expectedExample: "user@example.com",
		},
		{
			name: "string with min constraint",
			field: &models.FieldInfo{
				Name:        "Username",
				Shape:       prim("string"),
				JSONName:    "username",
				Constraints: map[string]string{"min": "3"},
			},
			expectedType:   "string",
			hasMinLength:   true,
			minLengthValue: 3,
		},
		{
			name: "integer field",
			field: &models.FieldInfo{
				Name:     "Age",
				Shape:    prim("int"),
				JSONName: "age",
			},
			expectedType:   "integer",
			expectedFormat: formatInt64,
		},
		{
			name: "int64 field",
			field: &models.FieldInfo{
				Name:     "ID",
				Shape:    prim("int64"),
				JSONName: "id",
			},
			expectedType:   "integer",
			expectedFormat: "int64",
		},
		{
			name: "float64 field",
			field: &models.FieldInfo{
				Name:     "Price",
				Shape:    prim("float64"),
				JSONName: "price",
			},
			expectedType:   "number",
			expectedFormat: "double",
		},
		{
			name: "boolean field",
			field: &models.FieldInfo{
				Name:     "Active",
				Shape:    prim("bool"),
				JSONName: "active",
			},
			expectedType: "boolean",
		},
		{
			name: "array field",
			field: &models.FieldInfo{
				Name:     "Tags",
				Shape:    sliceOf(prim("string")),
				JSONName: "tags",
			},
			expectedType: "array",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := gen.fieldInfoToProperty(tt.field)

			if prop.Type != tt.expectedType {
				t.Errorf(expectedTypeErrorMsg, tt.expectedType, prop.Type)
			}
			assertOptionalString(t, "format", tt.expectedFormat, prop.Format)
			assertOptionalString(t, "description", tt.expectedDesc, prop.Description)
			assertOptionalAny(t, "example", tt.expectedExample, prop.Example)
			if tt.hasMinLength {
				assertOptionalPtr(t, "MinLength", &tt.minLengthValue, prop.MinLength)
			}
		})
	}
}

func TestSetTypeAndFormat(t *testing.T) {
	tests := []struct {
		name           string
		shape          models.TypeShape
		expectedType   string
		expectedFormat string
		hasItems       bool
		itemType       string
	}{
		{name: "string", shape: prim("string"), expectedType: "string"},
		{name: "pointer string", shape: ptrOf(prim("string")), expectedType: "string"},
		// int and uint are 64-bit on every 64-bit target, and uint32 overflows
		// int32, so all three take int64; only the narrower widths keep int32.
		{name: "int", shape: prim("int"), expectedType: "integer", expectedFormat: formatInt64},
		{name: "int8", shape: prim("int8"), expectedType: "integer", expectedFormat: formatInt32},
		{name: "int16", shape: prim("int16"), expectedType: "integer", expectedFormat: formatInt32},
		{name: "int32", shape: prim("int32"), expectedType: "integer", expectedFormat: formatInt32},
		{name: "rune", shape: prim(goTypeRune), expectedType: "integer", expectedFormat: formatInt32},
		{name: "int64", shape: prim("int64"), expectedType: "integer", expectedFormat: formatInt64},
		{name: "uint", shape: prim("uint"), expectedType: "integer", expectedFormat: formatInt64},
		{name: "uint8", shape: prim(goTypeUint8), expectedType: "integer", expectedFormat: formatInt32},
		{name: "uint16", shape: prim(goTypeUint16), expectedType: "integer", expectedFormat: formatInt32},
		{name: "byte", shape: prim(goTypeByte), expectedType: "integer", expectedFormat: formatInt32},
		{name: "uint32", shape: prim(goTypeUint32), expectedType: "integer", expectedFormat: formatInt64},
		{name: "uint64", shape: prim("uint64"), expectedType: "integer", expectedFormat: formatInt64},
		{name: "float32", shape: prim("float32"), expectedType: "number", expectedFormat: "float"},
		{name: "float64", shape: prim("float64"), expectedType: "number", expectedFormat: "double"},
		{name: "bool", shape: prim("bool"), expectedType: "boolean"},
		{name: "array of strings", shape: sliceOf(prim("string")), expectedType: "array", hasItems: true, itemType: "string"},
		{name: "array of int", shape: sliceOf(prim("int")), expectedType: "array", hasItems: true, itemType: "integer"},
		{name: "map", shape: mapOf(prim("string"), prim("any")), expectedType: typeObject},
		{name: "custom struct", shape: named("CustomType"), expectedType: typeObject},
		// "any"/interface{} are "any JSON value" — an empty schema (no type), NOT
		// type:object, since type:object would wrongly forbid scalars/arrays/null.
		{name: "any", shape: prim("any"), expectedType: ""},
		{name: "interface{}", shape: prim("interface{}"), expectedType: ""},
		{name: "array of interface{}", shape: sliceOf(prim("interface{}")), expectedType: "array", hasItems: true, itemType: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := &OpenAPIProperty{}
			setTypeAndFormat(prop, tt.shape)

			if prop.Type != tt.expectedType {
				t.Errorf(expectedTypeErrorMsg, tt.expectedType, prop.Type)
			}
			assertOptionalString(t, "format", tt.expectedFormat, prop.Format)
			if !tt.hasItems {
				return
			}
			if prop.Items == nil {
				t.Error("Expected Items to be set for array type")
				return
			}
			if prop.Items.Type != tt.itemType {
				t.Errorf("Expected item type %q, got %q", tt.itemType, prop.Items.Type)
			}
		})
	}
}

func TestSetTypeAndFormatWellKnownTypes(t *testing.T) {
	tests := []struct {
		name                 string
		shape                models.TypeShape
		wantType, wantFormat string
	}{
		{"time.Time", named(goTypeTimeTime), typeString, formatDateTime},
		{"pointer time.Time", ptrOf(named(goTypeTimeTime)), typeString, formatDateTime},
		// encoding/json marshals a Duration as its int64 ns count, NOT a string.
		{"time.Duration", named(goTypeTimeDuration), typeInteger, formatInt64},
		{"byte slice", sliceOf(prim(goTypeByte)), typeString, formatByte},
		{"uint8 slice alias", sliceOf(prim(goTypeUint8)), typeString, formatByte},
		{"uuid.UUID", named(goTypeUUID), typeString, formatUUID},
		// json.RawMessage holds ANY JSON value: an untyped schema, never object,
		// and never the base64 string or array its underlying []byte suggests.
		{"json.RawMessage", named(goTypeRawMessage), "", ""},
		{"pointer json.RawMessage", ptrOf(named(goTypeRawMessage)), "", ""},
		// []byte must win over the generic []T array branch (not become an array).
		{"byte slice not array", sliceOf(prim(goTypeByte)), typeString, formatByte},
		// *[]byte sheds its one pointer level to the same base64 string.
		{"pointer byte slice", ptrOf(sliceOf(prim(goTypeByte))), typeString, formatByte},
		// encoding/json writes a json.Number as the number literal it holds, at
		// any precision: a number with no format, never a string.
		{"json.Number", named(goTypeJSONNumber), typeNumber, ""},
		{"pointer json.Number", ptrOf(named(goTypeJSONNumber)), typeNumber, ""},
		// time.Month and time.Weekday are ints with no marshaler, written as
		// their number; int is documented as int64 (#105).
		{"time.Month", named(goTypeTimeMonth), typeInteger, formatInt64},
		{"time.Weekday", named(goTypeTimeWeekday), typeInteger, formatInt64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := &OpenAPIProperty{}
			setTypeAndFormat(prop, tt.shape)
			assert.Equal(t, tt.wantType, prop.Type)
			assert.Equal(t, tt.wantFormat, prop.Format)
			assert.Nil(t, prop.Items, "well-known types must not be modeled as arrays")
		})
	}
}

// TestSetTypeAndFormatWellKnownStdlibScalarPositions pins json.Number,
// time.Month and time.Weekday (#89) in every position setTypeAndFormat types
// from the shape alone: the same leaf schema at the end of each container
// path, and no range bound invented for Month or Weekday (a zero Month is
// written as 0, and nothing rejects 13).
func TestSetTypeAndFormatWellKnownStdlibScalarPositions(t *testing.T) {
	// descend follows steps from prop: 'i' into an array's items, 'a' into an
	// object's additionalProperties.
	descend := func(t *testing.T, prop *OpenAPIProperty, steps string) *OpenAPIProperty {
		t.Helper()
		for _, step := range steps {
			if step == 'i' {
				require.Equal(t, typeArray, prop.Type)
				prop = prop.Items
			} else {
				require.Equal(t, typeObject, prop.Type)
				prop = prop.AdditionalProperties
			}
			require.NotNil(t, prop)
		}
		return prop
	}
	str := prim(goTypeString)
	for name, want := range map[string]wellKnownType{
		goTypeJSONNumber:  {typ: typeNumber},
		goTypeTimeMonth:   {typ: typeInteger, format: formatInt64},
		goTypeTimeWeekday: {typ: typeInteger, format: formatInt64},
	} {
		x := named(name)
		for _, pos := range []struct {
			name  string
			shape models.TypeShape
			steps string
		}{
			{"direct", x, ""},
			{"pointer", ptrOf(x), ""},
			{"slice item", sliceOf(x), "i"},
			{"slice of pointers item", sliceOf(ptrOf(x)), "i"},
			{"map value", mapOf(str, x), "a"},
			{"nested slice item", sliceOf(sliceOf(x)), "ii"},
			{"map of slices item", mapOf(str, sliceOf(x)), "ai"},
		} {
			t.Run(name+" "+pos.name, func(t *testing.T) {
				prop := &OpenAPIProperty{}
				setTypeAndFormat(prop, pos.shape)
				leaf := descend(t, prop, pos.steps)
				assert.Equal(t, want.typ, leaf.Type)
				assert.Equal(t, want.format, leaf.Format)
				assert.Nil(t, leaf.Minimum, "no invented lower bound")
				assert.Nil(t, leaf.Maximum, "no invented upper bound")
			})
		}
	}
}

// TestFieldInfoToPropertyWellKnownStdlibScalars pins the field-level rules for
// #89's types. json.Number is typed from its well-known entry alone (it has no
// kind-backed Resolution: its Go kind is string, but encoding/json writes a
// number), so its example is kept as a number and a validate min/max — a
// string-length rule to go-playground/validator — has no keyword to map to.
// time.Month and time.Weekday reach the generator resolved to int (the
// analyzer's knownUnderlyingBuiltins), so validate bounds and integer examples
// apply.
func TestFieldInfoToPropertyWellKnownStdlibScalars(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	overInt := func(shape models.TypeShape) *models.FieldInfo {
		return resolvedTo(&models.FieldInfo{Shape: shape, JSONName: "v"}, prim(goTypeInt))
	}

	t.Run("json.Number example kept as a number", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: named(goTypeJSONNumber), JSONName: "total", Example: "42"})
		assert.Equal(t, typeNumber, p.Type)
		assert.Empty(t, p.Format, "json.Number holds any precision")
		assert.Equal(t, 42.0, p.Example, "kept as a number, not the string \"42\"")
	})

	t.Run("json.Number min/max never become a string length", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: named(goTypeJSONNumber), JSONName: "total", Constraints: map[string]string{"min": "1", "max": "9"}})
		assert.Equal(t, typeNumber, p.Type)
		assert.Nil(t, p.MinLength)
		assert.Nil(t, p.MaxLength)
		assert.Nil(t, p.Minimum, "validator reads min on json.Number as a length, so no numeric bound either")
		assert.Nil(t, p.Maximum)
	})

	t.Run("time.Month validate bounds and example", func(t *testing.T) {
		f := overInt(named(goTypeTimeMonth))
		f.Constraints = map[string]string{"min": "1", "max": "12"}
		f.Example = "3"
		p := gen.fieldInfoToProperty(f)
		assert.Equal(t, typeInteger, p.Type)
		assert.Equal(t, formatInt64, p.Format)
		require.NotNil(t, p.Minimum)
		assert.InDelta(t, 1, p.Minimum.Float64(), 0)
		require.NotNil(t, p.Maximum)
		assert.InDelta(t, 12, p.Maximum.Float64(), 0)
		assert.Equal(t, int64(3), p.Example)
	})

	t.Run("[]time.Weekday dive bounds the items", func(t *testing.T) {
		f := overInt(sliceOf(named(goTypeTimeWeekday)))
		f.ElementConstraints = map[string]string{"min": "0", "max": "6"}
		p := gen.fieldInfoToProperty(f)
		assert.Equal(t, typeArray, p.Type)
		require.NotNil(t, p.Items)
		assert.Equal(t, formatInt64, p.Items.Format)
		require.NotNil(t, p.Items.Minimum)
		assert.InDelta(t, 0, p.Items.Minimum.Float64(), 0)
		require.NotNil(t, p.Items.Maximum)
		assert.InDelta(t, 6, p.Items.Maximum.Float64(), 0)
	})

	t.Run("no validate tag, no bounds", func(t *testing.T) {
		for _, name := range []string{goTypeTimeMonth, goTypeTimeWeekday} {
			p := gen.fieldInfoToProperty(overInt(named(name)))
			assert.Equal(t, typeInteger, p.Type, name)
			assert.Nil(t, p.Minimum, name)
			assert.Nil(t, p.Maximum, name)
		}
	})
}

// TestSetTypeAndFormatTypeRange pins the type-range pre-stamp (#107): each
// integer width narrower than its emitted format carries its Go range as
// inclusive minimum/maximum (never exclusive*), every other unsigned width the
// minimum: 0 floor alone, and the remaining signed widths no bound at all.
func TestSetTypeAndFormatTypeRange(t *testing.T) {
	none := (*Number)(nil)
	for _, c := range []struct {
		goType, format string
		min, max       *Number
	}{
		{"int8", formatInt32, num(-128), num(127)},
		{"int16", formatInt32, num(-32768), num(32767)},
		{"uint8", formatInt32, num(0), num(255)},
		{"byte", formatInt32, num(0), num(255)},
		{"uint16", formatInt32, num(0), num(65535)},
		{"uint32", formatInt64, num(0), num(4294967295)},
		{"uint", formatInt64, num(0), none},
		{"uint64", formatInt64, num(0), none},
		{"int32", formatInt32, none, none},
		{"rune", formatInt32, none, none},
		{"int", formatInt64, none, none},
		{"int64", formatInt64, none, none},
	} {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, prim(c.goType))
		assert.Equal(t, &OpenAPIProperty{Type: typeInteger, Format: c.format, Minimum: c.min, Maximum: c.max}, prop, c.goType)
	}
	for _, ft := range []string{goTypeFloat32, goTypeFloat64, goTypeString, goTypeBool} {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, prim(ft))
		assert.Nil(t, prop.Minimum, ft)
		assert.Nil(t, prop.Maximum, ft)
	}
}

// TestTypeRangeExplicitBounds pins how an explicit validate bound meets the
// type-range pre-stamp (#107): it overwrites only the keyword the tag sets,
// even when looser than the type's range (no clamp, no warning), and a
// one-sided bound keeps the other side's stamp.
func TestTypeRangeExplicitBounds(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	tru := boolPtr(true)
	for name, c := range map[string]struct {
		goType string
		rules  map[string]string
		want   *OpenAPIProperty
	}{
		"uint8 max=100": {goTypeUint8, map[string]string{"max": "100"},
			&OpenAPIProperty{Minimum: num(0), Maximum: num(100)}},
		"uint16 max=70000 (looser wins)": {goTypeUint16, map[string]string{"max": "70000"},
			&OpenAPIProperty{Minimum: num(0), Maximum: num(70000)}},
		"int8 min=-200 (looser wins)": {goTypeInt8, map[string]string{"min": "-200"},
			&OpenAPIProperty{Minimum: num(-200), Maximum: num(127)}},
		"int8 lt=50": {goTypeInt8, map[string]string{"lt": "50"},
			&OpenAPIProperty{Minimum: num(-128), Maximum: num(50), ExclusiveMaximum: tru}},
		"int16 gt=-10": {goTypeInt16, map[string]string{"gt": "-10"},
			&OpenAPIProperty{Minimum: num(-10), Maximum: num(32767), ExclusiveMinimum: tru}},
		"int8 gt=200 (empty range kept)": {goTypeInt8, map[string]string{"gt": "200"},
			&OpenAPIProperty{Minimum: num(200), Maximum: num(127), ExclusiveMinimum: tru}},
	} {
		c.want.Type, c.want.Format = typeInteger, formatInt32
		got := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim(c.goType), JSONName: "v", Constraints: c.rules})
		assert.Equal(t, c.want, got, name)
	}
}

func TestSetTypeAndFormatMaps(t *testing.T) {
	t.Run("primitive value", func(t *testing.T) {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, mapOf(prim("string"), prim("string")))
		assert.Equal(t, typeObject, prop.Type)
		require.NotNil(t, prop.AdditionalProperties)
		assert.Equal(t, typeString, prop.AdditionalProperties.Type)
	})

	t.Run("integer value carries format", func(t *testing.T) {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, mapOf(prim("string"), prim("int64")))
		require.NotNil(t, prop.AdditionalProperties)
		assert.Equal(t, typeInteger, prop.AdditionalProperties.Type)
		assert.Equal(t, formatInt64, prop.AdditionalProperties.Format)
	})

	t.Run("interface{} value is an empty (unconstrained) schema", func(t *testing.T) {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, mapOf(prim("string"), prim("interface{}")))
		assert.Equal(t, typeObject, prop.Type)
		require.NotNil(t, prop.AdditionalProperties)
		assert.Empty(t, prop.AdditionalProperties.Type)
	})

	// Tightens the "map" row in TestSetTypeAndFormat (shape: mapOf(prim("string"), prim("any"))):
	// the outer map is still type:object, but its additionalProperties must no
	// longer carry type:object for an "any" value.
	t.Run("any value is an empty (unconstrained) schema", func(t *testing.T) {
		prop := &OpenAPIProperty{}
		setTypeAndFormat(prop, mapOf(prim("string"), prim("any")))
		assert.Equal(t, typeObject, prop.Type)
		require.NotNil(t, prop.AdditionalProperties)
		assert.Empty(t, prop.AdditionalProperties.Type)
	})
}

func TestFieldInfoToPropertyMapValueRef(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("struct value", func(t *testing.T) {
		// object + additionalProperties.$ref (NOT a bare $ref for the whole field,
		// which is the struct-field path).
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Name: "Addrs", Shape: mapOf(prim("string"), named("Address")), JSONName: "addrs",
		}, refTo("Address")))
		assert.Equal(t, typeObject, prop.Type)
		assert.Empty(t, prop.Ref, "a map field must not be a whole-field $ref")
		require.NotNil(t, prop.AdditionalProperties)
		assert.Equal(t, refPath("Address"), prop.AdditionalProperties.Ref)
	})

	t.Run("slice-of-struct value wraps in array", func(t *testing.T) {
		// map[string][]Address -> additionalProperties is an ARRAY of $ref, not a
		// bare $ref (the array layer must survive).
		prop := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Name: "History", Shape: mapOf(prim("string"), sliceOf(named("Address"))), JSONName: "history",
		}, refTo("Address")))
		assert.Equal(t, typeObject, prop.Type)
		require.NotNil(t, prop.AdditionalProperties)
		assert.Equal(t, typeArray, prop.AdditionalProperties.Type)
		assert.Empty(t, prop.AdditionalProperties.Ref, "the array wrapper itself is not a $ref")
		require.NotNil(t, prop.AdditionalProperties.Items)
		assert.Equal(t, refPath("Address"), prop.AdditionalProperties.Items.Ref)
	})
}

func TestApplyConstraints(t *testing.T) {
	tests := []struct {
		name                  string
		field                 *models.FieldInfo
		expectedFormat        string
		expectedMinLength     *int
		expectedMaxLength     *int
		expectedMinProperties *int
		expectedMaxProperties *int
		expectedMinimum       *Number
		expectedMaximum       *Number
		expectedExclusiveMin  *bool
		expectedPattern       string
		expectedEnumCount     int
	}{
		{
			name: "no constraints",
			field: &models.FieldInfo{
				Shape:       prim("string"),
				Constraints: map[string]string{},
			},
		},
		{
			name: "email format",
			field: &models.FieldInfo{
				Shape:       prim("string"),
				Constraints: map[string]string{"email": ""},
			},
			expectedFormat: "email",
		},
		{
			name: "string min/max length",
			field: &models.FieldInfo{
				Shape:       prim("string"),
				Constraints: map[string]string{"min": "5", "max": "50"},
			},
			expectedMinLength: intPtr(5),
			expectedMaxLength: intPtr(50),
		},
		{
			name: "integer min/max",
			field: &models.FieldInfo{
				Shape:       prim("int64"),
				Constraints: map[string]string{"min": "1", "max": "100"},
			},
			expectedMinimum: num(1.0),
			expectedMaximum: num(100.0),
		},
		{
			name: "integer gt (exclusive minimum)",
			field: &models.FieldInfo{
				Shape:       prim("int"),
				Constraints: map[string]string{"gt": "0"},
			},
			expectedMinimum:      num(0.0),
			expectedExclusiveMin: boolPtr(true),
		},
		{
			name: "regexp pattern",
			field: &models.FieldInfo{
				Shape:       prim("string"),
				Constraints: map[string]string{"regexp": "^[A-Z][a-z]+$"},
			},
			expectedPattern: "^[A-Z][a-z]+$",
		},
		{
			name: "oneof enum",
			field: &models.FieldInfo{
				Shape:       prim("string"),
				Constraints: map[string]string{"oneof": "admin user guest"},
			},
			expectedEnumCount: 3,
		},
		{
			name: "map min/max -> minProperties/maxProperties",
			field: &models.FieldInfo{
				Shape:       mapOf(prim("string"), prim("string")),
				Constraints: map[string]string{"min": "1", "max": "10"},
			},
			expectedMinProperties: intPtr(1),
			expectedMaxProperties: intPtr(10),
		},
		{
			name: "map len -> minProperties == maxProperties",
			field: &models.FieldInfo{
				Shape:       mapOf(prim("string"), prim("int")),
				Constraints: map[string]string{"len": "3"},
			},
			expectedMinProperties: intPtr(3),
			expectedMaxProperties: intPtr(3),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := &OpenAPIProperty{}
			applyValidationConstraints(prop, tt.field)

			assertOptionalString(t, "format", tt.expectedFormat, prop.Format)
			assertOptionalPtr(t, "MinLength", tt.expectedMinLength, prop.MinLength)
			assertOptionalPtr(t, "MaxLength", tt.expectedMaxLength, prop.MaxLength)
			assertOptionalPtr(t, "MinProperties", tt.expectedMinProperties, prop.MinProperties)
			assertOptionalPtr(t, "MaxProperties", tt.expectedMaxProperties, prop.MaxProperties)
			assertOptionalPtr(t, "Minimum", tt.expectedMinimum, prop.Minimum)
			assertOptionalPtr(t, "Maximum", tt.expectedMaximum, prop.Maximum)
			assertOptionalPtr(t, "ExclusiveMinimum", tt.expectedExclusiveMin, prop.ExclusiveMinimum)
			assertOptionalString(t, "pattern", tt.expectedPattern, prop.Pattern)
			if tt.expectedEnumCount > 0 && len(prop.Enum) != tt.expectedEnumCount {
				t.Errorf("Expected %d enum values, got %d", tt.expectedEnumCount, len(prop.Enum))
			}
		})
	}
}

func TestApplyValidationConstraintsRefItemsTakeNothing(t *testing.T) {
	// Slice-of-$ref: collection cardinality lands on the array, element (dive)
	// rules have nowhere valid to go on a $ref and must be dropped — the rule
	// refProperty used to enforce by simply not calling the element path.
	arr := &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Ref: "#/components/schemas/Address"}}
	field := &models.FieldInfo{
		Shape:              sliceOf(named("Address")),
		Constraints:        map[string]string{"min": "1"},
		ElementConstraints: map[string]string{"email": "true"},
	}
	applyValidationConstraints(arr, field)
	if arr.MinItems == nil || *arr.MinItems != 1 {
		t.Errorf("minItems not applied: %+v", arr)
	}
	if arr.Items.Format != "" || arr.Items.Pattern != "" {
		t.Errorf("element rules must not be stamped beside a $ref: %+v", arr.Items)
	}
}

func TestApplyValidationConstraintsElementPath(t *testing.T) {
	prop := &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Type: typeString}}
	field := &models.FieldInfo{
		Shape:              sliceOf(prim("string")),
		Constraints:        map[string]string{"max": "3"},
		ElementConstraints: map[string]string{"email": "true"},
	}
	applyValidationConstraints(prop, field)
	if prop.MaxItems == nil || *prop.MaxItems != 3 || prop.Items.Format != "email" {
		t.Errorf("collection and element scopes both apply: %+v / %+v", prop, prop.Items)
	}
}

func TestApplyValidationConstraintsElementPathPointerToSlice(t *testing.T) {
	// *[]string: the pointer-unwrap branch in applyValidationConstraints has no
	// other package test exercising it directly.
	prop := &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Type: typeString}}
	field := &models.FieldInfo{
		Shape:              ptrOf(sliceOf(prim("string"))),
		Constraints:        map[string]string{"max": "3"},
		ElementConstraints: map[string]string{"email": "true"},
	}
	applyValidationConstraints(prop, field)
	if prop.MaxItems == nil || *prop.MaxItems != 3 || prop.Items.Format != "email" {
		t.Errorf("collection and element scopes both apply through the pointer unwrap: %+v / %+v", prop, prop.Items)
	}
}

func TestApplyValidationConstraintsUintFloorOverwritten(t *testing.T) {
	// Ordering invariant: setTypeAndFormat pre-stamps minimum: 0 for uints and
	// relies on constraint application running afterwards to overwrite it.
	prop := &OpenAPIProperty{}
	field := &models.FieldInfo{Shape: prim("uint"), Constraints: map[string]string{"min": "5"}}
	setTypeAndFormat(prop, field.Shape)
	if prop.Minimum == nil || prop.Minimum.Float64() != 0 {
		t.Fatalf("precondition: uint pre-stamp missing: %+v", prop)
	}
	applyValidationConstraints(prop, field)
	if prop.Minimum.Float64() != 5 {
		t.Errorf("explicit min must overwrite the uint floor, got %v", prop.Minimum.Float64())
	}
	// And with no constraint, the floor survives.
	bare := &OpenAPIProperty{}
	setTypeAndFormat(bare, prim("uint"))
	applyValidationConstraints(bare, &models.FieldInfo{Shape: prim("uint")})
	if bare.Minimum == nil || bare.Minimum.Float64() != 0 {
		t.Errorf("empty constraints must leave the uint floor: %+v", bare)
	}
}

// assertOptionalPtr asserts that an optional pointer field equals the expected
// value. When the expected pointer is nil, no assertion is performed (the
// caller didn't pin a value). When set but the actual is nil, or values
// differ, a t.Errorf is raised that names the field for diagnosis.
func assertOptionalPtr[T comparable](t *testing.T, name string, expected, actual *T) {
	t.Helper()
	if expected == nil {
		return
	}
	if actual == nil {
		t.Errorf("Expected %s to be set", name)
		return
	}
	if *actual != *expected {
		t.Errorf("Expected %s %v, got %v", name, *expected, *actual)
	}
}

// assertOptionalString asserts equality of a string field only when the
// expected value is non-empty. The empty-string sentinel mirrors the existing
// table convention ("" means caller didn't pin a value").
func assertOptionalString(t *testing.T, name, expected, actual string) {
	t.Helper()
	if expected == "" {
		return
	}
	if actual != expected {
		t.Errorf("Expected %s %q, got %q", name, expected, actual)
	}
}

// assertOptionalAny asserts equality of an any-typed field only when expected
// is non-nil. Both sides must be comparable (strings, numbers, etc.) — this
// helper preserves the original test's direct == comparison semantics.
func assertOptionalAny(t *testing.T, name string, expected, actual any) {
	t.Helper()
	if expected == nil {
		return
	}
	if actual != expected {
		t.Errorf("Expected %s %v, got %v", name, expected, actual)
	}
}

func TestGenerateWithTypedRequestResponse(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{
		Modules: []models.Module{
			{
				Name: "users",
				Routes: []models.Route{
					{
						Method:      "POST",
						Path:        usersAPIPath,
						HandlerName: "createUser",
						Summary:     createNewUserSummary,
						Request: &models.TypeInfo{
							Name:    "CreateUserReq",
							Package: "users",
							Fields: []models.FieldInfo{
								{
									Name:        "Name",
									Shape:       prim("string"),
									JSONName:    "name",
									Required:    true,
									Description: "User's full name",
									Constraints: map[string]string{"min": "2", "max": "100"},
								},
								{
									Name:        "Email",
									Shape:       prim("string"),
									JSONName:    "email",
									Required:    true,
									Constraints: map[string]string{"email": ""},
								},
								{
									Name:        "Age",
									Shape:       prim("int"),
									JSONName:    "age",
									Constraints: map[string]string{"gte": "18", "lte": "120"},
								},
							},
						},
						Response: &models.TypeInfo{
							Name:    "User",
							Package: "users",
							Fields: []models.FieldInfo{
								{
									Name:     "ID",
									Shape:    prim("int64"),
									JSONName: "id",
									Required: true,
								},
								{
									Name:     "Name",
									Shape:    prim("string"),
									JSONName: "name",
									Required: true,
								},
								{
									Name:     "Email",
									Shape:    prim("string"),
									JSONName: "email",
									Required: true,
								},
							},
						},
					},
				},
			},
		},
	}

	spec, err := gen.Generate(project)
	if err != nil {
		t.Fatal(usersIDAPIPath, err)
	}

	// Parse the spec to validate structure
	var parsed OpenAPISpec
	err = yaml.Unmarshal([]byte(spec), &parsed)
	if err != nil {
		t.Fatalf(yamlParsingFailedMsg, err)
	}

	// Verify components/schemas section exists and contains generated types
	components, ok := parsed.Components["schemas"].(map[string]any)
	if !ok {
		t.Fatal("Components/schemas should be a map")
	}

	// Check that generated schemas exist. SuccessResponse is intentionally absent:
	// typed routes use the inline data/meta envelope, and the generic SuccessResponse
	// is gated to JOSE-untyped fallbacks (no-unused-components).
	schemaNames := []string{"CreateUserReq", "User", "ErrorResponse"}
	for _, name := range schemaNames {
		if _, exists := components[name]; !exists {
			t.Errorf("Missing schema: %s", name)
		}
	}
	if _, exists := components["SuccessResponse"]; exists {
		t.Error("SuccessResponse should be gated out for non-JOSE typed routes")
	}

	// Verify CreateUserReq schema has proper constraints
	if !strings.Contains(spec, "CreateUserReq:") {
		t.Error("Missing CreateUserReq schema definition")
	}
	if !strings.Contains(spec, "minLength:") {
		t.Error("Missing minLength constraint")
	}
	if !strings.Contains(spec, "format: email") {
		t.Error("Missing email format constraint")
	}
}

// num builds an expected minimum/maximum the way the generator does from a tag
// value: a whole number in the int64 range is the integer kind, anything else
// a float. Use intNumber/uintNumber/floatNumber directly to pin a kind.
func num(f float64) *Number {
	if f == math.Trunc(f) && f >= math.MinInt64 && f < math.MaxInt64 {
		return numberPtr(intNumber(int64(f)))
	}
	return numberPtr(floatNumber(f))
}

// mustMarshalYAML marshals v with the same 2-space indent the generator uses,
// so tests can assert on the exact serialized form the single yaml.Marshal path
// produces (replacing the old hand-rolled text-writer assertions).
func mustMarshalYAML(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("marshal yaml: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close yaml encoder: %v", err)
	}
	return buf.String()
}

// Changeset 6: Parameter Extraction Tests

func TestExtractParameters(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name              string
		route             *models.Route
		expectedParams    int
		expectedBodyCount int
		checkParam        func(*testing.T, []Parameter)
	}{
		{
			name: "no request type",
			route: &models.Route{
				Method: "GET",
				Path:   usersAPIPath,
			},
			expectedParams:    0,
			expectedBodyCount: 0,
		},
		{
			name: "path parameter",
			route: &models.Route{
				Method: "GET",
				Path:   usersIDAPIPath,
				Request: &models.TypeInfo{
					Name: "GetUserReq",
					Fields: []models.FieldInfo{
						{
							Name:      "ID",
							Shape:     prim("int64"),
							ParamType: "path",
							ParamName: "id",
							Required:  true,
						},
					},
				},
			},
			expectedParams:    1,
			expectedBodyCount: 0,
			checkParam:        checkPathParameter,
		},
		{
			name: "query parameters",
			route: &models.Route{
				Method: "GET",
				Path:   usersAPIPath,
				Request: &models.TypeInfo{
					Name: "ListUsersReq",
					Fields: []models.FieldInfo{
						{
							Name:        "Page",
							Shape:       prim("int"),
							ParamType:   "query",
							ParamName:   "page",
							Description: pageNumberDescription,
							Constraints: map[string]string{"min": "1"},
						},
						{
							Name:      "Limit",
							Shape:     prim("int"),
							ParamType: "query",
							ParamName: "limit",
						},
					},
				},
			},
			expectedParams:    2,
			expectedBodyCount: 0,
			checkParam:        checkQueryParameters,
		},
		{
			name: "header parameter",
			route: &models.Route{
				Method: "POST",
				Path:   "/api/upload",
				Request: &models.TypeInfo{
					Name: "UploadReq",
					Fields: []models.FieldInfo{
						{
							Name:      "ContentType",
							Shape:     prim("string"),
							ParamType: "header",
							ParamName: "Content-Type",
							Required:  true,
						},
					},
				},
			},
			expectedParams:    1,
			expectedBodyCount: 0,
			checkParam:        checkHeaderParameter,
		},
		{
			name: "mixed parameters and body",
			route: &models.Route{
				Method: "POST",
				Path:   "/users/:id/update",
				Request: &models.TypeInfo{
					Name: "UpdateUserReq",
					Fields: []models.FieldInfo{
						{
							Name:      "ID",
							Shape:     prim("int64"),
							ParamType: "path",
							ParamName: "id",
						},
						{
							Name:      "Async",
							Shape:     prim("bool"),
							ParamType: "query",
							ParamName: "async",
						},
						{
							Name:     "Name",
							Shape:    prim("string"),
							JSONName: "name",
							Required: true,
						},
						{
							Name:     "Email",
							Shape:    prim("string"),
							JSONName: "email",
						},
					},
				},
			},
			expectedParams:    2,
			expectedBodyCount: 2,
			checkParam:        checkMixedParameters,
		},
		{
			name: "all body fields (no parameters)",
			route: &models.Route{
				Method: "POST",
				Path:   usersAPIPath,
				Request: &models.TypeInfo{
					Name: "CreateUserReq",
					Fields: []models.FieldInfo{
						{
							Name:     "Name",
							Shape:    prim("string"),
							JSONName: "name",
						},
						{
							Name:     "Email",
							Shape:    prim("string"),
							JSONName: "email",
						},
					},
				},
			},
			expectedParams:    0,
			expectedBodyCount: 2,
		},
		{
			name: "parameter with example",
			route: &models.Route{
				Method: "GET",
				Path:   usersIDAPIPath,
				Request: &models.TypeInfo{
					Name: "GetUserReq",
					Fields: []models.FieldInfo{
						{
							Name:      "ID",
							Shape:     prim("int64"),
							ParamType: "path",
							ParamName: "id",
							Example:   "123",
						},
					},
				},
			},
			expectedParams:    1,
			expectedBodyCount: 0,
			checkParam:        checkParameterWithExample,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, bodyFields := gen.extractParameters(tt.route)

			if len(params) != tt.expectedParams {
				t.Errorf("Expected %d parameters, got %d", tt.expectedParams, len(params))
			}

			if len(bodyFields) != tt.expectedBodyCount {
				t.Errorf("Expected %d body fields, got %d", tt.expectedBodyCount, len(bodyFields))
			}

			if tt.checkParam != nil && len(params) > 0 {
				tt.checkParam(t, params)
			}
		})
	}
}

// Per-case parameter verifiers for TestExtractParameters.

func checkPathParameter(t *testing.T, params []Parameter) {
	if params[0].Name != "id" {
		t.Errorf("Expected param name 'id', got %q", params[0].Name)
	}
	if params[0].In != "path" {
		t.Errorf("Expected param in 'path', got %q", params[0].In)
	}
	if !params[0].Required {
		t.Error("Path parameter should be required")
	}
}

func checkQueryParameters(t *testing.T, params []Parameter) {
	if params[0].Name != "page" {
		t.Errorf("Expected first param 'page', got %q", params[0].Name)
	}
	if params[0].Description != pageNumberDescription {
		t.Errorf("Expected description 'Page number', got %q", params[0].Description)
	}
}

func checkHeaderParameter(t *testing.T, params []Parameter) {
	if params[0].In != "header" {
		t.Errorf("Expected param in 'header', got %q", params[0].In)
	}
	if params[0].Name != "Content-Type" {
		t.Errorf("Expected param name 'Content-Type', got %q", params[0].Name)
	}
}

func checkMixedParameters(t *testing.T, params []Parameter) {
	// Should have path and query params, not body fields
	paramNames := make(map[string]bool, len(params))
	for _, p := range params {
		paramNames[p.Name] = true
	}
	if !paramNames["id"] {
		t.Error("Expected 'id' path parameter")
	}
	if !paramNames["async"] {
		t.Error("Expected 'async' query parameter")
	}
}

func checkParameterWithExample(t *testing.T, params []Parameter) {
	if params[0].Example == nil {
		t.Error("Expected parameter to have example")
	}
}

func TestParameterMarshaling(t *testing.T) {
	tests := []struct {
		name           string
		params         []Parameter
		expectedOutput []string // Strings that should appear in output
		notExpected    []string // Strings that should NOT appear
	}{
		{
			name: "single path parameter",
			params: []Parameter{
				{
					Name:     "id",
					In:       "path",
					Required: true,
					Schema: &OpenAPIProperty{
						Type:   "integer",
						Format: "int64",
					},
				},
			},
			expectedOutput: []string{
				parametersHeader,
				IDHeader,
				"in: path",
				"required: true",
				"type: integer",
				"format: int64",
			},
		},
		{
			name: "query parameter with constraints",
			params: []Parameter{
				{
					Name:        "page",
					In:          "query",
					Required:    false,
					Description: pageNumberDescription,
					Schema: &OpenAPIProperty{
						Type:    "integer",
						Minimum: num(1.0),
					},
					Example: "1",
				},
			},
			expectedOutput: []string{
				parametersHeader,
				"- name: page",
				"in: query",
				"required: false",
				"description: Page number",
				"minimum: 1",
				// example values come from string struct tags, so the single
				// yaml.Marshal path now (correctly) quotes them as strings.
				"example: \"1\"",
			},
		},
		{
			name: "multiple parameters",
			params: []Parameter{
				{
					Name:     "id",
					In:       "path",
					Required: true,
					Schema: &OpenAPIProperty{
						Type: "integer",
					},
				},
				{
					Name:     "format",
					In:       "query",
					Required: false,
					Schema: &OpenAPIProperty{
						Type: "string",
						Enum: []any{"json", "xml"},
					},
				},
			},
			expectedOutput: []string{
				IDHeader,
				"- name: format",
				"enum:",
				"- json",
				"- xml",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Parameters now serialize through the single yaml.Marshal path; marshal
			// them under a "parameters:" key to mirror their position in an operation.
			output := mustMarshalYAML(t, struct {
				Parameters []Parameter `yaml:"parameters"`
			}{Parameters: tt.params})

			for _, expected := range tt.expectedOutput {
				if !strings.Contains(output, expected) {
					t.Errorf("Expected output to contain %q, but it didn't.\nOutput:\n%s", expected, output)
				}
			}

			for _, notExpected := range tt.notExpected {
				if strings.Contains(output, notExpected) {
					t.Errorf("Expected output NOT to contain %q, but it did.\nOutput:\n%s", notExpected, output)
				}
			}
		})
	}
}

func TestBuildRequestBody(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	tests := []struct {
		name           string
		bodyFields     []models.FieldInfo
		schemaName     string
		expectedOutput []string
	}{
		{
			name: "with schema name",
			bodyFields: []models.FieldInfo{
				{Name: "Name", Shape: prim("string")},
			},
			schemaName: "CreateUserReq",
			expectedOutput: []string{
				requestBodyHeader,
				"required: true",
				"content:",
				"application/json:",
				"schema:",
				"$ref: '#/components/schemas/CreateUserReq'",
			},
		},
		{
			name: "without schema name (inline)",
			bodyFields: []models.FieldInfo{
				{Name: "Data", Shape: prim("string")},
			},
			schemaName: "",
			expectedOutput: []string{
				requestBodyHeader,
				"type: object",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := mustMarshalYAML(t, map[string]*OpenAPIRequestBody{
				"requestBody": gen.buildRequestBody(&models.TypeInfo{Name: tt.schemaName}),
			})

			for _, expected := range tt.expectedOutput {
				if !strings.Contains(output, expected) {
					t.Errorf("Expected output to contain %q.\nOutput:\n%s", expected, output)
				}
			}
		})
	}
}

// TestPropertySchemaMarshaling proves the single yaml.Marshal path (PR2) honors
// $ref, items.$ref, and the constraint fields the old hand-rolled writer emitted
// by hand — both inline (in an operation/parameter) and under components, since
// it is the same OpenAPIProperty type in either position.
func TestPropertySchemaMarshaling(t *testing.T) {
	tests := []struct {
		name     string
		prop     *OpenAPIProperty
		expected []string
	}{
		{
			name:     "ref",
			prop:     &OpenAPIProperty{Ref: refPath("Address")},
			expected: []string{"$ref: '#/components/schemas/Address'"},
		},
		{
			name:     "array of refs",
			prop:     &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Ref: refPath("Tag")}},
			expected: []string{"type: array", "items:", "$ref: '#/components/schemas/Tag'"},
		},
		{
			name:     "integer with numeric constraints",
			prop:     &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(1.0), Maximum: num(100.0)},
			expected: []string{"type: integer", "format: int64", "minimum: 1", "maximum: 100"},
		},
		{
			name:     "string length and exclusive bound",
			prop:     &OpenAPIProperty{Type: typeString, MinLength: intPtr(3), MaxLength: intPtr(50), ExclusiveMinimum: boolPtr(true)},
			expected: []string{"type: string", "minLength: 3", "maxLength: 50", "exclusiveMinimum: true"},
		},
		{
			// Locks pattern serialization (the yaml tag) — split into two substrings
			// so the assertion holds whether or not yaml.v3 quotes the regex.
			name:     "pattern",
			prop:     &OpenAPIProperty{Type: typeString, Pattern: "^[a-zA-Z]+$"},
			expected: []string{"pattern:", "^[a-zA-Z]+$"},
		},
		{
			name:     "number with exclusive maximum",
			prop:     &OpenAPIProperty{Type: typeNumber, Maximum: num(100.0), ExclusiveMaximum: boolPtr(true)},
			expected: []string{"type: number", "maximum: 100", "exclusiveMaximum: true"},
		},
		{
			name:     "enum",
			prop:     &OpenAPIProperty{Type: typeString, Enum: []any{"red", "green", "blue"}},
			expected: []string{"enum:", "- red", "- green", "- blue"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := mustMarshalYAML(t, tt.prop)
			for _, want := range tt.expected {
				assert.Contains(t, out, want, "marshaled schema:\n%s", out)
			}
		})
	}
}

// TestAssignOperationByMethod verifies each HTTP method routes to the correct
// path-item field, and that an unrecognized method is a no-op (the analyzer only
// emits the standard methods, but the switch must not panic on anything else).
func TestAssignOperationByMethod(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	cases := []struct {
		method string
		op     func(*OpenAPIPathItem) *OpenAPIOperation
	}{
		{httpMethodGet, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Get }},
		{httpMethodPut, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Put }},
		{httpMethodPost, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Post }},
		{httpMethodDelete, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Delete }},
		{httpMethodPatch, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Patch }},
		{httpMethodHead, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Head }},
		{httpMethodOptions, func(p *OpenAPIPathItem) *OpenAPIOperation { return p.Options }},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			item := &OpenAPIPathItem{}
			gen.assignOperation(item, &models.Route{Method: tc.method, Path: "/x", HandlerName: "h"}, nil)
			assert.NotNil(t, tc.op(item), "operation should be attached under %s", tc.method)
		})
	}

	t.Run("unknown_method_noop", func(t *testing.T) {
		item := &OpenAPIPathItem{}
		gen.assignOperation(item, &models.Route{Method: "TRACE", Path: "/x", HandlerName: "h"}, nil)
		assert.Nil(t, item.Get)
		assert.Nil(t, item.Post)
	})
}

// TestTypeInfoToSchemaSkipsIgnoredFields verifies fields with json:"-" are skipped
func TestTypeInfoToSchemaSkipsIgnoredFields(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	typeInfo := &models.TypeInfo{
		Name:    "TestStruct",
		Package: "test",
		Fields: []models.FieldInfo{
			{Name: "ID", Shape: prim("int64"), JSONName: "id", Required: true},
			{Name: "Internal", Shape: prim("string"), JSONName: "-", JSONSkip: true}, // Should be skipped
			{Name: "Name", Shape: prim("string"), JSONName: "name"},
		},
	}

	schema := gen.typeInfoToSchema(typeInfo)

	// Should have 2 properties, not 3 (Internal field should be skipped)
	if len(schema.Properties) != 2 {
		t.Errorf("Expected 2 properties (excluding json:\"-\" field), got %d", len(schema.Properties))
	}

	// Verify Internal field is not present
	if _, exists := schema.Properties["-"]; exists {
		t.Error("Field with json:\"-\" should not be included in properties")
	}
	if _, exists := schema.Properties["Internal"]; exists {
		t.Error("Field with json:\"-\" should not be included (even by original name)")
	}

	// Verify other fields are present
	if _, exists := schema.Properties["id"]; !exists {
		t.Error("Expected 'id' property to exist")
	}
	if _, exists := schema.Properties["name"]; !exists {
		t.Error("Expected 'name' property to exist")
	}
}

func TestGenerateWithParameters(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	project := &models.Project{
		Modules: []models.Module{
			{
				Name: "users",
				Routes: []models.Route{
					{
						Method:      "GET",
						Path:        usersIDAPIPath,
						HandlerName: "getUser",
						Summary:     getUserByIDSummary,
						Request: &models.TypeInfo{
							Name: "GetUserReq",
							Fields: []models.FieldInfo{
								{
									Name:        "ID",
									Shape:       prim("int64"),
									ParamType:   "path",
									ParamName:   "id",
									Description: "User identifier",
									Constraints: map[string]string{"min": "1"},
								},
								{
									Name:      "Include",
									Shape:     prim("string"),
									ParamType: "query",
									ParamName: "include",
								},
							},
						},
					},
					{
						Method:      "POST",
						Path:        usersAPIPath,
						HandlerName: "createUser",
						Summary:     createNewUserSummary,
						Request: &models.TypeInfo{
							Name: "CreateUserReq",
							Fields: []models.FieldInfo{
								{
									Name:     "Name",
									Shape:    prim("string"),
									JSONName: "name",
									Required: true,
								},
								{
									Name:     "Email",
									Shape:    prim("string"),
									JSONName: "email",
									Required: true,
								},
							},
						},
					},
				},
			},
		},
	}

	spec, err := gen.Generate(project)
	if err != nil {
		t.Fatal(usersIDAPIPath, err)
	}

	// Verify GET /users/:id has parameters
	if !strings.Contains(spec, parametersHeader) {
		t.Error("Expected spec to contain 'parameters:' section")
	}
	if !strings.Contains(spec, IDHeader) {
		t.Error("Expected spec to contain path parameter 'id'")
	}
	if !strings.Contains(spec, "in: path") {
		t.Error("Expected spec to contain 'in: path'")
	}
	if !strings.Contains(spec, "- name: include") {
		t.Error("Expected spec to contain query parameter 'include'")
	}
	if !strings.Contains(spec, "in: query") {
		t.Error("Expected spec to contain 'in: query'")
	}

	// Verify POST /users has requestBody (no parameters)
	if !strings.Contains(spec, requestBodyHeader) {
		t.Error("Expected spec to contain 'requestBody:' section")
	}
	if !strings.Contains(spec, "$ref: '#/components/schemas/CreateUserReq'") {
		t.Error("Expected spec to reference CreateUserReq schema in requestBody")
	}

	// Parse and validate structure
	var parsed OpenAPISpec
	err = yaml.Unmarshal([]byte(spec), &parsed)
	if err != nil {
		t.Fatalf(yamlParsingFailedMsg, err)
	}
}

func TestBuildRequestBodyJOSEContentType(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	out := mustMarshalYAML(t, map[string]*OpenAPIRequestBody{
		"requestBody": gen.buildRequestBody(&models.TypeInfo{Name: "CreateTokenRequest", JOSE: true}),
	})

	// Wire format: per OpenAPI 3.0.1, application/jose Media Type schema MUST describe
	// the on-the-wire payload (a string token), not the decrypted plaintext shape.
	assert.Contains(t, out, "application/jose:")
	assert.NotContains(t, out, "application/json:")
	assert.Contains(t, out, "type: string")
	assert.Contains(t, out, "format: jose")

	// Plaintext schema MUST NOT appear under content.application/jose — the spec
	// reserves Media Type Object schema for the wire shape only. The plaintext
	// component schema is still emitted (via generateSchemasFromTypes) and is
	// referenced from the description text.
	assert.NotContains(t, out, "application/jose:\n            schema:\n              $ref:")

	// Description on the parent RequestBody Object (spec-compliant location) names
	// the plaintext schema so consumers know what to expect after decrypt+verify.
	assert.Contains(t, out, "JOSE compact serialization")
	assert.Contains(t, out, "CreateTokenRequest schema")
	assert.Contains(t, out, "#/components/schemas/CreateTokenRequest")
}

func TestWriteMethodEmitsRequestBodyForJOSEEvenWithEmptyBodyFields(t *testing.T) {
	// Real bug caught by CodeRabbit: a JOSE-tagged request type whose plaintext
	// fields all live in path/query/header params (or are absent entirely) would
	// have produced no requestBody at all, even though the route still expects an
	// application/jose payload on the wire. The fix drives the requestBody emission
	// from `route.Request.JOSE || len(bodyFields) > 0`.
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	spec, err := gen.Generate(&models.Project{
		Name:    "JOSEOnlyApp",
		Version: "1.0.0",
		Modules: []models.Module{{
			Name:    "vts",
			Package: "vts",
			Routes: []models.Route{{
				Method:      "POST",
				Path:        "/v1/tokens",
				HandlerName: "createToken",
				Request:     &models.TypeInfo{Name: "CreateTokenRequest", JOSE: true},
				Response:    &models.TypeInfo{Name: "CreateTokenResponse", JOSE: true},
			}},
		}},
	})
	assert.NoError(t, err)
	assert.Contains(t, spec, "requestBody:", "JOSE-only routes must still emit a requestBody")
	assert.Contains(t, spec, "application/jose:", "the JOSE requestBody must be present even with no plaintext body fields")
}

func TestBuildResponsesJOSEResponse(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:   "POST",
		Path:     "/v1/tokens",
		Response: &models.TypeInfo{Name: "CreateTokenResponse", JOSE: true},
	})

	// JOSE-flagged 200 response uses application/jose with a string-token schema.
	// require the content-type key first so a regression fails cleanly here rather
	// than panicking on a nil media-type deref below.
	require.Contains(t, resps["200"].Content, mediaJOSE, "JOSE-flagged 200 response must use application/jose")
	assert.Equal(t, typeString, resps["200"].Content[mediaJOSE].Schema.Type)
	assert.Equal(t, "jose", resps["200"].Content[mediaJOSE].Schema.Format)

	// Pre-trust failure path: peer is unauthenticated so the envelope must be the
	// minimal JOSEErrorEnvelope, NOT the framework's standard ErrorResponse (which
	// carries traceId/meta and would leak fingerprint information).
	require.Contains(t, resps["400"].Content, mediaJSON)
	assert.Equal(t, refPath("JOSEErrorEnvelope"), resps["400"].Content[mediaJSON].Schema.Ref,
		"JOSE 4xx response must reference JOSEErrorEnvelope (security invariant)")
}

func TestBuildResponsesAsymmetricJOSERequestStillUsesJOSEErrorEnvelope(t *testing.T) {
	// The runtime enforces bidirectional symmetry (request and response must both
	// carry jose tags or neither). The analyzer runs statically against source —
	// it can encounter asymmetric setups that a developer is in the middle of
	// writing. In any such case the pre-trust failure path on the request side is
	// still routed through the JOSE plaintext-minimal envelope by the runtime, so
	// the OpenAPI 4xx schema must reference JOSEErrorEnvelope, NOT the standard
	// ErrorResponse (which would leak traceId/meta).
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:   "POST",
		Path:     "/v1/tokens",
		Request:  &models.TypeInfo{Name: "TokenRequest", JOSE: true},
		Response: &models.TypeInfo{Name: "TokenResponse", JOSE: false},
	})

	require.Contains(t, resps["400"].Content, mediaJSON)
	assert.Equal(t, refPath("JOSEErrorEnvelope"), resps["400"].Content[mediaJSON].Schema.Ref,
		"4xx path on JOSE-request route must reference JOSEErrorEnvelope (pre-trust failures fire on the request side)")
}

func TestBuildResponsesNonJOSE(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:   "POST",
		Path:     "/v1/users",
		Response: &models.TypeInfo{Name: "User", JOSE: false},
	})

	// Non-JOSE success uses application/json and the inline {data,meta} envelope
	// whose data is a $ref to the response component (closes the orphan-component
	// window: the discovered User schema is finally referenced).
	require.Contains(t, resps, "200")
	assert.NotContains(t, resps["200"].Content, mediaJOSE, "non-JOSE response must NOT use application/jose")
	require.Contains(t, resps["200"].Content, mediaJSON)
	envelope := resps["200"].Content[mediaJSON].Schema
	require.NotNil(t, envelope)
	assert.Equal(t, typeObject, envelope.Type)
	require.Contains(t, envelope.Properties, propNameData)
	assert.Equal(t, refPath("User"), envelope.Properties[propNameData].Ref, "data must $ref the response component")
	require.Contains(t, envelope.Properties, propNameMeta)
	require.Contains(t, envelope.Properties[propNameMeta].Properties, "timestamp")
	require.Contains(t, envelope.Properties[propNameMeta].Properties, "traceId")

	// Standard error set: 400 and 500 always present; both reference ErrorResponse.
	require.Contains(t, resps["400"].Content, mediaJSON)
	assert.Equal(t, refPath(schemaErrorResponse), resps["400"].Content[mediaJSON].Schema.Ref,
		"non-JOSE 4xx must reference standard ErrorResponse")
	require.Contains(t, resps, "500")
	assert.Equal(t, refPath(schemaErrorResponse), resps["500"].Content[mediaJSON].Schema.Ref)

	// No route ever advertises 422: v0.45 returns 400 for both binding and
	// validation failures; 422 only arises from handler-level BusinessLogicError,
	// which is invisible to static analysis.
	assert.NotContains(t, resps, "422", "no route may advertise 422")
}

func TestBuildResponsesStatusCodes(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("created_201", func(t *testing.T) {
		resps := gen.buildResponses(&models.Route{
			Method:        "POST",
			Response:      &models.TypeInfo{Name: "User"},
			SuccessStatus: 201,
		})
		require.Contains(t, resps, "201")
		assert.NotContains(t, resps, "200")
		assert.Equal(t, "Resource created successfully", resps["201"].Description)
	})

	t.Run("accepted_202", func(t *testing.T) {
		resps := gen.buildResponses(&models.Route{Method: "POST", SuccessStatus: 202})
		require.Contains(t, resps, "202")
		assert.Equal(t, "Request accepted for processing", resps["202"].Description)
	})

	t.Run("no_content_204_has_no_body", func(t *testing.T) {
		resps := gen.buildResponses(&models.Route{
			Method:   "DELETE",
			Response: &models.TypeInfo{NoContent: true},
		})
		require.Contains(t, resps, "204")
		assert.Nil(t, resps["204"].Content, "204 must not carry a response body")
		assert.Equal(t, "No Content", resps["204"].Description)
	})

	t.Run("custom_status_from_NewResult", func(t *testing.T) {
		resps := gen.buildResponses(&models.Route{Method: "GET", SuccessStatus: 207})
		require.Contains(t, resps, "207")
	})
}

func TestBuildResponsesRawMode(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:      "GET",
		Response:    &models.TypeInfo{Name: "LegacyUser"},
		RawResponse: true,
	})

	// Raw mode emits the bare payload schema ($ref), NOT the data/meta envelope.
	schema := resps["200"].Content[mediaJSON].Schema
	require.NotNil(t, schema)
	assert.Equal(t, refPath("LegacyUser"), schema.Ref, "raw response must $ref the payload directly")
	assert.NotContains(t, schema.Properties, propNameData, "raw response must NOT wrap in a data/meta envelope")

	// Raw routes use the minimal RawErrorResponse for errors.
	assert.Equal(t, refPath(schemaRawErrorResponse), resps["400"].Content[mediaJSON].Schema.Ref)
	assert.Equal(t, refPath(schemaRawErrorResponse), resps["500"].Content[mediaJSON].Schema.Ref)
}

func TestResponsePayloadSchemaFallbacks(t *testing.T) {
	// nil and unnamed responses fall back to a generic object (no $ref).
	for _, ti := range []*models.TypeInfo{nil, {Name: ""}} {
		schema := responsePayloadSchema(ti)
		assert.Equal(t, typeObject, schema.Type)
		assert.Empty(t, schema.Ref)
	}
	// Named responses become a $ref.
	assert.Equal(t, refPath("Widget"), responsePayloadSchema(&models.TypeInfo{Name: "Widget"}).Ref)
}

func TestResponsePayloadSchemaSlicePayloads(t *testing.T) {
	// []Item — items is a $ref to the element's component.
	named := responsePayloadSchema(&models.TypeInfo{
		Name:  "Item",
		Shape: payloadSlice(named("Item")),
	})
	assert.Equal(t, typeArray, named.Type)
	assert.Empty(t, named.Ref, "the array wrapper itself is never a $ref")
	require.NotNil(t, named.Items)
	assert.Equal(t, refPath("Item"), named.Items.Ref)

	// []string — items carries the primitive's type (and format where it has one).
	strs := responsePayloadSchema(&models.TypeInfo{
		Shape: payloadSlice(prim(goTypeString)),
	})
	assert.Equal(t, typeArray, strs.Type)
	require.NotNil(t, strs.Items)
	assert.Equal(t, typeString, strs.Items.Type)
	assert.Empty(t, strs.Items.Ref)

	// []int64 — the format survives.
	i64 := responsePayloadSchema(&models.TypeInfo{
		Shape: payloadSlice(prim(formatInt64)),
	})
	require.NotNil(t, i64.Items)
	assert.Equal(t, typeInteger, i64.Items.Type)
	assert.Equal(t, formatInt64, i64.Items.Format)
}

func TestResponsePayloadSchemaWellKnownSlice(t *testing.T) {
	// []byte / []uint8 is a base64 string on the field path (see the well_known
	// golden); a payload must get the identical schema, not an array of objects.
	for _, elem := range []string{goTypeByte, goTypeUint8} {
		got := responsePayloadSchema(&models.TypeInfo{Shape: payloadSlice(prim(elem))})
		assert.Equal(t, typeString, got.Type, elem)
		assert.Equal(t, formatByte, got.Format, elem)
		assert.Nil(t, got.Items, "a base64 string payload is not an array")
	}

	// The envelope must not annotate it as the untyped fallback either.
	data := successEnvelopeSchema(&models.TypeInfo{Shape: payloadSlice(prim(goTypeByte))}, nil).Properties[propNameData]
	assert.Equal(t, typeString, data.Type)
	assert.Empty(t, data.Description)
}

func TestResponsePayloadSchemaSliceWithoutElement(t *testing.T) {
	// Defensive: a slice Shape with no Elem (never stamped by the analyzer)
	// still yields a valid array, items {} (setTypeAndFormat), rather than an
	// items-less schema.
	got := responsePayloadSchema(&models.TypeInfo{Shape: &models.TypeShape{Kind: models.ShapeSlice}})
	assert.Equal(t, typeArray, got.Type)
	require.NotNil(t, got.Items)
	assert.Equal(t, &OpenAPIProperty{}, got.Items)
}

// payloadShape is the *TypeShape a response TypeInfo carries for a non-slice payload.
func payloadShape(s models.TypeShape) *models.TypeShape { return &s }

// TestResponsePayloadSchemaInlineScalars pins that a non-slice well-known or
// builtin payload, which the analyzer resolves to itself, documents inline —
// never as a $ref, even when the analyzer kept its Name (well-known types do),
// because no component is ever emitted for it. Pointers are shed, as on the
// field path.
func TestResponsePayloadSchemaInlineScalars(t *testing.T) {
	tests := []struct {
		name       string
		ti         *models.TypeInfo
		wantType   string
		wantFormat string
		wantMin    bool
	}{
		{"json.RawMessage", resolvedPayload(&models.TypeInfo{Name: "RawMessage", Shape: payloadShape(named(goTypeRawMessage))}), "", "", false},
		{"*json.RawMessage", resolvedPayload(&models.TypeInfo{Name: "RawMessage", Shape: payloadShape(ptrOf(named(goTypeRawMessage)))}), "", "", false},
		{"time.Time", resolvedPayload(&models.TypeInfo{Name: "Time", Shape: payloadShape(named(goTypeTimeTime))}), typeString, formatDateTime, false},
		{"*time.Time", resolvedPayload(&models.TypeInfo{Name: "Time", Shape: payloadShape(ptrOf(named(goTypeTimeTime)))}), typeString, formatDateTime, false},
		{"time.Duration", resolvedPayload(&models.TypeInfo{Name: "Duration", Shape: payloadShape(named(goTypeTimeDuration))}), typeInteger, formatInt64, false},
		{"uuid.UUID", resolvedPayload(&models.TypeInfo{Name: "UUID", Shape: payloadShape(named(goTypeUUID))}), typeString, formatUUID, false},
		{"json.Number", resolvedPayload(&models.TypeInfo{Name: "Number", Shape: payloadShape(named(goTypeJSONNumber))}), typeNumber, "", false},
		{"*json.Number", resolvedPayload(&models.TypeInfo{Name: "Number", Shape: payloadShape(ptrOf(named(goTypeJSONNumber)))}), typeNumber, "", false},
		{"time.Month", resolvedPayload(&models.TypeInfo{Name: "Month", Shape: payloadShape(named(goTypeTimeMonth))}), typeInteger, formatInt64, false},
		{"*time.Weekday", resolvedPayload(&models.TypeInfo{Name: "Weekday", Shape: payloadShape(ptrOf(named(goTypeTimeWeekday)))}), typeInteger, formatInt64, false},
		{"string", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(goTypeString))}), typeString, "", false},
		{"*string", resolvedPayload(&models.TypeInfo{Shape: payloadShape(ptrOf(prim(goTypeString)))}), typeString, "", false},
		{"int64", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(formatInt64))}), typeInteger, formatInt64, false},
		{"uint64", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(goTypeUint64))}), typeInteger, formatInt64, true},
		{"bool", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(goTypeBool))}), typeBoolean, "", false},
		{"any", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(goTypeAny))}), "", "", false},
		{"interface{}", resolvedPayload(&models.TypeInfo{Shape: payloadShape(prim(goTypeInterface))}), "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := responsePayloadSchema(tt.ti)
			assert.Empty(t, got.Ref, "no component exists for this payload — a $ref would dangle")
			assert.Equal(t, tt.wantType, got.Type)
			assert.Equal(t, tt.wantFormat, got.Format)
			if tt.wantMin {
				require.NotNil(t, got.Minimum)
				assert.InDelta(t, 0, got.Minimum.Float64(), 0)
			} else {
				assert.Nil(t, got.Minimum)
			}
			assert.Nil(t, got.Items, "a non-slice payload is never an array")
		})
	}
}

// TestResponsePayloadSchemaNamedShapes pins the two non-inline outcomes of a
// shaped non-slice payload: a named shape that is not well-known keeps its
// $ref (defensive — the analyzer sheds a registered struct's Shape, so it
// reaches the $ref path shapeless), and a payload whose name the analyzer
// cleared (it resolves to no component) is the untyped object fallback.
func TestResponsePayloadSchemaNamedShapes(t *testing.T) {
	item := responsePayloadSchema(&models.TypeInfo{Name: "Item", Shape: payloadShape(ptrOf(named("Item")))})
	assert.Equal(t, refPath("Item"), item.Ref)

	fallback := responsePayloadSchema(&models.TypeInfo{Shape: payloadShape(named("decimal.Decimal"))})
	assert.Empty(t, fallback.Ref)
	assert.Equal(t, typeObject, fallback.Type)
}

// TestBuildResponsesInlineScalarPayloads covers both callers: an enveloped
// route's data property and a WithRawResponse route's bare body, each typed
// inline with no description (only the untyped fallback is annotated).
func TestBuildResponsesInlineScalarPayloads(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	enveloped := gen.buildResponses(&models.Route{
		Method:   "GET",
		Response: resolvedPayload(&models.TypeInfo{Name: "Time", Package: "time", Shape: payloadShape(named(goTypeTimeTime))}),
	})
	data := enveloped["200"].Content[mediaJSON].Schema.Properties[propNameData]
	require.NotNil(t, data)
	assert.Empty(t, data.Ref)
	assert.Equal(t, typeString, data.Type)
	assert.Equal(t, formatDateTime, data.Format)
	assert.Empty(t, data.Description, "a typed payload is not the untyped 'Response data' fallback")

	raw := gen.buildResponses(&models.Route{
		Method:      "GET",
		RawResponse: true,
		Response:    resolvedPayload(&models.TypeInfo{Name: "RawMessage", Package: "json", Shape: payloadShape(ptrOf(named(goTypeRawMessage)))}),
	})
	body := raw["200"].Content[mediaJSON].Schema
	require.NotNil(t, body)
	assert.Empty(t, body.Ref, "a raw json.RawMessage body is {} — never a $ref")
	assert.Empty(t, body.Type)
}

func TestSuccessEnvelopeSchemaSliceData(t *testing.T) {
	env := successEnvelopeSchema(&models.TypeInfo{
		Name:  "Item",
		Shape: payloadSlice(named("Item")),
	}, nil)
	data := env.Properties[propNameData]
	require.NotNil(t, data)
	assert.Equal(t, typeArray, data.Type)
	require.NotNil(t, data.Items)
	assert.Equal(t, refPath("Item"), data.Items.Ref)
	assert.Empty(t, data.Description, "a typed array is not the untyped 'Response data' fallback")

	// The untyped fallback keeps its annotation.
	assert.Equal(t, responseDataDescription, successEnvelopeSchema(nil, nil).Properties[propNameData].Description)
}

func TestBuildResponsesSliceEnvelope(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method: "GET",
		Response: &models.TypeInfo{
			Name:  "Item",
			Shape: payloadSlice(named("Item")),
		},
	})
	data := resps["200"].Content[mediaJSON].Schema.Properties[propNameData]
	require.NotNil(t, data)
	assert.Equal(t, typeArray, data.Type)
	require.NotNil(t, data.Items)
	assert.Equal(t, refPath("Item"), data.Items.Ref)
}

func TestSuccessPlaintextSchemaFallsBackToSuccessResponse(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	// A JOSE response with no named type falls back to the generic envelope name.
	got := gen.successPlaintextSchema(&models.Route{Response: &models.TypeInfo{JOSE: true}})
	assert.Equal(t, schemaSuccessResponse, got)
	// A named response is used verbatim.
	got = gen.successPlaintextSchema(&models.Route{Response: &models.TypeInfo{Name: "TokenResponse"}})
	assert.Equal(t, "TokenResponse", got)
}

// TestNo422AndTypedErrorEnvelope locks the v0.45 error contract: validation
// failures surface as the framework's 400 (422 only arises from explicit
// BusinessLogicError, invisible to static analysis), and ErrorResponse models
// the real envelope {error:{code,message,details}, meta:{timestamp,traceId}}.
func TestNo422AndTypedErrorEnvelope(t *testing.T) {
	project := &models.Project{
		Name: "svc", Version: "1.0.0",
		Modules: []models.Module{{
			Name: "users", Package: "users",
			Routes: []models.Route{{
				Method: "POST", Path: "/users", HandlerName: "create", Module: "users", Package: "users",
				Request: &models.TypeInfo{Name: "CreateUser", Package: "users", Fields: []models.FieldInfo{
					{Name: "Email", Shape: prim("string"), JSONName: "email", Required: true, RawValidation: "required,email"},
				}},
			}},
		}},
		Types: map[string]*models.TypeInfo{},
	}
	spec, err := New("", "", "").Generate(project)
	require.NoError(t, err)

	assert.NotContains(t, spec, `"422"`, "no 422: the framework returns 400 on validation failure")
	assert.Contains(t, spec, "Bad Request", "400 remains the validation-failure response")
	assert.Contains(t, spec, "validationErrors", "the 400 details contract is documented")
	assert.Contains(t, spec, "traceId", "meta is typed, not a bare object")
}

// TestErrorResponseSchemaFollowsCurrentGoBricks pins the ErrorResponse details
// shape to go-bricks v0.61.0+: a validationErrors entry carries only field and
// message (the value key was dropped), and details is sent only when app.debug
// is on in a development environment.
func TestErrorResponseSchemaFollowsCurrentGoBricks(t *testing.T) {
	details := errorResponseSchema().Properties[propNameError].Properties["details"]
	require.NotNil(t, details)
	assert.Equal(t, "Contextual error payload, sent only when app.debug is enabled in a development environment", details.Description)

	validationErrors := details.Properties["validationErrors"]
	require.NotNil(t, validationErrors)
	require.NotNil(t, validationErrors.Items)
	itemKeys := make([]string, 0, len(validationErrors.Items.Properties))
	for k := range validationErrors.Items.Properties {
		itemKeys = append(itemKeys, k)
	}
	assert.ElementsMatch(t, []string{"field", "message"}, itemKeys)
}

// TestAssignOperationIDs covers module-qualification, explicit WithHandlerName
// override, and deterministic de-duplication.
func TestAssignOperationIDs(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	routes := []models.Route{
		{Method: "GET", Path: "/users/:id", Module: "users", HandlerName: "get"},
		{Method: "GET", Path: "/orders/:id", Module: "orders", HandlerName: "get"},
		{Method: "POST", Path: "/jobs", Module: "jobs", HandlerName: "create", OperationID: "enqueueJob"},
		{Method: "GET", Path: "/bare"}, // no module/handler -> method+path fallback
	}
	ids := gen.assignOperationIDs(routes)

	assert.Equal(t, "usersGet", ids["GET /users/:id"], "module-qualified")
	assert.Equal(t, "ordersGet", ids["GET /orders/:id"], "different module -> distinct, no collision")
	assert.Equal(t, "enqueueJob", ids["POST /jobs"], "explicit WithHandlerName wins verbatim")
	assert.Equal(t, "get_bare", ids["GET /bare"], "no handler -> method+path fallback")

	// All ids are unique.
	seen := map[string]bool{}
	for _, id := range ids {
		assert.False(t, seen[id], "duplicate operationId %q", id)
		seen[id] = true
	}
}

// TestAssignOperationIDsDedup verifies a deterministic numeric suffix when two
// routes derive the same base id (same module + handler).
func TestAssignOperationIDsDedup(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	routes := []models.Route{
		{Method: "GET", Path: "/a", Module: "m", HandlerName: "list"},
		{Method: "GET", Path: "/b", Module: "m", HandlerName: "list"},
	}
	ids := gen.assignOperationIDs(routes)
	// Deterministic, sorted first-wins: "GET /a" sorts before "GET /b", so /a keeps
	// the bare id and /b gets the suffix.
	assert.Equal(t, "mList", ids["GET /a"], "first sorted key keeps the bare id")
	assert.Equal(t, "mList2", ids["GET /b"], "later collision gets the numeric suffix")
}

// TestFieldInfoToPropertyConstraintsPR11 covers PR11's constraint additions:
// numeric exclusive bounds, string length comparisons, named numerics (by
// their Resolution), slice cardinality, and dive element constraints.
func TestFieldInfoToPropertyConstraintsPR11(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("numeric lt -> maximum + exclusiveMaximum", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim("int"), JSONName: "n", Constraints: map[string]string{"lt": "100"}})
		require.NotNil(t, p.Maximum)
		assert.Equal(t, 100.0, p.Maximum.Float64())
		require.NotNil(t, p.ExclusiveMaximum)
		assert.True(t, *p.ExclusiveMaximum)
	})

	t.Run("string gt -> minLength, not minimum", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim("string"), JSONName: "s", Constraints: map[string]string{"gt": "3"}})
		require.NotNil(t, p.MinLength)
		assert.Equal(t, 4, *p.MinLength)
		assert.Nil(t, p.Minimum, "a string gt must not leak a numeric minimum")
	})

	t.Run("named numeric via its Resolution -> minimum/maximum", func(t *testing.T) {
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Shape: named("Cents"), JSONName: "amt", Constraints: map[string]string{"min": "1", "max": "100"}}, prim(goTypeInt64)))
		assert.Equal(t, typeInteger, p.Type)
		assert.Equal(t, formatInt64, p.Format, "type Cents int64 keeps the builtin's format")
		require.NotNil(t, p.Minimum)
		assert.Equal(t, 1.0, p.Minimum.Float64())
		require.NotNil(t, p.Maximum)
		assert.Equal(t, 100.0, p.Maximum.Float64())
	})

	t.Run("slice cardinality + dive element format", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{
			Shape: sliceOf(prim("string")), JSONName: "tags",
			Constraints:        map[string]string{"min": "1", "max": "10"},
			ElementConstraints: map[string]string{"email": "true"},
		})
		assert.Equal(t, typeArray, p.Type)
		require.NotNil(t, p.MinItems)
		assert.Equal(t, 1, *p.MinItems)
		require.NotNil(t, p.MaxItems)
		assert.Equal(t, 10, *p.MaxItems)
		require.NotNil(t, p.Items)
		assert.Equal(t, "email", p.Items.Format, "dive,email puts format:email under items")
	})

	t.Run("named-scalar slice element keeps numeric kind (dive)", func(t *testing.T) {
		// []Cents resolves to []int64, so dive,gte=0 maps to a numeric minimum on
		// the items, not a dropped constraint.
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Shape: sliceOf(named("Cents")), JSONName: "amounts",
			ElementConstraints: map[string]string{"gte": "0"},
		}, prim(goTypeInt64)))
		assert.Equal(t, typeArray, p.Type)
		require.NotNil(t, p.Items)
		require.NotNil(t, p.Items.Minimum, "element gte must map to a numeric minimum on items")
		assert.Equal(t, 0.0, p.Items.Minimum.Float64())
	})

	t.Run("nested named-scalar slice: dive sizes the inner arrays", func(t *testing.T) {
		// One dive reaches the elements of the outer slice, which are slices
		// themselves, so dive,min=1 is their length: minItems on the inner
		// array, and nothing on the scalars inside it.
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Shape: sliceOf(sliceOf(named("Cents"))), JSONName: "grid",
			ElementConstraints: map[string]string{"min": "1"},
		}, prim(goTypeInt64)))
		require.NotNil(t, p.Items)
		assert.Equal(t, typeArray, p.Items.Type)
		require.NotNil(t, p.Items.MinItems)
		assert.Equal(t, 1, *p.Items.MinItems)
		require.NotNil(t, p.Items.Items)
		assert.Equal(t, typeInteger, p.Items.Items.Type)
		assert.Nil(t, p.Items.Items.Minimum)
	})

	t.Run("ref-slice carries minItems on the array wrapper", func(t *testing.T) {
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
			Shape: sliceOf(named("Address")), JSONName: "addrs",
			Constraints: map[string]string{"min": "1"},
		}, refTo("Address")))
		assert.Equal(t, typeArray, p.Type)
		require.NotNil(t, p.Items)
		assert.Equal(t, refPath("Address"), p.Items.Ref, "$ref element stands alone")
		require.NotNil(t, p.MinItems)
		assert.Equal(t, 1, *p.MinItems)
	})

	t.Run("map cardinality -> minProperties/maxProperties on object", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{
			Shape: mapOf(prim("string"), prim("string")), JSONName: "meta",
			Constraints: map[string]string{"min": "1", "max": "10"},
		})
		assert.Equal(t, typeObject, p.Type)
		require.NotNil(t, p.AdditionalProperties)
		assert.Equal(t, typeString, p.AdditionalProperties.Type, "additionalProperties carries the value type")
		require.NotNil(t, p.MinProperties)
		assert.Equal(t, 1, *p.MinProperties)
		require.NotNil(t, p.MaxProperties)
		assert.Equal(t, 10, *p.MaxProperties)
	})
}

// TestFieldInfoToPropertyNamedScalarMatchesBuiltin locks #78: a named scalar
// over builtin B (`type Cents int64`, `type Flag byte`) emits exactly the schema
// a bare B field emits — type, format, and the unsigned minimum: 0 floor —
// directly, behind a pointer, and in every container, a []Flag being the same
// base64 string a []byte is. The bare builtin's own output is the oracle.
//
// The named field carries the Resolution the analyzer stamps, which IS the
// hand-expanded shape, so this comparison is tautological by construction; it
// still pins that the generator types a field from its Resolution, not its
// Shape. The real named-vs-expanded guard is the analyzer-plus-generator
// TestNamedResolutionOracle in internal/spectest.
func TestFieldInfoToPropertyNamedScalarMatchesBuiltin(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	cases := []struct{ builtin, kind string }{
		{goTypeInt, typeInteger}, {goTypeInt8, typeInteger}, {goTypeInt16, typeInteger},
		{goTypeInt32, typeInteger}, {goTypeInt64, typeInteger}, {goTypeRune, typeInteger},
		{goTypeUint, typeInteger}, {goTypeUint8, typeInteger}, {goTypeUint16, typeInteger},
		{goTypeUint32, typeInteger}, {goTypeUint64, typeInteger}, {goTypeByte, typeInteger},
		{goTypeFloat32, typeNumber}, {goTypeFloat64, typeNumber},
		{goTypeString, typeString},
	}
	for _, c := range cases {
		t.Run(c.builtin, func(t *testing.T) {
			namedField := func(shape models.TypeShape) *models.FieldInfo {
				return resolvedTo(&models.FieldInfo{Shape: shape, JSONName: "v"}, prim(c.builtin))
			}
			bare := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim(c.builtin), JSONName: "v"})
			require.Equal(t, c.kind, bare.Type, "oracle sanity: the bare builtin is typed")

			assert.Equal(t, bare, gen.fieldInfoToProperty(namedField(named("N"))), "named scalar")

			barePtr := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(prim(c.builtin)), JSONName: "v"})
			assert.Equal(t, barePtr, gen.fieldInfoToProperty(namedField(ptrOf(named("N")))), "pointer to named scalar")

			// The analyzer resolves the builtin through every slice and pointer
			// level, so each container level must still be emitted: [][]N is
			// an array of arrays, exactly as [][]B is, never a flat array.
			for _, nest := range []struct {
				name string
				wrap func(models.TypeShape) models.TypeShape
			}{
				{"slice", sliceOf},
				{"slice of pointers", func(s models.TypeShape) models.TypeShape { return sliceOf(ptrOf(s)) }},
				{"pointer to slice", func(s models.TypeShape) models.TypeShape { return ptrOf(sliceOf(s)) }},
				{"nested slice", func(s models.TypeShape) models.TypeShape { return sliceOf(sliceOf(s)) }},
				{"slice of pointer to slice", func(s models.TypeShape) models.TypeShape { return sliceOf(ptrOf(sliceOf(s))) }},
			} {
				want := gen.fieldInfoToProperty(&models.FieldInfo{Shape: nest.wrap(prim(c.builtin)), JSONName: "v"})
				assert.Equal(t, want, gen.fieldInfoToProperty(namedField(nest.wrap(named("N")))), nest.name)
			}
		})
	}
}

// TestFieldInfoToPropertyNamedScalarBoundOverFloor locks the order the
// named-scalar path shares with the bare one: setBasicTypeAndFormat pre-stamps
// the unsigned minimum: 0 first, then applyValidationConstraints overwrites it
// only with an explicit bound — on the field itself and on dive items.
func TestFieldInfoToPropertyNamedScalarBoundOverFloor(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	count := func(shape models.TypeShape) *models.FieldInfo {
		return resolvedTo(&models.FieldInfo{Shape: shape, JSONName: "count"}, prim(goTypeUint32))
	}

	t.Run("type Count uint32 is int64 with the floor", func(t *testing.T) {
		p := gen.fieldInfoToProperty(count(named("Count")))
		assert.Equal(t, typeInteger, p.Type)
		assert.Equal(t, formatInt64, p.Format, "uint32 overflows int32")
		require.NotNil(t, p.Minimum)
		assert.Equal(t, 0.0, p.Minimum.Float64())
	})

	t.Run("explicit min overwrites the floor", func(t *testing.T) {
		f := count(named("Count"))
		f.Constraints = map[string]string{"min": "5"}
		p := gen.fieldInfoToProperty(f)
		assert.Equal(t, typeInteger, p.Type)
		assert.Equal(t, formatInt64, p.Format)
		require.NotNil(t, p.Minimum)
		assert.Equal(t, 5.0, p.Minimum.Float64())
	})

	t.Run("max alone keeps the floor", func(t *testing.T) {
		f := count(named("Count"))
		f.Constraints = map[string]string{"max": "10"}
		p := gen.fieldInfoToProperty(f)
		require.NotNil(t, p.Minimum)
		assert.Equal(t, 0.0, p.Minimum.Float64(), "an upper bound must not erase the unsigned floor")
		require.NotNil(t, p.Maximum)
		assert.Equal(t, 10.0, p.Maximum.Float64())
	})

	t.Run("dive min overwrites the items floor", func(t *testing.T) {
		f := count(sliceOf(named("Count")))
		f.ElementConstraints = map[string]string{"min": "5"}
		p := gen.fieldInfoToProperty(f)
		require.NotNil(t, p.Items)
		assert.Equal(t, formatInt64, p.Items.Format)
		require.NotNil(t, p.Items.Minimum)
		assert.Equal(t, 5.0, p.Items.Minimum.Float64())
	})
}

// TestFieldInfoToPropertyNamedScalarExample pins the consumer-visible side of
// #78: example coercion (unchanged) now sees the builtin's format and unsigned
// floor on a named scalar, so an example the bare builtin would drop is dropped
// here too — silently, keeping the document valid — and an in-range one is kept.
func TestFieldInfoToPropertyNamedScalarExample(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	cases := []struct {
		name, builtin, example string
		want                   any
	}{
		{name: "negative on a named byte is dropped by the floor", builtin: goTypeByte, example: "-1", want: nil},
		{name: "overflow on a named int32 is dropped by the format", builtin: goTypeInt32, example: "3000000000", want: nil},
		// Bare int is documented as int64 (setBasicTypeAndFormat), so a named
		// int keeps a 64-bit example exactly as a bare int field does.
		{name: "a 64-bit value on a named int is kept by the int64 format", builtin: goTypeInt, example: "3000000000", want: int64(3000000000)},
		{name: "in-range value on a named uint32 is kept", builtin: goTypeUint32, example: "7", want: int64(7)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bare := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim(c.builtin), JSONName: "v", Example: c.example})
			p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{
				Shape: named("N"), JSONName: "v", Example: c.example,
			}, prim(c.builtin)))
			assert.Equal(t, c.want, p.Example)
			assert.Equal(t, bare.Example, p.Example, "a named scalar keeps or drops an example exactly as its bare builtin does")
		})
	}
}

// TestFieldInfoToPropertyNamedScalarKindOnly locks the fallback for a named
// scalar the analyzer resolved to a kind but no builtin — its build-tagged
// declarations disagree on width (type Word int64 / type Word int32), so no
// single format holds on every target. The property is typed from the
// kind-only leaf alone, with no format and no type-derived bounds, directly, behind
// a pointer and as slice items; constraints and example coercion then apply
// to that kind-only schema exactly as they always have.
func TestFieldInfoToPropertyNamedScalarKindOnly(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	kindOnly := func(shape models.TypeShape, kind string) *models.FieldInfo {
		return resolvedTo(&models.FieldInfo{Shape: shape, JSONName: "v"}, kindOnlyLeaf(kind))
	}
	for _, kind := range []string{typeInteger, typeNumber, typeString} {
		t.Run(kind, func(t *testing.T) {
			assert.Equal(t, &OpenAPIProperty{Type: kind}, gen.fieldInfoToProperty(kindOnly(named("Word"), kind)), "named scalar")
			assert.Equal(t, &OpenAPIProperty{Type: kind, Nullable: true}, gen.fieldInfoToProperty(kindOnly(ptrOf(named("Word")), kind)), "pointer to named scalar")
			assert.Equal(t, &OpenAPIProperty{Type: typeArray, Items: &OpenAPIProperty{Type: kind}}, gen.fieldInfoToProperty(kindOnly(sliceOf(named("Word")), kind)), "items of a named-scalar slice")
		})
	}

	t.Run("constraints apply on the field and on dive items", func(t *testing.T) {
		f := kindOnly(named("Word"), typeInteger)
		f.Constraints = map[string]string{"min": "5"}
		p := gen.fieldInfoToProperty(f)
		assert.Empty(t, p.Format)
		require.NotNil(t, p.Minimum)
		assert.Equal(t, 5.0, p.Minimum.Float64())

		f = kindOnly(sliceOf(named("Word")), typeInteger)
		f.ElementConstraints = map[string]string{"max": "9"}
		p = gen.fieldInfoToProperty(f)
		require.NotNil(t, p.Items)
		assert.Nil(t, p.Items.Minimum, "no unsigned floor on kind-only items")
		require.NotNil(t, p.Items.Maximum)
		assert.Equal(t, 9.0, p.Items.Maximum.Float64())
	})

	t.Run("examples coerce against the kind alone", func(t *testing.T) {
		for _, c := range []struct {
			kind, example string
			want          any
		}{
			{typeInteger, "-1", int64(-1)},                 // no unsigned floor to reject it
			{typeInteger, "3000000000", int64(3000000000)}, // no int32 format to overflow
			{typeInteger, "1.5", nil},                      // still not an integer
			{typeNumber, "1.5", 1.5},
		} {
			f := kindOnly(named("Word"), c.kind)
			f.Example = c.example
			assert.Equal(t, c.want, gen.fieldInfoToProperty(f).Example, "%s example %q", c.kind, c.example)
		}
	})
}

// TestFieldInfoToPropertyNullable covers plan 018: a Go pointer field
// serializes JSON null, which OpenAPI 3.0 only permits when the schema
// carries `nullable: true`. Parameters are excluded (RULING 1): a path/query/
// header parameter carries URL or header text, never a JSON null.
func TestFieldInfoToPropertyNullable(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)

	t.Run("pointer scalar is nullable, format preserved", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(prim("int64")), JSONName: "balance"})
		assert.Equal(t, typeInteger, p.Type)
		assert.Equal(t, formatInt64, p.Format)
		assert.True(t, p.Nullable)
	})

	t.Run("pointer well-known type is nullable, format preserved", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(named("time.Time")), JSONName: "deletedAt"})
		assert.Equal(t, typeString, p.Type)
		assert.Equal(t, formatDateTime, p.Format)
		assert.True(t, p.Nullable)
	})

	t.Run("pointer uuid is nullable, format preserved", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(named("uuid.UUID")), JSONName: "id"})
		assert.Equal(t, typeString, p.Type)
		assert.Equal(t, formatUUID, p.Format)
		assert.True(t, p.Nullable)
	})

	t.Run("pointer to struct wraps the $ref in allOf with nullable", func(t *testing.T) {
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Shape: ptrOf(named("User")), JSONName: "manager"}, refTo("User")))
		assert.Empty(t, p.Ref, "a pointer-to-struct must not emit a bare top-level $ref")
		assert.Equal(t, typeObject, p.Type)
		require.Len(t, p.AllOf, 1)
		assert.Equal(t, refPath("User"), p.AllOf[0].Ref)
		assert.True(t, p.Nullable)
	})

	t.Run("value struct (non-pointer) keeps a bare ref, not nullable", func(t *testing.T) {
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Shape: named("User"), JSONName: "profile"}, refTo("User")))
		assert.Equal(t, refPath("User"), p.Ref)
		assert.Nil(t, p.AllOf)
		assert.False(t, p.Nullable)
	})

	t.Run("slices and pointer-to-collection are never nullable", func(t *testing.T) {
		cases := []*models.FieldInfo{
			{Shape: sliceOf(prim("int64")), JSONName: "a"},
			{Shape: sliceOf(ptrOf(prim("int64"))), JSONName: "b"},
			{Shape: ptrOf(sliceOf(prim("int64"))), JSONName: "c"},
			{Shape: ptrOf(mapOf(prim("string"), prim("int"))), JSONName: "d"},
		}
		for _, f := range cases {
			p := gen.fieldInfoToProperty(f)
			assert.False(t, p.Nullable, "field %q (%s) must not be nullable", f.JSONName, f.Shape.Kind)
		}
	})

	t.Run("non-pointer scalar is not nullable and omits the yaml key", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: prim("int64"), JSONName: "id"})
		assert.False(t, p.Nullable)
		out := mustMarshalYAML(t, p)
		assert.NotContains(t, out, "nullable", "non-pointer field must omit the nullable key entirely")
	})

	t.Run("pointer query parameter is not nullable (RULING 1)", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(prim("string")), ParamType: "query", ParamName: "cursor"})
		assert.False(t, p.Nullable)
	})

	t.Run("pointer-to-struct parameter keeps a bare ref, no allOf, no nullable (RULING 1)", func(t *testing.T) {
		p := gen.fieldInfoToProperty(resolvedTo(&models.FieldInfo{Shape: ptrOf(named("User")), ParamType: "query", ParamName: "filter"}, refTo("User")))
		assert.Equal(t, refPath("User"), p.Ref)
		assert.Nil(t, p.AllOf)
		assert.False(t, p.Nullable)
	})
}

// TestNewWithConfig covers the CLI-driven document metadata: custom servers,
// license, and the tenant-security opt-out.
func TestNewWithConfig(t *testing.T) {
	t.Run("custom servers + license", func(t *testing.T) {
		gen := NewWithConfig(&Config{
			Title: "My API", Version: "2.1.0", Description: "d",
			Servers: []string{"https://api.example.com", "https://staging.example.com"},
			License: &License{Name: "MIT", URL: "https://opensource.org/licenses/MIT"},
		})
		spec, err := gen.Generate(&models.Project{})
		require.NoError(t, err)
		assert.Contains(t, spec, "title: My API")
		assert.Contains(t, spec, "url: https://api.example.com")
		assert.Contains(t, spec, "url: https://staging.example.com")
		assert.Contains(t, spec, "name: MIT")
		assert.Contains(t, spec, "url: https://opensource.org/licenses/MIT")
		assert.Contains(t, spec, "X-Tenant-ID", "tenant security on by default")
	})

	t.Run("tenant security opt-out", func(t *testing.T) {
		gen := NewWithConfig(&Config{Title: "T", Version: "1.0.0", DisableTenantSecurity: true})
		spec, err := gen.Generate(&models.Project{})
		require.NoError(t, err)
		assert.NotContains(t, spec, "X-Tenant-ID", "opt-out omits the tenant scheme")
		assert.NotContains(t, spec, "securitySchemes", "no schemes when security disabled")
		// Default relative-root server still present.
		assert.Contains(t, spec, "url: /")
	})

	t.Run("blank server is dropped, not emitted as empty url", func(t *testing.T) {
		// A stray `--server ""` (e.g. an unset shell var) must not produce an
		// invalid `url: ""` Server Object; the valid entry survives.
		gen := NewWithConfig(&Config{
			Title: "T", Version: "1.0.0",
			Servers: []string{"  ", "https://api.example.com", ""},
		})
		spec, err := gen.Generate(&models.Project{})
		require.NoError(t, err)
		assert.Contains(t, spec, "url: https://api.example.com")
		assert.NotContains(t, spec, `url: ""`, "blank server must not be emitted")
	})

	t.Run("all-blank servers fall back to relative-root default", func(t *testing.T) {
		gen := NewWithConfig(&Config{
			Title: "T", Version: "1.0.0",
			Servers: []string{"", "   "},
		})
		spec, err := gen.Generate(&models.Project{})
		require.NoError(t, err)
		assert.Contains(t, spec, "url: /", "default server restored when none valid")
		assert.NotContains(t, spec, `url: ""`)
	})

	t.Run("generator is immutable after construction", func(t *testing.T) {
		// Mutating the caller's Config (or the slice/license it shared) after
		// construction must not change the generator's output.
		cfg := &Config{
			Title: "T", Version: "1.0.0",
			Servers: []string{"https://orig.example.com"},
			License: &License{Name: "MIT", URL: "https://mit"},
		}
		gen := NewWithConfig(cfg)
		cfg.Servers[0] = "https://mutated.example.com"
		cfg.License.Name = "MUTATED"

		spec, err := gen.Generate(&models.Project{})
		require.NoError(t, err)
		assert.Contains(t, spec, "url: https://orig.example.com", "server slice must be copied")
		assert.NotContains(t, spec, "mutated.example.com")
		assert.Contains(t, spec, "name: MIT", "license must be copied")
		assert.NotContains(t, spec, "MUTATED")
	})
}

// TestTenantSchemeHonestyAndHeaderOverride verifies the tenant scheme
// documents its deployment-dependent enforcement (400 on failure, not 401)
// and that --tenant-header renames the header.
func TestTenantSchemeHonestyAndHeaderOverride(t *testing.T) {
	project := &models.Project{Name: "svc", Version: "1.0.0", Modules: []models.Module{}, Types: map[string]*models.TypeInfo{}}

	spec, err := New("", "", "").Generate(project)
	require.NoError(t, err)
	assert.Contains(t, spec, "X-Tenant-ID", "default header name")
	assert.Contains(t, spec, "multitenancy", "description states enforcement is deployment-dependent")
	assert.Contains(t, spec, "400", "description states failure mode is 400")

	custom, err := NewWithConfig(&Config{TenantHeader: "X-Org-ID"}).Generate(project)
	require.NoError(t, err)
	assert.Contains(t, custom, "X-Org-ID")
	assert.NotContains(t, custom, "X-Tenant-ID")

	blank, err := NewWithConfig(&Config{TenantHeader: "   "}).Generate(project)
	require.NoError(t, err)
	assert.Contains(t, blank, "X-Tenant-ID", "whitespace-only --tenant-header must fall back to the default")
}

// TestBuildOperationPublicSecurityOverride covers the per-operation security
// opt-out: a route.Public route emits operation-level `security: []` only when
// the document carries a root tenant-security requirement to override.
func TestBuildOperationPublicSecurityOverride(t *testing.T) {
	route := &models.Route{Method: "GET", Path: "/health", HandlerName: "health"}

	t.Run("public + tenant auth on => empty-but-present override", func(t *testing.T) {
		gen := NewWithConfig(&Config{Title: "T", Version: "1.0.0"})
		route.Public = true
		op := gen.buildOperation(route, map[string]string{})
		require.NotNil(t, op.Security, "public route must override root security")
		assert.Empty(t, *op.Security, "override is an empty requirement list => no auth")
	})

	t.Run("public + tenant auth off => no override (nil)", func(t *testing.T) {
		gen := NewWithConfig(&Config{Title: "T", Version: "1.0.0", DisableTenantSecurity: true})
		route.Public = true
		op := gen.buildOperation(route, map[string]string{})
		assert.Nil(t, op.Security, "no root requirement => emitting security: [] would be redundant noise")
	})

	t.Run("not public => nil", func(t *testing.T) {
		gen := NewWithConfig(&Config{Title: "T", Version: "1.0.0"})
		route.Public = false
		op := gen.buildOperation(route, map[string]string{})
		assert.Nil(t, op.Security, "non-public route inherits the document-level security")
	})
}

// TestOperationSecurityYAMLMarshal pins the pointer-to-slice contract: a
// non-nil pointer to an empty slice marshals as `security: []`, while a nil
// pointer omits the key entirely.
func TestOperationSecurityYAMLMarshal(t *testing.T) {
	t.Run("non-nil empty slice emits security: []", func(t *testing.T) {
		empty := []map[string][]string{}
		op := &OpenAPIOperation{
			OperationID: "health",
			Summary:     "Health",
			Responses:   map[string]*OpenAPIResponse{"200": {Description: "ok"}},
			Security:    &empty,
		}
		out, err := yaml.Marshal(op)
		require.NoError(t, err)
		assert.Contains(t, string(out), "security: []", "empty-but-present override must serialize as security: []")
	})

	t.Run("nil pointer omits the security key", func(t *testing.T) {
		op := &OpenAPIOperation{
			OperationID: "list",
			Summary:     "List",
			Responses:   map[string]*OpenAPIResponse{"200": {Description: "ok"}},
		}
		out, err := yaml.Marshal(op)
		require.NoError(t, err)
		assert.NotContains(t, string(out), "security", "nil pointer must omit the security key")
	})
}

// TestJOSEErrorCatalog locks the v0.45 JOSE failure contract: pre-trust
// failures are application/json minimal envelopes on 400 (malformed), 401
// (decrypt/signature/kid — the primary auth-failure class), and 415 (plaintext
// rejected); post-trust failures are sealed application/jose, modeled as an
// alternate 500 content type.
func TestJOSEErrorCatalog(t *testing.T) {
	project := &models.Project{
		Name: "svc", Version: "1.0.0",
		Modules: []models.Module{{
			Name: "vault", Package: "vault",
			Routes: []models.Route{{
				Method: "POST", Path: "/seal", HandlerName: "seal", Module: "vault", Package: "vault",
				Request: &models.TypeInfo{Name: "SealReq", Package: "vault", JOSE: true, Fields: []models.FieldInfo{
					{Name: "Payload", Shape: prim("string"), JSONName: "payload"},
				}},
			}},
		}},
		Types: map[string]*models.TypeInfo{},
	}
	spec, err := New("", "", "").Generate(project)
	require.NoError(t, err)

	assert.Contains(t, spec, `"401"`, "JOSE decrypt/verify failures are 401")
	assert.Contains(t, spec, `"415"`, "plaintext on a JOSE route is 415")
	assert.Contains(t, spec, `"413"`, "an over-limit body on a JOSE route is 413")
	assert.Contains(t, spec, "JOSE_PLAINTEXT_REJECTED")
	assert.Contains(t, spec, "JOSE_BODY_TOO_LARGE")
	assert.Contains(t, spec, "application/jose", "post-trust errors are sealed")
}

// TestBuildResponsesJOSEErrorMediaTypes pins which media types each error of a
// JOSE route carries (issue 201): what go-bricks answers before inbound verify
// is a plaintext JOSEErrorEnvelope, and what the binder, the validator or the
// handler answers after it is a sealed ErrorResponse.
func TestBuildResponsesJOSEErrorMediaTypes(t *testing.T) {
	jose := &models.TypeInfo{Name: "T", JOSE: true}
	plain := &models.TypeInfo{Name: "T"}
	sealedNote := "decrypts to the ErrorResponse schema"
	tests := []struct {
		name  string
		route models.Route
		want  map[string][]string
	}{
		{"baseline", models.Route{Request: jose, Response: jose}, map[string][]string{
			"400": {mediaJSON, mediaJOSE}, "401": {mediaJSON}, "413": {mediaJSON}, "415": {mediaJSON}, "500": {mediaJSON, mediaJOSE},
		}},
		{"handler statuses", models.Route{Request: jose, Response: jose, ErrorStatuses: []int{400, 401, 404, 404, 413, 500}}, map[string][]string{
			"400": {mediaJSON, mediaJOSE}, "401": {mediaJSON, mediaJOSE}, "404": {mediaJOSE}, "413": {mediaJSON, mediaJOSE},
			"415": {mediaJSON}, "500": {mediaJSON, mediaJOSE},
		}},
		{"not a JOSE route", models.Route{Request: plain, Response: plain, ErrorStatuses: []int{401, 404}}, map[string][]string{
			"400": {mediaJSON}, "401": {mediaJSON}, "404": {mediaJSON}, "500": {mediaJSON},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := New(defaultTitle, "1.0.0", defaultDescription).buildResponses(&tt.route)
			delete(got, "200")
			require.Len(t, got, len(tt.want))
			for code, media := range tt.want {
				require.Contains(t, got, code)
				content := got[code].Content
				assert.ElementsMatch(t, media, slices.Collect(maps.Keys(content)), code)
				wantNotes := 0
				if slices.Contains(media, mediaJOSE) {
					wantNotes = 1
					assert.Equal(t, joseTokenSchema(), content[mediaJOSE].Schema, code)
				}
				assert.Equal(t, wantNotes, strings.Count(got[code].Description, sealedNote), code)
			}
		})
	}
}

// TestBuildResponsesJOSEResultWithMeta pins that a sealed ResultWithMeta[T] is
// described as the {data, meta} envelope go-bricks seals, and that every other
// JOSE success still names its bare plaintext (issue 145).
func TestBuildResponsesJOSEResultWithMeta(t *testing.T) {
	named := models.TypeInfo{Name: "Token", JOSE: true}
	undocumented := models.TypeInfo{JOSE: true, Resolution: &models.TypeShape{}}
	tests := []struct {
		name     string
		response models.TypeInfo
		wrapper  models.ResultWrapper
		want     string
	}{
		{"result with meta", named, models.ResultWrapperResultWithMeta, joseEnvelopeDescription("Token")},
		{"result", named, models.ResultWrapperResult, joseDescription("Token")},
		{"bare payload", named, models.ResultWrapperNone, joseDescription("Token")},
		{"undocumented data", undocumented, models.ResultWrapperResultWithMeta, joseEnvelopeDescription("")},
		{"data type named SuccessResponse", models.TypeInfo{Name: schemaSuccessResponse, JOSE: true}, models.ResultWrapperResultWithMeta, joseEnvelopeDescription(schemaSuccessResponse)},
		{"untyped data", models.TypeInfo{JOSE: true}, models.ResultWrapperResultWithMeta, joseDescription(schemaSuccessResponse)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := New(defaultTitle, "1.0.0", defaultDescription).buildResponses(&models.Route{Response: &tt.response, ResultWrapper: tt.wrapper})
			assert.Equal(t, tt.want, got["200"].Description)
		})
	}
	envelope := joseEnvelopeDescription("Token")
	assert.Contains(t, envelope, "is a {data, meta} envelope")
	assert.Contains(t, envelope, "data conforms to the Token schema")
	assert.Contains(t, envelope, refPath("Token"))
	assert.Contains(t, joseEnvelopeDescription(""), "which is not documented")
}

// TestBuildResponsesBodyTooLarge pins which routes document a 413 and in which
// envelope: one with a request body and every JOSE route, in the standard
// envelope, or on a raw or JOSE route in that or its own, both of which the
// document defines. A declared 413 rewrites nothing.
func TestBuildResponsesBodyTooLarge(t *testing.T) {
	body := []models.FieldInfo{{Name: "Name", Shape: prim("string"), JSONName: "name"}}
	params := []models.FieldInfo{{Name: "ID", Shape: prim("string"), ParamType: paramTypePath, ParamName: "id"}}
	tests := []struct {
		name       string
		route      models.Route
		wantSchema string // "" when no 413 is documented
		wantCode   string
	}{
		{"body", models.Route{Request: &models.TypeInfo{Name: "R", Fields: body}}, "ErrorResponse", "(BODY_TOO_LARGE)"},
		{"declared too", models.Route{Request: &models.TypeInfo{Name: "R", Fields: body}, ErrorStatuses: []int{413}}, "ErrorResponse", "(BODY_TOO_LARGE)"},
		{"raw response", models.Route{Request: &models.TypeInfo{Name: "R", Fields: body}, RawResponse: true}, "RawErrorResponse", "(BODY_TOO_LARGE)"},
		{"JOSE request", models.Route{Request: &models.TypeInfo{Name: "R", JOSE: true}}, "JOSEErrorEnvelope", "(JOSE_BODY_TOO_LARGE)"},
		{"JOSE response only", models.Route{Response: &models.TypeInfo{Name: "R", JOSE: true}}, "JOSEErrorEnvelope", "(JOSE_BODY_TOO_LARGE)"},
		{"parameters only", models.Route{Request: &models.TypeInfo{Name: "R", Fields: params}}, "", ""},
		{"no request", models.Route{}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := New(defaultTitle, "1.0.0", defaultDescription).buildResponses(&tt.route)["413"]
			if tt.wantSchema == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Contains(t, got.Description, tt.wantCode)
			schema := got.Content[mediaJSON].Schema
			refs := []string{schema.Ref}
			want := []string{refPath(schemaErrorResponse)}
			if tt.wantSchema != schemaErrorResponse {
				require.Len(t, schema.AnyOf, 2)
				refs = []string{schema.AnyOf[0].Ref, schema.AnyOf[1].Ref}
				want = append(want, refPath(tt.wantSchema))
			}
			assert.Equal(t, want, refs)
			defined := New(defaultTitle, "1.0.0", defaultDescription).createStandardSchemas([]models.Route{tt.route})
			for _, ref := range refs {
				assert.Contains(t, defined, strings.TrimPrefix(ref, refPath("")))
			}
		})
	}
}

func TestPathTemplateVars(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		expected []string
	}{
		{name: "no template vars", path: usersAPIPath, expected: nil},
		{name: "single var", path: "/users/{id}", expected: []string{"id"}},
		{name: "multiple vars", path: "/orgs/{orgID}/users/{id}", expected: []string{"orgID", "id"}},
		{name: "catch-all wildcard stays literal", path: "/files/*", expected: nil},
		{name: "bare braces are too short to be a var", path: "/{}", expected: nil},
		{name: "mid-segment var at end", path: "/m/a{x}", expected: []string{"x"}},
		{name: "mid-segment var before literal segment", path: "/files/file_{name}/raw", expected: []string{"name"}},
		{name: "two vars in one segment", path: "/r/{a}-{b}", expected: []string{"a", "b"}},
		{name: "var name containing a colon", path: "/n/a{x:y}", expected: []string{"x:y"}},
		{name: "literal colon beside a var", path: "/x/:a{b}", expected: []string{"b"}},
		{name: "unclosed brace is not a var", path: "/u/{id", expected: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pathTemplateVars(tt.path)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestAppendMissingPathParams(t *testing.T) {
	t.Run("var already declared as path param is left unchanged", func(t *testing.T) {
		params := []Parameter{{Name: "id", In: "path", Required: true, Schema: &OpenAPIProperty{Type: "integer"}}}
		got := appendMissingPathParams(params, "/users/{id}")
		require.Len(t, got, 1)
		assert.Equal(t, "integer", got[0].Schema.Type, "declared param's own schema must survive untouched")
	})

	t.Run("missing var is appended as required string path param", func(t *testing.T) {
		got := appendMissingPathParams(nil, "/things/{id}")
		require.Len(t, got, 1)
		assert.Equal(t, "id", got[0].Name)
		assert.Equal(t, "path", got[0].In)
		assert.True(t, got[0].Required)
		require.NotNil(t, got[0].Schema)
		assert.Equal(t, typeString, got[0].Schema.Type)
	})

	t.Run("same-named query param does not count as covering the path var", func(t *testing.T) {
		params := []Parameter{{Name: "id", In: "query", Required: false, Schema: &OpenAPIProperty{Type: typeString}}}
		got := appendMissingPathParams(params, "/things/{id}")
		require.Len(t, got, 2, "the query param must be kept AND a synthesized path param appended")
		assert.Equal(t, "query", got[0].In, "original query param retains its position")
		assert.Equal(t, "id", got[1].Name)
		assert.Equal(t, "path", got[1].In)
		assert.True(t, got[1].Required)
	})

	t.Run("duplicate template var is appended once", func(t *testing.T) {
		got := appendMissingPathParams(nil, "/a/{id}/b/{id}")
		require.Len(t, got, 1)
		assert.Equal(t, "id", got[0].Name)
	})

	t.Run("case-sensitive match: differently-cased declared param does not cover the var", func(t *testing.T) {
		params := []Parameter{{Name: "ID", In: "path", Required: true, Schema: &OpenAPIProperty{Type: typeString}}}
		got := appendMissingPathParams(params, "/things/{id}")
		require.Len(t, got, 2)
		assert.Equal(t, "ID", got[0].Name)
		assert.Equal(t, "id", got[1].Name)
	})
}

// TestBuildOperationSynthesizesMissingPathParams pins the previously-dead
// Request == nil path through buildOperation: a route with no request type at
// all (so extractParameters returns zero parameters) must still end up with a
// declared path parameter for every {var} in its path template.
func TestBuildOperationSynthesizesMissingPathParams(t *testing.T) {
	gen := New("", "", "")
	route := &models.Route{
		Method: "GET",
		Path:   "/things/{id}",
	}

	op := gen.buildOperation(route, map[string]string{})

	require.Len(t, op.Parameters, 1)
	assert.Equal(t, "id", op.Parameters[0].Name)
	assert.Equal(t, "path", op.Parameters[0].In)
	assert.True(t, op.Parameters[0].Required)
	require.NotNil(t, op.Parameters[0].Schema)
	assert.Equal(t, typeString, op.Parameters[0].Schema.Type)
}

// TestCoerceExample pins the coercion (and drop-on-failure) rules for every
// schema type an `example:` tag can land on. "want == nil" means the value is
// DROPPED — no example key is emitted at all.
func TestCoerceExample(t *testing.T) {
	// two63 is 2^63, exactly representable as a float64; the unsigned rows
	// probe the integers right beside it, which float64 cannot tell apart.
	const two63 = float64(1 << 63)
	i64Bounds := func(minimum, maximum *Number, exMin, exMax bool) *OpenAPIProperty {
		p := &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: minimum, Maximum: maximum}
		if exMin {
			p.ExclusiveMinimum = boolPtr(true)
		}
		if exMax {
			p.ExclusiveMaximum = boolPtr(true)
		}
		return p
	}
	tests := []struct {
		name     string
		raw      string
		prop     *OpenAPIProperty
		unsigned bool
		want     any
	}{
		{name: "integer int32 in range", raw: "3", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt32}, want: int64(3)},
		{name: "integer no format", raw: "3", prop: &OpenAPIProperty{Type: typeInteger}, want: int64(3)},
		{name: "integer rejects decimal text", raw: "3.0", prop: &OpenAPIProperty{Type: typeInteger}, want: nil},
		{name: "integer rejects non-numeric", raw: "abc", prop: &OpenAPIProperty{Type: typeInteger}, want: nil},
		{name: "integer int32 out of range", raw: "3000000000", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt32}, want: nil},
		{name: "integer int64 in range", raw: "3000000000", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64}, want: int64(3000000000)},
		{name: "integer overflows int64", raw: "9223372036854775808", prop: &OpenAPIProperty{Type: typeInteger}, want: nil},
		{name: "signed int64 min=0 above MaxInt64 dropped", raw: "9223372036854775808", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: nil},
		{name: "unsigned keeps 2^63", unsigned: true, raw: "9223372036854775808", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: uint64(9223372036854775808)},
		{name: "unsigned keeps MaxUint64", unsigned: true, raw: "18446744073709551615", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: uint64(18446744073709551615)},
		{name: "unsigned keeps value below MaxInt64", unsigned: true, raw: "42", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: uint64(42)},
		{name: "unsigned drops MaxUint64 plus one", unsigned: true, raw: "18446744073709551616", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: nil},
		{name: "unsigned drops negative", unsigned: true, raw: "-1", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(0)}, want: nil},
		{name: "unsigned drops non-numeric", unsigned: true, raw: "abc", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64}, want: nil},
		{name: "unsigned drops above maximum", unsigned: true, raw: "9223372036854775808", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Maximum: num(100)}, want: nil},
		{name: "unsigned keeps example equal to inclusive maximum 2^63", unsigned: true, raw: "9223372036854775808", prop: i64Bounds(nil, num(two63), false, false), want: uint64(9223372036854775808)},
		{name: "unsigned drops 2^63+1 above inclusive maximum 2^63", unsigned: true, raw: "9223372036854775809", prop: i64Bounds(nil, num(two63), false, false), want: nil},
		{name: "unsigned drops example equal to exclusive minimum 2^63", unsigned: true, raw: "9223372036854775808", prop: i64Bounds(num(two63), nil, true, false), want: nil},
		// Exactly above the bound, but kin-openapi rounds both to 2^63 and then
		// rejects the tie (TestIntegerExampleBoundsAgreeWithKin).
		{name: "unsigned drops 2^63+1 above exclusive minimum 2^63", unsigned: true, raw: "9223372036854775809", prop: i64Bounds(num(two63), nil, true, false), want: nil},
		{name: "unsigned keeps 2^63+2048 above exclusive minimum 2^63", unsigned: true, raw: "9223372036854777856", prop: i64Bounds(num(two63), nil, true, false), want: uint64(9223372036854777856)},
		{name: "unsigned keeps MaxUint64 at inclusive exact maximum", unsigned: true, raw: "18446744073709551615", prop: i64Bounds(nil, numberPtr(uintNumber(math.MaxUint64)), false, false), want: uint64(math.MaxUint64)},
		{name: "unsigned drops MaxUint64 above exact maximum MaxUint64-1", unsigned: true, raw: "18446744073709551615", prop: i64Bounds(nil, numberPtr(uintNumber(math.MaxUint64-1)), false, false), want: nil},
		{name: "signed drops 2^60+2 above exact maximum 2^60+1", raw: "1152921504606846978", prop: i64Bounds(nil, numberPtr(intNumber(1<<60+1)), false, false), want: nil},
		{name: "signed keeps 2^60+1 at exact maximum 2^60+1", raw: "1152921504606846977", prop: i64Bounds(nil, numberPtr(intNumber(1<<60+1)), false, false), want: int64(1<<60 + 1)},
		{name: "unsigned drops example equal to exclusive maximum 2^63", unsigned: true, raw: "9223372036854775808", prop: i64Bounds(nil, num(two63), false, true), want: nil},
		{name: "unsigned drops below inclusive minimum", unsigned: true, raw: "5", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: num(10)}, want: nil},
		{name: "unsigned drops above int32 format", unsigned: true, raw: "3000000000", prop: &OpenAPIProperty{Type: typeInteger, Format: formatInt32}, want: nil},
		{name: "number basic float", raw: "2.5", prop: &OpenAPIProperty{Type: typeNumber}, want: float64(2.5)},
		{name: "number rejects NaN", raw: "NaN", prop: &OpenAPIProperty{Type: typeNumber}, want: nil},
		{name: "number rejects Inf", raw: "Inf", prop: &OpenAPIProperty{Type: typeNumber}, want: nil},
		{name: "number below minimum", raw: "5", prop: &OpenAPIProperty{Type: typeNumber, Minimum: num(10)}, want: nil},
		{name: "number at exclusive minimum", raw: "10", prop: &OpenAPIProperty{Type: typeNumber, Minimum: num(10), ExclusiveMinimum: boolPtr(true)}, want: nil},
		{name: "number above exclusive minimum", raw: "11", prop: &OpenAPIProperty{Type: typeNumber, Minimum: num(10), ExclusiveMinimum: boolPtr(true)}, want: float64(11)},
		{name: "number at exclusive maximum", raw: "20", prop: &OpenAPIProperty{Type: typeNumber, Maximum: num(20), ExclusiveMaximum: boolPtr(true)}, want: nil},
		{name: "number at inclusive minimum is kept", raw: "10", prop: &OpenAPIProperty{Type: typeNumber, Minimum: num(10)}, want: float64(10)},
		{name: "boolean true", raw: "true", prop: &OpenAPIProperty{Type: typeBoolean}, want: true},
		{name: "boolean rejects yes", raw: "yes", prop: &OpenAPIProperty{Type: typeBoolean}, want: nil},
		{name: "string passthrough", raw: "12345", prop: &OpenAPIProperty{Type: typeString}, want: "12345"},
		{name: "byte keeps padded base64", raw: "aGVsbG8=", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: "aGVsbG8="},
		{name: "byte drops url-safe base64", raw: "_-8", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: nil},
		{name: "byte drops unpadded base64", raw: "aGVsbG8", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: nil},
		{name: "byte drops line-wrapped base64", raw: "aGk=\n", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: nil},
		{name: "byte drops non-base64 text", raw: "not base64!", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: nil},
		{name: "byte drops padding mid-value", raw: "a=b", prop: &OpenAPIProperty{Type: typeString, Format: formatByte}, want: nil},
		{name: "non-byte format keeps non-base64 text", raw: "not base64!", prop: &OpenAPIProperty{Type: typeString, Format: formatEmail}, want: "not base64!"},
		{name: "date-time keeps UTC", raw: "2024-01-02T03:04:05Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: "2024-01-02T03:04:05Z"},
		{name: "date-time keeps fraction and offset", raw: "2024-01-02T03:04:05.123+01:00", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: "2024-01-02T03:04:05.123+01:00"},
		{name: "date-time drops free text", raw: "now", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops comma fraction", raw: "2024-01-02T03:04:05,123Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops lowercase t", raw: "2024-01-02t03:04:05Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops lowercase z", raw: "2024-01-02T03:04:05z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops space separator", raw: "2024-01-02 03:04:05Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops colonless offset", raw: "2024-01-02T03:04:05+0100", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops impossible day", raw: "2024-02-31T00:00:00Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date-time drops leap second", raw: "2024-01-02T03:04:60Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDateTime}, want: nil},
		{name: "date keeps full-date", raw: "2024-01-02", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: "2024-01-02"},
		{name: "date drops impossible day", raw: "2024-02-31", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: nil},
		{name: "date drops slash layout", raw: "01/02/2024", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: nil},
		{name: "date drops year-month", raw: "2024-01", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: nil},
		{name: "date drops unpadded month and day", raw: "2024-1-2", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: nil},
		{name: "date drops date-time", raw: "2024-01-02T03:04:05Z", prop: &OpenAPIProperty{Type: typeString, Format: formatDate}, want: nil},
		{name: "uuid format keeps a non-uuid example", raw: "not-a-uuid", prop: &OpenAPIProperty{Type: typeString, Format: formatUUID}, want: "not-a-uuid"},
		{name: "untyped schema passthrough", raw: "7", prop: &OpenAPIProperty{Type: ""}, want: "7"},
		{name: "array cannot take a scalar", raw: "x", prop: &OpenAPIProperty{Type: typeArray}, want: nil},
		{name: "object cannot take a scalar", raw: "x", prop: &OpenAPIProperty{Type: typeObject}, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := coerceExample(tt.raw, tt.prop, tt.unsigned)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestIntegerExampleBoundsAgreeWithKin pins why integerInBounds needs both
// comparisons. Each row stamps the example onto the schema regardless and asks
// kin-openapi to validate the document: a kept example must always pass kin,
// and the rows kin accepts but the generator drops are exactly the ones
// outside the bound that go-bricks enforces exactly.
func TestIntegerExampleBoundsAgreeWithKin(t *testing.T) {
	maxU := numberPtr(uintNumber(math.MaxUint64))
	two63 := numberPtr(uintNumber(1 << 63))
	for _, c := range []struct {
		name                string
		raw                 string
		unsigned            bool
		minimum, maximum    *Number
		exclusive           bool
		wantKept, wantKinOK bool
	}{
		// float64 rounds both sides to 2^64 / 2^63 and kin rejects the tie.
		{"exclusive max MaxUint64, example MaxUint64-1", "18446744073709551614", true, nil, maxU, true, false, false},
		{"exclusive min 2^63, example 2^63+1", "9223372036854775809", true, two63, nil, true, false, false},
		{"exclusive max 2^63, example MaxInt64", "9223372036854775807", true, nil, two63, true, false, false},
		// Equal to an exclusive bound: both comparisons drop it.
		{"exclusive min 2^63, example 2^63", "9223372036854775808", true, two63, nil, true, false, false},
		{"exclusive max 2^63, example 2^63", "9223372036854775808", true, nil, two63, true, false, false},
		// kin's float64 compare accepts these; only the exact compare drops them.
		{"inclusive max 2^60+1, example 2^60+2", "1152921504606846978", false, nil, numberPtr(intNumber(1<<60 + 1)), false, false, true},
		{"inclusive max 2^63, example 2^63+1", "9223372036854775809", true, nil, two63, false, false, true},
		{"inclusive max MaxUint64-1, example MaxUint64", "18446744073709551615", true, nil, numberPtr(uintNumber(math.MaxUint64 - 1)), false, false, true},
		// Kept, and kin agrees.
		{"inclusive max 2^63, example 2^63", "9223372036854775808", true, nil, two63, false, true, true},
		{"inclusive max MaxUint64, example MaxUint64", "18446744073709551615", true, nil, maxU, false, true, true},
		{"minimum 0, example MaxUint64", "18446744073709551615", true, numberPtr(intNumber(0)), nil, false, true, true},
		{"exclusive max MaxUint64, example 2^63", "9223372036854775808", true, nil, maxU, true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			prop := &OpenAPIProperty{Type: typeInteger, Format: formatInt64, Minimum: c.minimum, Maximum: c.maximum}
			if c.exclusive {
				prop.ExclusiveMinimum = boolPtr(c.minimum != nil)
				prop.ExclusiveMaximum = boolPtr(c.maximum != nil)
			}
			kept := coerceExample(c.raw, prop, c.unsigned)
			assert.Equal(t, c.wantKept, kept != nil, "generator keeps the example")

			prop.Example = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: c.raw}
			doc := map[string]any{
				"openapi":    "3.0.3",
				"info":       map[string]any{"title": "t", "version": "1"},
				"paths":      map[string]any{},
				"components": map[string]any{"schemas": map[string]any{"X": prop}},
			}
			out, err := yaml.Marshal(doc)
			require.NoError(t, err)
			loaded, err := openapi3.NewLoader().LoadFromData(out)
			require.NoError(t, err)
			kinErr := loaded.Validate(context.Background())
			assert.Equal(t, c.wantKinOK, kinErr == nil, "kin-openapi accepts the example: %v", kinErr)
		})
	}
}

// TestIsBase64TextContract pins the byte-format example rule to the two
// decoders that judge it: an example is kept exactly when kin-openapi's
// `format: byte` pattern accepts it (so the document still validates) AND
// encoding/json can decode it into a []byte (so a client sending it back gets
// no 400). kin's pattern alone also passes unpadded and URL-safe text, which
// encoding/json rejects; the decoder alone skips '\r' and '\n', which kin
// rejects.
func TestIsBase64TextContract(t *testing.T) {
	kin := regexp.MustCompile(openapi3.FormatOfStringByte)
	for _, raw := range []string{
		"", "aGVsbG8=", "aGVsbG8", "aGk=", "aGk==", "aGl=", "YQ==", "_-8", "+/+/",
		"hello", "a=b", "=", "==", "a b", "not base64!", "aGk=\n", "\naGk=",
		"aG\r\nk=", "a.b", "é", "%%%", "aGVsbG8=\x00",
	} {
		quoted, err := json.Marshal(raw)
		require.NoError(t, err)
		var decoded []byte
		want := kin.MatchString(raw) && json.Unmarshal(quoted, &decoded) == nil
		assert.Equal(t, want, isBase64Text(raw), "%q", raw)
	}
}

// TestDateFormatPatternsContract pins the local date / date-time patterns to
// kin-openapi's, and pins the set of string formats kin checks by default to
// exactly the three coerceStringExample guards (byte, date, date-time): a kin
// upgrade that changes a pattern or starts checking another string format
// fails here rather than silently letting an ill-formatted example invalidate
// the document.
func TestDateFormatPatternsContract(t *testing.T) {
	assert.Equal(t, openapi3.FormatOfStringDate, formatOfStringDate)
	assert.Equal(t, openapi3.FormatOfStringDateTime, formatOfStringDateTime)
	formats := make([]string, 0, len(openapi3.SchemaStringFormats))
	for name := range openapi3.SchemaStringFormats {
		formats = append(formats, name)
	}
	assert.ElementsMatch(t, []string{formatByte, formatDate, formatDateTime}, formats)
}

// TestFieldInfoToPropertyDateFormatExample pins the date / date-time example
// rule through the fieldInfoToProperty wrapper, where the example is checked
// against the FINAL format: time.Time's well-known date-time, and the format a
// validate:"datetime=<layout>" or validate:"date" tag stamps over a string. An
// example that is not RFC 3339 is dropped silently; a valid one is kept verbatim.
func TestFieldInfoToPropertyDateFormatExample(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	dateLayout := map[string]string{validatorDatetime: "2006-01-02"}
	dateTag := map[string]string{formatDate: boolTrueString}
	tests := []struct {
		name   string
		field  models.FieldInfo
		format string
		want   any
	}{
		{"time.Time keeps RFC 3339", models.FieldInfo{Shape: named(goTypeTimeTime), Example: "2024-01-02T03:04:05Z"}, formatDateTime, "2024-01-02T03:04:05Z"},
		{"time.Time drops free text", models.FieldInfo{Shape: named(goTypeTimeTime), Example: "now"}, formatDateTime, nil},
		{"*time.Time drops impossible day", models.FieldInfo{Shape: ptrOf(named(goTypeTimeTime)), Example: "2024-02-31T00:00:00Z"}, formatDateTime, nil},
		{"datetime layout keeps full-date", models.FieldInfo{Shape: prim(goTypeString), Constraints: dateLayout, Example: "2024-01-02"}, formatDate, "2024-01-02"},
		{"datetime layout drops slash date", models.FieldInfo{Shape: prim(goTypeString), Constraints: dateLayout, Example: "01/02/2024"}, formatDate, nil},
		{"date tag drops year-month", models.FieldInfo{Shape: prim(goTypeString), Constraints: dateTag, Example: "2024-01"}, formatDate, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := gen.fieldInfoToProperty(&tt.field)
			assert.Equal(t, typeString, prop.Type)
			assert.Equal(t, tt.format, prop.Format)
			assert.Equal(t, tt.want, prop.Example)
		})
	}
}

// TestFieldInfoToPropertyByteFormatExample pins the example rule for the byte
// format through the fieldInfoToProperty wrapper, where the example is checked
// against the FINAL format: a []byte field's well-known format and a string
// field's validate:"base64" format alike. A non-base64 example is dropped
// silently; a base64 one is kept verbatim.
func TestFieldInfoToPropertyByteFormatExample(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	base64Tag := map[string]string{validatorBase64: boolTrueString}
	tests := []struct {
		name  string
		field models.FieldInfo
		want  any
	}{
		{"[]byte keeps base64", models.FieldInfo{Shape: sliceOf(prim(goTypeByte)), Example: "aGVsbG8="}, "aGVsbG8="},
		{"[]byte drops non-base64", models.FieldInfo{Shape: sliceOf(prim(goTypeByte)), Example: "not base64!"}, nil},
		{"*[]byte drops non-base64", models.FieldInfo{Shape: ptrOf(sliceOf(prim(goTypeUint8))), Example: "a=b"}, nil},
		{"base64 string keeps base64", models.FieldInfo{Shape: prim(goTypeString), Constraints: base64Tag, Example: "c2VjcmV0"}, "c2VjcmV0"},
		{"base64 string drops non-base64", models.FieldInfo{Shape: prim(goTypeString), Constraints: base64Tag, Example: "hello world"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prop := gen.fieldInfoToProperty(&tt.field)
			assert.Equal(t, typeString, prop.Type)
			assert.Equal(t, formatByte, prop.Format)
			assert.Equal(t, tt.want, prop.Example)
		})
	}
}

// TestApplyExample covers the two cases coerceExample's table doesn't reach:
// a $ref sibling and an empty raw tag, both of which must be no-ops.
func TestApplyExample(t *testing.T) {
	t.Run("ref sibling is left untouched", func(t *testing.T) {
		prop := &OpenAPIProperty{Ref: "#/components/schemas/X"}
		applyExample(prop, "anything", false)
		assert.Nil(t, prop.Example, "example must never sit beside $ref")
	})

	t.Run("empty raw is a no-op", func(t *testing.T) {
		prop := &OpenAPIProperty{Type: typeString}
		applyExample(prop, "", false)
		assert.Nil(t, prop.Example)
	})
}

// TestSetTypeAndFormatPredeclaredAliases locks Go's predeclared integer aliases:
// byte is uint8 (integer/int32 with uint8's 0..255 type-range pre-stamp) and
// rune is int32 (integer/int32, signed, so no bounds). uintptr has
// no meaningful API contract and stays the object fallback.
func TestSetTypeAndFormatPredeclaredAliases(t *testing.T) {
	byteProp := &OpenAPIProperty{}
	setTypeAndFormat(byteProp, prim(goTypeByte))
	assert.Equal(t, typeInteger, byteProp.Type)
	assert.Equal(t, formatInt32, byteProp.Format)
	if assert.NotNil(t, byteProp.Minimum, "byte is unsigned: minimum:0") {
		assert.Equal(t, 0.0, byteProp.Minimum.Float64())
	}
	if assert.NotNil(t, byteProp.Maximum, "byte is uint8: maximum:255") {
		assert.Equal(t, 255.0, byteProp.Maximum.Float64())
	}

	runeProp := &OpenAPIProperty{}
	setTypeAndFormat(runeProp, prim(goTypeRune))
	assert.Equal(t, typeInteger, runeProp.Type)
	assert.Equal(t, formatInt32, runeProp.Format)
	assert.Nil(t, runeProp.Minimum, "rune is signed (int32)")
	assert.Nil(t, runeProp.Maximum, "rune (int32) carries no type-derived bound")

	// []rune is an array of int32 — NOT a base64 string (only []byte is).
	runes := &OpenAPIProperty{}
	setTypeAndFormat(runes, sliceOf(prim(goTypeRune)))
	assert.Equal(t, typeArray, runes.Type)
	require.NotNil(t, runes.Items)
	assert.Equal(t, typeInteger, runes.Items.Type)
	assert.Equal(t, formatInt32, runes.Items.Format)

	ptr := &OpenAPIProperty{}
	setTypeAndFormat(ptr, prim(goTypeUintptr))
	assert.Equal(t, typeObject, ptr.Type, "uintptr is a machine address, not an API value")
	assert.Empty(t, ptr.Format)
}

// TestResponsePayloadSchemaNestedByteSliceItems locks the items path through the
// well-known resolver: a [][]byte payload's items are base64 strings, the same
// schema the top-level []byte field path produces.
func TestResponsePayloadSchemaNestedByteSliceItems(t *testing.T) {
	got := responsePayloadSchema(&models.TypeInfo{Shape: payloadSlice(sliceOf(prim(goTypeByte)))})
	assert.Equal(t, typeArray, got.Type)
	require.NotNil(t, got.Items)
	assert.Equal(t, typeString, got.Items.Type)
	assert.Equal(t, formatByte, got.Items.Format)
}

// TestSetTypeAndFormatNestedByteSlice locks the field-path counterpart of the
// payload case above: [][]byte is an array of base64 strings.
func TestSetTypeAndFormatNestedByteSlice(t *testing.T) {
	prop := &OpenAPIProperty{}
	setTypeAndFormat(prop, sliceOf(sliceOf(prim(goTypeByte))))
	assert.Equal(t, typeArray, prop.Type)
	require.NotNil(t, prop.Items)
	assert.Equal(t, typeString, prop.Items.Type)
	assert.Equal(t, formatByte, prop.Items.Format)

	// map[string][]byte: every value is a base64 string too.
	m := &OpenAPIProperty{}
	setTypeAndFormat(m, mapOf(prim(goTypeString), sliceOf(prim(goTypeByte))))
	assert.Equal(t, typeObject, m.Type)
	require.NotNil(t, m.AdditionalProperties)
	assert.Equal(t, typeString, m.AdditionalProperties.Type)
	assert.Equal(t, formatByte, m.AdditionalProperties.Format)
}

// TestResponsePayloadSchemaPointerElement pins a nameless slice payload's
// pointer element: *[]byte sheds the pointer to the well-known base64 shape,
// and a pointer-to-primitive element keeps its scalar mapping.
func TestResponsePayloadSchemaPointerElement(t *testing.T) {
	blob := responsePayloadSchema(&models.TypeInfo{Shape: payloadSlice(ptrOf(sliceOf(prim(goTypeByte))))})
	require.NotNil(t, blob.Items)
	assert.Equal(t, typeString, blob.Items.Type)
	assert.Equal(t, formatByte, blob.Items.Format)

	nums := responsePayloadSchema(&models.TypeInfo{Shape: payloadSlice(ptrOf(prim(formatInt64)))})
	require.NotNil(t, nums.Items)
	assert.Equal(t, typeInteger, nums.Items.Type)
	assert.Equal(t, formatInt64, nums.Items.Format)
}

// TestRawMessageIsUntypedInEveryPosition locks json.RawMessage to the untyped
// schema ({}) wherever it appears. A RawMessage holds any JSON value, so a
// `type` of any kind rejects valid payloads. Each position is compared whole,
// so a later step that stamps a type, format, `nullable`, constraint or array
// wrapper onto the empty schema fails here.
func TestRawMessageIsUntypedInEveryPosition(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	raw := named(goTypeRawMessage)

	// The entry stays in the table, empty: a miss would send the name to the
	// object fallback, and a []json.RawMessage payload's items to an element $ref.
	wk, ok := wellKnownShape(raw)
	require.True(t, ok, "json.RawMessage must stay a well-known type")
	assert.Equal(t, wellKnownType{}, wk)

	untyped := func() *OpenAPIProperty { return &OpenAPIProperty{} }
	for _, tc := range []struct {
		name  string
		field *models.FieldInfo
		want  *OpenAPIProperty
	}{
		{
			name:  "field",
			field: &models.FieldInfo{Shape: raw, JSONName: "body", Description: "d"},
			want:  &OpenAPIProperty{Description: "d"},
		},
		{
			// No `nullable`: an untyped schema already admits null, like *any.
			name:  "pointer field",
			field: &models.FieldInfo{Shape: ptrOf(raw), JSONName: "previous"},
			want:  untyped(),
		},
		{
			// min/max/len have no keyword on a schema with no kind: nothing lands.
			name: "field with scalar rules",
			field: &models.FieldInfo{Shape: raw, JSONName: "body",
				Constraints: map[string]string{"required": "", "min": "2", "max": "9", "len": "4", "gte": "1"}},
			want: untyped(),
		},
		{
			name: "slice field with dive rules",
			field: &models.FieldInfo{Shape: sliceOf(raw), JSONName: "patches",
				Constraints: map[string]string{"max": "5"}, ElementConstraints: map[string]string{"min": "1"}},
			want: &OpenAPIProperty{Type: typeArray, Items: untyped(), MaxItems: intPtr(5)},
		},
		{
			name:  "map value",
			field: &models.FieldInfo{Shape: mapOf(prim(goTypeString), raw), JSONName: "attrs"},
			want:  &OpenAPIProperty{Type: typeObject, AdditionalProperties: untyped()},
		},
		{
			// An example is kept as a plain string, exactly as on an any field.
			name:  "field with example",
			field: &models.FieldInfo{Shape: raw, JSONName: "body", Example: `{"a":1}`},
			want:  &OpenAPIProperty{Example: `{"a":1}`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, gen.fieldInfoToProperty(tc.field))
		})
	}

	t.Run("pointer field emits no nullable key", func(t *testing.T) {
		p := gen.fieldInfoToProperty(&models.FieldInfo{Shape: ptrOf(raw), JSONName: "previous"})
		assert.Equal(t, "{}\n", mustMarshalYAML(t, p))
	})

	// server.Result[[]json.RawMessage]: the analyzer stamps the element's bare
	// name and a Resolution, which types the items inline — never a $ref (no
	// component exists for it).
	t.Run("slice payload items", func(t *testing.T) {
		got := responsePayloadSchema(&models.TypeInfo{Name: "RawMessage", Package: "json", Shape: payloadSlice(raw), Resolution: payloadSlice(raw)})
		assert.Equal(t, &OpenAPIProperty{Type: typeArray, Items: untyped()}, got)
	})
}

// TestBuildResponsesDeclaredErrorStatuses verifies statuses declared with
// //openapi:errors become responses that reuse the route's error envelope $ref
// and carry the canonical HTTP status text as their description.
func TestBuildResponsesDeclaredErrorStatuses(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:        "POST",
		Path:          "/v1/users",
		Response:      &models.TypeInfo{Name: "User"},
		ErrorStatuses: []int{404, 409},
	})

	for code, want := range map[string]string{"404": "Not Found", "409": "Conflict"} {
		require.Contains(t, resps, code, "declared error status must be emitted")
		assert.Equal(t, want, resps[code].Description, "description must be the canonical HTTP status text")
		require.Contains(t, resps[code].Content, mediaJSON)
		assert.Equal(t, refPath("ErrorResponse"), resps[code].Content[mediaJSON].Schema.Ref,
			"declared error responses reuse the route's error envelope")
	}
	assert.Contains(t, resps, "400", "the 400 baseline stays unconditional")
	assert.Contains(t, resps, "500")
}

// TestBuildResponsesDeclaredErrorStatusesDedupe verifies declaring a baseline
// code rewrites nothing: the 400/500 descriptions and content survive intact.
func TestBuildResponsesDeclaredErrorStatusesDedupe(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	baseline := gen.buildResponses(&models.Route{Method: "GET", Path: "/v1/users"})
	resps := gen.buildResponses(&models.Route{
		Method:        "GET",
		Path:          "/v1/users",
		ErrorStatuses: []int{400, 500, 404, 404},
	})

	assert.Equal(t, baseline["400"].Description, resps["400"].Description, "a declared 400 must not rewrite the baseline")
	assert.Equal(t, baseline["500"].Description, resps["500"].Description, "a declared 500 must not rewrite the baseline")
	assert.Equal(t, "Not Found", resps["404"].Description, "a repeated code is emitted once")
	assert.Len(t, resps, 4, "400, 500, 404 and the success response")
}

// TestBuildResponsesDeclaredErrorStatusesJOSE verifies the declared set unions
// with the JOSE pre-trust catalog: 401/415 keep their JOSE descriptions and a
// declared 403 joins them sealed.
func TestBuildResponsesDeclaredErrorStatusesJOSE(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:        "POST",
		Path:          "/v1/tokens",
		Response:      &models.TypeInfo{Name: "TokenResponse", JOSE: true},
		ErrorStatuses: []int{401, 403, 415},
	})

	assert.Contains(t, resps["401"].Description, "JOSE decrypt/verify failure", "the JOSE 401 must not be rewritten")
	assert.Contains(t, resps["415"].Description, "plaintext request on a JOSE route", "the JOSE 415 must not be rewritten")
	require.Contains(t, resps, "403")
	assert.Contains(t, resps["403"].Description, "Forbidden")
	assert.NotContains(t, resps["403"].Content, mediaJSON, "the handler runs after inbound verify, so its error is sealed")
	assert.Contains(t, resps["403"].Content, mediaJOSE)
}

// TestBuildResponsesDeclaredErrorStatusClashesWithSuccess verifies the success
// response still wins a code collision — success is assigned last.
func TestBuildResponsesDeclaredErrorStatusClashesWithSuccess(t *testing.T) {
	gen := New(defaultTitle, "1.0.0", defaultDescription)
	resps := gen.buildResponses(&models.Route{
		Method:        "POST",
		Path:          "/v1/users",
		Response:      &models.TypeInfo{Name: "User"},
		SuccessStatus: 409,
		ErrorStatuses: []int{409},
	})

	assert.NotEqual(t, "Conflict", resps["409"].Description, "the documented success response wins a collision")
	require.Contains(t, resps["409"].Content, mediaJSON)
	assert.NotNil(t, resps["409"].Content[mediaJSON].Schema.Properties, "the success envelope survives")
}

// TestErrorStatusDescriptionFallback verifies a status net/http does not name
// still yields a non-empty description (an empty one is an invalid document).
func TestErrorStatusDescriptionFallback(t *testing.T) {
	assert.Equal(t, "Not Found", errorStatusDescription(404))
	assert.Equal(t, "HTTP 599", errorStatusDescription(599))
}

// TestReferencedSchemaNamesSkipsInlinePayloads pins that a well-known payload
// the generator documents inline (non-slice, or as a slice element) does not
// mark its short Name referenced. The analyzer keeps a well-known payload's
// Name (UUID for uuid.UUID), so without the guard a coincidental project
// struct of that name that nothing references — a params-only request type —
// would be emitted as an orphan component. The analyzer resolves such a
// payload, so it carries a Resolution. A payload with no Shape still
// references its component.
func TestReferencedSchemaNamesSkipsInlinePayloads(t *testing.T) {
	routes := []models.Route{
		{Method: "GET", Path: "/id", Response: resolvedPayload(&models.TypeInfo{Name: "UUID", Package: "uuid", Shape: payloadShape(named(goTypeUUID))})},
		{Method: "GET", Path: "/at", Response: resolvedPayload(&models.TypeInfo{Name: "Time", Package: "time", Shape: payloadShape(sliceOf(ptrOf(named(goTypeTimeTime))))})},
		{Method: "GET", Path: "/item", Response: &models.TypeInfo{Name: "Item", Package: "shop", Shape: payloadShape(ptrOf(named("Item")))}},
		{Method: "GET", Path: "/items", Response: &models.TypeInfo{Name: "Line", Package: "shop", Shape: payloadShape(sliceOf(named("Line")))}},
		{Method: "GET", Path: "/legacy", Response: &models.TypeInfo{Name: "Legacy", Package: "shop"}},
		{Method: "GET", Path: "/blob", Response: resolvedPayload(&models.TypeInfo{Name: "Blob", Package: "shop", Shape: payloadShape(sliceOf(prim(goTypeByte)))})},
		{Method: "GET", Path: "/count", Response: resolvedPayload(&models.TypeInfo{Package: "shop", Shape: payloadShape(prim(goTypeString))})},
	}

	got := referencedSchemaNames(routes, map[string]*models.TypeInfo{})

	assert.False(t, got["UUID"], "an inline uuid.UUID payload names no component")
	assert.False(t, got["Time"], "an inline []*time.Time payload's element names no component")
	assert.True(t, got["Item"], "a named non-well-known shape is still $ref'd")
	assert.True(t, got["Line"], "a struct slice element is still $ref'd")
	assert.True(t, got["Legacy"], "a payload with no Shape is still $ref'd")
	assert.False(t, got["Blob"], "a []byte payload is a base64 string, never a component")
	assert.False(t, got[""], "a nameless builtin payload marks nothing")
}

// TestPayloadNamesComponentJOSE pins that a JOSE payload always names its
// component, whatever its Shape. buildResponses' JOSE branch never inlines the
// payload: joseDescription names the plaintext component in prose whenever
// Name is set, so a JOSE project struct whose short name collides with a
// well-known type (package uuid, struct UUID) must still be emitted.
func TestPayloadNamesComponentJOSE(t *testing.T) {
	for name, shape := range map[string]*models.TypeShape{
		"non-slice": payloadShape(named(goTypeUUID)),
		"pointer":   payloadShape(ptrOf(named(goTypeUUID))),
		"slice":     payloadShape(sliceOf(named(goTypeUUID))),
		"no shape":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			assert.True(t, payloadNamesComponent(&models.TypeInfo{Name: "UUID", Package: "uuid", JOSE: true, Shape: shape}))
		})
	}
	assert.False(t, payloadNamesComponent(&models.TypeInfo{JOSE: true}), "a nameless JOSE payload names no component")
}

// TestGenerateJOSEPayloadNamedLikeWellKnownKeepsComponent drives the whole
// pipeline for the JOSE case: a project struct UUID carrying only a jose tag
// (no serializable fields, so it is emitted only when referenced) returned as
// server.Result[[]uuid.UUID] must keep its component, because the JOSE
// response description points at it.
func TestGenerateJOSEPayloadNamedLikeWellKnownKeepsComponent(t *testing.T) {
	joseUUID := &models.TypeInfo{Name: "UUID", Package: "uuid", JOSE: true}
	project := &models.Project{
		Name: "svc", Version: "1.0.0",
		Modules: []models.Module{{
			Name: "users", Package: "users",
			Routes: []models.Route{{
				Method: "GET", Path: "/users/ids", HandlerName: "ids", Module: "users", Package: "users",
				Response: &models.TypeInfo{Name: "UUID", Package: "uuid", JOSE: true, Shape: payloadShape(sliceOf(named(goTypeUUID)))},
			}},
		}},
		Types: map[string]*models.TypeInfo{"UUID": joseUUID},
	}
	spec, err := New("", "", "").Generate(project)
	require.NoError(t, err)

	assert.Contains(t, spec, "#/components/schemas/UUID", "the JOSE description names the plaintext component")
	assert.Regexp(t, `(?m)^\s+UUID:\s*$`, spec, "the component the description names must exist")
}

// TestGenerateNoOrphanForWellKnownPayloadName drives the whole pipeline: a
// params-only project struct named UUID (emitted only when referenced) must not
// be emitted just because a route returns server.Result[uuid.UUID].
func TestGenerateNoOrphanForWellKnownPayloadName(t *testing.T) {
	localUUID := &models.TypeInfo{
		Name: "UUID", Package: "users",
		Fields: []models.FieldInfo{{Name: "ID", Shape: prim(goTypeString), ParamName: "id", ParamType: "path"}},
	}
	project := &models.Project{
		Name: "svc", Version: "1.0.0",
		Modules: []models.Module{{
			Name: "users", Package: "users",
			Routes: []models.Route{{
				Method: "GET", Path: "/users/id", HandlerName: "id", Module: "users", Package: "users",
				Response: resolvedPayload(&models.TypeInfo{Name: "UUID", Package: "uuid", Shape: payloadShape(named(goTypeUUID))}),
			}},
		}},
		Types: map[string]*models.TypeInfo{"UUID": localUUID},
	}
	spec, err := New("", "", "").Generate(project)
	require.NoError(t, err)

	assert.NotContains(t, spec, "#/components/schemas/UUID")
	assert.NotRegexp(t, `(?m)^\s+UUID:\s*$`, spec, "no orphan UUID component")
	assert.Contains(t, spec, "format: uuid", "the payload is still typed inline")
}

// TestWellKnownFormatsMatchModels pins the generator's well-known table to the
// shared models.WellKnownTypeNames set, in both directions. The analyzer keeps
// a payload's name only when it is in that set, trusting the generator to type
// it inline: a key missing here would $ref a component that is never emitted,
// and an extra key here would be warned about and left untyped by the analyzer.
func TestWellKnownFormatsMatchModels(t *testing.T) {
	for name := range models.WellKnownTypeNames {
		_, ok := wellKnownFormats[name]
		assert.True(t, ok, "models.WellKnownTypeNames has %s but wellKnownFormats does not", name)
	}
	for name := range wellKnownFormats {
		assert.True(t, models.WellKnownTypeNames[name], "wellKnownFormats has %s but models.WellKnownTypeNames does not", name)
	}
}
