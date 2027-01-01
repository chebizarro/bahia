package app

import (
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
	"github.com/openagentsinc/bahia/internal/reconcile"
	"github.com/openagentsinc/bahia/test/testkit/gatewayadmin"
	"github.com/stretchr/testify/require"
)

func TestNewWiresSignetGatewayAdminAndAuthenticatedInspection(t *testing.T) {
	cfg := startupTestConfig("emergency")
	cfg.DB = config.DBConfig{}
	cfg.LLM.Enabled = true
	cfg.LLM.DefaultGatewayRef = "fleet"
	keyFile := filepath.Join(t.TempDir(), "requester.key")
	requester := nostr.Generate()
	require.NoError(t, os.WriteFile(keyFile, []byte(requester.Hex()), 0600))
	id := "cred_" + strings.Repeat("a", 64)
	signet := gatewayadmin.NewSignet(t, requester.Public(), "vault", id, "bahia-system/gateway-admin/fleet", "app-admin-canary")
	cfg.SecretStore = config.SecretStoreConfig{Backend: "signet", Signet: config.SecretStoreSignetConfig{Pubkey: signet.Pubkey.Hex(), Relays: []string{signet.RelayURL}, ClientKeyFile: keyFile, Owner: "vault", RequestTimeout: 10 * time.Second}}
	var requests atomic.Int32
	var unsupported atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/v1/namespace", r.URL.Path)
		require.Equal(t, "Bearer app-admin-canary", r.Header.Get("Authorization"))
		if unsupported.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"namespace_id":"physical-app-tenant","complete":true,"routes":[]}`))
	}))
	defer server.Close()
	ep := config.LLMGatewayEndpointConfig{BaseURL: server.URL, AdminCredential: &config.SystemKeyConfig{KeyID: "fleet", CredentialID: "cred_" + strings.Repeat("a", 64), Version: 1}}
	cfg.LLM.Gateways = map[string]config.LLMGatewayEndpointConfig{"fleet": ep}
	application, err := New(cfg)
	require.NoError(t, err)
	defer syncTestLogger(t, application.Logger)
	defer closeRelayPools(application.relayPools...)
	defer closeWithNoError(t, application.localEventStore.Close)
	defer closeWithNoError(t, application.localOutbox.Close)
	defer application.secretStore.Close()
	require.Equal(t, requester.Public().Hex(), application.secretStore.RequesterPubkey())
	_, revision, err := llmadapter.SignetGatewayEndpoint(ep, cfg.SecretStore, requester.Public().Hex(), application.secretStore)
	require.NoError(t, err)
	var controller *reconcile.LLMCanonicalController
	for _, registration := range application.Background.runners {
		if c, ok := registration.runner.(*reconcile.LLMCanonicalController); ok {
			controller = c
		}
	}
	require.NotNil(t, controller)
	require.NotNil(t, controller.Gateway)
	require.Equal(t, revision, controller.GatewayAdminRevision)
	require.Equal(t, "fleet", controller.GatewayRef)
	inspector, ok := controller.Gateway.(llmadapter.GatewayOwnershipInspector)
	require.True(t, ok)
	inventory, err := inspector.InspectNamespace(t.Context(), "fleet")
	require.NoError(t, err)
	require.Equal(t, "physical-app-tenant", inventory.NamespaceID)
	require.NoError(t, inventory.Validate())
	unsupported.Store(true)
	inventory, err = inspector.InspectNamespace(t.Context(), "fleet")
	require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
	require.Zero(t, inventory)
	require.EqualValues(t, 2, requests.Load())
	require.EqualValues(t, 2, signet.Deliveries.Load(), "the wired controller resolves a fresh credential for every inspection")
	for _, check := range application.Health.Readiness().Checks {
		if check.Name == "llm_provisioning_recovery" {
			require.Contains(t, check.Message, "each external route effect requires authenticated complete physical namespace evidence")
		}
	}
}
