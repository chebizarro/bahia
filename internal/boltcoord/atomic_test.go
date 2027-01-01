package boltcoord

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

func TestReplaceAtomicPreservesHeadAndIndexesOnFailure(t *testing.T) {
	for _, coord := range dCases() {
		t.Run(coord.name, func(t *testing.T) {
			backend := openTestBackend(t)
			st := NewStore(backend, testTagBucket)
			scan := routedScan(st, backend)
			key := nostr.Generate()
			old := signed(t, key, coord.kind, 100, append(coord.tags.Clone(), nostr.Tag{"t", "old"}), "active")
			next := signed(t, key, coord.kind, 101, append(coord.tags.Clone(), nostr.Tag{"t", "next"}), "candidate")
			stored, err := st.Replace(scan, old)
			require.NoError(t, err)
			require.True(t, stored)
			refused := errors.New("metadata persistence failure")
			stored, err = st.ReplaceAtomic(scan, next, func(tx *bbolt.Tx) error {
				require.NoError(t, tx.Bucket(testMetaBucket).Put([]byte("candidate"), next.ID[:]))
				return refused
			})
			require.ErrorIs(t, err, refused)
			require.False(t, stored)
			require.True(t, held(backend, old.ID))
			require.False(t, held(backend, next.ID))
			require.Equal(t, []nostr.ID{old.ID}, idsOf(st.Query(plainScan(backend), nostr.Filter{Tags: nostr.TagMap{"t": []string{"old"}}}, 10)))
			require.Empty(t, idsOf(st.Query(plainScan(backend), nostr.Filter{Tags: nostr.TagMap{"t": []string{"next"}}}, 10)))
			require.NoError(t, backend.DB.View(func(tx *bbolt.Tx) error {
				require.Nil(t, tx.Bucket(testMetaBucket).Get([]byte("candidate")))
				return nil
			}))
			stored, err = st.ReplaceAtomic(scan, next, nil)
			require.NoError(t, err)
			require.True(t, stored)
			require.False(t, held(backend, old.ID))
			require.True(t, held(backend, next.ID))
			require.Empty(t, idsOf(st.Query(plainScan(backend), nostr.Filter{Tags: nostr.TagMap{"t": []string{"old"}}}, 10)))
			// A late older commit may retire metadata but must not displace the winner.
			called := false
			stored, err = st.ReplaceAtomic(scan, old, func(_ *bbolt.Tx) error { called = true; return nil })
			require.NoError(t, err)
			require.False(t, stored)
			require.True(t, called)
			require.True(t, held(backend, next.ID))
		})
	}
}

func TestReplaceAtomicEqualTimestampUsesNIP01IDWinner(t *testing.T) {
	backend := openTestBackend(t)
	st := NewStore(backend, testTagBucket)
	scan := routedScan(st, backend)
	key := nostr.Generate()
	a := signed(t, key, 30078, 100, nostr.Tags{{"d", "same-time"}}, "A")
	b := signed(t, key, a.Kind, a.CreatedAt, a.Tags, "B")
	winner, loser := a, b
	if nostr.IsOlder(a, b) {
		winner, loser = b, a
	}
	stored, err := st.ReplaceAtomic(scan, loser, nil)
	require.NoError(t, err)
	require.True(t, stored)
	stored, err = st.ReplaceAtomic(scan, winner, nil)
	require.NoError(t, err)
	require.True(t, stored)
	stored, err = st.ReplaceAtomic(scan, loser, nil)
	require.NoError(t, err)
	require.False(t, stored)
	require.True(t, held(backend, winner.ID))
	require.False(t, held(backend, loser.ID))
}

// The atomic replace finds a long d through the tag index, as Replace does,
// and keeps the head and the index in step while doing so.
func TestReplaceAtomicFindsALongDWithoutReadingTheAuthorsOtherEvents(t *testing.T) {
	backend := openTestBackend(t)
	st := NewStore(backend, testTagBucket)
	sk := nostr.Generate()
	read := 0
	routed := routedScan(st, backend)
	counting := func(filter nostr.Filter, limit int) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) {
			for event := range routed(filter, limit) {
				read++
				if !yield(event) {
					return
				}
			}
		}
	}
	long := func(i int) string { return strings.Repeat("d", 110) + fmt.Sprint(i) }
	for i := range 40 {
		stored, err := st.ReplaceAtomic(counting, signed(t, sk, 30078, nostr.Timestamp(100+i), nostr.Tags{{"d", long(i)}}, "other"), nil)
		require.NoError(t, err)
		require.True(t, stored)
	}

	read = 0
	d := long(7)
	c := NewCoordinate(30078, sk.Public(), d)
	v2 := signed(t, sk, 30078, 500, nostr.Tags{{"d", d}}, "v2")
	stale := signed(t, sk, 30078, 50, nostr.Tags{{"d", d}}, "stale")
	stored, err := st.ReplaceAtomic(counting, v2, nil)
	require.NoError(t, err)
	require.True(t, stored)
	stored, err = st.ReplaceAtomic(counting, stale, nil)
	require.NoError(t, err)
	require.False(t, stored, "an older version is not stored")
	require.Zero(t, read, "events read through the scan for atomic writes to one long-d coordinate")

	latest, ok := st.LatestVersion(routed, c)
	require.True(t, ok)
	require.Equal(t, v2.ID, latest.ID)
	require.Equal(t, []nostr.ID{v2.ID}, idsOf(Versions(routed, c, 0, unbounded)))
	require.Len(t, slices.Collect(routed(nostr.Filter{Kinds: []nostr.Kind{30078}, Authors: []nostr.PubKey{sk.Public()}}, unbounded)), 40)
}
