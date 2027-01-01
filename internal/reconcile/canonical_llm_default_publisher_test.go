package reconcile

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/khatru"
	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	nostradapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Local external OCK custody; envelope encryption and coordinate authentication
// are the production scheme, not the base64-only controller test sealer.
type defaultLLMKey struct{ key controlplane.OrgContentKey }

func (k defaultLLMKey) EncryptConfidential(ctx context.Context, org string, plain []byte, kind int, d, topic string, inner []byte) (string, error) {
	if org != k.key.OrgID {
		return "", context.Canceled
	}
	return controlplane.EncryptConfidentialContent(ctx, k.key, plain, controlplane.ConfidentialRecordContext{LegacyKind: kind, DTag: d, Topic: topic}, inner, nil)
}
func (k defaultLLMKey) DecryptConfidential(_ context.Context, content string, kind int, d, topic string) ([]byte, error) {
	return controlplane.DecryptConfidentialContent(k.key, content, controlplane.ConfidentialRecordContext{LegacyKind: kind, DTag: d, Topic: topic})
}

type defaultLLMRelay struct {
	url    string
	reject atomic.Bool
	events atomic.Int32
}

func newDefaultLLMRelay(t *testing.T) *defaultLLMRelay {
	t.Helper()
	relay := khatru.NewRelay()
	events := &slicestore.SliceStore{}
	require.NoError(t, events.Init())
	t.Cleanup(events.Close)
	relay.UseEventstore(events, 1000)
	state := &defaultLLMRelay{}
	relay.OnEvent = func(_ context.Context, event nostr.Event) (bool, string) {
		state.events.Add(1)
		if state.reject.Load() {
			return true, "blocked: local test relay refuses publication"
		}
		return false, ""
	}
	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	state.url = "ws" + strings.TrimPrefix(server.URL, "http")
	return state
}

type defaultLLMHarness struct {
	controller               *LLMCanonicalController
	publisher                *nostradapter.Publisher
	pool                     *nostradapter.RelayPool
	store                    *localstore.Store
	outbox                   *localstore.Outbox
	serviceKey               nostr.SecretKey
	actorKey                 nostr.SecretKey
	org, route, env, release uuid.UUID
	releaseIntent            *controlplane.Intent
	gateway                  *gatewayHTTPFixture
	relays                   [3]*defaultLLMRelay
}

func newDefaultLLMHarness(t *testing.T) *defaultLLMHarness {
	t.Helper()
	h := &defaultLLMHarness{serviceKey: nostr.Generate(), actorKey: nostr.Generate(), org: uuid.Must(uuid.NewV7()), route: uuid.Must(uuid.NewV7()), env: uuid.Must(uuid.NewV7()), release: uuid.Must(uuid.NewV7())}
	dir := t.TempDir()
	var err error
	h.store, err = localstore.Open(filepath.Join(dir, "events.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.store.Close()) })
	path := filepath.Join(dir, "outbox.bolt")
	h.outbox, err = localstore.OpenOutbox(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.outbox.Close()) })
	lock, err := service.NewRuntimeApplyLock(path)
	require.NoError(t, err)
	var key defaultLLMKey
	key.key.OrgID, key.key.Version = kinds.FleetOCKScope, 1
	_, err = rand.Read(key.key.Key[:])
	require.NoError(t, err)
	urls := make([]string, 0, len(h.relays))
	for i := range h.relays {
		h.relays[i] = newDefaultLLMRelay(t)
		urls = append(urls, h.relays[i].url)
	}
	budget := nostrout.PurposeBudget{RatePerMinute: 600000, Burst: 10000}
	admission := nostrout.New(nostrout.Config{Aggregate: budget, RelayWire: budget, RelayWirePriority: budget,
		PurposeBudgets:        map[nostrout.Purpose]nostrout.PurposeBudget{nostrout.PurposePriority: budget, nostrout.PurposeState: budget, nostrout.PurposeGeneral: budget},
		MaxActivePublications: 1000, MaxRelayIdentities: 1000, MaxOpaqueWaiters: 1000})
	h.pool = nostradapter.NewRelayPool(urls, zap.NewNop(), nostradapter.WithAuthSigner(keyer.NewPlainKeySigner(h.serviceKey)), nostradapter.WithOutboundAdmission(admission))
	t.Cleanup(h.pool.Close)
	h.publisher = h.newPublisher("")
	// As in app.go: no target override. The effective service write policy
	// selects two relays out of the pool, and BOTH must return accepted OK.
	require.Equal(t, repository.NostrPublishTargetDefault, h.publisher.Target())
	h.gateway = &gatewayHTTPFixture{routes: make(map[string]llmadapter.GatewayRouteSpec)}
	server := httptest.NewServer(http.HandlerFunc(h.gateway.serve))
	t.Cleanup(server.Close)
	runtime, err := NewCanonicalRuntimeSource(h.store, h.serviceKey.Public().Hex())
	require.NoError(t, err)
	h.controller = &LLMCanonicalController{Runtime: runtime, Outbox: h.outbox, DeliveryTarget: h.publisher.Target(), Signer: keyer.NewPlainKeySigner(h.serviceKey), Encryptor: key,
		Gateway:    llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{"gateway": {BaseURL: server.URL, AuthToken: "fixture-admin"}}}, server.Client()),
		GatewayRef: "gateway", GatewayAdminRevision: "fixture-admin-revision", Lock: lock,
		AllowedAuthor: func(author string) bool { return author == h.actorKey.Public().Hex() },
		PublishRelease: func(ctx context.Context, event nostr.Event) error {
			return h.publisher.PublishBeforeCommit(ctx, event, "llm-release", nil)
		},
		Enqueue: func(ctx context.Context, event nostr.Event) error {
			return h.publisher.Enqueue(ctx, event, "llm-effect-status", nil)
		}}
	saveCanonicalRuntimeJSON(t, h.store, h.serviceKey, kinds.LLMRouteRegistry, h.route.String(), domain.LLMRoute{ID: h.route, Name: "default-publisher", GatewayConfig: &domain.LLMGatewayRouteConfig{PublicModel: "default-publisher"}}, nostr.Now()-5)
	saveCanonicalRuntimeJSON(t, h.store, h.serviceKey, kinds.EnvironmentRegistry, h.env.String(), canonicalEnvironment{Environment: domain.Environment{ID: h.env, OrgID: h.org, Name: "test"}}, nostr.Now()-5)
	h.releaseIntent = llmSignedIntent(t, h.actorKey, h.org, "release-register", "llm-release:"+h.release.String(), map[string]any{"id": h.release.String(), "route_id": h.route.String(), "version": "v1", "model_ref": "external-model", "model_source": string(domain.ModelSourceHuggingFace),
		"backend_preferences": []domain.LLMBackendKind{domain.LLMBackendKindExternalAPI}, "external_backend": domain.LLMExternalBackendConfig{BaseURL: "https://provider.example/v1"}})
	h.save(t, h.releaseIntent)
	return h
}
func (h *defaultLLMHarness) newPublisher(target string) *nostradapter.Publisher {
	options := []nostradapter.PublisherOption{nostradapter.WithLocalOutbox(h.outbox, h.store), nostradapter.WithPublisherSigner(keyer.NewPlainKeySigner(h.serviceKey)),
		nostradapter.WithPublisherWriteRelays(func() []string { return []string{h.relays[0].url, h.relays[1].url} })}
	if target != "" {
		options = append(options, nostradapter.WithPublishTarget(target))
	}
	return nostradapter.NewPublisher(config.NostrConfig{PublishEnabled: true, PublishQuorum: 2}, h.pool, nil, zap.NewNop(), options...)
}
func (h *defaultLLMHarness) save(t *testing.T, intent *controlplane.Intent) {
	t.Helper()
	_, err := h.store.SaveEvent(*intent.Event)
	require.NoError(t, err)
}
func (h *defaultLLMHarness) deploy(t *testing.T) *controlplane.Intent {
	t.Helper()
	intent := llmSignedIntent(t, h.actorKey, h.org, "deploy", h.route.String()+":"+h.env.String(), map[string]any{"route_id": h.route.String(), "environment_id": h.env.String(), "release_id": h.release.String()})
	h.save(t, intent)
	require.NoError(t, h.controller.HandleLLMIntent(t.Context(), intent))
	return intent
}
func (h *defaultLLMHarness) status(t *testing.T, intent *controlplane.Intent) nostr.Event {
	t.Helper()
	status := nostr.Event{Kind: 30315, CreatedAt: intent.Event.CreatedAt + 1, Tags: nostr.Tags{{"d", kinds.IntentStatusCoordinate(intent.Actor, intent.Coordinate)},
		{"domain", "intent"}, {"t", "intent-status"}, {"workflow", "llm"}, {"status", "accepted"}, {"p", intent.Actor}, {"e", intent.Event.ID.Hex()}, {"intent_id", intent.IntentID}}, Content: `{"result":"applied"}`}
	require.NoError(t, status.Sign(h.serviceKey))
	return status
}
func (h *defaultLLMHarness) source(intent *controlplane.Intent) *LLMCanonicalSource {
	return h.controller.source(intent.Event.ID, intent.Event.ID, uuid.MustParse(intent.IntentID), h.route, h.release, h.env, false)
}
func (h *defaultLLMHarness) releaseEvent(t *testing.T) nostr.Event {
	t.Helper()
	raw, err := h.outbox.GetControlRecord(llmReleaseAdmissionFamily, h.release.String())
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	var admission llmReleaseAdmission
	require.NoError(t, json.Unmarshal(raw, &admission))
	return admission.ReleaseEvent
}
func (h *defaultLLMHarness) proof(t *testing.T, event nostr.Event) localstore.DeliveryProof {
	t.Helper()
	proof, ok, err := h.outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, proof.ValidFor(event, repository.NostrPublishTargetDefault))
	require.False(t, proof.ValidFor(event, repository.NostrPublishTargetControlPlane))
	require.Equal(t, 2, proof.Policy.Required)
	require.ElementsMatch(t, []string{h.relays[0].url, h.relays[1].url}, proof.Policy.WriteRelays)
	require.Equal(t, map[string]bool{h.relays[0].url: true, h.relays[1].url: true}, proof.RelayOK)
	changed := event
	changed.Content += "tampered"
	require.False(t, proof.ValidFor(changed, repository.NostrPublishTargetDefault))
	changed = event
	changed.Sig[0] ^= 1
	require.True(t, changed.CheckID())
	require.False(t, changed.VerifySignature())
	require.False(t, proof.ValidFor(changed, repository.NostrPublishTargetDefault), "a matching event ID is not a valid signature")
	proofCopy := proof
	proofCopy.RelayOK = map[string]bool{h.relays[0].url: true, h.relays[1].url: false}
	require.False(t, proofCopy.ValidFor(event, repository.NostrPublishTargetDefault), "one ACK cannot satisfy the historical quorum of two")
	require.Zero(t, h.relays[2].events.Load(), "a pool peer outside the effective service write set is not publication authority")
	return proof
}

func TestCanonicalLLMDefaultPublisherReleaseAcceptanceAndRuntime(t *testing.T) {
	h := newDefaultLLMHarness(t)
	require.NoError(t, h.controller.HandleLLMIntent(t.Context(), h.releaseIntent))
	event := h.releaseEvent(t)
	h.proof(t, event)
	require.NotContains(t, event.Content, "external-model", "release uses the real confidential envelope")
	request := h.deploy(t)
	status := h.status(t, request)
	require.NoError(t, h.publisher.PublishBeforeCommit(t.Context(), status, "intent-status", nil))
	h.proof(t, status)
	source := h.source(request)
	require.NoError(t, source.accepted(t.Context(), request))
	snapshot, err := source.LoadAutoApplySnapshot(t.Context(), h.route, h.env)
	require.NoError(t, err)
	require.Equal(t, event.ID.Hex(), snapshot.ReleaseEventID)
	require.Equal(t, request.Event.ID.Hex(), snapshot.LLM.RequestEventID)
	require.Equal(t, "external-model", snapshot.LLM.Release.ModelRef)
	complete := make(chan struct{}, 1)
	h.publisher.OnDelivered(func(event nostr.Event) {
		var body struct {
			Phase string `json:"phase"`
		}
		if tagValue(event.Tags, "intent_id") == request.IntentID && json.Unmarshal([]byte(event.Content), &body) == nil && body.Phase == "terminal" {
			select {
			case complete <- struct{}{}:
			default:
			}
		}
	})
	stopPublisher := runRecovery(t, h.publisher.Run)
	defer stopPublisher()
	stop := runRecovery(t, h.controller.Run)
	awaitRecovery(t, complete)
	stop()
	receipt, err := h.controller.executor(nil, nil).readReceipt(uuid.MustParse(request.IntentID))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, "terminal", receipt.Phase)
	require.Equal(t, repository.NostrPublishTargetDefault, receipt.DeliveryTarget)
	proof := h.proof(t, receipt.Checkpoint)
	require.NotNil(t, proof.Lifecycle)
	require.Equal(t, request.IntentID, proof.Lifecycle.ReceiptKey)
	require.NoError(t, h.controller.HandleLLMIntent(t.Context(), request))
	require.NoError(t, h.controller.reconcilePending(t.Context()))
	h.gateway.mu.Lock()
	defer h.gateway.mu.Unlock()
	require.Equal(t, 1, h.gateway.writes)
}

func TestCanonicalLLMDefaultPublisherACKedAcceptance(t *testing.T) {
	h := newDefaultLLMHarness(t)
	request := llmSignedIntent(t, h.actorKey, h.org, "deploy", h.route.String()+":"+h.env.String(), map[string]any{"route_id": h.route.String(), "environment_id": h.env.String(), "release_id": h.release.String()})
	h.save(t, request)
	status := h.status(t, request)
	require.NoError(t, h.publisher.PublishBeforeCommit(t.Context(), status, "intent-status", nil))
	h.proof(t, status)
	require.NoError(t, h.source(request).accepted(t.Context(), request))
}

func TestCanonicalLLMDefaultPublisherMissingDependencies(t *testing.T) {
	for _, missing := range []string{"outbox", "publisher", "encryptor", "signer"} {
		t.Run(missing, func(t *testing.T) {
			h := newDefaultLLMHarness(t)
			switch missing {
			case "outbox":
				h.controller.Outbox = nil
			case "publisher":
				h.controller.PublishRelease = nil
			case "encryptor":
				h.controller.Encryptor = nil
			case "signer":
				h.controller.Signer = nil
			}
			require.Error(t, h.controller.HandleLLMIntent(t.Context(), h.releaseIntent))
			raw, err := h.outbox.GetControlRecord(llmReleaseAdmissionFamily, h.release.String())
			require.NoError(t, err)
			require.Empty(t, raw)
			require.Zero(t, h.relays[0].events.Load())
			require.Zero(t, h.relays[1].events.Load())
		})
	}
	h := newDefaultLLMHarness(t)
	source := h.controller.source(nostr.ZeroID, nostr.ZeroID, uuid.Nil, uuid.Nil, uuid.Nil, uuid.Nil, false)
	source.Outbox = nil
	require.ErrorContains(t, source.accepted(t.Context(), h.releaseIntent), "proof store unavailable")
}

func TestCanonicalLLMDefaultPublisherRejectsUnprovenRelease(t *testing.T) {
	for _, failure := range []string{"missing", "unACKed", "wrong-target", "quorum"} {
		t.Run(failure, func(t *testing.T) {
			h := newDefaultLLMHarness(t)
			switch failure {
			case "missing":
				var publisher *nostradapter.Publisher
				h.controller.PublishRelease = func(ctx context.Context, event nostr.Event) error {
					return publisher.PublishBeforeCommit(ctx, event, "llm-release", nil)
				}
			case "unACKed":
				h.controller.PublishRelease = func(ctx context.Context, event nostr.Event) error {
					return h.publisher.Enqueue(ctx, event, "llm-release", nil)
				}
			case "wrong-target":
				other := h.newPublisher(repository.NostrPublishTargetControlPlane)
				h.controller.PublishRelease = func(ctx context.Context, event nostr.Event) error {
					return other.PublishBeforeCommit(ctx, event, "llm-release", nil)
				}
			case "quorum":
				h.relays[1].reject.Store(true)
			}
			require.Error(t, h.controller.HandleLLMIntent(t.Context(), h.releaseIntent))
			event := h.releaseEvent(t)
			proof, found, err := h.outbox.GetDeliveryProof(event.ID)
			require.NoError(t, err)
			if failure == "wrong-target" {
				require.True(t, found)
				require.True(t, proof.ValidFor(event, repository.NostrPublishTargetControlPlane))
				require.False(t, proof.ValidFor(event, repository.NostrPublishTargetDefault))
			} else {
				require.False(t, found)
			}
			entry, queued, err := h.outbox.Get(event.ID)
			require.NoError(t, err)
			if failure == "unACKed" {
				require.True(t, queued)
				require.Equal(t, localstore.OutboxPending, entry.State)
				require.False(t, entry.Delivered)
			}
			if failure == "missing" || failure == "quorum" {
				require.False(t, queued)
			}
			// The retained, real service-signed admission event (or a relay copy after
			// partial ACK) can enter local history. Its presence cannot create proof.
			_, err = h.store.SaveEvent(event)
			require.NoError(t, err)
			source := h.controller.source(nostr.ZeroID, nostr.ZeroID, uuid.Nil, h.route, h.release, h.env, false)
			_, _, err = source.release(t.Context(), h.release)
			require.ErrorIs(t, err, ErrFreshDecisionRequired)
			h.gateway.mu.Lock()
			defer h.gateway.mu.Unlock()
			require.Zero(t, h.gateway.writes)
		})
	}
}

func TestCanonicalLLMDefaultPublisherRejectsUnprovenAcceptance(t *testing.T) {
	for _, failure := range []string{"missing", "unACKed", "wrong-target", "quorum", "wrong-event", "wrong-author"} {
		t.Run(failure, func(t *testing.T) {
			h := newDefaultLLMHarness(t)
			require.NoError(t, h.controller.HandleLLMIntent(t.Context(), h.releaseIntent))
			request := h.deploy(t)
			status := h.status(t, request)
			switch failure {
			case "missing":
			case "unACKed":
				require.NoError(t, h.publisher.Enqueue(t.Context(), status, "intent-status", nil))
			case "wrong-target":
				require.NoError(t, h.newPublisher(repository.NostrPublishTargetControlPlane).PublishBeforeCommit(t.Context(), status, "intent-status", nil))
			case "quorum":
				h.relays[1].reject.Store(true)
				require.Error(t, h.publisher.PublishBeforeCommit(t.Context(), status, "intent-status", nil))
			case "wrong-event":
				for i := range status.Tags {
					if status.Tags[i][0] == "e" {
						status.Tags[i][1] = h.releaseIntent.Event.ID.Hex()
					}
				}
				require.NoError(t, status.Sign(h.serviceKey))
				require.NoError(t, h.publisher.PublishBeforeCommit(t.Context(), status, "intent-status", nil))
			case "wrong-author":
				require.NoError(t, status.Sign(nostr.Generate()))
				require.NoError(t, h.publisher.PublishBeforeCommit(t.Context(), status, "intent-status", nil))
			}
			if failure != "missing" {
				_, err := h.store.SaveEvent(status)
				require.NoError(t, err)
			}
			require.ErrorIs(t, h.source(request).accepted(t.Context(), request), errAcceptanceProofPending)
			_, err := h.source(request).LoadAutoApplySnapshot(t.Context(), h.route, h.env)
			require.ErrorIs(t, err, errAcceptanceProofPending)
			require.NoError(t, h.controller.reconcilePending(t.Context()))
			receipt, err := h.controller.executor(nil, nil).readReceipt(uuid.MustParse(request.IntentID))
			require.NoError(t, err)
			require.Nil(t, receipt)
			h.gateway.mu.Lock()
			defer h.gateway.mu.Unlock()
			require.Zero(t, h.gateway.writes)
		})
	}
}
