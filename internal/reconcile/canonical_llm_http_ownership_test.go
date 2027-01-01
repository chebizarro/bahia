package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openagentsinc/bahia/internal/secretstore"

	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// This HTTP contract fixture is not real pinned LiteLLM acceptance.
type gatewayHTTPFixture struct {
	mu                         sync.Mutex
	routes                     map[string]llmadapter.GatewayRouteSpec
	writes                     int
	readFailures               int
	readFailed                 chan struct{}
	namespace                  string
	inventoryStatus            int
	partial                    bool
	resources                  []llmadapter.GatewayResource
	namespaceReads             int
	moveIdentity               bool
	drift                      string
	namespaceFailures          int
	namespaceFailureAfterWrite bool
	namespaceFailed            chan struct{}
	namespaceTransportFault    string
	dropWriteResponse          bool
	writeFailed                chan struct{}
	transportFailureErr        error
}

func (g *gatewayHTTPFixture) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer fixture-admin" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespace" {
		g.namespaceReads++
		if g.namespaceFailures > 0 && (!g.namespaceFailureAfterWrite || g.writes > 0) {
			g.namespaceFailures--
			if g.namespaceTransportFault != "" {
				g.transportFailureErr = failGatewayHTTPResponse(w, g.namespaceTransportFault)
			} else {
				http.Error(w, "namespace unavailable", http.StatusServiceUnavailable)
			}
			g.namespaceFailed <- struct{}{}
			return
		}
		if g.inventoryStatus != 0 {
			http.Error(w, "witness unavailable", g.inventoryStatus)
			return
		}
		id := g.namespace
		if id == "" {
			id = "one-physical-http-tenant"
		}
		if g.moveIdentity && g.namespaceReads > 1 {
			id = "different-physical-tenant"
		}
		inventory := llmadapter.GatewayNamespaceInspection{NamespaceID: id, Complete: !g.partial, Routes: []llmadapter.GatewayResource{}}
		inventory.Routes = append(inventory.Routes, g.resources...)
		for _, spec := range g.routes {
			inventory.Routes = append(inventory.Routes, llmadapter.GatewayResource{RouteName: spec.RouteName, PublicModel: spec.PublicModel, Path: spec.CanonicalPath(), ManagedConfigHash: spec.ManagedConfigHash()})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inventory)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/routes/")
	if r.Method == http.MethodGet && g.readFailures > 0 {
		g.readFailures--
		http.Error(w, "gateway observer unavailable", http.StatusServiceUnavailable)
		g.readFailed <- struct{}{}
		return
	}
	if r.Method == http.MethodPut {
		var spec llmadapter.GatewayRouteSpec
		if json.NewDecoder(r.Body).Decode(&spec) != nil || spec.RouteName != name {
			http.Error(w, "invalid route", 400)
			return
		}
		switch g.drift {
		case "target":
			spec.TargetURL = "https://wrong.example/v1"
		case "credential":
			spec.Headers = map[string]string{"Authorization": "rotated-provider-canary"}
		}
		g.routes[name] = spec
		g.writes++
		if g.dropWriteResponse {
			g.transportFailureErr = failGatewayHTTPResponse(w, "drop")
			g.writeFailed <- struct{}{}
			return
		}
	}
	spec, ok := g.routes[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	hash := spec.ManagedConfigHash()
	if g.drift == "hash" {
		hash = "wrong-config-hash"
	}
	_ = json.NewEncoder(w).Encode(llmadapter.GatewayRouteObservation{RouteName: name, PublicModel: spec.PublicModel, Path: spec.CanonicalPath(), TargetURL: spec.TargetURL, Status: domain.GatewayRouteStatusSynced, GatewayConfigHash: hash})
}
func TestCanonicalHTTPPhysicalAliasesRejectCrossEnvironmentAndPublicKeyCollisions(t *testing.T) {
	f := newLLMFixture(t, false, false)
	gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec)}
	server := httptest.NewServer(http.HandlerFunc(gateway.serve))
	defer server.Close()
	manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}, "alias": {BaseURL: server.URL + "/", AuthToken: "fixture-admin"}}}, server.Client())
	f.controller.Gateway = manager
	f.deploy(t)
	require.NoError(t, f.controller.reconcilePending(t.Context()))
	require.Equal(t, 1, gateway.writes)
	f.controller.GatewayRef = "alias"
	otherEnv := uuid.New()
	saveCanonicalRuntimeJSON(t, f.store, f.serviceKey, kinds.EnvironmentRegistry, otherEnv.String(), canonicalEnvironment{Environment: domain.Environment{ID: otherEnv, OrgID: f.orgID, Name: "other"}}, 101)
	request := llmSignedIntent(t, f.actorKey, f.orgID, "deploy", f.routeID.String()+":"+otherEnv.String(), map[string]any{"route_id": f.routeID.String(), "environment_id": otherEnv.String(), "release_id": f.releaseID.String()})
	_, err := f.store.SaveEvent(*request.Event)
	require.NoError(t, err)
	require.ErrorIs(t, f.controller.HandleLLMIntent(t.Context(), request), ErrGatewayTransitionRequired)
	for _, collision := range []string{"public-model", "noncanonical-public-model", "path"} {
		routeID, releaseID := uuid.New(), uuid.New()
		config := &domain.LLMGatewayRouteConfig{PublicModel: "model", Path: "/different"}
		expected := ErrGatewayTransitionRequired
		if collision == "noncanonical-public-model" {
			config.PublicModel = " model "
			expected = ErrFreshDecisionRequired
		}
		if collision == "path" {
			config.PublicModel = "different"
			config.Path = "/v1/models/" + f.routeID.String()
		}
		saveCanonicalRuntimeJSON(t, f.store, f.serviceKey, kinds.LLMRouteRegistry, routeID.String(), domain.LLMRoute{ID: routeID, Name: collision, GatewayConfig: config}, 101)
		release := llmSignedIntent(t, f.actorKey, f.orgID, "release-register", "llm-release:"+releaseID.String(), map[string]any{"id": releaseID.String(), "route_id": routeID.String(), "version": "v2", "model_ref": "external-model", "model_source": string(domain.ModelSourceHuggingFace), "backend_preferences": []domain.LLMBackendKind{domain.LLMBackendKindExternalAPI}, "external_backend": domain.LLMExternalBackendConfig{BaseURL: "https://other.example/v1"}})
		_, err = f.store.SaveEvent(*release.Event)
		require.NoError(t, err)
		require.NoError(t, f.controller.HandleLLMIntent(t.Context(), release))
		request = llmSignedIntent(t, f.actorKey, f.orgID, "deploy", routeID.String()+":"+otherEnv.String(), map[string]any{"route_id": routeID.String(), "environment_id": otherEnv.String(), "release_id": releaseID.String()})
		_, err = f.store.SaveEvent(*request.Event)
		require.NoError(t, err)
		require.ErrorIs(t, f.controller.HandleLLMIntent(t.Context(), request), expected, collision)
	}
	require.Equal(t, 1, gateway.writes, "rejected ownership must never reach the physical HTTP mutation")
	require.Len(t, gateway.routes, 1)
	require.Contains(t, gateway.routes, f.routeID.String(), "existing physical resource keeps its UUID name")
}

func TestCanonicalHTTPRunRetriesExplicitReadFailureWithoutRepeatingEffect(t *testing.T) {
	f := newLLMFixture(t, false, false)
	gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec), readFailures: 1, readFailed: make(chan struct{}, 1)}
	server := httptest.NewServer(http.HandlerFunc(gateway.serve))
	defer server.Close()
	manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client())
	f.controller.Gateway = manager
	f.deploy(t)
	complete := finalWake(t, f.outbox, "terminal")
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, gateway.readFailed)
	awaitRecovery(t, complete)
	stop()
	require.Equal(t, 1, gateway.writes)
	require.Len(t, gateway.routes, 1)
	require.Contains(t, gateway.routes, f.routeID.String())
}

func TestRecoveryClassifiesRealGatewayHTTPReadOutcomes(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusPartialContent, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusNotImplemented,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "admin outcome", status) }))
			defer server.Close()
			manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client())
			_, err := manager.GetRoute(t.Context(), "gateway", "route")
			transient := status == http.StatusRequestTimeout || status == http.StatusTooManyRequests ||
				status == http.StatusInternalServerError || status == http.StatusBadGateway ||
				status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
			// Route GET treats 404 as a confirmed absence, not an error.
			if status == http.StatusNotFound {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, transient, recoveryRetry(err))
			_, namespaceErr := manager.InspectNamespace(t.Context(), "gateway")
			require.Error(t, namespaceErr, "namespace errors never establish absence or write authority")
			require.Equal(t, transient, recoveryRetry(namespaceErr), "classify the actual namespace read, not only a route read")
			if !transient {
				require.ErrorIs(t, namespaceErr, llmadapter.ErrGatewayInspectionUnavailable)
			}
			for _, hold := range []error{ErrAutoApplyRecoveryRequired, ErrFreshDecisionRequired, ErrGatewayTransitionRequired, secretstore.ErrDenied} {
				require.False(t, recoveryRetry(errors.Join(hold, namespaceErr)), "authority and uncertain-effect holds outrank a transient namespace read")
			}
			// An HTTP write failure is never itself permission to replay an effect.
			_, err = manager.UpsertRoute(t.Context(), "gateway", llmadapter.GatewayRouteSpec{RouteName: "route", TargetURL: "https://provider.example", PublicModel: "chat"})
			require.Error(t, err)
			require.False(t, recoveryRetry(errors.Join(ErrAutoApplyRecoveryRequired, err)))
			require.False(t, recoveryRetry(err))
		})
	}
}

func TestCanonicalHTTPNamespaceWitnessRefusesBeforeWrites(t *testing.T) {
	for _, scenario := range []string{"unsupported", "partial", "identity-change", "unmanaged-model", "unmanaged-path", "duplicate-resource"} {
		t.Run(scenario, func(t *testing.T) {
			f := newLLMFixture(t, false, false)
			gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec)}
			resource := llmadapter.GatewayResource{PublicModel: "model", Path: "/unmanaged"}
			switch scenario {
			case "unsupported":
				gateway.inventoryStatus = http.StatusNotFound
			case "partial":
				gateway.partial = true
			case "identity-change":
				gateway.moveIdentity = true
			case "unmanaged-model":
				gateway.resources = []llmadapter.GatewayResource{resource}
			case "unmanaged-path":
				resource.PublicModel, resource.Path = "unmanaged", "/v1/models/"+f.routeID.String()
				gateway.resources = []llmadapter.GatewayResource{resource}
			case "duplicate-resource":
				gateway.resources = []llmadapter.GatewayResource{resource, resource}
			}
			server := httptest.NewServer(http.HandlerFunc(gateway.serve))
			defer server.Close()
			f.controller.Gateway = llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client())
			request := llmSignedIntent(t, f.actorKey, f.orgID, "deploy", f.routeID.String()+":"+f.envID.String(), map[string]any{"route_id": f.routeID.String(), "environment_id": f.envID.String(), "release_id": f.releaseID.String()})
			_, err := f.store.SaveEvent(*request.Event)
			require.NoError(t, err)
			err = f.controller.HandleLLMIntent(t.Context(), request)
			if scenario == "unsupported" || scenario == "partial" {
				require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
			} else {
				require.ErrorIs(t, err, ErrGatewayTransitionRequired)
			}
			require.Zero(t, gateway.writes)
		})
	}
}

func TestCanonicalHTTPDriftCannotConfirmEffect(t *testing.T) {
	for _, drift := range []string{"target", "hash", "credential", "namespace", "admin-version", "secret-version", "duplicate-resource"} {
		t.Run(drift, func(t *testing.T) {
			f := newLLMFixture(t, false, drift == "credential" || drift == "secret-version")
			gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec), drift: drift}
			server := httptest.NewServer(http.HandlerFunc(gateway.serve))
			defer server.Close()
			f.controller.Gateway = llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client())
			f.deploy(t)
			switch drift {
			case "namespace":
				gateway.namespace = "reprovisioned-backend"
			case "admin-version":
				f.controller.GatewayAdminRevision = "new-admin-version"
			case "secret-version":
				f.secret.activeVersion = 8
			case "duplicate-resource":
				resource := llmadapter.GatewayResource{RouteName: f.routeID.String(), PublicModel: "model", Path: "/v1/models/" + f.routeID.String(), ManagedConfigHash: "hash"}
				gateway.resources = []llmadapter.GatewayResource{resource, resource}
			}
			_ = f.controller.reconcilePending(t.Context())
			receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
			require.NoError(t, err)
			require.NotNil(t, receipt)
			require.NotEqual(t, "terminal", receipt.Phase, "drift cannot produce successful effect confirmation")
			if drift == "namespace" || drift == "admin-version" || drift == "secret-version" || drift == "duplicate-resource" {
				require.Zero(t, gateway.writes, "changed authority refuses before HTTP writes")
			} else {
				require.Equal(t, 1, gateway.writes, "an unconfirmed mutation must not be replayed")
			}
		})
	}
}

func TestCanonicalHTTPRunRecoversNamespaceReadWithoutReplayingWrite(t *testing.T) {
	for _, afterWrite := range []bool{false, true} {
		name, phase := "before-effect", "terminal"
		if afterWrite {
			name, phase = "after-effect", "recovery_required"
		}
		t.Run(name, func(t *testing.T) {
			f := newLLMFixture(t, false, false)
			gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec), namespaceFailed: make(chan struct{}, 1)}
			server := httptest.NewServer(http.HandlerFunc(gateway.serve))
			defer server.Close()
			f.controller.Gateway = llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client())
			f.deploy(t)
			gateway.mu.Lock()
			gateway.namespaceFailures, gateway.namespaceFailureAfterWrite = 1, afterWrite
			gateway.mu.Unlock()
			complete := finalWake(t, f.outbox, phase)
			stop := runRecovery(t, f.controller.Run)
			awaitRecovery(t, gateway.namespaceFailed)
			// No new intent, journal change or explicit wake follows the outage.
			// Before the effect, only the positively classified read deadline can
			// resume work. After the effect, uncertainty requires a final hold.
			awaitRecovery(t, complete)
			stop()
			receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
			require.NoError(t, err)
			require.Equal(t, phase, receipt.Phase)
			if afterWrite {
				require.ErrorIs(t, f.controller.reconcilePending(t.Context()), ErrAutoApplyRecoveryRequired)
			}
			gateway.mu.Lock()
			defer gateway.mu.Unlock()
			require.Equal(t, 1, gateway.writes, "neither retry nor subsequent recovery may replay the mutation")
			require.Zero(t, gateway.namespaceFailures)
			require.Len(t, gateway.routes, 1)
		})
	}
}

func TestRecoveryKeepsInvalidAndUnknownNamespaceEvidenceOnHold(t *testing.T) {
	for _, body := range []string{"malformed", `{"namespace_id":"physical","complete":false,"routes":[]}`, `{"namespace_id":"physical","complete":true}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		manager := llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL}}}, server.Client())
		_, err := manager.InspectNamespace(t.Context(), "gateway")
		require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
		require.False(t, recoveryRetry(err))
		server.Close()
	}
	require.False(t, recoveryRetry(llmadapter.ErrGatewayInspectionUnavailable))
	require.False(t, recoveryRetry(errors.Join(llmadapter.ErrGatewayInspectionUnavailable, errors.New("unknown namespace failure"))))
}

// Both failures occur on the real HTTP connection, not an inspector override.
func failGatewayHTTPResponse(w http.ResponseWriter, fault string) error {
	if fault == "truncated" {
		w.Header().Set("Content-Length", "4096")
		_, err := io.WriteString(w, `{"namespace_id":"one-physical-http-tenant","complete":true,"routes":[]}`)
		return err
	}
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	return conn.Close()
}

func TestCanonicalHTTPRunRecoversReadTransportWithFreshCredentialsAndNoWriteReplay(t *testing.T) {
	for _, scenario := range []string{"drop-before-effect", "truncated-before-effect", "drop-after-effect", "truncated-after-effect", "uncertain-write"} {
		t.Run(scenario, func(t *testing.T) {
			f := newLLMFixture(t, false, false)
			logger, logs := observer.New(zap.ErrorLevel)
			f.controller.Logger = zap.New(logger)
			gateway := &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec), namespaceFailed: make(chan struct{}, 1), writeFailed: make(chan struct{}, 1)}
			var requests, resolutions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				r.URL.Path = strings.TrimPrefix(r.URL.Path, "/private-url-canary")
				gateway.serve(w, r)
			}))
			defer server.Close()
			var credentialMu sync.Mutex
			var values []*secretstore.Value
			var buffers [][]byte
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			defer client.CloseIdleConnections()
			f.controller.Gateway = llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {
				BaseURL: server.URL + "/private-url-canary", Timeout: time.Second,
				TokenProvider: func(ctx context.Context) (*secretstore.Value, error) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					resolutions.Add(1)
					buffer := []byte("fixture-admin")
					value := secretstore.NewValue(buffer, time.Now().Add(time.Minute))
					credentialMu.Lock()
					values, buffers = append(values, value), append(buffers, buffer)
					credentialMu.Unlock()
					return value, nil
				},
			}}}, client)
			f.deploy(t)
			initialResolutions := resolutions.Load()
			phase := "terminal"
			failed := gateway.namespaceFailed
			gateway.mu.Lock()
			if scenario == "uncertain-write" {
				gateway.dropWriteResponse = true
				failed = gateway.writeFailed
				phase = "recovery_required"
			} else {
				gateway.namespaceFailures = 1
				gateway.namespaceTransportFault = strings.Split(scenario, "-")[0]
				gateway.namespaceFailureAfterWrite = strings.HasSuffix(scenario, "after-effect")
				if gateway.namespaceFailureAfterWrite {
					phase = "recovery_required"
				}
			}
			gateway.mu.Unlock()
			complete := finalWake(t, f.outbox, phase)
			stop := runRecovery(t, f.controller.Run)
			awaitRecovery(t, failed)
			// The fixture restores availability without an intent, journal change
			// or wake. Only safe read failures may resume from their deadline.
			awaitRecovery(t, complete)
			stop()
			receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
			require.NoError(t, err)
			require.Equal(t, phase, receipt.Phase)
			if phase == "recovery_required" {
				require.ErrorIs(t, f.controller.reconcilePending(t.Context()), ErrAutoApplyRecoveryRequired)
			}
			gateway.mu.Lock()
			require.NoError(t, gateway.transportFailureErr, "the test must inject the real transport failure, not an HTTP fallback")
			require.Equal(t, 1, gateway.writes, "transport recovery must not replay an uncertain or already completed mutation")
			require.Len(t, gateway.routes, 1)
			gateway.mu.Unlock()
			require.Greater(t, resolutions.Load(), initialResolutions)
			require.Equal(t, requests.Load(), resolutions.Load(), "each real HTTP attempt must resolve its own credential")
			credentialMu.Lock()
			for i, value := range values {
				require.Empty(t, value.Bytes())
				require.Equal(t, make([]byte, len(buffers[i])), buffers[i])
			}
			credentialMu.Unlock()
			for _, entry := range logs.All() {
				text := fmt.Sprint(entry.Message, entry.ContextMap())
				for _, sensitive := range []string{server.URL, "private-url-canary", "fixture-admin"} {
					require.NotContains(t, text, sensitive)
				}
			}
		})
	}
}
