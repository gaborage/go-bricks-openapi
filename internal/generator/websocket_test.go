package generator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// TestBuildResponsesWebSocket pins the answers of a WebSocket route: a bodiless
// 101 instead of a 2xx, the error envelope for a refusal, plain text for a
// failed handshake, and any other status its Open function returns.
func TestBuildResponsesWebSocket(t *testing.T) {
	route := &models.Route{Method: "GET", Path: "/live", WebSocket: true, ErrorStatuses: []int{403, 404}}

	got := New(defaultTitle, defaultVersion, defaultDescription).buildResponses(route)

	wantMedia := map[string][]string{
		"101": nil,
		"400": {mediaJSON, mediaText},
		"403": {mediaJSON, mediaText},
		"404": {mediaJSON},
		"426": {mediaText},
		"429": {mediaJSON},
		"500": {mediaJSON},
		"503": {mediaJSON},
	}
	require.Len(t, got, len(wantMedia))
	for status, media := range wantMedia {
		require.Contains(t, got, status)
		assert.NotEmpty(t, got[status].Description, status)
		require.Len(t, got[status].Content, len(media), status)
		for _, m := range media {
			require.Contains(t, got[status].Content, m, status)
			schema := got[status].Content[m].Schema
			if m == mediaText {
				assert.Equal(t, &OpenAPIProperty{Type: typeString}, schema, status)
				continue
			}
			assert.Equal(t, jsonMediaRef(errorSchemaName(route))[m].Schema, schema, status)
		}
	}
}

// TestBuildResponsesWebSocketOpenRefusesWith426 pins that a 426 the Open
// function returns keeps its error envelope beside the handshake's plain text.
func TestBuildResponsesWebSocketOpenRefusesWith426(t *testing.T) {
	route := &models.Route{Method: "GET", Path: "/live", WebSocket: true, ErrorStatuses: []int{426}}

	got := New(defaultTitle, defaultVersion, defaultDescription).buildResponses(route)

	want := jsonMediaRef(errorSchemaName(route))
	want[mediaText] = &OpenAPIMediaType{Schema: &OpenAPIProperty{Type: typeString}}
	require.Contains(t, got, "426")
	assert.Equal(t, want, got["426"].Content)
}
