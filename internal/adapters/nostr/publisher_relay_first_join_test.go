package nostr

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	gonostr "fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/repository/repositorytest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// The optional archive runs after durable admission but before persistRound.
// This seam pauses the real relay-first path without inventing its quorum or
// pre-saving canonical output through a fixture.
type pausedRelayFirstArchive struct {
	*repositorytest.InMemoryNostrEventRepository
	eventID        string
	records        atomic.Int32
	admitted       chan struct{}
	proceed        chan struct{}
	failReceipt    func() error
	receiptFailure chan error
}

func (a *pausedRelayFirstArchive) Record(ctx context.Context, rec *repository.NostrEventRecord) (bool, error) {
	if rec.ID == a.eventID && a.records.Add(1) == 1 {
		close(a.admitted)
		<-a.proceed
		if a.failReceipt != nil {
			a.receiptFailure <- a.failReceipt()
		}
	}
	return a.InMemoryNostrEventRepository.Record(ctx, rec)
}

func TestRelayFirstJoinWaitsForCompleteReceiptAndHeadOutcome(t *testing.T) {
	for _, samePublisher := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("same-publisher=%v/receipt-write-fails=%v", samePublisher, fail), func(t *testing.T) {
				relay := startSyncTestRelay(t, syncTestRelayOptions{})
				pool := newSyncTestPool(relay)
				defer pool.Close()
				key, dir := gonostr.Generate(), t.TempDir()
				h := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1, WithPublishTarget(repository.NostrPublishTargetControlPlane))
				joining := h.pub
				var peer *localOutboxHarness
				if !samePublisher {
					peer = newLocalOutboxHarness(t, dir, pool, key.Hex(), 1, WithPublishTarget(repository.NostrPublishTargetControlPlane))
					joining = peer.pub
				}
				a := gonostr.Event{Kind: KindCASControlState, CreatedAt: gonostr.Now() - 2,
					Tags: gonostr.Tags{{"d", "backup-recipe:relay-first-join"}, {"t", kinds.CPStateTopicBackupRecipe}, {"domain", "backup"}}, Content: `{"deleted":false,"revision":"A"}`}
				b := a
				b.CreatedAt++
				b.Content = `{"deleted":false,"revision":"B"}`
				require.NoError(t, a.Sign(key))
				require.NoError(t, b.Sign(key))
				_, err := h.pub.PublishPresignedEvent(t.Context(), a, "backup-recipe")
				require.NoError(t, err)
				requireCanonicalHead(t, h.store, a)
				receive(t, h.rounds, "predecessor relay round")
				var bAttempts atomic.Int32
				relay.relay.OnEvent = func(_ context.Context, ev gonostr.Event) (bool, string) {
					if ev.ID == b.ID {
						bAttempts.Add(1)
					}
					return false, ""
				}
				archive := &pausedRelayFirstArchive{InMemoryNostrEventRepository: repositorytest.NewInMemoryNostrEventRepository(), eventID: b.ID.Hex(),
					admitted: make(chan struct{}), proceed: make(chan struct{}), receiptFailure: make(chan error, 1)}
				if fail {
					archive.failReceipt = func() error {
						if peer != nil {
							if err := peer.outbox.Close(); err != nil {
								return err
							}
						}
						return h.outbox.Close()
					}
				}
				h.pub.archive = newPostgresArchive(archive, zap.NewNop())
				resume := sync.OnceFunc(func() { close(archive.proceed) })
				defer resume()
				ownerDone := make(chan struct{})
				var ownerErr error
				go func() { ownerErr = h.pub.PublishBeforeCommit(t.Context(), b, "backup-recipe", nil); close(ownerDone) }()
				defer func() { resume(); receive(t, ownerDone, "owner exits") }()
				receive(t, archive.admitted, "real quorum admitted before receipt write")
				entry := h.entry(t, b.ID)
				require.True(t, entry.Delivered)
				require.False(t, entry.PublisherRoundCommitted)
				require.Equal(t, localstore.OutboxPending, entry.State)
				require.Equal(t, 1, entry.Rounds)
				_, found, err := h.outbox.GetDeliveryProof(b.ID)
				require.NoError(t, err)
				require.False(t, found)
				requireCanonicalHead(t, h.store, a)
				ctx := &publicationWaitContext{Context: t.Context(), waiting: make(chan struct{})}
				joinDone := make(chan struct{})
				var joinErr error
				go func() {
					if samePublisher {
						_, joinErr = joining.PublishPresignedEvent(ctx, b, "backup-recipe")
					} else {
						joinErr = joining.PublishBeforeCommit(ctx, b, "backup-recipe", nil)
					}
					close(joinDone)
				}()
				defer func() { resume(); receive(t, joinDone, "joined caller exits") }()
				select {
				case <-joinDone:
					t.Fatalf("join completed before owner's receipt/head outcome: %v", joinErr)
				case <-ctx.waiting:
				}
				outcome, err := joining.DeliveryOutcome(t.Context(), b.ID.Hex())
				require.Error(t, err)
				require.Equal(t, nostrutil.DeliveryUnknown, outcome)

				requireCanonicalHead(t, h.store, a)
				_, found, err = h.outbox.GetDeliveryProof(b.ID)
				require.NoError(t, err)
				require.False(t, found)
				resume()
				receive(t, ownerDone, "owner complete outcome")
				receive(t, joinDone, "joined complete outcome")
				receive(t, h.rounds, "one real B round")
				require.Empty(t, h.rounds)
				if peer != nil {
					require.Empty(t, peer.rounds, "different publisher must not run another round")
				}
				require.Equal(t, int32(1), bAttempts.Load(), "join consumes no second round")
				if fail {
					require.NoError(t, receive(t, archive.receiptFailure, "receipt write failure injected"))
					require.ErrorContains(t, ownerErr, "delivery proof was not recorded")
					require.Error(t, joinErr)
					require.NotErrorIs(t, joinErr, ErrPublishIncomplete)
					if samePublisher {
						require.EqualError(t, joinErr, ownerErr.Error())
					}
					requireCanonicalHead(t, h.store, a)
					h.close()
					if peer != nil {
						peer.close()
					}
					restarted := newLocalOutboxHarness(t, dir, pool, key.Hex(), 1, WithPublishTarget(repository.NostrPublishTargetControlPlane))
					entry = restarted.entry(t, b.ID)
					require.True(t, entry.Delivered)
					require.False(t, entry.PublisherRoundCommitted)
					require.Equal(t, 1, entry.Rounds)
					_, found, err = restarted.outbox.GetDeliveryProof(b.ID)
					require.NoError(t, err)
					require.False(t, found)
					startup, cancelStartup := context.WithCancel(t.Context())
					cancelStartup()
					require.ErrorIs(t, restarted.pub.Run(startup), localstore.ErrDeliveryIntegrity)
					err = restarted.pub.PublishBeforeCommit(t.Context(), b, "backup-recipe", nil)
					require.ErrorIs(t, err, localstore.ErrDeliveryIntegrity)
					require.ErrorIs(t, restarted.pub.Enqueue(t.Context(), b, "backup-recipe", nil), localstore.ErrDeliveryIntegrity)
					require.ErrorIs(t, restarted.pub.EnqueueSignedEvent(t.Context(), &b), localstore.ErrDeliveryIntegrity)
					requireCanonicalHead(t, restarted.store, a)
					require.Equal(t, int32(1), bAttempts.Load(), "bounded recovery is not another relay attempt")
					require.Equal(t, 1, restarted.entry(t, b.ID).Rounds)
				} else {
					require.NoError(t, ownerErr)
					require.NoError(t, joinErr)
					proof, found, err := h.outbox.GetDeliveryProof(b.ID)
					require.NoError(t, err)
					require.True(t, found)
					require.True(t, proof.ValidFor(b, repository.NostrPublishTargetControlPlane))
					require.True(t, h.entry(t, b.ID).PublisherRoundCommitted)
					requireCanonicalHead(t, h.store, b)
				}
			})
		}
	}
}
