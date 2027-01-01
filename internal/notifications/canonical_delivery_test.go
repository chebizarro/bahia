package notifications

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	adapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/test/testkit/systemkeys"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type notificationStateSink struct {
	store     *localstore.Store
	fail      bool
	committed chan nostr.Event
}

func (s *notificationStateSink) PublishProjection(_ context.Context, ev nostr.Event, _ string, _ *uuid.UUID) error {
	if s.fail {
		return errors.New("canonical persistence unavailable")
	}
	_, err := s.store.SaveEvent(ev)
	if err == nil && s.committed != nil {
		for _, tag := range ev.Tags {
			if len(tag) > 1 && tag[0] == "t" && tag[1] == kinds.CPStateTopicNotificationLog {
				s.committed <- ev
				break
			}
		}
	}
	return err
}

type notificationEventBus struct{ handler events.ErrorHandler }

func (b *notificationEventBus) Publish(ctx context.Context, e events.Event) { _ = b.handler(ctx, e) }
func (b *notificationEventBus) Subscribe(_ events.EventType, _ events.Handler) {
	panic("error-aware subscription required")
}
func (b *notificationEventBus) SubscribeWithError(typ events.EventType, h events.ErrorHandler) {
	if typ == events.EventReconcileCompleted {
		b.handler = h
	}
}

func canonicalNotificationFixture(t *testing.T, store *localstore.Store, sk nostr.SecretKey, opts ...adapter.ProjectorOption) (*adapter.CanonicalNotificationRepository, *notificationStateSink, *controlplane.ConfidentialEncryptor) {
	t.Helper()
	signer, err := nostrutil.NewLocalKeyer(sk.Hex())
	require.NoError(t, err)
	history := adapter.NewLocalEventRepository(store, nil).Authored(sk.Public().Hex())
	sink := &notificationStateSink{store: store}
	options := append([]adapter.ProjectorOption{adapter.WithProjectorSigner(signer, sk.Public().Hex()), adapter.WithConfidentialStateHashKeys(systemkeys.Keyring(secretstore.PurposeConfidentialDedupe, 0x73))}, opts...)
	projector := adapter.NewProjector(config.NostrConfig{PublishEnabled: true}, nil, sink, history, zap.NewNop(), options...)
	manager := controlplane.NewOCKManager(controlplane.OCKManagerConfig{Signer: signer, ServicePubkey: sk.Public().Hex(), Publisher: projector, History: adapter.NewProjectorOCKEnvelopeHistory(history)})
	crypto := controlplane.NewConfidentialEncryptor(manager, zap.NewNop())
	return adapter.NewCanonicalNotificationRepository(adapter.NewF74bCanonicalPublisher(projector, crypto)), sink, crypto
}

func TestCanonicalNotificationStartupEventUnavailable(t *testing.T) {
	repo := adapter.NewCanonicalNotificationRepository(adapter.NewF74bCanonicalPublisher(nil, nil))
	dispatcher := NewDispatcher(repo, zap.NewNop())
	bus := &notificationEventBus{}
	dispatcher.SetupSubscriptions(bus)
	require.NotNil(t, bus.handler)
	require.NotPanics(t, func() {
		require.ErrorContains(t, bus.handler(context.Background(), events.Event{Type: events.EventReconcileCompleted}), "unavailable")
	})
}

func TestCanonicalNotificationDBLessWebhookAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "events.bolt")
	store, err := localstore.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	sk := nostr.Generate()
	repo, _, crypto := canonicalNotificationFixture(t, store, sk)
	const secret = "webhook-signing-credential"
	var received atomic.Int32
	var fail atomic.Bool
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Error(readErr)
			w.WriteHeader(400)
			return
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		if r.Header.Get("X-Bahia-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("invalid webhook signature")
		}
		if !strings.Contains(string(body), string(events.EventReconcileCompleted)) || strings.Contains(string(body), secret) {
			t.Error("unexpected webhook payload")
		}
		received.Add(1)
		if fail.Load() {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(secret))
			return
		}
		w.WriteHeader(204)
	}))
	defer webhook.Close()
	ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "alerts", ChannelType: domain.ChannelTypeWebhook, Enabled: true, Config: map[string]any{"url": webhook.URL + "/private-token", "secret": secret}, EventFilter: map[string]any{"type": string(events.EventReconcileCompleted)}}
	// Provision through the real intent handler, then rebuild the dispatcher and
	// repository so only retained signed/encrypted state can authorize delivery.
	owners, err := controlplane.NewLocalNotificationOwnershipReader(store, crypto, sk.Public().Hex())
	require.NoError(t, err)
	handler := controlplane.NewNotificationIntentHandler(controlplane.NotificationIntentHandlerConfig{Registry: repo, Owners: owners})
	require.NoError(t, handler.HandleIntent(ctx, &controlplane.Intent{Op: "create", Coordinate: ch.ID.String(), OrgID: ch.OrgID, Content: controlplane.BuildNotificationIntentContent(ch)}))
	require.NoError(t, store.Close())
	store, err = localstore.Open(path)
	require.NoError(t, err)
	repo, sink, _ := canonicalNotificationFixture(t, store, sk)
	core, diagnostics := observer.New(zap.DebugLevel)
	dispatcher := NewDispatcher(repo, zap.New(core))
	dispatcher.RegisterSender(domain.ChannelTypeWebhook, NewWebhookSender())
	bus := &notificationEventBus{}
	dispatcher.SetupSubscriptions(bus)
	event := events.Event{Type: events.EventReconcileCompleted, EntityID: uuid.NewString(), Data: map[string]any{"changed": 1, "detail": strings.Repeat("a", 1024)}}
	sink.committed = make(chan nostr.Event, 8)
	actualBus := events.NewInProcessPublisher(zap.New(core))
	dispatcher.SetupSubscriptions(actualBus)
	deliveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	actualBus.Publish(deliveryCtx, event)
	for range 2 {
		select {
		case <-sink.committed:
		case <-deliveryCtx.Done():
			t.Fatal("canonical event delivery did not commit pending and sent logs")
		}
	}
	require.EqualValues(t, 1, received.Load())
	logs, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, domain.NotificationStatusSent, logs[0].Status)
	fail.Store(true)
	err = bus.handler(ctx, event)
	require.ErrorContains(t, err, "503")
	require.NotContains(t, err.Error(), secret)
	require.NotContains(t, err.Error(), "private-token")
	logs, err = repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	require.Len(t, logs, 2)
	require.Equal(t, domain.NotificationStatusRetrying, logs[0].Status)
	require.NotContains(t, logs[0].LastError, secret)
	require.Equal(t, strings.Repeat("a", 1024), logs[0].Payload["data"].(map[string]any)["detail"], "retry retains the original payload")
	fail.Store(false)
	n, err := dispatcher.RetryFailed(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	sink.fail = true
	before := received.Load()
	require.Error(t, bus.handler(ctx, event))
	require.Equal(t, before, received.Load(), "no webhook without durable pending log")
	for _, entry := range diagnostics.All() {
		require.NotContains(t, entry.ContextMap(), secret)
		for _, value := range entry.ContextMap() {
			if value, ok := value.(string); ok {
				require.NotContains(t, value, secret)
				require.NotContains(t, value, "private-token")
			}
		}
	}
	for ev := range store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(kinds.CASControlState)}}) {
		require.True(t, ev.CheckID())
		require.True(t, ev.VerifySignature())
		raw, e := json.Marshal(ev)
		require.NoError(t, e)
		require.NotContains(t, string(raw), secret)
		require.NotContains(t, string(raw), webhook.URL)
		require.NotContains(t, string(raw), "private-token")
	}
}

func TestCanonicalNotificationMissingDedupeNeverBecomesEmptySuccess(t *testing.T) {
	for _, unready := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "unresolved"}[unready], func(t *testing.T) {
			store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			var keys *secretstore.Keyring
			if unready {
				keys, err = secretstore.NewKeyring(systemkeys.Keyring(secretstore.PurposeConfidentialDedupe, 0x73).Refs(secretstore.PurposeConfidentialDedupe))
				require.NoError(t, err)
			}
			repo, _, _ := canonicalNotificationFixture(t, store, nostr.Generate(), adapter.WithConfidentialStateHashKeys(keys))
			d := NewDispatcher(repo, zap.NewNop())
			require.ErrorContains(t, d.Dispatch(t.Context(), string(events.EventReconcileCompleted), nil), "confidential-dedupe")
			_, err = repo.ListChannels(t.Context(), false)
			require.ErrorContains(t, err, "unavailable")
		})
	}
}

func TestCanonicalNotificationReadsUpdatesAndTombstonesAfterHydration(t *testing.T) {
	store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sk := nostr.Generate()
	repo, _, crypto := canonicalNotificationFixture(t, store, sk)
	d := NewDispatcher(repo, zap.NewNop())
	d.RegisterSender(domain.ChannelTypeWebhook, NewWebhookSender())
	ctx := t.Context()
	require.NoError(t, d.Dispatch(ctx, "test", nil))
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { count.Add(1); w.WriteHeader(204) }))
	defer server.Close()
	ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "late-channel", Enabled: true, ChannelType: domain.ChannelTypeWebhook, Config: map[string]any{"url": server.URL}}
	require.NoError(t, repo.CreateChannel(ctx, ch))
	require.NoError(t, d.Dispatch(ctx, "test", nil))
	require.EqualValues(t, 1, count.Load())
	foreignOrg := uuid.New()
	_, err = repo.GetChannelByIDForOrg(ctx, ch.ID, foreignOrg)
	require.Error(t, err)
	owners, err := controlplane.NewLocalNotificationOwnershipReader(store, crypto, sk.Public().Hex())
	require.NoError(t, err)
	handler := controlplane.NewNotificationIntentHandler(controlplane.NotificationIntentHandlerConfig{Registry: repo, Owners: owners})
	require.ErrorContains(t, handler.HandleIntent(ctx, &controlplane.Intent{Op: "delete", OrgID: foreignOrg, Coordinate: ch.ID.String(), Content: map[string]any{"id": ch.ID.String()}}), "another organization")
	ch.Enabled = false
	require.NoError(t, repo.UpdateChannel(ctx, ch))
	require.NoError(t, d.Dispatch(ctx, "test", nil))
	require.EqualValues(t, 1, count.Load())
	require.NoError(t, repo.DeleteChannel(ctx, ch.ID))
	require.NoError(t, repo.DeleteChannel(ctx, ch.ID), "replayed delete retains its canonical owner")
	require.NoError(t, d.Dispatch(ctx, "test", nil))
	require.EqualValues(t, 1, count.Load())
	logs, err := repo.ListRecentLogs(ctx, 50)
	require.NoError(t, err)
	require.Empty(t, logs)
}

func TestCanonicalNotificationRejectsInvalidSignatureAndIgnoresForeignAuthor(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalid-signature", true: "foreign-author"}[foreign], func(t *testing.T) {
			store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			sk := nostr.Generate()
			repo, _, _ := canonicalNotificationFixture(t, store, sk)
			ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "signed-channel", ChannelType: domain.ChannelTypeWebhook, Enabled: true}
			require.NoError(t, repo.CreateChannel(t.Context(), ch))
			var altered nostr.Event
			for ev := range store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(kinds.CASControlState)}, Tags: nostr.TagMap{"t": {kinds.CPStateTopicNotificationChannelRegistry}}}) {
				altered = ev
			}
			altered.CreatedAt++
			key := sk
			if foreign {
				key = nostr.Generate()
			}
			require.NoError(t, altered.Sign(key))
			if !foreign {
				altered.Sig[0] ^= 1
			}
			_, err = store.SaveEvent(altered)
			require.NoError(t, err)
			channels, err := repo.ListChannels(t.Context(), false)
			if foreign {
				require.NoError(t, err)
				require.Len(t, channels, 1)
				require.Equal(t, ch.ID, channels[0].ID)
			} else {
				require.ErrorContains(t, err, "invalid signed state")
			}
		})
	}
}
