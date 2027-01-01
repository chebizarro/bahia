package reconcile

import (
	"context"
	"encoding/json"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/stretchr/testify/require"
)

func TestCanonicalAutoApplyStartupQueuedFinalCheckpointIsHealthyButUnproven(t *testing.T) {
	for _, phase := range []string{"terminal", "refused", "superseded", "recovery_required"} {
		t.Run(phase, func(t *testing.T) {
			f := newAutoApplyFixture(t)
			snapshot := f.source.snapshot
			digest, err := snapshot.digest()
			require.NoError(t, err)
			retained, err := f.executor.checkpoint(t.Context(), snapshot, digest, "", phase, "retained-result")
			require.NoError(t, err)
			f.executor.Enqueue = func(context.Context, nostr.Event) error { return nil }
			f.executor.Source, f.executor.Effect = nil, nil
			require.NoError(t, f.executor.Run(t.Context()), "ordinary publication waiting must not fail the startup runner")
			require.NoError(t, f.executor.ReconcileReceipts(t.Context()))
			outcome, err := f.executor.publishCheckpoint(t.Context(), retained.Checkpoint)
			require.NoError(t, err)
			require.Equal(t, checkpointQueued, outcome)
			require.ErrorIs(t, f.executor.RecoverReceipt(t.Context(), snapshot.IntentID), nostrutil.ErrPublishIncomplete)
			_, found, err := f.outbox.GetDeliveryProof(retained.Checkpoint.ID)
			require.NoError(t, err)
			require.False(t, found)
			unchanged, err := f.executor.readReceipt(snapshot.IntentID)
			require.NoError(t, err)
			require.Equal(t, retained.Checkpoint, unchanged.Checkpoint)
			require.Equal(t, phase, unchanged.Phase)
			require.Zero(t, f.effect.applyCalls)
		})
	}
}

func TestCanonicalAutoApplyStartupWaitingCannotHideFailedOrCorruptReceipt(t *testing.T) {
	for _, state := range []string{"failed", "corrupt"} {
		t.Run(state, func(t *testing.T) {
			f := newAutoApplyFixture(t)
			f.executor.Enqueue = func(context.Context, nostr.Event) error { return nil }
			for i := 0; i < 2; i++ {
				snapshot := f.source.snapshot
				snapshot.IntentID = uuid.New()
				digest, err := snapshot.digest()
				require.NoError(t, err)
				retained, err := f.executor.checkpoint(t.Context(), snapshot, digest, "", "terminal", "retained-result")
				require.NoError(t, err)
				require.NoError(t, f.executor.queueCheckpoint(t.Context(), retained.Checkpoint))
				if i == 0 {
					continue
				}
				if state == "failed" {
					_, err = f.outbox.CommitPublisherRound(retained.Checkpoint.ID, localstore.OutboxRound{Target: "default", State: localstore.OutboxFailed})
					require.NoError(t, err)
				} else {
					retained.Digest = "sha256:corrupt"
					raw, err := json.Marshal(retained)
					require.NoError(t, err)
					_, err = f.outbox.UpdateControlRecord(f.executor.family(), snapshot.IntentID.String(), func([]byte) ([]byte, error) { return raw, nil })
					require.NoError(t, err)
				}
			}
			f.executor.Source, f.executor.Effect = nil, nil
			err := f.executor.Run(t.Context())
			if state == "failed" {
				require.ErrorIs(t, err, nostrutil.ErrPublishAbandoned)
			} else {
				require.ErrorContains(t, err, "conflicts with retained receipt")
			}
			require.Zero(t, f.effect.applyCalls)
		})
	}
}
