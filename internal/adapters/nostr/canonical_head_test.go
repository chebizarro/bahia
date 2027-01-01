package nostr

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	gonostr "fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/stretchr/testify/require"
)

func headCandidate(t *testing.T, key gonostr.SecretKey, offset int, content string) gonostr.Event {
	t.Helper()
	ev := gonostr.Event{Kind: KindCASControlState, CreatedAt: gonostr.Now() - 100 + gonostr.Timestamp(offset),
		Tags: gonostr.Tags{{"d", "canonical-head:" + strings.Repeat("x", 120)}, {"t", "canonical-head-test"}, {"domain", "test"}}, Content: content}
	require.NoError(t, ev.Sign(key))
	return ev
}

func requireCanonicalHead(t *testing.T, store *localstore.Store, expected gonostr.Event) {
	t.Helper()
	var held []gonostr.Event
	for ev := range store.QueryEvents(gonostr.Filter{Kinds: []gonostr.Kind{expected.Kind}, Authors: []gonostr.PubKey{expected.PubKey}, Tags: gonostr.TagMap{"d": []string{expected.Tags.GetD()}}}) {
		held = append(held, ev)
	}
	require.Equal(t, []gonostr.Event{expected}, held)
}

func TestCanonicalHeadRejectedReplacementSurvivesRestartFailedReplayAndExplicitRetry(t *testing.T) {
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool := newSyncTestPool(relay)
	defer pool.Close()
	key := gonostr.Generate()
	dir := t.TempDir()
	h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
	a := headCandidate(t, key, 1, `{"attempts":["pending-http-A"]}`)
	b := headCandidate(t, key, 2, `{"attempts":["pending-http-A","pending-http-B"]}`)
	_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	receive(t, h.rounds, "accepted predecessor")
	requireCanonicalHead(t, h.store, a)
	var rejected atomic.Int32
	type echoResult struct {
		stored bool
		err    error
	}
	echo := make(chan echoResult, 1)
	relay.relay.OnEvent = func(_ context.Context, event gonostr.Event) (bool, string) {
		if event.ID == b.ID {
			rejected.Add(1)
			// An own echo during the round must not install the candidate.
			stored, err := h.store.SaveEvent(event)
			echo <- echoResult{stored, err}
			return true, "blocked: replacement refused"
		}
		return false, ""
	}
	_, err = h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.ErrorIs(t, err, ErrPublishAbandoned)
	receive(t, h.rounds, "actual relay refusal")
	echoed := receive(t, echo, "own echo")
	require.NoError(t, echoed.err)
	require.False(t, echoed.stored)
	requireCanonicalHead(t, h.store, a)
	require.Equal(t, localstore.OutboxFailed, h.entry(t, b.ID).State)
	require.Equal(t, 1, h.entry(t, b.ID).Rounds)
	h.close()
	restarted := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
	startupCtx, stopStartup := context.WithCancel(t.Context())
	stopStartup()
	require.NoError(t, restarted.pub.Run(startupCtx))
	requireCanonicalHead(t, restarted.store, a)
	stored, err := restarted.store.SaveEvent(b)
	require.NoError(t, err)
	require.False(t, stored, "a retained failed candidate's relay echo must remain suppressed")
	_, err = restarted.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.ErrorIs(t, err, ErrPublishAbandoned)
	require.Equal(t, int32(1), rejected.Load(), "failed replay must not contact the relay")
	requireCanonicalHead(t, restarted.store, a)
	require.Equal(t, 1, restarted.entry(t, b.ID).Rounds)
	_, err = restarted.outbox.Retry(b.ID)
	require.NoError(t, err)
	relay.relay.OnEvent = nil
	_, err = restarted.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.NoError(t, err)
	requireCanonicalHead(t, restarted.store, b)
	require.Equal(t, 1, restarted.entry(t, b.ID).Rounds)
}

func TestCanonicalHeadPartialQuorumKeepsCommittedPayloadOnLateFailure(t *testing.T) {
	aRelay := startSyncTestRelay(t, syncTestRelayOptions{})
	bRelay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool := newSyncTestPool(aRelay, bRelay)
	defer pool.Close()
	key := gonostr.Generate()
	dir := t.TempDir()
	h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 2)
	a := headCandidate(t, key, 1, `{"attempts":["A"]}`)
	b := headCandidate(t, key, 2, `{"attempts":["A","B"]}`)
	_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	receive(t, h.rounds, "accepted predecessor")
	rejectEvents(bRelay, "error: temporarily unavailable")
	_, err = h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.ErrorIs(t, err, ErrPublishIncomplete)
	receive(t, h.rounds, "partial quorum")
	requireCanonicalHead(t, h.store, b)
	_, found, err := h.outbox.GetDeliveryProof(b.ID)
	require.NoError(t, err)
	require.False(t, found)
	h.close()
	rejectEvents(bRelay, "blocked: no longer authorized")
	restarted := newLocalOutboxHarness(t, dir, pool, key.Hex(), 2)
	_, err = restarted.pub.discoverPending(t.Context())
	require.NoError(t, err)
	requireCanonicalHead(t, restarted.store, b)
	require.Equal(t, localstore.OutboxFailed, restarted.entry(t, b.ID).State)
	require.Equal(t, 2, restarted.entry(t, b.ID).Rounds)
	marker, found, err := restarted.store.Undelivered(b)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, b.ID, marker.EventID)
	_, err = restarted.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.ErrorIs(t, err, ErrPublishAbandoned)
	requireCanonicalHead(t, restarted.store, b)
}

func TestCanonicalHeadLateOutcomeCannotReplaceConcurrentNewerAcceptedHead(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject=%v", reject), func(t *testing.T) {
			relay := startSyncTestRelay(t, syncTestRelayOptions{})
			pool := newSyncTestPool(relay)
			defer pool.Close()
			otherPool := newSyncTestPool(relay)
			defer otherPool.Close()
			key := gonostr.Generate()
			dir := t.TempDir()
			h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
			other := newLocalOutboxHarness(t, dir, otherPool, key.Hex(), 1)
			a, b, c := headCandidate(t, key, 1, "A"), headCandidate(t, key, 2, "A+B"), headCandidate(t, key, 3, "A+C")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			entered, release := make(chan struct{}), make(chan struct{})
			relay.relay.OnEvent = func(_ context.Context, event gonostr.Event) (bool, string) {
				if event.ID == b.ID {
					close(entered)
					<-release
					if reject {
						return true, "invalid: rejected"
					}
					return false, ""
				}
				return false, ""
			}
			done := make(chan error, 1)
			go func() { _, err := h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test"); done <- err }()
			receive(t, entered, "candidate in flight")
			_, err = other.pub.PublishPresignedEvent(t.Context(), c, "canonical-test")
			require.NoError(t, err)
			close(release)
			if reject {
				require.ErrorIs(t, receive(t, done, "late refusal"), ErrPublishAbandoned)
			} else {
				require.NoError(t, receive(t, done, "late acceptance"))
			}
			requireCanonicalHead(t, h.store, c)
			h.pub.restoreUndelivered()
			requireCanonicalHead(t, h.store, c)
		})
	}
}

func TestCanonicalHeadValidationAndPersistenceFailureLeaveAcceptedPredecessor(t *testing.T) {
	for _, failure := range []string{"validation", "outbox-write", "cache-write"} {
		t.Run(failure, func(t *testing.T) {
			relay := startSyncTestRelay(t, syncTestRelayOptions{})
			pool := newSyncTestPool(relay)
			defer pool.Close()
			key := gonostr.Generate()
			dir := t.TempDir()
			h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
			a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+candidate-B")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			callbackErr := make(chan error, 1)
			relay.relay.OnEvent = func(_ context.Context, event gonostr.Event) (bool, string) {
				if event.ID != b.ID {
					return false, ""
				}
				switch failure {
				case "validation":
					h.store.SetAdmission(func(event gonostr.Event) error {
						if event.ID == b.ID {
							return errors.New("candidate validation refused")
						}
						return nil
					})
				case "outbox-write":
					callbackErr <- h.outbox.Close()
				case "cache-write":
					callbackErr <- h.store.Close()
				}
				return false, ""
			}
			_, err = h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
			require.Error(t, err, "local persistence/validation failure must not be reported as success or queued")
			if failure != "validation" {
				require.NoError(t, receive(t, callbackErr, "injected write failure"))
			}
			h.close()
			reopened := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
			requireCanonicalHead(t, reopened.store, a)
			if failure != "outbox-write" {
				// Quorum was real and durable, but head installation failed.
				// Startup may repair that exact accepted event, never fabricate OK.
				require.True(t, reopened.entry(t, b.ID).Delivered)
				startupCtx, stopStartup := context.WithCancel(t.Context())
				stopStartup()
				require.NoError(t, reopened.pub.Run(startupCtx))
				requireCanonicalHead(t, reopened.store, b)
			} else {
				require.False(t, reopened.entry(t, b.ID).Delivered)
				require.Equal(t, 0, reopened.entry(t, b.ID).Rounds)
				require.NoError(t, reopened.pub.restoreOwnPublications(t.Context()))
				requireCanonicalHead(t, reopened.store, a)
			}
		})
	}
}

func TestCanonicalHeadUnreachablePartialQuorumKeepsPredecessor(t *testing.T) {
	for _, beforeCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay-first=%v", beforeCommit), func(t *testing.T) {
			accepted := startSyncTestRelay(t, syncTestRelayOptions{})
			refused := startSyncTestRelay(t, syncTestRelayOptions{})
			pool := newSyncTestPool(accepted, refused)
			defer pool.Close()
			key := gonostr.Generate()
			h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 2)
			a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+candidate-B")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			rejectEvents(refused, "blocked: refused replacement")
			if beforeCommit {
				err = h.pub.PublishBeforeCommit(t.Context(), b, "canonical-test", nil)
				require.Error(t, err)
				_, found, err := h.outbox.Get(b.ID)
				require.NoError(t, err)
				require.False(t, found)
			} else {
				_, err = h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
				require.ErrorIs(t, err, ErrPublishAbandoned)
				require.Equal(t, localstore.OutboxFailed, h.entry(t, b.ID).State)
				require.Equal(t, 1, h.entry(t, b.ID).Rounds)
			}
			requireCanonicalHead(t, h.store, a)
			stored, err := h.store.SaveEvent(b)
			require.NoError(t, err)
			require.False(t, stored, "late echo from the accepting relay is not local commitment")
			requireCanonicalHead(t, h.store, a)
			_, proof, err := h.outbox.GetDeliveryProof(b.ID)
			require.NoError(t, err)
			require.False(t, proof)
		})
	}
}

func TestCanonicalHeadAdmissionRefusalLeavesPredecessorWithoutRelayIO(t *testing.T) {
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool := newSyncTestPool(relay)
	defer pool.Close()
	key := gonostr.Generate()
	h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 1)
	a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "candidate-B")
	_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	var contacted atomic.Bool
	relay.relay.OnEvent = func(_ context.Context, _ gonostr.Event) (bool, string) { contacted.Store(true); return false, "" }
	h.store.SetAdmission(func(ev gonostr.Event) error {
		if ev.ID == b.ID {
			return errors.New("validation refused")
		}
		return nil
	})
	_, err = h.pub.PublishPresignedEvent(t.Context(), b, "canonical-test")
	require.ErrorContains(t, err, "validation refused")
	require.False(t, contacted.Load())
	requireCanonicalHead(t, h.store, a)
	_, found, err := h.outbox.Get(b.ID)
	require.NoError(t, err)
	require.False(t, found)
}

func TestCanonicalHeadQueuedEntryPointsRetainCommitWithoutMintingProof(t *testing.T) {
	for _, signedQueue := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed-queue=%v", signedQueue), func(t *testing.T) {
			relay := startSyncTestRelay(t, syncTestRelayOptions{})
			pool := newSyncTestPool(relay)
			defer pool.Close()
			key := gonostr.Generate()
			h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 1)
			a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+queued-B")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			enqueue := func() error {
				if signedQueue {
					return h.pub.EnqueueSignedEvent(t.Context(), &b)
				}
				return h.pub.Enqueue(t.Context(), b, "canonical-test", nil)
			}
			require.NoError(t, enqueue())
			requireCanonicalHead(t, h.store, b)
			require.Equal(t, 0, h.entry(t, b.ID).Rounds)
			_, proof, err := h.outbox.GetDeliveryProof(b.ID)
			require.NoError(t, err)
			require.False(t, proof)
			rejectEvents(relay, "blocked: queued event refused")
			_, err = h.pub.discoverPending(t.Context())
			require.NoError(t, err)
			require.Equal(t, localstore.OutboxFailed, h.entry(t, b.ID).State)
			require.Equal(t, 1, h.entry(t, b.ID).Rounds)
			require.ErrorIs(t, enqueue(), ErrPublishAbandoned)
			requireCanonicalHead(t, h.store, b)
			require.Equal(t, 1, h.entry(t, b.ID).Rounds, "failed queue replay cannot reset the durable budget")
			marker, found, err := h.store.Undelivered(b)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, b.ID, marker.EventID)
		})
	}
}

func TestCanonicalHeadRestartDoesNotPromoteOrphanCandidate(t *testing.T) {
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool := newSyncTestPool(relay)
	defer pool.Close()
	key, dir := gonostr.Generate(), t.TempDir()
	h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
	a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "unadmitted-B")
	_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	// Simulate a crash between the durable echo barrier and outbox admission.
	// The predecessor was published above through the actual loopback relay.
	require.NoError(t, h.pub.prepareOwnEvent(b))
	h.close()
	reopened := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, reopened.pub.Run(ctx), "an unproven candidate is a healthy wait, never acceptance")
	requireCanonicalHead(t, reopened.store, a)
	staged, err := reopened.store.PendingOwnEvents()
	require.NoError(t, err)
	require.Equal(t, []gonostr.Event{b}, staged)
	stored, err := reopened.store.SaveEvent(b)
	require.NoError(t, err)
	require.False(t, stored)
	_, found, err := reopened.outbox.Get(b.ID)
	require.NoError(t, err)
	require.False(t, found)
}
