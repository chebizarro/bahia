package nostr

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gonostr "fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/stretchr/testify/require"
)

// Signal when the actual publication is waiting on cancellation/completion of
// another owner, rather than relying on a sleep to guess that it has joined.
type publicationWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *publicationWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCanonicalHeadSharedInflightLoserJoinsRejectedOwner(t *testing.T) {
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool, otherPool := newSyncTestPool(relay), newSyncTestPool(relay)
	defer pool.Close()
	defer otherPool.Close()
	key, dir := gonostr.Generate(), t.TempDir()
	owner := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
	loser := newLocalOutboxHarness(t, dir, otherPool, key.Hex(), 1)
	a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+proposed-B")
	_, err := owner.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	allowOwner := sync.OnceFunc(func() { close(release) })
	signalOwner := sync.OnceFunc(func() { close(entered) })
	defer allowOwner()
	var attempts atomic.Int32
	relay.relay.OnEvent = func(_ context.Context, ev gonostr.Event) (bool, string) {
		if ev.ID != b.ID {
			return false, ""
		}
		attempts.Add(1)
		signalOwner()
		<-release
		return true, "blocked: owner rejected"
	}
	ownerDone := make(chan error, 1)
	go func() { _, err := owner.pub.PublishPresignedEvent(t.Context(), b, "canonical-test"); ownerDone <- err }()
	receive(t, entered, "real owner relay attempt")
	ctx := &publicationWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	loserDone := make(chan error, 1)
	go func() { _, err := loser.pub.PublishPresignedEvent(ctx, b, "canonical-test"); loserDone <- err }()
	receive(t, ctx.waiting, "shared-store loser waits for actual owner outcome")
	select {
	case err := <-loserDone:
		t.Fatalf("loser acknowledged before owner disposition: %v", err)
	default:
	}
	requireCanonicalHead(t, owner.store, a)
	allowOwner()
	require.ErrorIs(t, receive(t, ownerDone, "rejected owner"), ErrPublishAbandoned)
	require.ErrorIs(t, receive(t, loserDone, "joined rejected outcome"), ErrPublishAbandoned)
	require.Equal(t, int32(1), attempts.Load())
	require.Equal(t, 1, owner.entry(t, b.ID).Rounds)
	require.Equal(t, localstore.OutboxFailed, owner.entry(t, b.ID).State)
	requireCanonicalHead(t, owner.store, a)
	staged, err := owner.store.PendingOwnEvents()
	require.NoError(t, err)
	require.Empty(t, staged)
	stored, err := loser.store.SaveEvent(b)
	require.NoError(t, err)
	require.False(t, stored)
}

func TestCanonicalHeadInlineJoinCommitsRunnerIncompleteBeforeAcknowledgment(t *testing.T) {
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	pool := newSyncTestPool(relay)
	defer pool.Close()
	key := gonostr.Generate()
	h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 1)
	a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+queued-B")
	_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
	require.NoError(t, err)
	_, err = h.pub.admit(t.Context(), b, "canonical-test", nil, nil)
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	allowOwner := sync.OnceFunc(func() { close(release) })
	signalOwner := sync.OnceFunc(func() { close(entered) })
	defer allowOwner()
	var attempts atomic.Int32
	relay.relay.OnEvent = func(_ context.Context, ev gonostr.Event) (bool, string) {
		if ev.ID != b.ID {
			return false, ""
		}
		attempts.Add(1)
		signalOwner()
		<-release
		return true, "error: temporarily unavailable"
	}
	runnerDone := make(chan error, 1)
	go func() { _, err := h.pub.discoverPending(t.Context()); runnerDone <- err }()
	receive(t, entered, "real runner attempt")
	ctx := &publicationWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	joined := make(chan error, 1)
	go func() { _, err := h.pub.PublishPresignedEvent(ctx, b, "canonical-test"); joined <- err }()
	receive(t, ctx.waiting, "inline caller joins runner")
	allowOwner()
	require.NoError(t, receive(t, runnerDone, "runner incomplete outcome"))
	require.ErrorIs(t, receive(t, joined, "queued acknowledgment"), ErrPublishIncomplete)
	require.Equal(t, int32(1), attempts.Load(), "joining cannot run a second relay round")
	require.Equal(t, 1, h.entry(t, b.ID).Rounds)
	requireCanonicalHead(t, h.store, b)
	committed, err := h.store.OwnEventCommitted(b)
	require.NoError(t, err)
	require.True(t, committed)
	_, proof, err := h.outbox.GetDeliveryProof(b.ID)
	require.NoError(t, err)
	require.False(t, proof)
	rejectEvents(relay, "blocked: later refusal")
	h.pub.now = func() time.Time { return time.Now().Add(time.Hour) }
	h.pub.redeliverDue(t.Context())
	require.Equal(t, localstore.OutboxFailed, h.entry(t, b.ID).State)
	require.Equal(t, 2, h.entry(t, b.ID).Rounds)
	requireCanonicalHead(t, h.store, b)
	marker, found, err := h.store.Undelivered(b)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, b.ID, marker.EventID)
}

func TestCanonicalHeadQueuedCommitExcludesRejectingRunner(t *testing.T) {
	for _, signed := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed=%v", signed), func(t *testing.T) {
			relay := startSyncTestRelay(t, syncTestRelayOptions{})
			pool, runnerPool := newSyncTestPool(relay), newSyncTestPool(relay)
			defer pool.Close()
			defer runnerPool.Close()
			key, dir := gonostr.Generate(), t.TempDir()
			h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1)
			runner := newLocalOutboxHarness(t, dir, runnerPool, key.Hex(), 1)
			a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "active-A+queued-B")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			committing, release := make(chan struct{}), make(chan struct{})
			allowCommit := sync.OnceFunc(func() { close(release) })
			defer allowCommit()
			var validations atomic.Int32
			h.store.SetAdmission(func(ev gonostr.Event) error {
				if ev.ID == b.ID && validations.Add(1) == 2 {
					close(committing)
					<-release
				}
				return nil
			})
			var attempts atomic.Int32
			relay.relay.OnEvent = func(_ context.Context, ev gonostr.Event) (bool, string) {
				if ev.ID == b.ID {
					attempts.Add(1)
					return true, "blocked: no delivery"
				}
				return false, ""
			}
			queuedDone := make(chan struct{})
			var queuedErr error
			enqueue := func() error {
				if signed {
					return h.pub.EnqueueSignedEvent(t.Context(), &b)
				}
				return h.pub.Enqueue(t.Context(), b, "canonical-test", nil)
			}
			go func() { queuedErr = enqueue(); close(queuedDone) }()
			defer func() { allowCommit(); receive(t, queuedDone, "queued caller exits") }()
			receive(t, committing, "row admitted before local queued commit")
			requireCanonicalHead(t, h.store, a)
			_, err = runner.pub.discoverPending(t.Context())
			require.NoError(t, err)
			require.Zero(t, attempts.Load(), "runner cannot settle between queued admission and local commitment")
			require.Equal(t, localstore.OutboxPending, h.entry(t, b.ID).State)
			require.Zero(t, h.entry(t, b.ID).Rounds)
			allowCommit()
			receive(t, queuedDone, "queued commitment")
			require.NoError(t, queuedErr)
			requireCanonicalHead(t, h.store, b)
			runner.pub.now = func() time.Time { return time.Now().Add(time.Hour) }
			runner.pub.redeliverDue(t.Context())
			require.Equal(t, int32(1), attempts.Load())
			require.Equal(t, localstore.OutboxFailed, h.entry(t, b.ID).State)
			require.Equal(t, 1, h.entry(t, b.ID).Rounds)
			requireCanonicalHead(t, h.store, b)
			committed, err := h.store.OwnEventCommitted(b)
			require.NoError(t, err)
			require.True(t, committed)
			marker, found, err := h.store.Undelivered(b)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, b.ID, marker.EventID)
			require.ErrorIs(t, enqueue(), ErrPublishAbandoned)
			require.Equal(t, 1, h.entry(t, b.ID).Rounds)
		})
	}
}

func TestCanonicalHeadRecoveryRejectsUnverifiedDeliveredClaims(t *testing.T) {
	for _, invalid := range []string{"delivered-bit-only", "insufficient-OK", "outside-policy-OK", "duplicate-policy"} {
		t.Run(invalid, func(t *testing.T) {
			first, second := startSyncTestRelay(t, syncTestRelayOptions{}), startSyncTestRelay(t, syncTestRelayOptions{})
			pool := newSyncTestPool(first, second)
			defer pool.Close()
			key := gonostr.Generate()
			h := newLocalOutboxHarness(t, t.TempDir(), pool, key.Hex(), 1)
			a, b := headCandidate(t, key, 1, "active-A"), headCandidate(t, key, 2, "unverified-B")
			_, err := h.pub.PublishPresignedEvent(t.Context(), a, "canonical-test")
			require.NoError(t, err)
			require.NoError(t, h.pub.prepareOwnEvent(b))
			urls := h.pub.relayURLs()
			// Deliberately invalid retained metadata, not a publication fixture. Neither
			// a Delivered bit nor a high round count is actual quorum evidence.
			claimed := localstore.OutboxEntry{Event: b, Target: h.pub.Target(), Delivered: true, Rounds: 937,
				Policy: localstore.DeliveryPolicy{WriteRelays: urls, Required: 2}, Relays: map[string]localstore.RelayDelivery{urls[0]: {Accepted: true}}}
			switch invalid {
			case "delivered-bit-only":
				claimed.Policy = localstore.DeliveryPolicy{}
				claimed.Relays = nil
			case "outside-policy-OK":
				claimed.Relays["wss://outside.invalid"] = localstore.RelayDelivery{Accepted: true}
			case "duplicate-policy":
				claimed.Policy.WriteRelays = []string{urls[0], urls[0]}
			}
			_, err = h.outbox.EnqueuePublisherDelivery(claimed)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, h.pub.Run(ctx), localstore.ErrDeliveryIntegrity)
			requireCanonicalHead(t, h.store, a)
			staged, err := h.store.PendingOwnEvents()
			require.NoError(t, err)
			require.Equal(t, []gonostr.Event{b}, staged)
			_, proof, err := h.outbox.GetDeliveryProof(b.ID)
			require.NoError(t, err)
			require.False(t, proof)
			require.Equal(t, 937, h.entry(t, b.ID).Rounds, "recovery cannot consume or reset attempts")
		})
	}
}
