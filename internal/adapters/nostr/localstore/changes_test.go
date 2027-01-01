package localstore

import (
	"encoding/json"
	"fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestControlChangeWakesAfterCommitAndUnsubscribes(t *testing.T) {
	outbox, err := OpenOutbox(t.TempDir() + "/outbox.bolt")
	require.NoError(t, err)
	defer func() { require.NoError(t, outbox.Close()) }()
	count := 0
	unsubscribe := outbox.SubscribeChanges(func(change Change) {
		count++
		raw, err := outbox.GetControlRecord(change.Family, change.Key)
		require.NoError(t, err)
		require.JSONEq(t, `{"value":1}`, string(raw))
	})
	_, err = outbox.UpdateControlRecord("admission", "id", func([]byte) ([]byte, error) { return []byte(`{"value":1}`), nil })
	require.NoError(t, err)
	require.Equal(t, 1, count)
	_, err = outbox.UpdateControlRecord("admission", "id", func(raw []byte) ([]byte, error) { return raw, nil })
	require.NoError(t, err)
	require.Equal(t, 1, count)
	unsubscribe()
	_, err = outbox.UpdateControlRecord("admission", "id", func([]byte) ([]byte, error) { return []byte(`{"value":2}`), nil })
	require.NoError(t, err)
	require.Equal(t, 1, count)
}
func TestStoreChangeIsDurableAndDuplicateFree(t *testing.T) {
	store, err := Open(t.TempDir() + "/events.bolt")
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	event := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "local change"}
	require.NoError(t, event.Sign(nostr.Generate()))
	calls := 0
	stop := store.SubscribeChanges(func(change Change) {
		calls++
		require.NotNil(t, change.Event)
		raw, _ := json.Marshal(change.Event)
		require.NotEmpty(t, raw)
		found := false
		for stored := range store.QueryEvents(nostr.Filter{IDs: []nostr.ID{event.ID}}) {
			found = stored.ID == event.ID
		}
		require.True(t, found, "callback sees committed data and can read without deadlock")
	})
	defer stop()
	_, err = store.SaveEvent(event)
	require.NoError(t, err)
	_, err = store.SaveEvent(event)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

func TestOutboxChangeIgnoresPartialRoundsAndWakesOnState(t *testing.T) {
	outbox, err := OpenOutbox(t.TempDir() + "/outbox.bolt")
	require.NoError(t, err)
	defer func() { require.NoError(t, outbox.Close()) }()
	event := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "delivery progress"}
	require.NoError(t, event.Sign(nostr.Generate()))
	_, err = outbox.Enqueue(OutboxEntry{Event: event, Target: "target"})
	require.NoError(t, err)
	calls := 0
	stop := outbox.SubscribeChanges(func(Change) { calls++ })
	defer stop()
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "target", Rounds: 1, State: OutboxPending, Relays: map[string]RelayDelivery{"relay": {Accepted: true}}})
	require.NoError(t, err)
	require.Zero(t, calls, "partial delivery progress must not drive another controller publication attempt")
	_, err = outbox.CommitPublisherRound(event.ID, OutboxRound{Target: "target", Rounds: 2, State: OutboxFailed})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	_, err = outbox.Retry(event.ID)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

func TestLifecycleIntegrityClassificationIsNotOperationalFailure(t *testing.T) {
	outbox, err := OpenOutbox(t.TempDir() + "/outbox.bolt")
	require.NoError(t, err)
	defer func() { require.NoError(t, outbox.Close()) }()
	_, err = outbox.AdmitLifecycleCheckpoint("unregistered", "invalid", nostr.Event{}, nostr.PubKey{}, "target")
	require.ErrorIs(t, err, ErrDeliveryIntegrity)
}
