package localstore

import (
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
)

func TestPublisherRoundCommitMarkerCannotComeFromAdmission(t *testing.T) {
	outbox, _ := openTempOutbox(t)
	ev := signed(t, nostr.Generate(), 30078, 100, nostr.Tags{{"d", "non-proof-eligible"}}, "output")
	policy := DeliveryPolicy{WriteRelays: []string{"wss://relay.invalid"}, Required: 1}
	outcomes := map[string]RelayDelivery{"wss://relay.invalid": {Accepted: true}}
	proposed := OutboxEntry{Event: ev, Target: "control-plane", Delivered: true, PublisherRoundCommitted: true, Policy: policy, Relays: outcomes, Rounds: 1}
	// The common admission primitive also strips this claim from specialized
	// admission paths, not only the generic Enqueue/Admit API checks.
	other := outboxEvent(t, "admission-cannot-attest-completion")
	admitted, _, err := outbox.admitEntry(OutboxEntry{Event: other, PublisherRoundCommitted: true})
	require.NoError(t, err)
	require.False(t, admitted.PublisherRoundCommitted)

	_, err = outbox.Enqueue(proposed)
	require.Error(t, err)
	_, _, err = outbox.Admit(proposed)
	require.Error(t, err)
	_, err = outbox.EnqueuePublisherDelivery(proposed)
	require.NoError(t, err)
	entry, found, err := outbox.Get(ev.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, entry.PublisherRoundCommitted)
	// Failed receipt transactions cannot turn admission metadata into completion.
	_, err = outbox.CommitPublisherRound(ev.ID, OutboxRound{Target: "wrong-target", Delivered: true, Policy: policy, Relays: outcomes, Rounds: 1, State: OutboxPublished, At: time.Now()})
	require.Error(t, err)
	entry, _, err = outbox.Get(ev.ID)
	require.NoError(t, err)
	require.False(t, entry.PublisherRoundCommitted)
	entry, err = outbox.CommitRound(ev.ID, OutboxRound{Delivered: true, Policy: policy, Relays: outcomes, Rounds: 1})
	require.NoError(t, err)
	require.False(t, entry.PublisherRoundCommitted, "generic bookkeeping cannot attest a publisher round")
	entry, err = outbox.CommitPublisherRound(ev.ID, OutboxRound{Target: "control-plane", Delivered: true, Policy: policy, Relays: outcomes, Rounds: 1, State: OutboxPublished, At: time.Now()})
	require.NoError(t, err)
	require.True(t, entry.PublisherRoundCommitted)
	_, found, err = outbox.GetDeliveryProof(ev.ID)
	require.NoError(t, err)
	require.False(t, found, "local completion marker cannot grant canonical/lifecycle proof eligibility")
}
