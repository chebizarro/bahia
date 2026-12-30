package hiveci

import (
	"context"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	nostrAdapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// relaysHolding answers one request with the given stored events, then EOSE.
func relaysHolding(events ...*nostr.Event) *fakeRelaySubscriber {
	stored := make(chan *nostr.Event, len(events))
	for _, ev := range events {
		stored <- ev
	}
	eose := make(chan struct{})
	close(eose)
	return &fakeRelaySubscriber{subscriptions: []*nostrAdapter.MergedSubscription{{Events: stored, EndOfStoredEvents: eose}}}
}

func resultArrives(t *testing.T, d *canonicalDaemon, pool *fakeRelaySubscriber, result *nostr.Event) (processed, dispatched int) {
	t.Helper()
	processor := &countingProcessor{}
	sub := NewSubscriber(nil, d.repo, []string{hiveCITestPubkey(t)}, zap.NewNop(),
		func(ctx context.Context, id string) { _ = processor.ProcessResult(ctx, id) })
	sub.pool = pool
	sub.SetEvidenceStore(d.store)
	sub.SetRunConsumer(func(context.Context, WorkflowRunDispatch) { dispatched++ })
	sub.now = func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }
	sub.handleEvent(context.Background(), result)
	return processor.count(), dispatched
}

// A run event that was never delivered must not leave its result waiting for
// the next restart: the result's arrival asks the relays for the run it names.
func TestResultFetchesTheRunItNamesWhenTheRunWasNotDelivered(t *testing.T) {
	ctx := context.Background()
	run, result := signedRunAndResult(t, time.Unix(1_800_000_000, 0).UTC().Add(-time.Hour))
	d := startCanonicalDaemon(t, t.TempDir(), nil, []string{hiveCITestPubkey(t)})
	pool := relaysHolding(run)

	processed, dispatched := resultArrives(t, d, pool, result)

	require.Equal(t, 1, processed, "the result is processed once its run was fetched")
	require.Zero(t, dispatched, "a run that already has a result is not dispatched again")
	stored, err := d.repo.GetResultByEventID(ctx, result.ID.Hex())
	require.NoError(t, err)
	require.Equal(t, domain.HiveCIProcessingStatePendingResult, stored.ProcessingState)
	loaded, err := d.repo.GetRunByEventID(ctx, run.ID.Hex())
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Len(t, pool.filters, 1)
	require.Equal(t, []nostr.Filter{{IDs: []nostr.ID{run.ID}, Kinds: []nostr.Kind{kinds.HiveCIWorkflowRun}}}, pool.filters[0])
}

func TestResultStaysAnOrphanWhenNoRelayHoldsItsRunOrTheRunIsUntrusted(t *testing.T) {
	ctx := context.Background()
	run, result := signedRunAndResult(t, time.Unix(1_800_000_000, 0).UTC().Add(-time.Hour))
	untrusted := &nostr.Event{Kind: run.Kind, CreatedAt: run.CreatedAt, Tags: run.Tags, Content: run.Content}
	require.NoError(t, untrusted.Sign(nostr.Generate()))

	for name, pool := range map[string]*fakeRelaySubscriber{
		"no relay holds the run":      relaysHolding(),
		"relays answer another event": relaysHolding(untrusted),
		"relays cannot be asked":      {},
	} {
		t.Run(name, func(t *testing.T) {
			d := startCanonicalDaemon(t, t.TempDir(), nil, []string{hiveCITestPubkey(t)})
			processed, _ := resultArrives(t, d, pool, result)
			require.Zero(t, processed)
			orphans, err := d.repo.ListOrphanedResultsByRun(ctx, run.ID.Hex())
			require.NoError(t, err)
			require.Len(t, orphans, 1, "the result waits for its run as before")
		})
	}
}
