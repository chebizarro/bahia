package notifications

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	adapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func retentionHeads(t *testing.T, store *localstore.Store) map[string]string {
	t.Helper()
	heads := map[string]string{}
	for ev := range store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(kinds.CASControlState)}}) {
		require.True(t, ev.CheckID())
		require.True(t, ev.VerifySignature())
		for _, tag := range ev.Tags {
			if len(tag) > 1 && tag[0] == "d" {
				heads[tag[1]] = ev.ID.Hex()
			}
		}
	}
	return heads
}

func requireRetainedAttempts(t *testing.T, repo *adapter.CanonicalNotificationRepository, ch uuid.UUID, accepted []domain.NotificationLog) {
	t.Helper()
	logs, err := repo.ListLogsByChannel(t.Context(), ch, adapter.NotificationLogWindowLimit)
	require.NoError(t, err)
	byID := map[uuid.UUID]domain.NotificationLog{}
	for _, log := range logs {
		byID[log.ID] = log
	}
	for _, expected := range accepted {
		got, ok := byID[expected.ID]
		require.True(t, ok, "accepted unresolved ID %s was erased", expected.ID)
		require.Equal(t, expected.Payload, got.Payload)
		require.Equal(t, expected.Status, got.Status)
		require.Equal(t, expected.Attempts, got.Attempts)
	}
}

func TestCanonicalNotificationActiveRetentionHTTPBarriers(t *testing.T) {
	for _, pressure := range []string{"count", "bytes", "encoded"} {
		t.Run(pressure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "events.bolt")
			store, err := localstore.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			key := nostr.Generate()
			// Real local signing, OCK encryption and durable bbolt writes have no relay
			// rate limiter. Every prefill must succeed; refusal must name retention.
			repo, _, _ := canonicalNotificationFixture(t, store, key)
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			t.Cleanup(server.Close)
			t.Cleanup(unblock)
			ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "retention", ChannelType: domain.ChannelTypeWebhook, Enabled: true, Config: map[string]any{"url": server.URL}}
			require.NoError(t, repo.CreateChannel(ctx, ch))
			d := NewDispatcher(repo, zap.NewNop())
			sender := NewWebhookSender()
			sender.client.Timeout = 30 * time.Second
			d.RegisterSender(domain.ChannelTypeWebhook, sender)
			payload := map[string]any{"message": "in-flight"}
			seedCount, seedBytes := adapter.NotificationLogWindowLimit-1, 32
			if pressure == "bytes" {
				payload["message"] = strings.Repeat("i", 16000)
				seedCount, seedBytes = 1, 16000
			}
			if pressure == "encoded" {
				payload["message"] = strings.Repeat("i", 24000)
				seedCount, seedBytes = 1, 128
			}
			finished := make(chan error, 1)
			go func() { finished <- d.DispatchToChannel(ctx, ch, "test", payload) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("webhook did not reach its barrier")
			}
			logs, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
			require.NoError(t, err)
			require.Len(t, logs, 1)
			inFlight := logs[0]
			require.Equal(t, domain.NotificationStatusPending, inFlight.Status)
			accepted := []domain.NotificationLog{inFlight}
			for i := 0; i < seedCount; i++ {
				status := domain.NotificationStatusPending
				if i%2 == 1 {
					status = domain.NotificationStatusRetrying
				}
				log := domain.NotificationLog{ID: uuid.New(), ChannelID: ch.ID, EventType: "test", Status: status, Attempts: 1, CreatedAt: inFlight.CreatedAt.Add(time.Duration(i+1) * time.Second), Payload: map[string]any{"body": strings.Repeat("a", seedBytes)}}
				require.NoError(t, repo.CreateLog(ctx, &log), "prefill must not hit rate or capacity limits")
				accepted = append(accepted, log)
			}
			requireRetainedAttempts(t, repo, ch.ID, accepted)
			before := retentionHeads(t, store)
			rejectedPayload := map[string]any{"message": "backpressure"}
			if pressure == "bytes" {
				rejectedPayload["message"] = strings.Repeat("n", 31000)
			}
			if pressure == "encoded" {
				rejectedPayload["message"] = strings.Repeat("n", 25000)
			}
			err = d.DispatchToChannel(ctx, ch, "test", rejectedPayload)
			retained, readErr := repo.ListLogsByChannel(ctx, ch.ID, 50)
			require.NoError(t, readErr)
			present := map[uuid.UUID]bool{}
			for _, log := range retained {
				present[log.ID] = true
			}
			missing := 0
			for _, log := range accepted {
				if !present[log.ID] {
					missing++
				}
			}
			t.Logf("pressure=%s admission_error=%v HTTP_requests=%d accepted_unresolved_missing=%d", pressure, err, requests.Load(), missing)
			require.ErrorContains(t, err, "retention")
			require.EqualValues(t, 1, requests.Load(), "refused admission must not contact HTTP")
			require.Equal(t, before, retentionHeads(t, store), "rejected admission changed canonical heads")
			requireRetainedAttempts(t, repo, ch.ID, accepted)
			err = repo.DeleteChannel(ctx, ch.ID)
			require.ErrorContains(t, err, "unresolved")
			require.Equal(t, before, retentionHeads(t, store), "deletion orphaned an unresolved effect")
			// Completing the oldest in-flight target must retain its terminal result,
			// even though all other accepted attempts are newer.
			unblock()
			select {
			case err = <-finished:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("delivery did not finalize")
			}
			logs, err = repo.ListLogsByChannel(ctx, ch.ID, 50)
			require.NoError(t, err)
			targetFound := false
			for _, log := range logs {
				if log.ID == inFlight.ID {
					targetFound = log.Status == domain.NotificationStatusSent
				}
			}
			require.True(t, targetFound, "finalized mutation target was trimmed")
			requireRetainedAttempts(t, repo, ch.ID, accepted[1:])
			// The actual completion reclaims count/bytes, permitting another HTTP effect
			// without sacrificing any remaining pending/retrying attempt.
			require.NoError(t, d.DispatchToChannel(ctx, ch, "test", rejectedPayload))
			require.EqualValues(t, 2, requests.Load())
			requireRetainedAttempts(t, repo, ch.ID, accepted[1:])
			require.NoError(t, store.Close())
			store, err = localstore.Open(path)
			require.NoError(t, err)
			reopened, _, _ := canonicalNotificationFixture(t, store, key)
			requireRetainedAttempts(t, reopened, ch.ID, accepted[1:])
			before = retentionHeads(t, store)
			require.ErrorContains(t, reopened.DeleteChannel(ctx, ch.ID), "unresolved")
			require.Equal(t, before, retentionHeads(t, store))
		})
	}
}

func TestCanonicalNotificationUpdateTargetCannotBeTrimmed(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "events.bolt")
	store, err := localstore.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	key := nostr.Generate()
	repo, _, _ := canonicalNotificationFixture(t, store, key)
	ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "updates", ChannelType: domain.ChannelTypeWebhook, Enabled: true}
	require.NoError(t, repo.CreateChannel(ctx, ch))
	old := domain.NotificationLog{ID: uuid.New(), ChannelID: ch.ID, EventType: "test", Status: domain.NotificationStatusRetrying, Attempts: 1, CreatedAt: time.Now().UTC(), Payload: map[string]any{"body": strings.Repeat("o", 24000)}}
	newer := domain.NotificationLog{ID: uuid.New(), ChannelID: ch.ID, EventType: "test", Status: domain.NotificationStatusPending, Attempts: 1, CreatedAt: old.CreatedAt.Add(time.Second), Payload: map[string]any{"body": strings.Repeat("n", 24000)}}
	require.NoError(t, repo.CreateLog(ctx, &old))
	require.NoError(t, repo.CreateLog(ctx, &newer))
	before := retentionHeads(t, store)
	oversized := old
	oversized.Payload = map[string]any{"body": strings.Repeat("o", 40000)}
	updateErr := repo.UpdateLog(ctx, &oversized)
	retained, readErr := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, readErr)
	targetPresent := false
	for _, log := range retained {
		if log.ID == old.ID {
			targetPresent = true
		}
	}
	t.Logf("oversized_update_error=%v accepted_target_present=%t", updateErr, targetPresent)
	require.ErrorContains(t, updateErr, "retention")
	require.Equal(t, before, retentionHeads(t, store))
	requireRetainedAttempts(t, repo, ch.ID, []domain.NotificationLog{old, newer})
	// A fitting update of the oldest target is durable and remains addressable.
	old.Attempts++
	require.NoError(t, repo.UpdateLog(ctx, &old))
	requireRetainedAttempts(t, repo, ch.ID, []domain.NotificationLog{old, newer})
	require.NoError(t, store.Close())
	store, err = localstore.Open(path)
	require.NoError(t, err)
	repo, _, _ = canonicalNotificationFixture(t, store, key)
	requireRetainedAttempts(t, repo, ch.ID, []domain.NotificationLog{old, newer})
}

func TestCanonicalNotificationDeleteCannotOrphanHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	repo, _, _ := canonicalNotificationFixture(t, store, nostr.Generate())
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	ch := &domain.NotificationChannel{ID: uuid.New(), OrgID: uuid.New(), Name: "inflight-delete", ChannelType: domain.ChannelTypeWebhook, Enabled: true, Config: map[string]any{"url": server.URL}}
	require.NoError(t, repo.CreateChannel(ctx, ch))
	d := NewDispatcher(repo, zap.NewNop())
	sender := NewWebhookSender()
	sender.client.Timeout = 30 * time.Second
	d.RegisterSender(domain.ChannelTypeWebhook, sender)
	done := make(chan error, 1)
	go func() { done <- d.DispatchToChannel(ctx, ch, "test", map[string]any{"message": "accepted effect"}) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("HTTP did not reach barrier")
	}
	before := retentionHeads(t, store)
	deleteErr := repo.DeleteChannel(ctx, ch.ID)
	remaining, readErr := repo.GetChannelByID(ctx, ch.ID)
	require.NoError(t, readErr)
	t.Logf("inflight_delete_error=%v channel_present=%t heads_unchanged=%t", deleteErr, remaining != nil, len(before) == len(retentionHeads(t, store)) && before[ch.ID.String()] == retentionHeads(t, store)[ch.ID.String()])
	require.ErrorContains(t, deleteErr, "unresolved")
	require.Equal(t, before, retentionHeads(t, store))
	unblock()
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("HTTP did not finalize")
	}
	logs, err := repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, domain.NotificationStatusSent, logs[0].Status)
	require.NoError(t, repo.DeleteChannel(ctx, ch.ID))
	deleted, err := repo.GetChannelByID(ctx, ch.ID)
	require.NoError(t, err)
	require.Nil(t, deleted)
	logs, err = repo.ListLogsByChannel(ctx, ch.ID, 50)
	require.NoError(t, err)
	require.Empty(t, logs)
}
