package nostr

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gonostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip11"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Relay-stack polish: terminal CLOSEDs recorded in stored
// outcomes, the CLOSED retry budget across consumers, and max_limit paging.
// Every wait is on a protocol signal under a deadline; none sleeps.

// TestRelayPoolRecordsTerminalBeforeEndOfStoredEvents: a terminal CLOSED is
// recorded before EndOfStoredEvents closes on it, so a consumer woken by
// EndOfStoredEvents, with the CLOSED still queued on Closed, already sees
// that the pool gave up and must not resubscribe.
func TestRelayPoolRecordsTerminalBeforeEndOfStoredEvents(t *testing.T) {
	var reqs atomic.Int32
	relay := newPoolKhatruRelay(t, func(rl *khatru.Relay) {
		rl.OnRequest = func(context.Context, gonostr.Filter) (bool, string) {
			reqs.Add(1)
			return true, "blocked: not on the allowlist"
		}
	})
	pool := NewRelayPool([]string{relay.url}, zap.NewNop())
	defer pool.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	merged, err := pool.SubscribeAllWithEOSE(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{1}}})
	require.NoError(t, err)
	defer merged.Close()
	select {
	case <-merged.EndOfStoredEvents:
	case <-ctx.Done():
		t.Fatal("EndOfStoredEvents never closed")
	}
	// Closed has not been read yet.
	outcomes := merged.StoredOutcomes()
	require.Len(t, outcomes, 1)
	require.Equal(t, RelayStoredClosed, outcomes[0].Status)
	require.True(t, outcomes[0].Terminal, "the terminal CLOSED is recorded before EndOfStoredEvents closes")
	require.False(t, merged.HasRealEOSE())
	gaveUp := merged.GaveUp()
	require.ErrorIs(t, gaveUp, ErrSubscriptionGaveUp)
	require.ErrorContains(t, gaveUp, "blocked: not on the allowlist")
	require.ErrorContains(t, merged.StoredEventsIncomplete(nil), "closed, terminal (blocked: not on the allowlist)")

	closed := <-merged.Closed
	require.True(t, closed.Terminal)
	for range merged.Events {
	}
	require.Equal(t, int32(1), reqs.Load())
}

// TestRelayPoolGaveUpAfterEOSEWhenTheBudgetRunsOut: a relay that answered
// with EOSE and then keeps closing the live REQ with a retryable reason is
// given up on once the budget runs out. Its stored outcome stays EOSE but is
// marked Terminal, and GaveUp reports it once Events closes.
func TestRelayPoolGaveUpAfterEOSEWhenTheBudgetRunsOut(t *testing.T) {
	const relayURL = "wss://gave-up-after-eose.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	WithRetryableClosedBudget(1)(pool)
	markRelayConnectedForSubscribeTest(pool, relayURL)
	fastResubscribeBackoff(pool)
	reqs := newScriptedSubscribes(t)

	merged, err := pool.SubscribeAllWithEOSE(t.Context(), []gonostr.Filter{{Kinds: []gonostr.Kind{1}}})
	require.NoError(t, err)
	defer merged.Close()
	first := reqs.next(t).sub
	close(first.EndOfStoredEvents)
	<-merged.EndOfStoredEvents
	require.NoError(t, merged.GaveUp())

	closeScripted(first, "error: overloaded")
	require.False(t, (<-merged.Closed).Terminal)
	require.NoError(t, merged.GaveUp(), "a retryable CLOSED within the budget is not a give-up")
	closeScripted(reqs.next(t).sub, "error: overloaded")
	require.True(t, (<-merged.Closed).Terminal)
	for range merged.Events {
	}
	require.ErrorIs(t, merged.GaveUp(), ErrSubscriptionGaveUp)
	require.Equal(t, []RelayStoredOutcome{{RelayURL: relayURL, Status: RelayStoredEOSE, Terminal: true}}, merged.StoredOutcomes())
	require.NoError(t, merged.StoredEventsIncomplete(nil), "the stored answer itself was complete")
	reqs.none(t)
}

// testDeadlineContext bounds a test by the test binary's own deadline
// (go test -timeout), less a grace period so a wait that never ends fails
// with the test's own message rather than the binary's panic, and only by
// test end when there is no deadline. Every wait in the tests that use it is
// on a protocol signal, so no fixed wall-clock budget is needed, and a loaded
// package run (-race, -count=N, a busy host) cannot consume one.
func testDeadlineContext(t *testing.T) context.Context {
	t.Helper()
	deadline, ok := t.Deadline()
	if !ok {
		return t.Context()
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-5*time.Second))
	t.Cleanup(cancel)
	return ctx
}

// maxLimitRelay is an in-process khatru relay that serves at most maxLimit
// events per REQ and says so in its NIP-11 document, like a production relay
// with a query cap. It records every REQ filter, and reports each live
// follow-up REQ once the relay is listening for it.
type maxLimitRelay struct {
	url   string
	relay *khatru.Relay
	mu    sync.Mutex
	reqs  []gonostr.Filter
	// following receives the filter of each REQ that has a since and no
	// until, which is the REQ that follows a paged answer live, when the
	// relay starts listening for it.
	following chan gonostr.Filter
}

func newMaxLimitRelay(t *testing.T, maxLimit int) *maxLimitRelay {
	t.Helper()
	r := &maxLimitRelay{relay: khatru.NewRelay(), following: make(chan gonostr.Filter, 16)}
	store := &slicestore.SliceStore{}
	require.NoError(t, store.Init())
	t.Cleanup(store.Close)
	r.relay.UseEventstore(store, maxLimit)
	r.relay.Info.Limitation = &nip11.RelayLimitationDocument{MaxLimit: maxLimit}
	r.relay.OnRequest = func(_ context.Context, filter gonostr.Filter) (bool, string) {
		r.mu.Lock()
		r.reqs = append(r.reqs, filter)
		r.mu.Unlock()
		return false, ""
	}
	r.relay.OnListenerAdded = func(_ *khatru.WebSocket, _ int, _ string, filter gonostr.Filter) {
		if filter.Since != 0 && filter.Until == 0 {
			select {
			case r.following <- filter:
			default: // nobody is waiting for this many; never hold the relay up
			}
		}
	}
	server := httptest.NewServer(r.relay)
	t.Cleanup(server.Close)
	r.url = gonostr.NormalizeURL("ws" + strings.TrimPrefix(server.URL, "http"))
	return r
}

// awaitFollow returns once the relay is listening for the live REQ that
// follows a paged answer. khatru answers a REQ from the store before it
// starts listening, so an event published sooner can fall between the two
// and reach neither; a test that publishes one waits for this first.
func (r *maxLimitRelay) awaitFollow(t *testing.T, ctx context.Context) gonostr.Filter {
	t.Helper()
	select {
	case filter := <-r.following:
		return filter
	case <-ctx.Done():
		t.Fatal("the relay was never followed live after the paged answer")
		return gonostr.Filter{}
	}
}

func (r *maxLimitRelay) requests() []gonostr.Filter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gonostr.Filter(nil), r.reqs...)
}

func (r *maxLimitRelay) resetRequests() {
	r.mu.Lock()
	r.reqs = nil
	r.mu.Unlock()
}

// storeHistory adds n kind-1 events, one second apart, ending a minute ago.
// It returns them newest first.
func (r *maxLimitRelay) storeHistory(t *testing.T, n int) []gonostr.Event {
	t.Helper()
	secret := gonostr.Generate()
	newest := gonostr.Now() - 60
	events := make([]gonostr.Event, n)
	for i := range events {
		ev := gonostr.Event{Kind: 1, CreatedAt: newest - gonostr.Timestamp(i), Content: fmt.Sprintf("history %d", i)}
		require.NoError(t, ev.Sign(secret))
		_, err := r.relay.AddEvent(t.Context(), ev)
		require.NoError(t, err)
		events[i] = ev
	}
	return events
}

func idSet(events []*gonostr.Event) map[gonostr.ID]struct{} {
	ids := make(map[gonostr.ID]struct{}, len(events))
	for _, ev := range events {
		ids[ev.ID] = struct{}{}
	}
	return ids
}

// TestRelayPoolPagesPastNIP11MaxLimit: a caller that asks for more events
// than the relay's max_limit, and does not page, still gets every event it
// asked for before EndOfStoredEvents. The pool sends REQs capped at
// max_limit and pages with `until`, then follows the relay live.
func TestRelayPoolPagesPastNIP11MaxLimit(t *testing.T) {
	relay := newMaxLimitRelay(t, 5)
	history := relay.storeHistory(t, 23)
	pool := NewRelayPool([]string{relay.url}, zap.NewNop())
	defer pool.Close()
	ctx := testDeadlineContext(t)
	pool.Connect(ctx)

	t.Run("limit below the history", func(t *testing.T) {
		relay.resetRequests()
		merged, err := pool.SubscribeAllWithEOSE(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{1}, Limit: 12}})
		require.NoError(t, err)
		defer merged.Close()
		got := collectStored(t, ctx, merged)
		require.NoError(t, merged.StoredEventsIncomplete(nil))
		require.Len(t, got, 12, "exactly the caller's limit")
		want := make([]*gonostr.Event, 12)
		for i := range want {
			want[i] = &history[i]
		}
		require.Equal(t, idSet(want), idSet(got), "the newest 12 events")
		follow := relay.awaitFollow(t, ctx)
		require.Equal(t, max(history[0].CreatedAt-pagedFollowOverlap, 1), follow.Since, "followed from the newest stored event, less the overlap")
		for _, filter := range relay.requests() {
			require.LessOrEqual(t, filter.Limit, 5, "no REQ asks for more than max_limit")
		}
	})

	t.Run("limit beyond the history", func(t *testing.T) {
		relay.resetRequests()
		merged, err := pool.SubscribeAllWithEOSE(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{1}, Limit: 1000}})
		require.NoError(t, err)
		defer merged.Close()
		got := collectStored(t, ctx, merged)
		require.NoError(t, merged.StoredEventsIncomplete(nil))
		require.Len(t, got, len(history), "every stored event, not the newest max_limit")
		// The previous subscription's live REQ may be recorded here too, so
		// look for this answer's pages by their until.
		paged := false
		for _, filter := range relay.requests() {
			paged = paged || (filter.Until == history[4].CreatedAt && filter.Limit == 5)
		}
		require.True(t, paged, "the page after the first full one ends at its oldest event")

		// After paging, the relay is followed live.
		relay.awaitFollow(t, ctx)
		secret := gonostr.Generate()
		live := gonostr.Event{Kind: 1, CreatedAt: gonostr.Now(), Content: "live after paging"}
		require.NoError(t, live.Sign(secret))
		results, err := pool.PublishWithResults(ctx, live)
		require.NoError(t, err)
		require.True(t, results[0].Accepted, "%+v", results)
		for {
			select {
			case ev := <-merged.Events:
				if ev.ID == live.ID {
					return
				}
			case <-ctx.Done():
				t.Fatal("event published after paging never arrived")
			}
		}
	})
}

// TestRelayPoolReportsAnAnswerItCannotPageAsTruncated: NIP-01 cannot page
// within one second, so when more events share one created_at than max_limit
// lets a page hold, the answer is marked Truncated and StoredEventsIncomplete
// reports it instead of passing a partial answer off as complete.
func TestRelayPoolReportsAnAnswerItCannotPageAsTruncated(t *testing.T) {
	relay := newMaxLimitRelay(t, 5)
	secret := gonostr.Generate()
	createdAt := gonostr.Now() - 60
	for i := range 12 {
		ev := gonostr.Event{Kind: 1, CreatedAt: createdAt, Content: fmt.Sprintf("same second %d", i)}
		require.NoError(t, ev.Sign(secret))
		_, err := relay.relay.AddEvent(t.Context(), ev)
		require.NoError(t, err)
	}
	pool := NewRelayPool([]string{relay.url}, zap.NewNop())
	defer pool.Close()
	ctx := testDeadlineContext(t)
	pool.Connect(ctx)

	merged, err := pool.SubscribeAllWithEOSE(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{1}, Limit: 100}})
	require.NoError(t, err)
	defer merged.Close()
	got := collectStored(t, ctx, merged)
	require.Less(t, len(got), 12)
	require.True(t, merged.AllRelaysReachedEOSE())
	outcomes := merged.StoredOutcomes()
	require.Len(t, outcomes, 1)
	require.True(t, outcomes[0].Truncated)
	err = merged.StoredEventsIncomplete(nil)
	require.ErrorIs(t, err, ErrStoredEventsIncomplete)
	require.ErrorContains(t, err, "eose, truncated")
}

// TestInboundSyncRetryBudgetGivesUpARefusedFilterAndKeepsTheRest: the
// inbound sync applies the pool's CLOSED retry budget per (relay, filter)
// instead of resyncing forever. A filter the relay keeps closing with a
// retryable reason is given up on after the budget, the relay's other filter
// keeps syncing from its cursor, and the give-up is counted.
func TestInboundSyncRetryBudgetGivesUpARefusedFilterAndKeepsTheRest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), syncTestTimeout)
	defer cancel()
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	var refused atomic.Int32
	relay.relay.OnRequest = func(ctx context.Context, filter gonostr.Filter) (bool, string) {
		if !khatru.IsNegentropySession(ctx) && len(filter.Kinds) == 1 && filter.Kinds[0] == syncTestRegularKind {
			refused.Add(1)
			return true, "error: overloaded"
		}
		return false, ""
	}
	state := syncTestEvent(t, gonostr.Generate(), syncTestStateKind, gonostr.Now()-60, gonostr.Tags{{"d", "kept"}}, "state")
	relay.add(t, state)
	pool := newSyncTestPool(relay)
	WithRetryableClosedBudget(1)(pool)
	defer pool.Close()

	run := startSyncRun(t, pool, openTestLocalStore(t, ""), nil, syncTestConfig())
	run.waitCaughtUp(t, ctx, relay.url, 1)
	waitEvent(t, ctx, run.handled, state.ID, "the state event from the filter the relay serves")
	require.Equal(t, int32(2), refused.Load(), "the first REQ and one reissue (budget 1), then no more")
	require.Equal(t, int64(1), pool.HealthSnapshot().Relays[0].ClosedRetryExhausted)
	require.True(t, run.sub.IsCaughtUp())
}

// TestInboundSyncStopsARelayThatRefusesEveryFilter: policy refusals are
// terminal for the inbound sync too. Once the relay has refused every filter
// its worker stops (opRelayGaveUp) rather than resyncing with backoff
// forever, and ProcessSync, which has no other relay, returns a
// SubscriptionGaveUpError instead of idling.
func TestInboundSyncStopsARelayThatRefusesEveryFilter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), syncTestTimeout)
	defer cancel()
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	var reqs atomic.Int32
	relay.relay.OnRequest = func(ctx context.Context, _ gonostr.Filter) (bool, string) {
		if !khatru.IsNegentropySession(ctx) {
			reqs.Add(1)
		}
		return true, "restricted: members only"
	}

	t.Run("subscriber", func(t *testing.T) {
		reqs.Store(0)
		pool := newSyncTestPool(relay)
		defer pool.Close()
		run := startSyncRun(t, pool, openTestLocalStore(t, ""), nil, syncTestConfig())
		run.waitCount(t, ctx, "relay given up", 1, func(item inboundItem) bool {
			return item.op == opRelayGaveUp && item.relay == relay.url
		})
		require.Equal(t, int32(2), reqs.Load(), "each filter refused once, never retried")
		require.False(t, run.sub.IsCaughtUp())
	})

	t.Run("process sync", func(t *testing.T) {
		reqs.Store(0)
		pool := newSyncTestPool(relay)
		defer pool.Close()
		syncer := &ProcessSync{
			Pool: pool, Store: openTestLocalStore(t, ""), Config: syncTestConfig(),
			RelayBackoff: fastTestBackoff,
			Apply:        func(context.Context, *gonostr.Event) {},
		}
		err := syncer.Run(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{syncTestRegularKind}}})
		require.ErrorIs(t, err, ErrSubscriptionGaveUp)
		require.ErrorContains(t, err, "restricted: members only")
		require.NoError(t, ctx.Err())
		require.Equal(t, int32(1), reqs.Load())
	})
}

// TestFIPSSubscriberStopsWhenThePoolGivesUp: once the pool has given up on
// every relay, the FIPS subscriber stops with the give-up instead of
// resubscribing, which would only restart the refusals with a fresh budget.
func TestFIPSSubscriberStopsWhenThePoolGivesUp(t *testing.T) {
	var reqs atomic.Int32
	relay := newPoolKhatruRelay(t, func(rl *khatru.Relay) {
		rl.OnRequest = func(context.Context, gonostr.Filter) (bool, string) {
			reqs.Add(1)
			return true, "error: overloaded"
		}
	})
	pool := NewRelayPool([]string{relay.url}, zap.NewNop(), WithRetryableClosedBudget(1))
	fastResubscribeBackoff(pool)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := NewFIPSSubscriber(pool, newFIPSTestWorkerRepo(), zap.NewNop()).Run(ctx)
	require.ErrorIs(t, err, ErrSubscriptionGaveUp)
	require.ErrorContains(t, err, "error: overloaded")
	require.NoError(t, ctx.Err(), "Run returned on the give-up, not the deadline")
	require.Equal(t, int32(4), reqs.Load(), "two filters, each sent once and reissued once")
	require.Equal(t, int64(2), pool.HealthSnapshot().Relays[0].ClosedRetryExhausted)
}

// TestStoreBackedSubscriptionReportsTheGiveUp: the store-backed
// subscription's Events closes when its sync gives up, and GaveUp says why.
func TestStoreBackedSubscriptionReportsTheGiveUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), syncTestTimeout)
	defer cancel()
	relay := startSyncTestRelay(t, syncTestRelayOptions{})
	relay.relay.OnRequest = func(context.Context, gonostr.Filter) (bool, string) {
		return true, "blocked: no"
	}
	pool := newSyncTestPool(relay)
	defer pool.Close()
	sub := &StoreBackedSubscriber{Pool: pool, Store: openTestLocalStore(t, ""), Logger: zap.NewNop(), Config: syncTestConfig()}
	merged, err := sub.SubscribeAllWithEOSE(ctx, []gonostr.Filter{{Kinds: []gonostr.Kind{syncTestRegularKind}}})
	require.NoError(t, err)
	defer merged.Close()
	for {
		select {
		case _, ok := <-merged.Events:
			if !ok {
				require.ErrorIs(t, merged.GaveUp(), ErrSubscriptionGaveUp)
				return
			}
		case <-ctx.Done():
			t.Fatal("the store-backed subscription never ended")
		}
	}
}

// inboundREQ is one REQ the inbound sync sent to a scripted relay, with the
// reply the test chooses for it: a subscription to drive, or a failure.
type inboundREQ struct {
	filter gonostr.Filter
	reply  chan inboundREQReply
}

type inboundREQReply struct {
	sub *gonostr.Subscription
	err error
}

// scriptInboundREQs hands the test every REQ the inbound sync sends through
// subscribeOnRelay, in order, and blocks each until the test answers it.
func scriptInboundREQs(t *testing.T) chan inboundREQ {
	t.Helper()
	reqs := make(chan inboundREQ, 16)
	setSubscribeOnRelayForTest(t, func(_ *gonostr.Relay, ctx context.Context, filter gonostr.Filter) (*gonostr.Subscription, error) {
		req := inboundREQ{filter: filter, reply: make(chan inboundREQReply, 1)}
		select {
		case reqs <- req:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case reply := <-req.reply:
			return reply.sub, reply.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	return reqs
}

// nextInboundREQ waits for the inbound sync's next REQ and checks its kind.
func nextInboundREQ(t *testing.T, ctx context.Context, reqs chan inboundREQ, kind gonostr.Kind, what string) inboundREQ {
	t.Helper()
	select {
	case req := <-reqs:
		require.Equal(t, []gonostr.Kind{kind}, req.filter.Kinds, "the %s", what)
		return req
	case <-ctx.Done():
		t.Fatalf("timed out waiting for the %s", what)
		return inboundREQ{}
	}
}

// serveInboundREQ answers a REQ with a subscription the test drives.
func serveInboundREQ(req inboundREQ) *gonostr.Subscription {
	sub := newTestSubscription()
	req.reply <- inboundREQReply{sub: sub}
	return sub
}

// TestInboundSyncChargesAClosedTheSessionEndedWithout: the CLOSED retry
// budget is charged for every CLOSED a filter's REQ receives, not only for the
// one that ends the sync session. Here filter A's live REQ is CLOSED with a
// retryable reason at the same moment filter B's live REQ fails (the
// connection dropped), so the session ends on B's error with A's CLOSED still
// in flight. A's budget is 1: the CLOSED counts, the next session's refusal
// exhausts it, and A is given up on while B keeps syncing. Before the fix the
// in-flight CLOSED was lost, and A was reissued once more than its budget.
func TestInboundSyncChargesAClosedTheSessionEndedWithout(t *testing.T) {
	const (
		relayURL = "wss://closed-in-flight.example"
		kindA    = gonostr.Kind(syncTestRegularKind)
		kindB    = gonostr.Kind(1) // any regular kind: a second, cursor-resumed filter
	)
	ctx, cancel := context.WithTimeout(t.Context(), syncTestTimeout)
	defer cancel()
	pool := newRelayPoolWithManagedRelays(relayURL)
	WithRetryableClosedBudget(1)(pool)
	markRelayConnectedForSubscribeTest(pool, relayURL)
	// A cached NIP-11 document keeps the sync from fetching one.
	pool.mu.Lock()
	pool.relayInfoCache[relayURL] = &nip11.RelayInformationDocument{}
	pool.mu.Unlock()
	reqs := scriptInboundREQs(t)

	sub := NewSubscriber(pool, nil, zap.NewNop(),
		WithKinds([]int{int(kindA), int(kindB)}),
		WithLocalStore(openTestLocalStore(t, "")),
		WithInboundSync(syncTestConfig()))
	sub.newRelayBackoff = fastTestBackoff
	filterA := gonostr.Filter{Kinds: []gonostr.Kind{kindA}}
	filterB := gonostr.Filter{Kinds: []gonostr.Kind{kindB}}
	filters := []inboundFilter{
		{filter: filterA, hash: inboundFilterHash(filterA)},
		{filter: filterB, hash: inboundFilterHash(filterB)},
	}
	runCtx, stopRun := context.WithCancel(ctx)
	out := make(chan inboundItem, 1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sub.runRelay(runCtx, relayURL, filters, out)
	}()
	t.Cleanup(func() {
		stopRun()
		<-done
	})

	// Session 1: both filters catch up, then are followed live.
	serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindA, "catch-up REQ for A")).EndOfStoredEvents <- gonostr.EndOfStoredEvent{}
	serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindB, "catch-up REQ for B")).EndOfStoredEvents <- gonostr.EndOfStoredEvent{}
	liveA := serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindA, "live REQ for A"))
	liveB := nextInboundREQ(t, ctx, reqs, kindB, "live REQ for B")
	// The relay refuses A's live REQ and the connection drops before B's live
	// REQ is up: the session ends on B's error, with A's CLOSED in flight.
	closeScripted(liveA, "error: overloaded")
	liveB.reply <- inboundREQReply{err: errors.New("connection dropped")}

	// Session 2: A's first reissue (its whole budget) is refused again.
	closeScripted(serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindA, "reissued catch-up REQ for A")), "error: overloaded")

	// Session 3: A is given up on; only B is synced, and never A again.
	serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindB, "catch-up REQ for B after A was given up")).EndOfStoredEvents <- gonostr.EndOfStoredEvent{}
	serveInboundREQ(nextInboundREQ(t, ctx, reqs, kindB, "live REQ for B after A was given up"))
	require.Equal(t, int64(1), pool.HealthSnapshot().Relays[0].ClosedRetryExhausted)
	select {
	case req := <-reqs:
		t.Fatalf("unexpected REQ after A was given up: %+v", req.filter)
	default:
	}
}
