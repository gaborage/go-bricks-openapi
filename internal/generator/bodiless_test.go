package generator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// TestReferencedSchemaNamesSkipsBodilessResponse pins issue 144's guard: a
// bodiless (NoContent) response marks nothing, neither its Name nor the refs
// in its Resolution, so a params-only type its Name also names stays
// unemitted, while a response with a body still marks its component.
func TestReferencedSchemaNamesSkipsBodilessResponse(t *testing.T) {
	gen := New(defaultTitle, defaultVersion, defaultDescription)
	res := refTo("Inner")
	params := &models.TypeInfo{Name: "Params", Fields: []models.FieldInfo{{Name: "ID", ParamType: "path", ParamName: "id", Shape: prim(goTypeString)}}}
	types := map[string]*models.TypeInfo{"Params": params}
	routes := []models.Route{
		{Method: "PUT", Path: "/a", SuccessStatus: 204, Response: &models.TypeInfo{Name: "Params", NoContent: true}},
		{Method: "PUT", Path: "/b", SuccessStatus: 204, Response: &models.TypeInfo{NoContent: true, Resolution: &res}},
		{Method: "GET", Path: "/c", Response: &models.TypeInfo{Name: "Body"}},
	}
	got := referencedSchemaNames(routes, types)
	assert.Equal(t, map[string]bool{"Body": true}, got)
	assert.NotContains(t, gen.generateSchemasFromTypes(types, got), "Params")
}

// TestBuildResponsesNotModified pins issue 202: a 304 has no body and carries
// the handler's headers, beside the success response or in its place.
func TestBuildResponsesNotModified(t *testing.T) {
	headers := []string{"Etag"}
	beside := New("", "", "").buildResponses(&models.Route{
		Method: "GET", SuccessStatus: 200, NotModified: true, ResponseHeaders: headers, Response: &models.TypeInfo{Name: "Item"},
	})
	require.Contains(t, beside, "200")
	assert.NotEmpty(t, beside["200"].Content)
	only := New("", "", "").buildResponses(&models.Route{
		Method: "GET", SuccessStatus: 304, ResponseHeaders: headers, Response: &models.TypeInfo{Name: "Item", NoContent: true},
	})
	assert.NotContains(t, only, "200")
	assert.NotContains(t, only, "204")
	for _, responses := range []map[string]*OpenAPIResponse{beside, only} {
		require.Contains(t, responses, "304")
		assert.Equal(t, "Not Modified", responses["304"].Description)
		assert.Empty(t, responses["304"].Content)
		assert.Contains(t, responses["304"].Headers, "Etag")
	}
}

// TestRouteTypeRegistrySkipsBodilessResponse pins that the route-derived
// fallback registry does not collect a bodiless response's payload, which
// would otherwise be emitted as an orphan component.
func TestRouteTypeRegistrySkipsBodilessResponse(t *testing.T) {
	project := &models.Project{Modules: []models.Module{{Routes: []models.Route{
		{Method: "PUT", Path: "/a", Response: &models.TypeInfo{Name: "Gone", NoContent: true}},
		{Method: "GET", Path: "/b", Response: &models.TypeInfo{Name: "Kept"}},
	}}}}
	got := routeTypeRegistry(project)
	assert.NotContains(t, got, "Gone")
	assert.Contains(t, got, "Kept")
}
