package localstore

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

func retainedLifecycleCheckpoint(t *testing.T, outbox *Outbox, target string) (nostr.Event, nostr.SecretKey, string) {
	t.Helper()
	key := nostr.Generate()
	id := uuid.NewString()
	decision := nostr.Generate().Public().Hex()
	snapshot, err := json.Marshal(map[string]string{"intent_id": id, "decision_event_id": decision, "decision_actor": key.Public().Hex()})
	require.NoError(t, err)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(snapshot))
	content, err := json.Marshal(map[string]any{"intent_id": id, "decision_event_id": decision, "snapshot_hash": digest, "phase": "terminal", "sequence": 4})
	require.NoError(t, err)
	event := signed(t, key, 30315, nostr.Now(), nostr.Tags{
		{"d", "intent-status:" + key.Public().Hex() + ":auto-apply:" + id}, {"p", key.Public().Hex()}, {"e", decision},
		{"intent_id", id}, {"status", "success"}, {"domain", "intent"}, {"t", "intent-status"},
	}, string(content))
	raw, err := json.Marshal(map[string]any{"snapshot": json.RawMessage(snapshot), "digest": digest, "phase": "terminal", "sequence": 4,
		"checkpoint": event, "delivery_target": target})
	require.NoError(t, err)
	if target == "" {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &fields))
		delete(fields, "delivery_target")
		raw, err = json.Marshal(fields)
		require.NoError(t, err)
	}
	_, err = outbox.UpdateControlRecord("canonical-auto-apply-v1", id, func([]byte) ([]byte, error) { return raw, nil })
	require.NoError(t, err)
	return event, key, id
}

func TestLifecycleEligibilityRequiresRetainedExactAuthorizedCheckpoint(t *testing.T) {
	outbox, _ := openTempOutbox(t)
	event, key, id := retainedLifecycleCheckpoint(t, outbox, "service")
	for _, tc := range []struct {
		family, id, target string
		authority          nostr.PubKey
		event              nostr.Event
	}{
		{"arbitrary-family", id, "service", key.Public(), event},
		{"canonical-auto-apply-v1", uuid.NewString(), "service", key.Public(), event},
		{"canonical-auto-apply-v1", id, "operator", key.Public(), event},
		{"canonical-auto-apply-v1", id, "service", nostr.Generate().Public(), event},
	} {
		_, err := outbox.AdmitLifecycleCheckpoint(tc.family, tc.id, tc.event, tc.authority, tc.target)
		require.Error(t, err)
	}
	changed := event
	changed.Content = `{"phase":"terminal"}`
	require.NoError(t, changed.Sign(key))
	_, err := outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, changed, key.Public(), "service")
	require.Error(t, err)
	_, found, err := outbox.Get(event.ID)
	require.NoError(t, err)
	require.False(t, found, "refusals do not partially admit a row")
	entry, err := outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.NoError(t, err)
	require.Equal(t, OutboxPending, entry.State)
	_, found, err = outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.False(t, found, "eligibility is not delivery")
}

func TestLifecycleGenericHistoryCannotMintProofAndUnprovenFinalIsPinned(t *testing.T) {
	outbox, path := openTempOutbox(t)
	event, key, id := retainedLifecycleCheckpoint(t, outbox, "") // pre-target receipt
	_, err := outbox.Enqueue(OutboxEntry{Event: event, Target: "service"})
	require.NoError(t, err)
	policy := DeliveryPolicy{WriteRelays: []string{"wss://a", "wss://b"}, Required: 2}
	accepted := map[string]RelayDelivery{"wss://a": {Accepted: true}, "wss://b": {Accepted: true}}
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "service", Rounds: 1, State: OutboxPublished, Delivered: true,
		Policy: policy, Relays: accepted})
	require.NoError(t, err)
	_, found, err := outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.False(t, found, "generic lifecycle enqueue is not proof eligible")
	entry, err := outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.NoError(t, err)
	require.Equal(t, OutboxPending, entry.State)
	require.False(t, entry.Delivered)
	require.Empty(t, entry.Relays)
	require.Equal(t, 1, entry.Rounds, "migration does not reset the attempt budget")
	_, err = outbox.CommitRound(event.ID, OutboxRound{Target: "service", Delivered: true, Policy: policy, Relays: accepted})
	require.ErrorContains(t, err, "require the publisher path")
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "operator", Delivered: true, Policy: policy, Relays: accepted})
	require.Error(t, err)
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "service", Rounds: 2, State: OutboxFailed})
	require.NoError(t, err)
	n, err := outbox.Prune(time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Zero(t, n)
	_, err = outbox.PurgeEvents(func(nostr.Event) bool { return true })
	require.ErrorContains(t, err, "unproven lifecycle")
	entry, err = outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.NoError(t, err)
	require.Equal(t, OutboxFailed, entry.State, "ordinary repair cannot reopen failed rows")
	_, err = outbox.Retry(event.ID)
	require.NoError(t, err)
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "service", Rounds: 1, State: OutboxPublished,
		Delivered: true, Policy: policy, Relays: accepted})
	require.NoError(t, err)
	proof, found, err := outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, proof.ValidFor(event, "service"))
	require.False(t, proof.ValidFor(event, "operator"))
	require.NotNil(t, proof.Lifecycle)
	require.Equal(t, id, proof.Lifecycle.ReceiptKey)
	proof.Lifecycle.Sequence++
	require.False(t, proof.ValidFor(event, "service"))
	n, err = outbox.Prune(time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoError(t, outbox.Close())
	reopened, err := OpenOutbox(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	entry, err = reopened.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.NoError(t, err)
	require.Equal(t, OutboxPublished, entry.State)
	_, found, err = reopened.Get(event.ID)
	require.NoError(t, err)
	require.False(t, found, "proof-only repair must not recreate a pruned delivery")
	proof, found, err = reopened.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, proof.ValidFor(event, "service"))
}

func TestOutboxAdmissionReturnsDurableStateAndRefusesRoutingConflict(t *testing.T) {
	outbox, _ := openTempOutbox(t)
	event := outboxEvent(t, "immutable")
	entry, inserted, err := outbox.Admit(OutboxEntry{Event: event, Target: "service"})
	require.NoError(t, err)
	require.True(t, inserted)
	_, err = outbox.CommitRound(event.ID, OutboxRound{Rounds: 7, Relays: map[string]RelayDelivery{"wss://a": {Rejected: "blocked: policy"}}})
	require.NoError(t, err)
	stored, inserted, err := outbox.Admit(OutboxEntry{Event: event, Target: "service"})
	require.NoError(t, err)
	require.False(t, inserted)
	require.Equal(t, 7, stored.Rounds)
	require.Equal(t, entry.EnqueuedAt, stored.EnqueuedAt)
	require.Equal(t, "blocked: policy", stored.Relays["wss://a"].Rejected)
	_, _, err = outbox.Admit(OutboxEntry{Event: event, Target: "operator"})
	require.ErrorContains(t, err, "routing conflict")
	changed := event
	changed.Content += "tampered"
	_, _, err = outbox.Admit(OutboxEntry{Event: changed, Target: "service"})
	require.ErrorContains(t, err, "valid signed event")
}

func TestLifecycleWrongTargetProofCannotAuthorizeRepairOrPruning(t *testing.T) {
	outbox, _ := openTempOutbox(t)
	event, key, id := retainedLifecycleCheckpoint(t, outbox, "service")
	_, err := outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.NoError(t, err)
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "service", Rounds: 1, Delivered: true, State: OutboxPublished,
		Policy: DeliveryPolicy{WriteRelays: []string{"wss://a"}, Required: 1}, Relays: map[string]RelayDelivery{"wss://a": {Accepted: true}}})
	require.NoError(t, err)
	proof, found, err := outbox.GetDeliveryProof(event.ID)
	require.NoError(t, err)
	require.True(t, found)
	proof.Target, proof.Lifecycle.Target = "operator", "operator"
	raw, err := json.Marshal(proof)
	require.NoError(t, err)
	require.NoError(t, outbox.shared.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(outboxDeliveryProofsBucket).Put(event.ID[:], raw) }))
	_, err = outbox.AdmitLifecycleCheckpoint("canonical-auto-apply-v1", id, event, key.Public(), "service")
	require.ErrorContains(t, err, "conflicting proof")
	removed, err := outbox.Prune(time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Zero(t, removed, "a proof for another pool cannot unpin the final checkpoint")
}
