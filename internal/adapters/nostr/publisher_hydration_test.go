package nostr

import (
	"context"
	"errors"
	"testing"
	"time"

	gonostr "fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func restartedDeliveryPublisher(t *testing.T, previous *Publisher, relays *scriptedRelays, urls ...string) *Publisher {
	t.Helper()
	p := newKeyedTestPublisher(config.NostrConfig{PrivateKey: gonostr.Generate().Hex(), PublishEnabled: true, PublishQuorum: previous.quorum},
		NewRelayPool(nil, zap.NewNop()), nil, zap.NewNop(), WithLocalOutbox(previous.localOutbox, nil))
	p.publishFn = relays.publish
	p.relayURLs = func() []string { return urls }
	return p
}

func TestInlineReplayHydratesPartialQuorumAndAttemptBudgetAcrossRestart(t *testing.T) {
	relays := newScriptedRelays(map[string][]PublishResult{
		relayA: {{Accepted: true}}, relayB: {{Error: errors.New("connection lost")}, {Accepted: true}},
		relayC: {{Reason: "blocked: policy"}},
	})
	p := newDeliveryTestPublisher(t, nil, relays, 2, relayA, relayB, relayC)
	event := testSignedEvent("restart-inline")
	require.NoError(t, event.Sign(gonostr.Generate()))
	_, err := p.PublishPresignedEvent(t.Context(), *event, "test")
	require.ErrorIs(t, err, ErrPublishIncomplete)
	require.ElementsMatch(t, []string{relayA, relayB, relayC}, relays.nextCall(t))
	first, ok, err := p.localOutbox.Get(event.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, first.Rounds)
	restarted := restartedDeliveryPublisher(t, p, relays, relayA, relayB, relayC)
	_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
	require.NoError(t, err)
	require.Equal(t, []string{relayB}, relays.nextCall(t), "accepted and permanently rejected relays are restored before I/O")
	entry, ok, err := p.localOutbox.Get(event.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 2, entry.Rounds)
	require.Equal(t, localstore.OutboxPublished, entry.State)
	_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
	require.NoError(t, err)
	relays.requireNoPendingCalls(t)
}

func TestInlineReplayFailedRequiresExplicitRetryAndHonorsConsumedBudget(t *testing.T) {
	for _, permanent := range []bool{true, false} {
		t.Run(map[bool]string{true: "all-relays-reject", false: "budget-exhausted"}[permanent], func(t *testing.T) {
			result := PublishResult{Error: errors.New("connection lost")}
			if permanent {
				result = PublishResult{Reason: "invalid: rejected"}
			}
			relays := newScriptedRelays(map[string][]PublishResult{relayA: {result}, relayB: {result}})
			p := newDeliveryTestPublisher(t, nil, relays, 2, relayA, relayB)
			p.maxAttempts = 2
			event := testSignedEvent("failed-inline")
			require.NoError(t, event.Sign(gonostr.Generate()))
			_, err := p.PublishPresignedEvent(t.Context(), *event, "test")
			if permanent {
				require.ErrorIs(t, err, ErrPublishAbandoned)
			} else {
				require.ErrorIs(t, err, ErrPublishIncomplete)
			}
			relays.nextCall(t)
			restarted := restartedDeliveryPublisher(t, p, relays, relayA, relayB)
			restarted.maxAttempts = 2
			if !permanent {
				_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
				require.ErrorIs(t, err, ErrPublishAbandoned)
				relays.nextCall(t)
			}
			_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
			require.ErrorIs(t, err, ErrPublishAbandoned)
			err = restarted.PublishBeforeCommit(t.Context(), *event, "test", nil)
			require.ErrorIs(t, err, ErrPublishAbandoned, "relay-first replay cannot bypass explicit retry either")
			relays.requireNoPendingCalls(t)
			_, err = p.localOutbox.Retry(event.ID)
			require.NoError(t, err)
			relays.mu.Lock()
			relays.responses = map[string][]PublishResult{relayA: {{Accepted: true}}, relayB: {{Accepted: true}}}
			relays.mu.Unlock()
			_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
			require.NoError(t, err)
			require.ElementsMatch(t, []string{relayA, relayB}, relays.nextCall(t))
			entry, ok, err := p.localOutbox.Get(event.ID)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, event.ID, entry.Event.ID)
			require.Equal(t, 1, entry.Rounds)
		})
	}
}

func TestInlineAndRunnerShareEntryInflightGuardAcrossPublishers(t *testing.T) {
	relays := newScriptedRelays(map[string][]PublishResult{relayA: {{Accepted: true}}})
	p := newDeliveryTestPublisher(t, nil, relays, 1, relayA)
	other := restartedDeliveryPublisher(t, p, relays, relayA)
	event := testSignedEvent("contended-entry")
	require.NoError(t, event.Sign(gonostr.Generate()))
	entered, release := make(chan struct{}), make(chan struct{})
	p.publishFn = func(ctx context.Context, event gonostr.Event, urls []string) ([]PublishResult, error) {
		close(entered)
		<-release
		return relays.publish(ctx, event, urls)
	}
	completed := make(chan error, 1)
	go func() { _, err := p.PublishPresignedEvent(t.Context(), *event, "test"); completed <- err }()
	<-entered
	_, err := other.discoverPending(t.Context())
	require.NoError(t, err)
	joined := make(chan error, 1)
	go func() { _, err := p.PublishPresignedEvent(t.Context(), *event, "test"); joined <- err }()
	otherJoined := make(chan error, 1)
	go func() { _, err := other.PublishPresignedEvent(t.Context(), *event, "test"); otherJoined <- err }()
	close(release)
	require.NoError(t, <-completed)
	require.NoError(t, <-joined)
	require.NoError(t, receive(t, otherJoined, "other publisher joins accepted outcome"))
	require.Equal(t, []string{relayA}, relays.nextCall(t))
	other.now = func() time.Time { return time.Now().Add(time.Hour) }
	other.redeliverDue(t.Context())
	relays.requireNoPendingCalls(t)
	entry, ok, err := p.localOutbox.Get(event.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, entry.Rounds)
}

func TestInlineHydrationUsesCurrentWriteRelayPolicy(t *testing.T) {
	relays := newScriptedRelays(map[string][]PublishResult{relayA: {{Accepted: true}}, relayB: {{Error: errors.New("offline")}}, relayC: {{Accepted: true}}})
	p := newDeliveryTestPublisher(t, nil, relays, 2, relayA, relayB)
	event := testSignedEvent("current-policy")
	require.NoError(t, event.Sign(gonostr.Generate()))
	_, err := p.PublishPresignedEvent(t.Context(), *event, "test")
	require.ErrorIs(t, err, ErrPublishIncomplete)
	require.ElementsMatch(t, []string{relayA, relayB}, relays.nextCall(t))
	restarted := restartedDeliveryPublisher(t, p, relays, relayA, relayC)
	_, err = restarted.PublishPresignedEvent(t.Context(), *event, "test")
	require.NoError(t, err)
	require.Equal(t, []string{relayC}, relays.nextCall(t), "restored history does not freeze the old write-relay set")
}

func TestInlineHydrationFailureSchedulesBookkeepingWithoutRelayIO(t *testing.T) {
	relays := newScriptedRelays(map[string][]PublishResult{relayA: {{Accepted: true}}})
	p := newDeliveryTestPublisher(t, nil, relays, 1, relayA)
	event := testSignedEvent("hydrate-read-failure")
	require.NoError(t, event.Sign(gonostr.Generate()))
	entry, _, err := p.localOutbox.Admit(localstore.OutboxEntry{Event: *event, Target: p.Target()})
	require.NoError(t, err)
	d, _ := p.trackStoredDelivery(entry)
	require.NoError(t, p.localOutbox.Close())
	d.mu.Lock()
	report := p.deliverRound(t.Context(), d)
	d.mu.Unlock()
	require.Error(t, report.err)
	require.Zero(t, d.rounds)
	require.False(t, d.settled)
	require.False(t, d.nextAt.Equal(deliveryUnscheduled), "bookkeeping failure must not strand the tracked entry")
	relays.requireNoPendingCalls(t)
}
