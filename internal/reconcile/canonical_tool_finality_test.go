package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/stretchr/testify/require"
)

type refusalFailSigner struct {
	nostr.Signer
	failure error
}

func (s refusalFailSigner) SignEvent(ctx context.Context, event *nostr.Event) error {
	for _, tag := range event.Tags {
		if len(tag) > 1 && tag[0] == "d" && strings.Contains(tag[1], ":tool-decision:") {
			return s.failure
		}
	}
	return s.Signer.SignEvent(ctx, event)
}

func retainedToolStep(t *testing.T, f *toolFixture, step, phase string) (*CanonicalAutoApplyExecutor, *autoApplyReceipt) {
	t.Helper()
	require.NoError(t, f.controller.Decide(t.Context(), f.approval))
	raw, err := f.outbox.GetControlRecord(toolPendingFamily, f.controllerID().String())
	require.NoError(t, err)
	var stage toolPending
	require.NoError(t, json.Unmarshal(raw, &stage))
	snapshot, family, scope := stage.Build, toolBuildReceiptFamily, "tool-build"
	if step == "deploy" {
		snapshot, family, scope = stage.Deploy, toolDeployReceiptFamily, "tool-deploy"
	}
	executor := f.controller.executor(nil, nil, family, scope)
	digest, err := snapshot.digest()
	require.NoError(t, err)
	retained, err := executor.checkpoint(t.Context(), snapshot, digest, "", phase, "retained-step-result")
	require.NoError(t, err)
	return executor, retained
}

func TestCanonicalToolFinalStepRepairsDecisionRefusalAfterFailureAndRestart(t *testing.T) {
	for _, step := range []string{"build", "deploy"} {
		for _, phase := range []string{"refused", "superseded"} {
			for _, failure := range []string{"sign", "enqueue", "abandoned"} {
				t.Run(step+"/"+phase+"/"+failure, func(t *testing.T) {
					f := newToolFixture(t, "approve")
					executor, retained := retainedToolStep(t, f, step, phase)
					require.NoError(t, executor.queueCheckpoint(t.Context(), retained.Checkpoint))
					originalSigner := f.controller.Signer
					failureErr := errors.New("decision refusal unavailable")
					if failure == "sign" {
						f.controller.Signer = refusalFailSigner{Signer: originalSigner, failure: failureErr}
					} else {
						f.controller.Enqueue = func(context.Context, nostr.Event) error { return failureErr }
					}
					require.ErrorIs(t, f.controller.reconcilePending(t.Context()), failureErr)
					decision := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision")
					beforeRestart, err := decision.readReceipt(f.controllerID())
					require.NoError(t, err)
					if failure == "sign" {
						require.Nil(t, beforeRestart)
					} else {
						require.NotNil(t, beforeRestart)
						require.Equal(t, "refused", beforeRestart.Phase)
						if failure == "abandoned" {
							_, err = f.outbox.CommitPublisherRound(beforeRestart.Checkpoint.ID, localstore.OutboxRound{Target: "default", State: localstore.OutboxFailed, Rounds: 30})
							require.NoError(t, err)
						}
					}
					require.NoError(t, f.outbox.Close())
					outbox, err := localstore.OpenOutbox(f.outboxPath)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, outbox.Close()) })
					// No mutable source, builder or deploy effect is available after restart.
					restarted := &ToolCanonicalController{Outbox: outbox, DeliveryTarget: "default", Signer: originalSigner,
						Enqueue: func(_ context.Context, event nostr.Event) error {
							commitCheckpointTestRound(t, outbox, event)
							return nil
						}}
					if failure == "abandoned" {
						require.ErrorIs(t, restarted.reconcilePending(t.Context()), nostrutil.ErrPublishAbandoned)
						_, err = outbox.Retry(beforeRestart.Checkpoint.ID)
						require.NoError(t, err)
					}
					require.NoError(t, restarted.reconcilePending(t.Context()))
					decision = restarted.executor(nil, nil, toolDecisionFamily, "tool-decision")
					refused, err := decision.readReceipt(f.controllerID())
					require.NoError(t, err)
					require.NotNil(t, refused)
					require.Equal(t, "refused", refused.Phase)
					if beforeRestart != nil {
						require.Equal(t, beforeRestart.Checkpoint, refused.Checkpoint)
					}
					require.NoError(t, restarted.reconcilePending(t.Context()))
					replayed, err := decision.readReceipt(f.controllerID())
					require.NoError(t, err)
					require.Equal(t, refused.Checkpoint, replayed.Checkpoint)
					stepExecutor := restarted.executor(nil, nil, executor.family(), executor.statusScope())
					unchanged, err := stepExecutor.readReceipt(f.controllerID())
					require.NoError(t, err)
					require.Equal(t, retained.Checkpoint, unchanged.Checkpoint)
					require.Equal(t, phase, unchanged.Phase)
					require.Zero(t, f.build.calls+f.deploy.calls)
				})
			}
		}
	}
}

func TestCanonicalToolRecoveryRequiredSurvivesFinalPublicationRepair(t *testing.T) {
	for _, step := range []string{"build", "deploy"} {
		for _, publication := range []string{"queued", "proven", "failed"} {
			t.Run(step+"/"+publication, func(t *testing.T) {
				f := newToolFixture(t, "approve")
				executor, retained := retainedToolStep(t, f, step, "recovery_required")
				f.controller.Enqueue = func(context.Context, nostr.Event) error { return nil }
				executor.Enqueue = f.controller.Enqueue
				require.NoError(t, executor.queueCheckpoint(t.Context(), retained.Checkpoint))
				switch publication {
				case "proven":
					commitCheckpointTestRound(t, f.outbox, retained.Checkpoint)
				case "failed":
					_, err := f.outbox.CommitPublisherRound(retained.Checkpoint.ID, localstore.OutboxRound{Target: "default", State: localstore.OutboxFailed})
					require.NoError(t, err)
				}
				err := f.controller.reconcilePending(t.Context())
				require.ErrorIs(t, err, ErrAutoApplyRecoveryRequired)
				switch publication {
				case "queued":
					require.ErrorIs(t, err, nostrutil.ErrPublishIncomplete)
				case "failed":
					require.ErrorIs(t, err, nostrutil.ErrPublishAbandoned)
				}
				decision, readErr := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision").readReceipt(f.controllerID())
				require.NoError(t, readErr)
				require.Nil(t, decision, "uncertainty is not a fresh-decision refusal")
				require.Zero(t, f.build.calls+f.deploy.calls)
			})
		}
	}
}

func TestCanonicalToolQueuedFinalStepRetainsDecisionRefusalWithoutClaimingProof(t *testing.T) {
	for _, step := range []string{"build", "deploy"} {
		for _, phase := range []string{"refused", "superseded"} {
			t.Run(step+"/"+phase, func(t *testing.T) {
				f := newToolFixture(t, "approve")
				_, retained := retainedToolStep(t, f, step, phase)
				f.controller.Enqueue = func(context.Context, nostr.Event) error { return nil }
				require.ErrorIs(t, f.controller.reconcilePending(t.Context()), nostrutil.ErrPublishIncomplete)
				decision := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision")
				refused, err := decision.readReceipt(f.controllerID())
				require.NoError(t, err)
				require.NotNil(t, refused)
				require.Equal(t, "refused", refused.Phase)
				for _, event := range []nostr.Event{retained.Checkpoint, refused.Checkpoint} {
					_, found, err := f.outbox.GetDeliveryProof(event.ID)
					require.NoError(t, err)
					require.False(t, found)
				}
				require.ErrorIs(t, f.controller.reconcilePending(t.Context()), nostrutil.ErrPublishIncomplete)
				replayed, err := decision.readReceipt(f.controllerID())
				require.NoError(t, err)
				require.Equal(t, refused.Checkpoint, replayed.Checkpoint)
				commitCheckpointTestRound(t, f.outbox, retained.Checkpoint)
				commitCheckpointTestRound(t, f.outbox, refused.Checkpoint)
				require.NoError(t, f.controller.reconcilePending(t.Context()))
				require.Zero(t, f.build.calls+f.deploy.calls)
			})
		}
	}
}
