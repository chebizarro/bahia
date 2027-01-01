package localstore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/stretchr/testify/require"
)

func signed(t *testing.T, sk nostr.SecretKey, kind nostr.Kind, createdAt nostr.Timestamp, tags nostr.Tags, content string) nostr.Event {
	t.Helper()
	ev := nostr.Event{Kind: kind, CreatedAt: createdAt, Tags: tags, Content: content}
	require.NoError(t, ev.Sign(sk))
	return ev
}

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache", "daemon.bolt")
	store, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func ids(events []nostr.Event) []nostr.ID {
	out := make([]nostr.ID, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.ID)
	}
	return out
}

func TestSaveEventDedupsByIDAndCollapsesReplaceables(t *testing.T) {
	store, _ := openTemp(t)
	sk := nostr.Generate()

	note := signed(t, sk, 4903, 100, nil, "audit")
	stored, err := store.SaveEvent(note)
	require.NoError(t, err)
	require.True(t, stored)
	stored, err = store.SaveEvent(note)
	require.NoError(t, err)
	require.False(t, stored, "a redelivered id is not new")

	v1 := signed(t, sk, 30078, 100, nostr.Tags{{"d", "app"}}, "v1")
	v2 := signed(t, sk, 30078, 200, nostr.Tags{{"d", "app"}}, "v2")
	stored, err = store.SaveEvent(v2)
	require.NoError(t, err)
	require.True(t, stored)
	stored, err = store.SaveEvent(v1)
	require.NoError(t, err)
	require.False(t, stored, "an older version of a held coordinate is not new")
	require.False(t, store.hasLocked(v1.ID))

	v3 := signed(t, sk, 30078, 300, nostr.Tags{{"d", "app"}}, "v3")
	stored, err = store.SaveEvent(v3)
	require.NoError(t, err)
	require.True(t, stored)
	require.False(t, store.hasLocked(v2.ID), "the newer version replaces the older one")
	require.Equal(t, []nostr.ID{v3.ID}, ids(slices.Collect(store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{30078}}))))

	ephemeral := signed(t, sk, 25910, 100, nil, "")
	stored, err = store.SaveEvent(ephemeral)
	require.NoError(t, err)
	require.True(t, stored)
	require.False(t, store.hasLocked(ephemeral.ID), "ephemeral events are never cached")
}

func TestEventsAndCursorsSurviveReopenAndDeletingTheFileResetsBoth(t *testing.T) {
	store, path := openTemp(t)
	ev := signed(t, nostr.Generate(), 5101, 100, nil, "result")
	_, err := store.SaveEvent(ev)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceCursor("wss://a", "f1", 150))
	require.NoError(t, store.AdvanceCursor("wss://a", "f1", 120), "a cursor never moves back")
	require.NoError(t, store.AdvanceCursor("wss://b", "f1", 90))
	require.NoError(t, store.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	require.True(t, reopened.hasLocked(ev.ID))
	cursor, err := reopened.Cursor("wss://a", "f1")
	require.NoError(t, err)
	require.EqualValues(t, 150, cursor)
	cursor, err = reopened.Cursor("wss://b", "f1")
	require.NoError(t, err)
	require.EqualValues(t, 90, cursor, "cursors are per relay")
	cursor, err = reopened.Cursor("wss://a", "f2")
	require.NoError(t, err)
	require.Zero(t, cursor, "cursors are per filter")
	require.NoError(t, reopened.Close())

	require.NoError(t, os.Remove(path))
	fresh, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fresh.Close()) })
	require.False(t, fresh.hasLocked(ev.ID))
	cursor, err = fresh.Cursor("wss://a", "f1")
	require.NoError(t, err)
	require.Zero(t, cursor)
}

func TestOpenSharesOneDatabasePerPathAndRefusesCorruptFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.bolt")
	first, err := Open(path)
	require.NoError(t, err)
	second, err := Open(path)
	require.NoError(t, err, "a replacement App opening the same path must not wait on bbolt's lock")
	ev := signed(t, nostr.Generate(), 4903, 100, nil, "")
	_, err = first.SaveEvent(ev)
	require.NoError(t, err)
	require.True(t, second.hasLocked(ev.ID))
	require.NoError(t, first.Close())
	require.True(t, second.hasLocked(ev.ID), "the database stays open until its last handle closes")
	require.NoError(t, second.Close())
	require.NoError(t, second.Close())

	corrupt := filepath.Join(t.TempDir(), "corrupt.bolt")
	require.NoError(t, os.WriteFile(corrupt, []byte("this is not a bbolt file, it is a cache that was damaged"), 0o600))
	store, err := Open(corrupt)
	require.Nil(t, store)
	require.Error(t, err, "corruption must not silently discard assistant history")
	data, err := os.ReadFile(corrupt)
	require.NoError(t, err)
	require.Equal(t, []byte("this is not a bbolt file, it is a cache that was damaged"), data)
}

func TestQueryEventsPagesPastTiesAndHonoursLimit(t *testing.T) {
	previous := queryPageSize
	queryPageSize = 3
	t.Cleanup(func() { queryPageSize = previous })
	store, _ := openTemp(t)
	sk := nostr.Generate()
	var all []nostr.Event
	for i := range 10 {
		// Seven events share one timestamp: more than a page.
		createdAt := nostr.Timestamp(100)
		if i >= 7 {
			createdAt = nostr.Timestamp(100 + i)
		}
		ev := signed(t, sk, 4903, createdAt, nil, string(rune('a'+i)))
		_, err := store.SaveEvent(ev)
		require.NoError(t, err)
		all = append(all, ev)
	}
	got := slices.Collect(store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{4903}}))
	require.ElementsMatch(t, ids(all), ids(got))
	require.Len(t, slices.Collect(store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{4903}, Limit: 4})), 4)
}

func TestPruneRegularEventsKeepsReplaceableState(t *testing.T) {
	store, _ := openTemp(t)
	sk := nostr.Generate()
	now := time.Unix(10_000, 0)
	old := signed(t, sk, 4903, 1_000, nil, "old audit")
	recent := signed(t, sk, 4903, 9_000, nil, "recent audit")
	state := signed(t, sk, 30900, 1_000, nostr.Tags{{"d", "svc"}}, "state")
	for _, ev := range []nostr.Event{old, recent, state} {
		_, err := store.SaveEvent(ev)
		require.NoError(t, err)
	}
	removed, err := store.PruneRegularEvents(now.Add(-2 * time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.False(t, store.hasLocked(old.ID))
	require.True(t, store.hasLocked(recent.ID))
	require.True(t, store.hasLocked(state.ID), "replaceable state is bounded by its coordinates, never by age")
}

// NIP-40: an event whose expiration has passed is pruned whatever its kind
// (addressable tombstones included), one that has not, or carries no
// expiration, is kept.
func TestPruneExpiredEventsHonoursNIP40OnEveryKind(t *testing.T) {
	store, _ := openTemp(t)
	sk := nostr.Generate()
	now := time.Unix(1_700_000_000, 0)
	expiredTombstone := signed(t, sk, 30900, 100, nostr.Tags{{"d", "security:run:1"}, {"deleted", "true"}, {"expiration", "1699999999"}}, "{}")
	liveTombstone := signed(t, sk, 30900, 100, nostr.Tags{{"d", "security:run:2"}, {"deleted", "true"}, {"expiration", "1700000001"}}, "{}")
	noExpiry := signed(t, sk, 30900, 100, nostr.Tags{{"d", "security:run:3"}}, "{}")
	expiredRegular := signed(t, sk, 4903, 100, nostr.Tags{{"expiration", "1"}}, "audit")
	malformed := signed(t, sk, 30900, 100, nostr.Tags{{"d", "security:run:4"}, {"expiration", "soon"}}, "{}")
	for _, ev := range []nostr.Event{expiredTombstone, liveTombstone, noExpiry, expiredRegular, malformed} {
		_, err := store.SaveEvent(ev)
		require.NoError(t, err)
	}
	removed, err := store.PruneExpiredEvents(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, 2, removed)
	var held []nostr.ID
	for ev := range store.QueryEvents(nostr.Filter{}) {
		held = append(held, ev.ID)
	}
	require.ElementsMatch(t, []nostr.ID{liveTombstone.ID, noExpiry.ID, malformed.ID}, held)
	removed, err = store.PruneExpiredEvents(context.Background(), now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, removed, "the deadline is inclusive")
}

func TestPruneRegularEventsRetainsAssistantCheckpointEvidence(t *testing.T) {
	store, path := openTemp(t)
	sk := nostr.Generate()
	tags := nostr.Tags{{domain.AssistantCheckpointTagDomain, domain.AssistantDomain}, {domain.AssistantCheckpointTagType, domain.AssistantCheckpointTypeExecution}, {domain.AssistantCheckpointTagSchema, domain.AssistantExecutionCheckpointSchema}, {domain.AssistantCheckpointTagSession, "session"}, {domain.AssistantCheckpointTagRun, "run"}}
	root := signed(t, sk, nostr.Kind(domain.AssistantExecutionCheckpointKind), 100, tags, "root")
	head := signed(t, sk, nostr.Kind(domain.AssistantExecutionCheckpointKind), 101, tags, "head")
	pending := signed(t, sk, nostr.Kind(domain.AssistantExecutionCheckpointKind), 102, tags, "not relay accepted")
	other := signed(t, sk, nostr.Kind(domain.AssistantExecutionCheckpointKind), 100, nostr.Tags{{"domain", "other"}}, "other")
	for _, ev := range []nostr.Event{root, head, pending, other} {
		_, err := store.SaveEvent(ev)
		require.NoError(t, err)
	}
	for _, ev := range []nostr.Event{root, head} {
		require.NoError(t, store.MarkAssistantCheckpointAccepted(ev.ID))
	}
	require.NoError(t, store.Close())
	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	accepted, err := reopened.AssistantCheckpointAccepted(head.ID)
	require.NoError(t, err)
	require.True(t, accepted, "relay acceptance marker must survive restart")
	accepted, err = reopened.AssistantCheckpointAccepted(pending.ID)
	require.NoError(t, err)
	require.False(t, accepted, "pre-OK cache copy is not committed")
	removed, err := reopened.PruneRegularEvents(time.Unix(1000, 0))
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.True(t, reopened.hasLocked(root.ID))
	require.True(t, reopened.hasLocked(head.ID))
	require.True(t, reopened.hasLocked(pending.ID), "pre-OK evidence can only trigger refusal")
	require.False(t, reopened.hasLocked(other.ID))
	require.Error(t, reopened.DeleteEvent(root.ID), "committed checkpoint cannot be removed")
}

// One prune runs per store at a time: a second caller returns at once and
// leaves the work to the first. A prune stops when its context ends.
func TestPruneRegularEventsRunsOnceAtATimeAndStopsWithItsContext(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "events.bolt"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for i := 0; i < 6; i++ {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(100 + i), Content: "old"}
		ev.ID[0], ev.ID[20] = byte(i+1), byte(i+1)
		if _, err := store.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := time.Unix(1000, 0)

	store.shared.pruning.Store(true)
	if removed, err := store.PruneRegularEvents(cutoff); err != nil || removed != 0 {
		t.Fatalf("prune while another runs = %d, %v; want it to leave the work to the other", removed, err)
	}
	store.shared.pruning.Store(false)

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if removed, err := store.PruneRegularEventsContext(ended, cutoff); err != nil || removed != 0 {
		t.Fatalf("prune with an ended context = %d, %v; want it to stop before removing anything", removed, err)
	}
	if removed, err := store.PruneRegularEvents(cutoff); err != nil || removed != 6 {
		t.Fatalf("prune = %d, %v; want all 6 removed, and the flag released by the earlier calls", removed, err)
	}
}

// endsAtCheck is a context that ends at its nth check.
type endsAtCheck struct {
	context.Context
	left int
}

func (c *endsAtCheck) Err() error {
	if c.left--; c.left <= 0 {
		return context.Canceled
	}
	return nil
}

// A prune whose context ends while it is still reading the store stops there:
// it has removed nothing, and it does not go on to read the rest.
func TestPruneRegularEventsStopsReadingWhenItsContextEnds(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "events.bolt"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for i := 0; i < 6; i++ {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(100 + i), Content: "old"}
		ev.ID[0], ev.ID[20] = byte(i+1), byte(i+1)
		if _, err := store.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}

	ending := &endsAtCheck{Context: context.Background(), left: 3}
	removed, err := store.PruneRegularEventsContext(ending, time.Unix(1000, 0))
	if err != nil || removed != 0 {
		t.Fatalf("prune whose context ended at its third check = %d, %v; want it to stop while reading, with nothing removed", removed, err)
	}
	if kept := len(slices.Collect(store.QueryEvents(nostr.Filter{}))); kept != 6 {
		t.Fatalf("the store holds %d events after the stopped prune, want all 6", kept)
	}
}

// A scan that is told to stop in the middle of a page stops there. It used to
// read the page to its end first, and on the daemon's store one page of the
// prune's scan outlasted the 15 s a stopping daemon waits (production,
// 2027-01-01 13:49 UTC: the stack was inside the page read).
func TestAScanEndsInsideAPageWhenItsContextEnds(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "events.bolt"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const stored = 40 // one page: far fewer than queryPageSize
	for i := 0; i < stored; i++ {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(100 + i), Content: "old"}
		ev.ID[0], ev.ID[20] = byte(i+1), byte(i+1)
		if _, err := store.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	if stored >= queryPageSize {
		t.Fatalf("the test needs its events in one page; page size is %d", queryPageSize)
	}

	// The consumer below never looks at the context, so every check counted
	// is the read's own. It ends at the third event taken from the page.
	ending := &endsAtCheck{Context: context.Background(), left: 3}
	yielded := 0
	for range store.QueryEventsContext(ending, nostr.Filter{}) {
		yielded++
	}
	if yielded != 0 {
		t.Fatalf("a scan whose context ended inside its first page yielded %d events, want none of that page", yielded)
	}
	if ending.left < -1 {
		t.Fatalf("the scan looked at its context %d more times after it had ended, want it to stop at once", -ending.left)
	}
	if all := len(slices.Collect(store.QueryEvents(nostr.Filter{}))); all != stored {
		t.Fatalf("a plain scan reads %d events, want all %d", all, stored)
	}
}
