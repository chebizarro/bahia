package llm

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/openagentsinc/bahia/internal/secretstore"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPGatewayOwnershipRefusesPerRouteOrReferenceEvidence(t *testing.T) {
	var requests atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"route_name":"route","public_model":"chat","path":"/chat","gateway_config_hash":"hash","status":"synced"}`))
	}))
	defer gateway.Close()
	manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{
		"prod": {BaseURL: gateway.URL}, "staging-alias": {BaseURL: gateway.URL + "/"},
	}}, gateway.Client())
	_, err := manager.GetRoute(t.Context(), "prod", "route")
	require.NoError(t, err)
	for _, ref := range []string{"prod", "staging-alias"} {
		_, err := manager.InspectNamespace(t.Context(), ref)
		require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
	}
	require.Equal(t, int32(3), requests.Load(), "per-route evidence cannot satisfy the real namespace request")
}
func TestGatewayInventoryRejectsPartialAliasEvidence(t *testing.T) {
	for _, inventory := range []GatewayNamespaceInspection{
		{Complete: false, NamespaceID: "physical"}, {Complete: true},
		{Complete: true, NamespaceID: "physical", Routes: []GatewayResource{{RouteName: "managed", PublicModel: "chat"}}},
	} {
		require.ErrorIs(t, inventory.Validate(), ErrGatewayInspectionUnavailable)
	}
}

func TestGatewayInventoryRejectsNoncanonicalCollisionKeys(t *testing.T) {
	for _, resource := range []GatewayResource{
		{RouteName: "route", PublicModel: " chat ", Path: "/chat"},
		{RouteName: "route", PublicModel: "chat\t", Path: "/chat"},
		{RouteName: " route ", PublicModel: "chat", Path: "/chat"},
		{PublicModel: "chat", Path: " /chat "},
		{PublicModel: "chat", Path: "chat"},
	} {
		inventory := GatewayNamespaceInspection{Complete: true, NamespaceID: "physical", Routes: []GatewayResource{resource}}
		require.ErrorIs(t, inventory.Validate(), ErrGatewayInspectionUnavailable)
	}
	require.ErrorIs(t, (GatewayNamespaceInspection{Complete: true, NamespaceID: " physical "}).Validate(), ErrGatewayInspectionUnavailable)
}

func TestHTTPGatewayNamespaceContract(t *testing.T) {
	inventory := GatewayNamespaceInspection{NamespaceID: "43f1f8d7-7f8f-42fc-983f-e845fe9506a3", Complete: true,
		Routes: []GatewayResource{{RouteName: "managed", PublicModel: "chat", Path: "/chat", ManagedConfigHash: "hash"},
			{PublicModel: "unmanaged", Path: "/unmanaged"}}}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "Bearer admin", r.Header.Get("Authorization"))
		require.Equal(t, "application/json", r.Header.Get("Accept"))
		paths = append(paths, r.URL.EscapedPath())
		require.NoError(t, json.NewEncoder(w).Encode(inventory))
	}))
	defer server.Close()
	manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{
		"primary": {BaseURL: server.URL + "/admin%20prefix/", AuthToken: "admin"},
		"alias":   {BaseURL: server.URL + "/admin%20prefix", AuthToken: "admin"},
	}}, server.Client())
	for _, ref := range []string{"primary", "alias"} {
		got, err := manager.InspectNamespace(t.Context(), ref)
		require.NoError(t, err)
		require.Equal(t, inventory, got, "physical identity is independent of configured references")
	}
	require.Equal(t, []string{"/admin%20prefix/api/v1/namespace", "/admin%20prefix/api/v1/namespace"}, paths)
	// Duplicate resources remain evidence for the ownership layer, never deduped.
	inventory.Routes = append(inventory.Routes, inventory.Routes[0])
	duplicated, err := manager.InspectNamespace(t.Context(), "primary")
	require.NoError(t, err)
	require.Equal(t, inventory.Routes, duplicated.Routes)
	inventory.Routes = []GatewayResource{}
	got, err := manager.InspectNamespace(t.Context(), "primary")
	require.NoError(t, err)
	require.NotNil(t, got.Routes, "only an explicit complete empty array establishes absence")
	require.Empty(t, got.Routes)
}

func TestHTTPGatewayNamespaceRefusesInvalidInventory(t *testing.T) {
	const valid = `{"namespace_id":"physical","complete":true,"routes":[]}`
	for name, body := range map[string]string{
		"empty": "", "null": "null", "array": "[]", "malformed": "{",
		"missing routes":    `{"namespace_id":"physical","complete":true}`,
		"null routes":       `{"namespace_id":"physical","complete":true,"routes":null}`,
		"object routes":     `{"namespace_id":"physical","complete":true,"routes":{}}`,
		"missing complete":  `{"namespace_id":"physical","routes":[]}`,
		"partial":           `{"namespace_id":"physical","complete":false,"routes":[]}`,
		"null complete":     `{"namespace_id":"physical","complete":null,"routes":[]}`,
		"missing identity":  `{"complete":true,"routes":[]}`,
		"null identity":     `{"namespace_id":null,"complete":true,"routes":[]}`,
		"empty identity":    strings.Replace(valid, "physical", "", 1),
		"padded identity":   strings.Replace(valid, "physical", " physical ", 1),
		"control identity":  strings.Replace(valid, "physical", `phys\u0000ical`, 1),
		"oversize identity": strings.Replace(valid, "physical", strings.Repeat("x", 513), 1),
		"invalid utf8":      strings.Replace(valid, "physical", string([]byte{255}), 1),
		"trailing JSON":     valid + valid, "trailing null": valid + "null", "trailing garbage": valid + "secret-canary",
		"duplicate complete":     `{"namespace_id":"physical","complete":false,"complete":true,"routes":[]}`,
		"duplicate case variant": `{"namespace_id":"physical","complete":false,"Complete":true,"routes":[]}`,
		"duplicate escaped key":  `{"namespace_id":"physical","complete":false,"comple\u0074e":true,"routes":[]}`,
		"duplicate unicode fold": `{"namespace_id":"first","name\u017fpace_id":"second","complete":true,"routes":[]}`,
		"duplicate routes":       `{"namespace_id":"physical","complete":true,"routes":[null],"routes":[]}`,
		"duplicate resource key": strings.Replace(valid, "[]", `[{"public_model":"one","path":"invalid","path":"/chat"}]`, 1),
		"pagination":             strings.Replace(valid, `"routes":[]`, `"routes":[],"next_cursor":"secret-canary"`, 1),
		"secret field":           strings.Replace(valid, `"routes":[]`, `"routes":[],"token":"secret-canary"`, 1),
		"null route name":        strings.Replace(valid, "[]", `[{"route_name":null,"public_model":"chat","path":"/chat"}]`, 1),
		"null hash":              strings.Replace(valid, "[]", `[{"managed_config_hash":null,"public_model":"chat","path":"/chat"}]`, 1),
		"null resource":          strings.Replace(valid, "[]", "[null]", 1),
		"missing public model":   strings.Replace(valid, "[]", `[{"path":"/chat"}]`, 1),
		"missing path":           strings.Replace(valid, "[]", `[{"public_model":"chat"}]`, 1),
		"padded model":           strings.Replace(valid, "[]", `[{"public_model":" chat ","path":"/chat"}]`, 1),
		"control model":          strings.Replace(valid, "[]", `[{"public_model":"ch\nat","path":"/chat"}]`, 1),
		"noncanonical path":      strings.Replace(valid, "[]", `[{"public_model":"chat","path":"chat"}]`, 1),
		"secret resource field":  strings.Replace(valid, "[]", `[{"public_model":"chat","path":"/chat","headers":{"authorization":"secret-canary"}}]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()
			manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: server.URL}}}, server.Client())
			got, err := manager.InspectNamespace(t.Context(), "fleet")
			require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
			require.Zero(t, got, "never return partial inventory on refusal")
			require.NotContains(t, err.Error(), "secret-canary")
		})
	}
}

func TestHTTPGatewayNamespaceRefusesStatusRedirectAndOversize(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusPartialContent, http.StatusMovedPermanently, http.StatusTemporaryRedirect,
		http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Location", "/leak/secret-canary")
				w.WriteHeader(status)
				if status != http.StatusNoContent {
					_, _ = w.Write([]byte(`{"namespace_id":"physical","complete":true,"routes":[]}`))
				}
			}))
			defer server.Close()
			manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: server.URL, AuthToken: "secret-canary"}}}, server.Client())
			got, err := manager.InspectNamespace(t.Context(), "fleet")
			require.Error(t, err)
			if status == http.StatusInternalServerError || status == http.StatusServiceUnavailable {
				var httpErr gatewayHTTPStatusError
				require.ErrorAs(t, err, &httpErr)
				require.True(t, httpErr.Temporary(), "the caller may retry only this classified read, not a mutation")
				require.NotErrorIs(t, err, ErrGatewayInspectionUnavailable, "the permanent hold sentinel must not mask a transient read")
			} else {
				require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
			}
			require.Zero(t, got)
			require.NotContains(t, err.Error(), "secret-canary")
			require.Equal(t, int32(1), requests.Load(), "do not retry or follow redirects")
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"namespace_id":"physical","complete":true,"routes":[]}` + strings.Repeat(" ", 1<<20)))
	}))
	defer server.Close()
	manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: server.URL}}}, server.Client())
	_, err := manager.InspectNamespace(t.Context(), "fleet")
	require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
	require.ErrorContains(t, err, "exceeds limit")
}

func TestHTTPGatewayNamespaceLeaseAndTimeout(t *testing.T) {
	for _, boundary := range []string{"lease", "endpoint", "caller"} {
		t.Run(boundary, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
			defer server.Close()
			var buffer []byte
			var value *secretstore.Value
			ep := GatewayHTTPEndpointConfig{BaseURL: server.URL, Timeout: time.Second, TokenProvider: func(ctx context.Context) (*secretstore.Value, error) {
				lease := time.Now().Add(time.Minute)
				if boundary == "lease" {
					lease = time.Now().Add(100 * time.Millisecond)
				}
				buffer = []byte("secret-canary")
				value = secretstore.NewValue(buffer, lease)
				return value, nil
			}}
			ctx := t.Context()
			if boundary == "endpoint" {
				ep.Timeout = 100 * time.Millisecond
			}
			if boundary == "caller" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": ep}}, server.Client())
			_, err := manager.InspectNamespace(ctx, "fleet")
			require.Error(t, err)
			if boundary == "caller" {
				require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
			} else {
				var temporary interface{ Temporary() bool }
				require.ErrorAs(t, err, &temporary)
				require.True(t, temporary.Temporary())
			}
			require.NotContains(t, err.Error(), "secret-canary")
			require.Empty(t, value.Bytes())
			require.Equal(t, make([]byte, len(buffer)), buffer)
		})
	}
}
