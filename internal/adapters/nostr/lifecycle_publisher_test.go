package nostr

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	gonostr "fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/stretchr/testify/require"
)

func stageLifecyclePublisherReceipt(t *testing.T, outbox *localstore.Outbox, key gonostr.SecretKey, target string) (gonostr.Event, string) {
	t.Helper()
	id, decision := uuid.NewString(), gonostr.Generate().Public().Hex()
	snapshot, err := json.Marshal(map[string]string{"intent_id": id, "decision_event_id": decision, "decision_actor": key.Public().Hex()})
	require.NoError(t, err)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(snapshot))
	content, err := json.Marshal(map[string]any{"intent_id": id, "decision_event_id": decision, "snapshot_hash": digest, "phase": "terminal", "sequence": 4})
	require.NoError(t, err)
	event := gonostr.Event{Kind: 30315, CreatedAt: gonostr.Now(), Tags: gonostr.Tags{
		{"d", "intent-status:" + key.Public().Hex() + ":auto-apply:" + id}, {"p", key.Public().Hex()}, {"e", decision},
		{"intent_id", id}, {"status", "success"}, {"domain", "intent"}, {"t", "intent-status"},
	}, Content: string(content)}
	require.NoError(t, event.Sign(key))
	raw, err := json.Marshal(map[string]any{"snapshot": json.RawMessage(snapshot), "digest": digest, "phase": "terminal", "sequence": 4,
		"checkpoint": event, "delivery_target": target})
	require.NoError(t, err)
	_, err = outbox.UpdateControlRecord("canonical-auto-apply-v1", id, func([]byte) ([]byte, error) { return raw, nil })
	require.NoError(t, err)
	return event, id
}

func TestLifecyclePublisherProofRequiresRealQuorumOKAndSurvivesRestart(t *testing.T) {
	a := startSyncTestRelay(t, syncTestRelayOptions{})
	b := startSyncTestRelay(t, syncTestRelayOptions{})
	var ready atomic.Bool
	b.relay.OnEvent = func(context.Context, gonostr.Event) (bool, string) {
		if !ready.Load() {
			return true, "error: temporarily unavailable"
		}
		return false, ""
	}
	pool := newSyncTestPool(a, b)
	defer pool.Close()
	key := gonostr.Generate()
	dir := t.TempDir()
	h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 2)
	event, id := stageLifecyclePublisherReceipt(t, h.outbox, key, h.pub.Target())
	_, err := h.outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), h.pub.Target())
	require.NoError(t, err)
	_, err = h.pub.PublishPresignedEvent(t.Context(), event, "auto-apply-status")
	require.ErrorIs(t, err, ErrPublishIncomplete)
	_, found, err := h.outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.False(t, found, "one relay OK is not a two-relay lifecycle proof")
	entry := h.entry(t, event.ID)
	require.Equal(t, 1, entry.Rounds)
	require.True(t, entry.Relays[a.url].Accepted)
	h.close()
	ready.Store(true)
	restarted := newLocalOutboxHarness(t, dir, pool, key.Hex(), 2)
	_, err = restarted.pub.PublishPresignedEvent(t.Context(), event, "auto-apply-status")
	require.NoError(t, err)
	proof, found, err := restarted.outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, proof.Lifecycle)
	require.Equal(t, id, proof.Lifecycle.ReceiptKey)
	require.True(t, proof.ValidFor(event, restarted.pub.Target()))
	require.False(t, proof.ValidFor(event, "unrelated-pool"))
	require.Equal(t, 2, restarted.entry(t, event.ID).Rounds)
	round := receive(t, restarted.rounds, "restart relay round")
	require.Equal(t, []string{b.url}, round.targets, "inline replay restores accepted relay A")
}

func TestLifecyclePublisherAllRejectionsStayFailedUntilExplicitRetry(t *testing.T) {
	a := startSyncTestRelay(t, syncTestRelayOptions{})
	b := startSyncTestRelay(t, syncTestRelayOptions{})
	var allow atomic.Bool
	reject := func(context.Context, gonostr.Event) (bool, string) {
		if allow.Load() {
			return false, ""
		}
		return true, "blocked: service not authorized"
	}
	a.relay.OnEvent, b.relay.OnEvent = reject, reject
	pool := newSyncTestPool(a, b)
	defer pool.Close()
	key := gonostr.Generate()
	h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 2)
	event, id := stageLifecyclePublisherReceipt(t, h.outbox, key, h.pub.Target())
	_, err := h.outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), h.pub.Target())
	require.NoError(t, err)
	_, err = h.pub.PublishPresignedEvent(t.Context(), event, "auto-apply-status")
	require.ErrorIs(t, err, ErrPublishAbandoned)
	receive(t, h.rounds, "all relays rejected")
	allow.Store(true)
	_, err = h.pub.PublishPresignedEvent(t.Context(), event, "auto-apply-status")
	require.ErrorIs(t, err, ErrPublishAbandoned)
	select {
	case <-h.rounds:
		t.Fatal("failed replay contacted a relay")
	default:
	}
	_, found, err := h.outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.False(t, found)
	_, err = h.outbox.Retry(event.ID)
	require.NoError(t, err)
	_, err = h.pub.PublishPresignedEvent(t.Context(), event, "auto-apply-status")
	require.NoError(t, err)
	proof, found, err := h.outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, proof.ValidFor(event, h.pub.Target()))
}
