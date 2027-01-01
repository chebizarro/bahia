package signet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Exercises the production config bootstrap, gift-wrapped Signet protocol,
// exact scope/version boundary and HTTP manager together. This is deterministic
// local protocol evidence, not deployed Signet or gateway acceptance.
func TestConfiguredGatewayAdminSignetProtocolAndHTTP(t *testing.T) {
	relay := recipientAuthRelay(t, relayOptions{})
	vault := startFakeVault(t, t.Context(), relay)
	client := nostr.Generate()
	vault.set(func(v *fakeVault) {
		v.provisioners[client.Public()] = true
		v.grants["bahia-vault"] = client.Public()
		v.reportVersion = true
		v.echoRefusalID = true
	})
	id := vault.put("bahia-vault", "bahia-system/gateway-admin/fleet", 3, "active", "admin-v3-canary")
	keyFile := filepath.Join(t.TempDir(), "requester.key")
	require.NoError(t, os.WriteFile(keyFile, []byte(client.Hex()), 0600))
	cfg := &config.Config{SecretStore: config.SecretStoreConfig{Backend: "signet", Signet: config.SecretStoreSignetConfig{
		Pubkey: vault.key.Public().Hex(), Relays: []string{relay}, ClientKeyFile: keyFile, Owner: "bahia-vault", RequestTimeout: 10 * time.Second,
	}}}
	store, err := OpenConfiguredCredentialStore(t.Context(), cfg, nostr.Generate().Public().Hex(), generousTestAdmission(), zap.NewNop())
	require.NoError(t, err)
	defer store.Close()
	require.Equal(t, client.Public().Hex(), store.RequesterPubkey())
	var requests atomic.Int32
	var spec llmadapter.GatewayRouteSpec
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		require.Equal(t, "Bearer admin-v3-canary", r.Header.Get("Authorization"))
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespace" {
			require.NoError(t, json.NewEncoder(w).Encode(llmadapter.GatewayNamespaceInspection{NamespaceID: "physical", Complete: true, Routes: []llmadapter.GatewayResource{}}))
			return
		}
		switch r.Method {
		case http.MethodPut:
			require.NoError(t, json.NewDecoder(r.Body).Decode(&spec))
			require.NoError(t, json.NewEncoder(w).Encode(llmadapter.GatewayRouteObservation{RouteName: spec.RouteName, GatewayConfigHash: spec.ManagedConfigHash()}))
		case http.MethodGet:
			require.NoError(t, json.NewEncoder(w).Encode(spec))
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	ep := config.LLMGatewayEndpointConfig{Type: "http", BaseURL: server.URL, Timeout: 10 * time.Second, AdminCredential: &config.SystemKeyConfig{KeyID: "fleet", CredentialID: id, Version: 3}}
	bound, revision, err := llmadapter.SignetGatewayEndpoint(ep, cfg.SecretStore, store.RequesterPubkey(), store)
	require.NoError(t, err)
	manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"fleet": bound}}, server.Client())
	_, err = manager.InspectNamespace(t.Context(), "fleet")
	require.NoError(t, err)
	_, err = manager.UpsertRoute(t.Context(), "fleet", llmadapter.GatewayRouteSpec{RouteName: "chat", TargetURL: "https://provider.internal"})
	require.NoError(t, err)
	_, err = manager.GetRoute(t.Context(), "fleet", "chat")
	require.NoError(t, err)
	require.NoError(t, manager.DeleteRoute(t.Context(), "fleet", "chat"))
	require.EqualValues(t, 4, requests.Load())
	// Delivery on every request, not a gateway credential cache.
	methods := vault.seen()
	deliveries := 0
	for _, method := range methods {
		if method == "credential/deliver" {
			deliveries++
		}
	}
	require.Equal(t, 4, deliveries)
	vault.rotate(id, "rotated-v4-canary")
	_, err = manager.InspectNamespace(t.Context(), "fleet")
	require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
	require.ErrorIs(t, err, secretstore.ErrVersionMismatch)
	require.NotContains(t, err.Error(), "canary")
	require.EqualValues(t, 4, requests.Load())
	ep.AdminCredential.Version = 4
	_, rotatedRevision, err := llmadapter.SignetGatewayEndpoint(ep, cfg.SecretStore, store.RequesterPubkey(), store)
	require.NoError(t, err)
	require.NotEqual(t, revision, rotatedRevision)
	vault.set(func(v *fakeVault) { delete(v.grants, "bahia-vault") })
	_, err = manager.GetRoute(t.Context(), "fleet", "chat")
	require.ErrorIs(t, err, secretstore.ErrDenied)
	require.NotContains(t, err.Error(), "free text")
	require.EqualValues(t, 4, requests.Load())
	// Replacing a key at the same path changes the actual opened requester pin.
	replacement := nostr.Generate()
	require.NoError(t, os.WriteFile(keyFile, []byte(replacement.Hex()), 0600))
	replaced, err := OpenConfiguredCredentialStore(t.Context(), cfg, nostr.Generate().Public().Hex(), generousTestAdmission(), zap.NewNop())
	require.NoError(t, err)
	defer replaced.Close()
	_, replacementRevision, err := llmadapter.SignetGatewayEndpoint(ep, cfg.SecretStore, replaced.RequesterPubkey(), replaced)
	require.NoError(t, err)
	require.NotEqual(t, rotatedRevision, replacementRevision)
}

func TestGatewayAdminSignetRejectsWrongScopeOwnerVersionAndMissingBeforeHTTP(t *testing.T) {
	for _, scenario := range []string{"purpose", "key-id", "suffix", "tenant", "owner", "version", "missing", "denied", "rotation-during-delivery"} {
		t.Run(scenario, func(t *testing.T) {
			f := newVaultFixture(t, 10*time.Second)
			f.vault.set(func(v *fakeVault) { v.reportVersion = true; v.echoRefusalID = true })
			owner, label, version := "bahia-vault", "bahia-system/gateway-admin/fleet", 3
			switch scenario {
			case "purpose":
				label = "bahia-system/confidential-dedupe/fleet"
			case "key-id":
				label = "bahia-system/gateway-admin/other"
			case "suffix":
				label += "/suffix"
			case "tenant":
				label = f.label("admin")
			case "owner":
				owner = "other-vault"
			case "version":
				version = 4
			}
			id := f.vault.put(owner, label, version, "active", "must-never-reach-http")
			if scenario == "missing" {
				id = "cred_" + strings.Repeat("f", 64)
			}
			if scenario == "denied" {
				f.vault.set(func(v *fakeVault) { delete(v.grants, "bahia-vault") })
			}
			if scenario == "rotation-during-delivery" {
				f.vault.set(func(v *fakeVault) { v.rotateOnDeliver = true })
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer server.Close()
			ep := config.LLMGatewayEndpointConfig{BaseURL: server.URL, AdminCredential: &config.SystemKeyConfig{KeyID: "fleet", CredentialID: id, Version: 3}}
			authority := config.SecretStoreConfig{Backend: "signet", Signet: config.SecretStoreSignetConfig{Pubkey: f.vault.key.Public().Hex(), Owner: "bahia-vault", Relays: []string{"ws://signet.internal"}, RequestTimeout: time.Second}}
			bound, _, err := llmadapter.SignetGatewayEndpoint(ep, authority, f.store.RequesterPubkey(), f.store)
			require.NoError(t, err)
			manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"fleet": bound}}, server.Client())
			_, err = manager.InspectNamespace(t.Context(), "fleet")
			require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
			require.NotContains(t, err.Error(), "must-never-reach-http")
			require.Zero(t, calls.Load())
			if scenario == "purpose" || scenario == "key-id" || scenario == "suffix" || scenario == "tenant" || scenario == "owner" {
				require.NotContains(t, f.vault.seen(), "credential/deliver", "exact label/owner must be checked before delivery")
			}
		})
	}
}
