package notifications

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	adapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/test/testkit/systemkeys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCanonicalNotificationRejectedReplacementRetainsInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	var rejectWindow atomic.Bool
	rejected := make(chan nostr.Event, 1)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/nostr+json" {
			w.Header().Set("Content-Type", "application/nostr+json")
			_, _ = w.Write([]byte(`{"name":"notification-retention","supported_nips":[1,11]}`))
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame []json.RawMessage
			if json.Unmarshal(msg, &frame) != nil || len(frame) != 2 || string(frame[0]) != `"EVENT"` {
				t.Error("relay received an unexpected frame")
				return
			}
			var ev nostr.Event
			if err := json.Unmarshal(frame[1], &ev); err != nil || !ev.CheckID() || !ev.VerifySignature() {
				t.Error("relay received an invalid signed event")
				return
			}
			accepted, reason := true, ""
			for _, tag := range ev.Tags {
				if len(tag) > 1 && tag[0] == "t" && tag[1] == kinds.CPStateTopicNotificationLog && rejectWindow.Load() {
					accepted, reason = false, "blocked: notification replacement rejected"
				}
			}
			ack, err := json.Marshal([]any{"OK", ev.ID.Hex(), accepted, reason})
			if err != nil || conn.Write(ctx, websocket.MessageText, ack) != nil {
				return
			}
			if !accepted {
				rejected <- ev
			}
		}
	}))
	t.Cleanup(relay.Close)
	relayURL := "ws" + strings.TrimPrefix(relay.URL, "http")

	dir := t.TempDir()
	store, err := localstore.Open(filepath.Join(dir, "events.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	outbox, err := localstore.OpenOutbox(filepath.Join(dir, "outbox.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, outbox.Close()) })
	// Isolate every admission lane and wire budget: rejection must come from
	// the relay's permanent OK=false, not from a default rate/burst limit.
	generous := nostrout.PurposeBudget{RatePerMinute: 60_000, Burst: 10_000}
	admission := nostrout.New(nostrout.Config{
		Aggregate: generous,
		PurposeBudgets: map[nostrout.Purpose]nostrout.PurposeBudget{
			nostrout.PurposePriority: generous, nostrout.PurposeState: generous,
			nostrout.PurposeGeneral: generous, nostrout.PurposeBulk: generous,
			nostrout.PurposeSigner: generous,
		},
		RelayWire: generous, RelayWirePriority: generous,
	})
	pool := adapter.NewRelayPool([]string{relayURL}, zap.NewNop(), adapter.WithOutboundAdmission(admission))
	t.Cleanup(pool.Close)
	key := nostr.Generate()
	signer, err := nostrutil.NewLocalKeyer(key.Hex())
	require.NoError(t, err)
	cfg := config.NostrConfig{PublishEnabled: true, PublishQuorum: 1}
	publisher := adapter.NewPublisher(cfg, pool, nil, zap.NewNop(),
		adapter.WithPublisherSigner(signer), adapter.WithLocalOutbox(outbox, store),
		adapter.WithPublishTarget(repository.NostrPublishTargetControlPlane))
	history := adapter.NewLocalEventRepository(store, nil).Authored(key.Public().Hex())
	projector := adapter.NewProjector(cfg, nil, publisher, history, zap.NewNop(),
		adapter.WithProjectorSigner(signer, key.Public().Hex()),
		adapter.WithConfidentialStateHashKeys(systemkeys.Keyring(secretstore.PurposeConfidentialDedupe, 0x73)))
	publisher.OnDeliveryAbandoned(projector.ForgetAbandonedProjection)
	manager := controlplane.NewOCKManager(controlplane.OCKManagerConfig{
		Signer: signer, ServicePubkey: key.Public().Hex(), Publisher: projector,
		History: adapter.NewProjectorOCKEnvelopeHistory(history),
	})
	crypto := controlplane.NewConfidentialEncryptor(manager, zap.NewNop())
	repo := adapter.NewCanonicalNotificationRepository(adapter.NewF74bCanonicalPublisher(projector, crypto))

	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var requests atomic.Int32
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(webhook.Close)
	t.Cleanup(unblock)
	ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "relay-retention", ChannelType: domain.ChannelTypeWebhook, Enabled: true, Config: map[string]any{"url": webhook.URL}}
	require.NoError(t, repo.CreateChannel(ctx, ch))
	d := NewDispatcher(repo, zap.NewNop())
	sender := NewWebhookSender()
	sender.client.Timeout = 30 * time.Second
	d.RegisterSender(domain.ChannelTypeWebhook, sender)
	payloadA := map[string]any{"message": "accepted attempt A"}
	finished := make(chan error, 1)
	go func() { finished <- d.DispatchToChannel(ctx, ch, "test", payloadA) }()
	finishedRead := false
	t.Cleanup(func() {
		unblock()
		if !finishedRead {
			select {
			case <-finished:
			case <-ctx.Done():
				t.Error("dispatcher did not finish after releasing HTTP")
			}
		}
	})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("accepted attempt A did not reach HTTP")
	}
	logs, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	attemptA := logs[0]
	require.Equal(t, domain.NotificationStatusPending, attemptA.Status)
	before := retentionHeads(t, store)
	coordinate := "notification:log:" + ch.ID.String()
	headA, err := nostr.IDFromHex(before[coordinate])
	require.NoError(t, err)
	entryA, found, err := outbox.Get(headA)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, entryA.Delivered)
	require.True(t, entryA.Relays[relayURL].Accepted, "A must have a real relay OK=true")

	rejectWindow.Store(true)
	err = d.DispatchToChannel(ctx, ch, "test", map[string]any{"message": "rejected attempt B"})
	require.ErrorIs(t, err, adapter.ErrPublishAbandoned)
	var rejectedB nostr.Event
	select {
	case rejectedB = <-rejected:
	case <-ctx.Done():
		t.Fatal("relay did not reject replacement B")
	}
	entryB, found, err := outbox.Get(rejectedB.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, entryB.Delivered)
	require.Equal(t, localstore.OutboxFailed, entryB.State)
	require.Contains(t, entryB.Relays[relayURL].Rejected, "blocked:")
	assert.EqualValues(t, 1, requests.Load(), "rejected B must not start HTTP")
	retained, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	t.Logf("relay_rejected_B=%s HTTP_requests=%d retained_attempts=%d prior_head_preserved=%t", rejectedB.ID.Hex(), requests.Load(), len(retained), before[coordinate] == retentionHeads(t, store)[coordinate])
	assert.Equal(t, []domain.NotificationLog{attemptA}, retained, "rejected B must leave accepted A and its payload visible")
	assert.Equal(t, before, retentionHeads(t, store), "rejected B must preserve the prior canonical heads")
	rejectWindow.Store(false)
	err = repo.DeleteChannel(ctx, ch.ID)
	assert.ErrorContains(t, err, "unresolved", "in-flight A must still hold deletion after B was rejected")
	assert.Equal(t, before, retentionHeads(t, store), "refused deletion must preserve A")
	unblock()
	select {
	case err = <-finished:
		finishedRead = true
		assert.NoError(t, err, "accepted A must still finalize after rejected B")
	case <-ctx.Done():
		t.Fatal("accepted A did not finalize")
	}
	completed, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	if assert.Len(t, completed, 1) {
		assert.Equal(t, attemptA.ID, completed[0].ID)
		assert.Equal(t, domain.NotificationStatusSent, completed[0].Status)
		assert.Equal(t, payloadA, completed[0].Payload)
	}
	assert.EqualValues(t, 1, requests.Load())
	require.NoError(t, repo.DeleteChannel(ctx, ch.ID), "terminal A releases the deletion hold")
}
