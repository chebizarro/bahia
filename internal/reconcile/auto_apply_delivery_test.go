package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/stretchr/testify/require"
)

func TestFinalCheckpointCrashBeforeAdmissionRepairsExactEventWithoutInputsOrEffect(t *testing.T) {
	for _, phase := range []string{"terminal", "refused", "superseded", "recovery_required"} {
		t.Run(phase, func(t *testing.T) {
			f := newAutoApplyFixture(t)
			snapshot := f.source.snapshot
			digest, err := snapshot.digest()
			require.NoError(t, err)
			receipt, err := f.executor.checkpoint(t.Context(), snapshot, digest, "", phase, "retained-result")
			require.NoError(t, err)
			_, found, err := f.outbox.Get(receipt.Checkpoint.ID)
			require.NoError(t, err)
			require.False(t, found, "crash boundary is after signing/retention and before admission")
			require.NoError(t, f.outbox.Close())
			reopened, err := localstore.OpenOutbox(f.outboxPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			f.outbox = reopened
			restarted := *f.executor
			restarted.Outbox = reopened
			restarted.Source, restarted.Effect = nil, nil
			restarted.Enqueue = func(_ context.Context, event nostr.Event) error { return nil }
			require.ErrorIs(t, restarted.RecoverReceipt(t.Context(), snapshot.IntentID), nostrutil.ErrPublishIncomplete)
			entry, found, err := f.outbox.Get(receipt.Checkpoint.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, receipt.Checkpoint, entry.Event)
			require.Equal(t, localstore.OutboxPending, entry.State)
			outcome, err := restarted.publishCheckpoint(t.Context(), receipt.Checkpoint)
			require.NoError(t, err)
			require.Equal(t, checkpointQueued, outcome)
			commitCheckpointTestRound(t, f.outbox, receipt.Checkpoint)
			require.NoError(t, restarted.RecoverReceipt(t.Context(), snapshot.IntentID))
			replayed, err := restarted.readReceipt(snapshot.IntentID)
			require.NoError(t, err)
			require.Equal(t, receipt.Checkpoint, replayed.Checkpoint)
			require.Equal(t, phase, replayed.Phase)
			require.Equal(t, receipt.Sequence, replayed.Sequence)
			require.Equal(t, "retained-result", replayed.Observation)
			require.Zero(t, f.effect.applyCalls)
		})
	}
}

func TestLifecycleFailedRepairRequiresOperatorRetryAndNeverRepeatsEffects(t *testing.T) {
	f := newAutoApplyFixture(t)
	_, err := f.run()
	require.NoError(t, err)
	receipt, err := f.executor.readReceipt(f.source.snapshot.IntentID)
	require.NoError(t, err)
	// Retain another final checkpoint to model completion with no relay OK yet.
	next := newAutoApplyFixture(t)
	snapshot := next.source.snapshot
	digest, err := snapshot.digest()
	require.NoError(t, err)
	retained, err := next.executor.checkpoint(t.Context(), snapshot, digest, "", "terminal", receipt.Observation)
	require.NoError(t, err)
	next.executor.Enqueue = func(context.Context, nostr.Event) error { return nil }
	outcome, err := next.executor.publishCheckpoint(t.Context(), retained.Checkpoint)
	require.NoError(t, err)
	require.Equal(t, checkpointQueued, outcome)
	_, err = next.outbox.CommitPublisherRound(retained.Checkpoint.ID, localstore.OutboxRound{Target: "default", Rounds: 30, State: localstore.OutboxFailed})
	require.NoError(t, err)
	next.executor.Source, next.executor.Effect = nil, nil
	outcome, err = next.executor.publishCheckpoint(t.Context(), retained.Checkpoint)
	require.Equal(t, checkpointFailed, outcome)
	require.ErrorIs(t, err, nostrutil.ErrPublishAbandoned)
	require.ErrorIs(t, next.executor.RecoverReceipt(t.Context(), snapshot.IntentID), nostrutil.ErrPublishAbandoned)
	entry, found, err := next.outbox.Get(retained.Checkpoint.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, localstore.OutboxFailed, entry.State)
	require.Equal(t, 30, entry.Rounds)
	_, err = next.outbox.Retry(retained.Checkpoint.ID)
	require.NoError(t, err)
	commitCheckpointTestRound(t, next.outbox, retained.Checkpoint)
	require.NoError(t, next.executor.RecoverReceipt(t.Context(), snapshot.IntentID))
	replayed, err := next.executor.readReceipt(snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, retained.Checkpoint, replayed.Checkpoint)
	require.Zero(t, next.effect.applyCalls)
}

func TestLegacyFinalReceiptBindsConfiguredTargetWithoutChangingSnapshotOrSigning(t *testing.T) {
	f := newAutoApplyFixture(t)
	snapshot := f.source.snapshot
	digest, err := snapshot.digest()
	require.NoError(t, err)
	receipt, err := f.executor.checkpoint(t.Context(), snapshot, digest, "", "terminal", "result")
	require.NoError(t, err)
	receipt.DeliveryTarget = ""
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	delete(fields, "delivery_target")
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	_, err = f.outbox.UpdateControlRecord(f.executor.family(), snapshot.IntentID.String(), func([]byte) ([]byte, error) { return raw, nil })
	require.NoError(t, err)
	f.executor.Enqueue = func(context.Context, nostr.Event) error { return nil }
	f.executor.Source, f.executor.Effect = nil, nil
	require.ErrorIs(t, f.executor.RecoverReceipt(t.Context(), snapshot.IntentID), nostrutil.ErrPublishIncomplete)
	repaired, err := f.executor.readReceipt(snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, "default", repaired.DeliveryTarget)
	require.Equal(t, receipt.Digest, repaired.Digest)
	require.Equal(t, receipt.Snapshot, repaired.Snapshot)
	require.Equal(t, receipt.Checkpoint, repaired.Checkpoint)
	f.executor.DeliveryTarget = "operator"
	outcome, err := f.executor.publishCheckpoint(t.Context(), receipt.Checkpoint)
	require.ErrorContains(t, err, "target")
	require.Equal(t, checkpointError, outcome)
}

func TestTransientFinalizationReadLeavesObservedEffectResumable(t *testing.T) {
	f := newAutoApplyFixture(t)
	snapshot := f.source.snapshot
	digest, err := snapshot.digest()
	require.NoError(t, err)
	receipt, err := f.executor.checkpoint(t.Context(), snapshot, digest, "", "effect_observed", "observed")
	require.NoError(t, err)
	f.source.loadErr = errors.New("local record store temporarily unavailable")
	_, err = f.executor.finish(t.Context(), snapshot, digest, nil)
	require.ErrorIs(t, err, f.source.loadErr)
	current, err := f.executor.readReceipt(snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, receipt.Checkpoint, current.Checkpoint)
	require.Equal(t, "effect_observed", current.Phase)
	f.source.loadErr = nil
	f.effect.applied = true
	_, err = f.run()
	require.NoError(t, err)
	require.Zero(t, f.effect.applyCalls)
	current, err = f.executor.readReceipt(snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, "terminal", current.Phase)
	_, err = f.outbox.Prune(time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	require.NoError(t, err)
}
