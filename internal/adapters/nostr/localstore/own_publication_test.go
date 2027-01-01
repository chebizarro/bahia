package localstore

import (
	"slices"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

func TestOwnPublicationAtomicFailureAndReopen(t *testing.T) {
	store, path := openTemp(t)
	key := nostr.Generate()
	d := strings.Repeat("long-coordinate", 12)
	a := signed(t, key, 30078, 100, nostr.Tags{{"d", d}, {"t", "A"}}, "active-A")
	b := signed(t, key, 30078, 101, nostr.Tags{{"d", d}, {"t", "B"}}, "active-A+candidate-B")
	require.NoError(t, store.StageOwnEvent(a))
	require.NoError(t, store.CommitOwnEvent(a))
	require.NoError(t, store.StageOwnEvent(b))
	require.Equal(t, []nostr.Event{b}, mustPendingOwn(t, store))
	// A corrupt adjacent metadata record forces failure after event/index writes
	// inside the transaction, not a preflight refusal before replacement begins.
	require.NoError(t, store.backend().DB.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(undeliveredBucket).Put([]byte(undeliveredKey(a)), []byte("invalid-json"))
	}))
	require.Error(t, store.CommitOwnEvent(b))
	require.Equal(t, []nostr.Event{a}, slices.Collect(store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{a.Kind}, Tags: nostr.TagMap{"d": []string{d}}})))
	require.Empty(t, slices.Collect(store.QueryEvents(nostr.Filter{Tags: nostr.TagMap{"t": []string{"B"}}})))
	require.Equal(t, []nostr.Event{b}, mustPendingOwn(t, store), "candidate retirement must also roll back")
	require.NoError(t, store.Close())
	reopened, err := Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.Equal(t, []nostr.Event{b}, mustPendingOwn(t, reopened))
	stored, err := reopened.SaveEvent(b)
	require.NoError(t, err)
	require.False(t, stored)
	require.NoError(t, reopened.backend().DB.Update(func(tx *bbolt.Tx) error { return tx.Bucket(undeliveredBucket).Delete([]byte(undeliveredKey(a))) }))
	require.NoError(t, reopened.CommitOwnEvent(b))
	require.Empty(t, mustPendingOwn(t, reopened))
	require.Equal(t, []nostr.Event{b}, slices.Collect(reopened.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{b.Kind}, Tags: nostr.TagMap{"d": []string{d}}})))
}

func mustPendingOwn(t *testing.T, s *Store) []nostr.Event {
	t.Helper()
	pending, err := s.PendingOwnEvents()
	require.NoError(t, err)
	return pending
}

func TestOwnPublicationRefusalAndConcurrentWinner(t *testing.T) {
	store, path := openTemp(t)
	other, err := Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, other.Close()) }()
	key := nostr.Generate()
	a := signed(t, key, 30078, 100, nostr.Tags{{"d", "head"}}, "A")
	b := signed(t, key, 30078, 101, a.Tags, "A+B")
	c := signed(t, key, 30078, 102, a.Tags, "A+C")
	require.NoError(t, store.StageOwnEvent(a))
	require.NoError(t, store.CommitOwnEvent(a))
	require.NoError(t, store.StageOwnEvent(b))
	stored, err := other.SaveEvent(b)
	require.NoError(t, err)
	require.False(t, stored)
	require.NoError(t, other.StageOwnEvent(c))
	require.NoError(t, other.CommitOwnEvent(c))
	require.NoError(t, store.AbortOwnEvent(b))
	require.NoError(t, store.StageOwnEvent(b))
	// Eligible late acceptance of B clears only its barrier; it cannot replace C.
	require.NoError(t, store.CommitOwnEvent(b))
	require.Empty(t, mustPendingOwn(t, store))
	require.Equal(t, []nostr.Event{c}, slices.Collect(store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{a.Kind}, Authors: []nostr.PubKey{key.Public()}})))
	// Nor can an abort of an already committed head remove that head.
	require.NoError(t, other.AbortOwnEvent(c))
	committed, err := store.OwnEventCommitted(c)
	require.NoError(t, err)
	require.True(t, committed)
}

func TestOwnPublicationCannotBypassRetainedDeletion(t *testing.T) {
	store, _ := openTemp(t)
	key := nostr.Generate()
	candidate := signed(t, key, 30078, 100, nostr.Tags{{"d", "deleted"}}, "A")
	require.NoError(t, store.StageOwnEvent(candidate))
	deletion := signed(t, key, nostr.KindDeletion, 101, nostr.Tags{{"e", candidate.ID.Hex()}}, "")
	_, err := store.SaveEvent(deletion)
	require.NoError(t, err)
	require.Error(t, store.CommitOwnEvent(candidate))
	require.Empty(t, slices.Collect(store.QueryEvents(nostr.Filter{IDs: []nostr.ID{candidate.ID}})))
	require.NoError(t, store.AbortOwnEvent(candidate))
	require.Error(t, store.StageOwnEvent(candidate))
}
