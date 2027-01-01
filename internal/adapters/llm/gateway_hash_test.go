package llm

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGatewayManagedConfigHashGoldens(t *testing.T) {
	var fixtures []struct {
		Name          string           `json:"name"`
		Spec          GatewayRouteSpec `json:"spec"`
		CanonicalJSON string           `json:"canonical_json"`
		SHA256        string           `json:"sha256"`
	}
	raw, err := os.ReadFile("testdata/gateway-hash-goldens.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixtures))
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			encoded, err := fixture.Spec.managedConfigJSON()
			require.NoError(t, err)
			require.Equal(t, fixture.CanonicalJSON, string(encoded))
			require.Equal(t, fixture.SHA256, fixture.Spec.ManagedConfigHash())
		})
	}
}

func TestGatewayRejectsAmbiguousHeadersAndMalformedMetadataBeforeHTTP(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++; t.Error("invalid spec reached HTTP") }))
	defer server.Close()
	manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: server.URL}}}, server.Client())
	for _, invalid := range []GatewayRouteSpec{
		{Headers: map[string]string{"Authorization": "private-canary", " authorization ": "another-secret"}},
		{Headers: map[string]string{"X-Key": "private-canary", "x-key": "private-canary"}},
		{Headers: map[string]string{" ": "private-canary"}},
		{Metadata: map[string]any{"bad": math.NaN()}},
		{Metadata: map[string]any{"bad": math.Inf(1)}},
		{Metadata: map[string]any{"bad": json.RawMessage(`private-canary`)}},
	} {
		invalid.RouteName = "chat"
		invalid.TargetURL = "https://backend.internal"
		require.Error(t, invalid.Validate())
		require.Empty(t, invalid.ManagedConfigHash())
		_, err := manager.UpsertRoute(t.Context(), "fleet", invalid)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-canary")
	}
	require.Zero(t, calls)
}
