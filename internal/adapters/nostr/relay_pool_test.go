package nostr

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gonostr "fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newTestSubscription() *gonostr.Subscription {
	return &gonostr.Subscription{
		Events:            make(chan gonostr.Event, 4),
		EndOfStoredEvents: make(chan gonostr.EndOfStoredEvent),
		ClosedReason:      make(chan string, 1),
	}
}

func TestRelayPool_ConnectedCount(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://relay-one.example", "wss://relay-two.example", "wss://relay-three.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-one.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-three.example")

	require.Equal(t, 2, pool.ConnectedCount())
}

func TestRelayPool_HealthyCount(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://healthy.example", "wss://unhealthy.example", "wss://disconnected.example")

	healthy := pool.health.GetOrCreate("wss://healthy.example")
	healthy.SetConnected(true)
	healthy.RecordPublishSuccess(10 * time.Millisecond)
	markRelayConnectedForSubscribeTest(pool, "wss://healthy.example")

	unhealthy := pool.health.GetOrCreate("wss://unhealthy.example")
	unhealthy.SetConnected(true)
	for i := 0; i < 10; i++ {
		unhealthy.RecordPublishFailure("relay rejected event")
	}
	markRelayConnectedForSubscribeTest(pool, "wss://unhealthy.example")

	require.Equal(t, 1, pool.HealthyCount())
}

func TestRelayPool_HealthSnapshotReturnsPerRelayStatus(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://relay-one.example", "wss://relay-two.example")

	relayOne := pool.health.GetOrCreate("wss://relay-one.example")
	relayOne.SetConnected(true)
	relayOne.RecordPublishSuccess(25 * time.Millisecond)
	pool.RecordRelayClosed("wss://relay-one.example", "rate-limited: slow down")
	pool.RecordRelayReREQ()
	relayOne.RecordReconnect()
	markRelayConnectedForSubscribeTest(pool, "wss://relay-one.example")

	relayTwo := pool.health.GetOrCreate("wss://relay-two.example")
	relayTwo.SetConnected(false)
	relayTwo.RecordError("dial tcp: connection refused")

	snapshot := pool.HealthSnapshot()
	require.Equal(t, 2, snapshot.Total)
	require.Equal(t, 1, snapshot.Connected)
	require.Equal(t, 1, snapshot.Healthy)
	require.Len(t, snapshot.Relays, 2)

	statuses := make(map[string]RelayStatus, len(snapshot.Relays))
	for _, relay := range snapshot.Relays {
		statuses[relay.URL] = relay
	}

	require.True(t, statuses["wss://relay-one.example"].Connected)
	require.True(t, statuses["wss://relay-one.example"].Healthy)
	require.False(t, statuses["wss://relay-one.example"].LastSeen.IsZero())
	require.Equal(t, 0, statuses["wss://relay-one.example"].Errors)
	require.Equal(t, int64(1), statuses["wss://relay-one.example"].ClosedReasons["rate-limited"])
	require.Equal(t, int64(1), statuses["wss://relay-one.example"].ReREQAttempts)
	require.Equal(t, int64(1), statuses["wss://relay-one.example"].ReconnectAttempts)

	require.False(t, statuses["wss://relay-two.example"].Connected)
	require.False(t, statuses["wss://relay-two.example"].Healthy)
	require.Equal(t, 1, statuses["wss://relay-two.example"].Errors)
	require.Equal(t, "dial tcp: connection refused", statuses["wss://relay-two.example"].LastError)
}

// The tests below pin MergedSubscription semantics through the production
// SubscribeAllWithEOSE path. They replace tests of the deleted, test-only
// mergeSubscriptions/mergeRelaySubscriptions helpers.

func subscribeAllWithTestSubscriptions(t *testing.T, relayURLs ...string) (*MergedSubscription, map[string]*gonostr.Subscription) {
	t.Helper()
	pool := newRelayPoolWithManagedRelays(relayURLs...)
	for _, relayURL := range relayURLs {
		markRelayConnectedForSubscribeTest(pool, relayURL)
	}
	var mu sync.Mutex
	subs := make(map[string]*gonostr.Subscription, len(relayURLs))
	setSubscribeOnRelayForTest(t, func(relay *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub := newTestSubscription()
		mu.Lock()
		subs[relay.URL] = sub
		mu.Unlock()
		return sub, nil
	})
	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(1)}}})
	require.NoError(t, err)
	t.Cleanup(merged.Close)
	require.Len(t, subs, len(relayURLs))
	return merged, subs
}

func TestSubscribeAllWithEOSEEmitsPerRelayEOSEAndWaitsForEveryRelay(t *testing.T) {
	merged, subs := subscribeAllWithTestSubscriptions(t, "wss://relay-one.example", "wss://relay-two.example")

	close(subs["wss://relay-one.example"].EndOfStoredEvents)
	require.Equal(t, "wss://relay-one.example", (<-merged.RelayEOSE).RelayURL)
	select {
	case <-merged.EndOfStoredEvents:
		t.Fatal("aggregate EOSE must wait for every relay")
	default:
	}

	close(subs["wss://relay-two.example"].EndOfStoredEvents)
	require.Equal(t, "wss://relay-two.example", (<-merged.RelayEOSE).RelayURL)
	<-merged.EndOfStoredEvents
	// A closed EOSE channel is reusable by callers.
	<-merged.EndOfStoredEvents
	require.True(t, merged.HasRealEOSE())
}

func TestSubscribeAllWithEOSEForwardsEventsBeforeEOSEAndTracksSource(t *testing.T) {
	merged, subs := subscribeAllWithTestSubscriptions(t, "wss://primary.example", "wss://secondary.example")

	event := gonostr.Event{ID: gonostr.ID{31: 0x42}, Kind: canonicalKind(5101)}
	subs["wss://secondary.example"].Events <- event
	got := <-merged.Events
	require.Equal(t, event.ID, got.ID)
	require.Equal(t, "wss://secondary.example", merged.EventSource(event.ID.Hex()))
	require.ElementsMatch(t, []string{"wss://primary.example", "wss://secondary.example"}, merged.RelayURLs())
	select {
	case <-merged.EndOfStoredEvents:
		t.Fatal("forwarding an event must not imply EOSE")
	default:
	}
}

func TestSubscribeAllWithEOSEEmitsRelayClosedReason(t *testing.T) {
	merged, subs := subscribeAllWithTestSubscriptions(t, "wss://relay.example")

	subs["wss://relay.example"].ClosedReason <- "auth-required: sign in first"
	closed := <-merged.Closed
	require.Equal(t, "wss://relay.example", closed.RelayURL)
	require.Equal(t, "auth-required: sign in first", closed.Reason)
	require.True(t, IsAuthRequiredReason(closed.Reason))
	require.True(t, IsAuthRequiredReason("auth-required"))
	require.False(t, IsAuthRequiredReason("closed: not auth-required; maintenance"))
}

func TestSubscribeAllWithEOSEPreservesClosedReasonAfterEventsClose(t *testing.T) {
	merged, subs := subscribeAllWithTestSubscriptions(t, "wss://relay.example")

	sub := subs["wss://relay.example"]
	sub.ClosedReason <- "auth-required: sign in first"
	close(sub.Events)

	closed := <-merged.Closed
	require.Equal(t, "wss://relay.example", closed.RelayURL)
	require.Equal(t, "auth-required: sign in first", closed.Reason)
}

func TestRelayPoolSubscribeAllWithEOSESubscribesEveryFilter(t *testing.T) {
	const relayURL = "wss://relay.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	markRelayConnectedForSubscribeTest(pool, relayURL)

	var subs []*gonostr.Subscription
	setSubscribeOnRelayForTest(t, func(_ *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub := newTestSubscription()
		subs = append(subs, sub)
		return sub, nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{
		{Kinds: []gonostr.Kind{canonicalKind(1)}},
		{Kinds: []gonostr.Kind{canonicalKind(2)}},
	})
	require.NoError(t, err)
	require.Len(t, subs, 2)

	close(subs[0].EndOfStoredEvents)
	close(subs[1].EndOfStoredEvents)
	require.Equal(t, relayURL, (<-merged.RelayEOSE).RelayURL)
	require.Equal(t, relayURL, (<-merged.RelayEOSE).RelayURL)
	<-merged.EndOfStoredEvents

	close(subs[0].Events)
	close(subs[1].Events)
}

func TestRelayPoolStalledPublishDoesNotBlockBootstrapSubscription(t *testing.T) {
	const relayURL = "wss://relay.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	markRelayConnectedForSubscribeTest(pool, relayURL)

	publishStarted := make(chan struct{})
	releasePublish := make(chan struct{})
	var publishStartedOnce sync.Once
	setPublishOnRelayForTest(t, func(_ *gonostr.Relay, ctx context.Context, _ gonostr.Event) error {
		publishStartedOnce.Do(func() { close(publishStarted) })
		select {
		case <-releasePublish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	setSubscribeOnRelayForTest(t, func(_ *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		return newTestSubscription(), nil
	})

	publishDone := make(chan error, 1)
	go func() {
		_, err := pool.PublishWithResults(context.Background(), gonostr.Event{})
		publishDone <- err
	}()
	<-publishStarted

	type subscribeResult struct {
		merged *MergedSubscription
		err    error
	}
	subscribeDone := make(chan subscribeResult, 1)
	go func() {
		merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(4903)}}})
		subscribeDone <- subscribeResult{merged: merged, err: err}
	}()

	var merged *MergedSubscription
	select {
	case result := <-subscribeDone:
		require.NoError(t, result.err)
		merged = result.merged
	case <-time.After(250 * time.Millisecond):
		t.Fatal("bootstrap subscription was blocked behind stalled relay publish")
	}

	close(releasePublish)
	require.NoError(t, <-publishDone)
	if merged != nil {
		merged.Close()
	}
}

func TestActiveMergedSubscriptionDoesNotReportTerminationAsRelayEOSE(t *testing.T) {
	const relayURL = "wss://relay.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	markRelayConnectedForSubscribeTest(pool, relayURL)
	var sub *gonostr.Subscription
	setSubscribeOnRelayForTest(t, func(_ *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub = newTestSubscription()
		return sub, nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(1)}}})
	require.NoError(t, err)
	require.Equal(t, []string{relayURL}, merged.PendingEOSE())
	close(sub.Events)
	<-merged.EndOfStoredEvents
	require.Empty(t, merged.PendingEOSE())
	require.False(t, merged.HasRealEOSE())
	select {
	case eose, ok := <-merged.RelayEOSE:
		if ok {
			t.Fatalf("termination was reported as real EOSE: %+v", eose)
		}
	default:
	}
}

// A relay answers an unauthenticated REQ with an asynchronous CLOSED
// "auth-required:" (the library never reports it from Subscribe). Without an
// AUTH signer the pool cannot recover: it records the auth-unavailable
// metadata, surfaces the CLOSED as terminal and does not reissue the REQ.
func TestRelayPoolSubscribeAllWithEOSEAuthRequiredFailureRecordsMergedMetadata(t *testing.T) {
	const relayURL = "wss://auth-eose.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	markRelayConnectedForSubscribeTest(pool, relayURL)

	var attempts atomic.Int32
	setSubscribeOnRelayForTest(t, func(_ *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		attempts.Add(1)
		sub := newTestSubscription()
		sub.ClosedReason <- "auth-required: sign in before replay"
		close(sub.Events)
		return sub, nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(30002)}}})
	require.NoError(t, err)
	closed := <-merged.Closed
	require.Equal(t, "auth-required: sign in before replay", closed.Reason)
	require.True(t, closed.Terminal, "an auth-required CLOSED without a signer is terminal")
	<-merged.EndOfStoredEvents
	require.False(t, merged.AllRelaysReachedEOSE())
	for range merged.Events {
	}
	require.Equal(t, int32(1), attempts.Load(), "missing AUTH credentials must not reissue the REQ")

	snapshot := pool.HealthSnapshot()
	require.Len(t, snapshot.Relays, 1)
	require.Equal(t, "auth-unavailable: auth-required: sign in before replay: no signer configured for NIP-42 AUTH", snapshot.Relays[0].LastError)
}

func TestNewRelayPoolNormalizesAndDeduplicatesConfiguredURLs(t *testing.T) {
	pool := NewRelayPool([]string{
		" https://Relay.Example/path/ ",
		"wss://relay.example/path",
		"relay.example/path",
		"",
	}, zap.NewNop())

	require.Equal(t, []string{"wss://relay.example/path"}, pool.URLs())
	require.Equal(t, 1, pool.health.TotalCount())
}

func TestRelayPoolURLsReturnsImmutableSnapshot(t *testing.T) {
	pool := NewRelayPool([]string{"wss://relay.example", "wss://other.example"}, zap.NewNop())
	urls := pool.URLs()
	urls[0] = "wss://mutated.example"

	require.Equal(t, []string{"wss://relay.example", "wss://other.example"}, pool.URLs())
}

func TestRelayPoolAuthenticateRelayNormalizesRelayURLForLookup(t *testing.T) {
	pool := NewRelayPool([]string{"https://Relay.Example/"}, zap.NewNop(), WithAuthSigner(mustLocalKeyer(gonostr.Generate().Hex())))

	// Add relay to pool via Connect with a failing connectRelay so it exists
	// but is not connected — verifying URL normalisation in the error message.
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		require.Equal(t, "wss://relay.example", url)
		return nil, errors.New("connection refused")
	})
	pool.Connect(context.Background())

	err := pool.AuthenticateRelay(context.Background(), "relay.example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "relay not connected: wss://relay.example")
	require.NotContains(t, err.Error(), "relay not found")
}

func TestRelayPoolReconfigureRelayURLsNoopsForUnchangedURLOrder(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("https://Relay-One.example/", "wss://relay-two.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-one.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-two.example")

	result := pool.ReconfigureRelayURLs([]string{
		"relay-one.example",
		"wss://relay-two.example/",
		"wss://relay-one.example/",
	})

	require.False(t, result.Changed)
	require.Equal(t, []string{"wss://relay-one.example", "wss://relay-two.example"}, result.PreviousURLs)
	require.Equal(t, []string{"wss://relay-one.example", "wss://relay-two.example"}, result.CurrentURLs)
	require.Empty(t, result.AddedURLs)
	require.Empty(t, result.RemovedURLs)
	require.Equal(t, []string{"wss://relay-one.example", "wss://relay-two.example"}, pool.URLs())

	// Behavioural: unchanged order preserves connectivity.
	snapshot := pool.HealthSnapshot()
	require.Equal(t, 2, snapshot.Connected)
	statuses := make(map[string]bool, len(snapshot.Relays))
	for _, r := range snapshot.Relays {
		statuses[r.URL] = r.Connected
	}
	require.True(t, statuses["wss://relay-one.example"], "relay-one must stay connected")
	require.True(t, statuses["wss://relay-two.example"], "relay-two must stay connected")
}

func TestRelayPoolReconfigureRelayURLsUpdatesOrderForSameSet(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://relay-one.example", "wss://relay-two.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-one.example")
	markRelayConnectedForSubscribeTest(pool, "wss://relay-two.example")

	result := pool.ReconfigureRelayURLs([]string{
		"wss://RELAY-TWO.example/",
		"relay-one.example",
	})

	require.True(t, result.Changed)
	require.Equal(t, []string{"wss://relay-one.example", "wss://relay-two.example"}, result.PreviousURLs)
	require.Equal(t, []string{"wss://relay-two.example", "wss://relay-one.example"}, result.CurrentURLs)
	require.Empty(t, result.AddedURLs)
	require.Empty(t, result.RemovedURLs)
	require.Equal(t, []string{"wss://relay-two.example", "wss://relay-one.example"}, pool.URLs())

	// Behavioural: reorder preserves connectivity and relay identity.
	snapshot := pool.HealthSnapshot()
	require.Equal(t, 2, snapshot.Connected)
	statuses := make(map[string]bool, len(snapshot.Relays))
	for _, r := range snapshot.Relays {
		statuses[r.URL] = r.Connected
	}
	require.True(t, statuses["wss://relay-one.example"], "relay-one must stay connected")
	require.True(t, statuses["wss://relay-two.example"], "relay-two must stay connected")
}

func TestRelayPoolReconfigureRelayURLsMigratesAddedRelayIntoActiveSubscription(t *testing.T) {
	const (
		oldURL = "wss://old.example"
		newURL = "wss://new.example"
	)
	pool := newRelayPoolWithManagedRelays(oldURL)
	markRelayConnectedForSubscribeTest(pool, oldURL)

	subs := make(map[string]*gonostr.Subscription)
	setSubscribeOnRelayForTest(t, func(relay *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub := newTestSubscription()
		subs[relay.URL] = sub
		return sub, nil
	})
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		return gonostr.NewRelay(context.Background(), url, gonostr.RelayOptions{}), nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(1)}}})
	require.NoError(t, err)
	require.Contains(t, subs, oldURL)

	result := pool.ReconfigureRelayURLs([]string{oldURL, newURL})
	require.Empty(t, result.MigrationErrors)
	require.Equal(t, 1, result.ActiveSubscriptions)
	require.Equal(t, 1, result.MigratedSubscriptions)
	require.Contains(t, subs, newURL)
	require.Equal(t, []string{newURL, oldURL}, merged.RelayURLs())

	// Behavioural: connectivity observable through HealthSnapshot.
	snap := pool.HealthSnapshot()
	require.Equal(t, 2, snap.Total)
	status := make(map[string]bool)
	for _, r := range snap.Relays {
		status[r.URL] = r.Connected
	}
	require.True(t, status[newURL], "new relay must be connected")

	event := gonostr.Event{ID: gonostr.ID{31: 0x51}, Kind: canonicalKind(1)}
	subs[newURL].Events <- event
	require.Equal(t, event.ID, (<-merged.Events).ID)
	require.Equal(t, newURL, merged.EventSource(event.ID.Hex()))
	merged.Close()
}

func TestRelayPoolReconfigureRelayURLsAddRemoveDeduplicatesReplay(t *testing.T) {
	const (
		oldURL = "wss://old.example"
		newURL = "wss://new.example"
	)
	pool := newRelayPoolWithManagedRelays(oldURL)
	markRelayConnectedForSubscribeTest(pool, oldURL)
	// connectRelay set via setConnectRelayForTest above — relay identity verified through subscription event flow

	subs := make(map[string]*gonostr.Subscription)
	setSubscribeOnRelayForTest(t, func(relay *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub := newTestSubscription()
		subs[relay.URL] = sub
		return sub, nil
	})
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		return gonostr.NewRelay(context.Background(), url, gonostr.RelayOptions{}), nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(1)}}})
	require.NoError(t, err)
	duplicate := gonostr.Event{ID: gonostr.ID{31: 0x61}, Kind: canonicalKind(1)}
	subs[oldURL].Events <- duplicate
	require.Equal(t, duplicate.ID, (<-merged.Events).ID)

	result := pool.ReconfigureRelayURLs([]string{newURL})
	require.Empty(t, result.MigrationErrors)
	require.Equal(t, 1, result.MigratedSubscriptions)
	require.Equal(t, []string{newURL}, merged.RelayURLs())

	unique := gonostr.Event{ID: gonostr.ID{31: 0x62}, Kind: canonicalKind(1)}
	subs[newURL].Events <- duplicate
	subs[newURL].Events <- unique
	require.Equal(t, unique.ID, (<-merged.Events).ID, "replayed event ID must be suppressed across relay migration")
	merged.Close()
}

func TestRelayPoolReconfigureRelayURLsCanonicalRelayEOSEDoesNotWaitForRemovedInitialRelay(t *testing.T) {
	const (
		initialURL   = "wss://initial.example"
		canonicalURL = "wss://canonical.example"
	)
	pool := newRelayPoolWithManagedRelays(initialURL)
	markRelayConnectedForSubscribeTest(pool, initialURL)
	subs := make(map[string]*gonostr.Subscription)
	setSubscribeOnRelayForTest(t, func(relay *gonostr.Relay, _ context.Context, _ gonostr.Filter) (*gonostr.Subscription, error) {
		sub := newTestSubscription()
		subs[relay.URL] = sub
		return sub, nil
	})
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		return gonostr.NewRelay(context.Background(), url, gonostr.RelayOptions{}), nil
	})

	merged, err := pool.SubscribeAllWithEOSE(context.Background(), []gonostr.Filter{{Kinds: []gonostr.Kind{canonicalKind(1)}}})
	require.NoError(t, err)
	require.Equal(t, []string{initialURL}, merged.PendingEOSE())

	result := pool.ReconfigureRelayURLs([]string{canonicalURL})
	require.Empty(t, result.MigrationErrors)
	require.Equal(t, 1, result.MigratedSubscriptions)
	close(subs[initialURL].Events)
	close(subs[canonicalURL].EndOfStoredEvents)

	require.Equal(t, RelayEOSE{RelayURL: canonicalURL}, <-merged.RelayEOSE)
	select {
	case <-merged.EndOfStoredEvents:
	case <-time.After(time.Second):
		t.Fatal("removed initial relay stranded aggregate EOSE")
	}
	require.Empty(t, merged.PendingEOSE())
	merged.Close()
}

func TestRelayPoolReconfigureRelayURLsReplacesChangedTopology(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://old.example", "wss://keep.example")
	markRelayConnectedForSubscribeTest(pool, "wss://old.example")
	markRelayConnectedForSubscribeTest(pool, "wss://keep.example")
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		return gonostr.NewRelay(context.Background(), url, gonostr.RelayOptions{}), nil
	})

	result := pool.ReconfigureRelayURLs([]string{
		"https://KEEP.example/",
		"wss://new.example/",
		"new.example",
	})

	require.True(t, result.Changed)
	require.Equal(t, []string{"wss://old.example", "wss://keep.example"}, result.PreviousURLs)
	require.Equal(t, []string{"wss://keep.example", "wss://new.example"}, result.CurrentURLs)
	require.Equal(t, []string{"wss://new.example"}, result.AddedURLs)
	require.Equal(t, []string{"wss://old.example"}, result.RemovedURLs)
	require.Equal(t, []string{"wss://keep.example", "wss://new.example"}, pool.URLs())

	// Exported public API must succeed and not reference the removed relay.
	snapshot := pool.HealthSnapshot()
	require.Equal(t, 2, snapshot.Total)
	statuses := make(map[string]bool, len(snapshot.Relays))
	for _, relay := range snapshot.Relays {
		statuses[relay.URL] = relay.Connected
	}
	require.NotContains(t, statuses, "wss://old.example")
	require.True(t, statuses["wss://keep.example"], "keep relay must remain connected")
	require.True(t, statuses["wss://new.example"], "new relay must be connected")
}

func newRelayPoolWithManagedRelays(urls ...string) *RelayPool {
	// A fresh generous controller per pool: tests that script rate-limited
	// CLOSEDs or OKs must not open the shared breaker for later cases.
	pool := NewRelayPool(urls, zap.NewNop(), WithOutboundAdmission(newIsolatedTestAdmission()))
	for _, url := range pool.URLs() {
		pool.relays[url] = &managedRelay{url: url}
	}
	testPoolsMu.Lock()
	testPools = append(testPools, pool)
	testPoolsMu.Unlock()
	return pool
}

// testPools are the fake-relay pools created since the last hook cleanup.
// Their subscription workers reissue REQs through subscribeOnRelay, so they
// are stopped, and waited for, before a test restores that hook.
var (
	testPoolsMu sync.Mutex
	testPools   []*RelayPool
)

func stopTestPools() {
	testPoolsMu.Lock()
	pools := testPools
	testPools = nil
	testPoolsMu.Unlock()
	for _, pool := range pools {
		pool.subscriptionsMu.Lock()
		active := make([]*activeMergedSubscription, 0, len(pool.activeSubscriptions))
		for _, subscription := range pool.activeSubscriptions {
			active = append(active, subscription)
		}
		pool.subscriptionsMu.Unlock()
		for _, subscription := range active {
			subscription.close()
			subscription.workers.Wait()
		}
	}
}

func markRelayConnectedForSubscribeTest(pool *RelayPool, relayURL string) {
	pool.relays[relayURL].relay = gonostr.NewRelay(context.Background(), relayURL, gonostr.RelayOptions{})
	pool.relays[relayURL].connected = true
	pool.health.GetOrCreate(relayURL).SetConnected(true)
}

func setSubscribeOnRelayForTest(t *testing.T, fn func(*gonostr.Relay, context.Context, gonostr.Filter) (*gonostr.Subscription, error)) {
	t.Helper()
	original := subscribeOnRelay
	subscribeOnRelay = fn
	t.Cleanup(func() {
		stopTestPools()
		subscribeOnRelay = original
	})
}

func setPublishOnRelayForTest(t *testing.T, fn func(*gonostr.Relay, context.Context, gonostr.Event) error) {
	t.Helper()
	original := publishOnRelay
	publishOnRelay = fn
	t.Cleanup(func() { publishOnRelay = original })
}

func setConnectRelayForTest(t *testing.T, pool *RelayPool, fn func(context.Context, string, gonostr.RelayOptions) (*gonostr.Relay, error)) {
	t.Helper()
	original := pool.connectRelay
	pool.connectRelay = fn
	t.Cleanup(func() { pool.connectRelay = original })
}

func TestNotifyRelayRemovedSignalsWhenRelaysLeaveTopology(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://keep.example", "wss://remove.example")
	markRelayConnectedForSubscribeTest(pool, "wss://keep.example")
	markRelayConnectedForSubscribeTest(pool, "wss://remove.example")
	setConnectRelayForTest(t, pool, func(_ context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
		return gonostr.NewRelay(context.Background(), url, gonostr.RelayOptions{}), nil
	})

	removed, stopNotify := pool.NotifyRelayRemoved()
	defer stopNotify()

	// Reconfigure to drop "wss://remove.example".
	result := pool.ReconfigureRelayURLs([]string{"wss://keep.example"})
	require.True(t, result.Changed)
	require.Equal(t, []string{"wss://remove.example"}, result.RemovedURLs)

	// The removed channel must become readable.
	select {
	case <-removed:
		// expected
	case <-time.After(time.Second):
		t.Fatal("NotifyRelayRemoved channel not signalled after relay removal")
	}

	// An idempotent reconfigure with no removals must not signal again.
	result2 := pool.ReconfigureRelayURLs([]string{"wss://keep.example"})
	require.False(t, result2.Changed)
	select {
	case <-removed:
		t.Fatal("NotifyRelayRemoved should not fire on a no-op reconfigure")
	default:
		// expected: channel stays blocked
	}
}
func TestWaitForTopologyChangeUnblocksOnRelayConnected(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://r1.example")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Signal from a goroutine after a brief yield.
	go func() {
		time.Sleep(50 * time.Millisecond)
		pool.recordRelayConnectionState("wss://r1.example", true)
	}()

	err := pool.WaitForTopologyChange(ctx)
	require.NoError(t, err)
}

func TestWaitForTopologyChangeUnblocksOnRelayRemoved(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://r1.example", "wss://r2.example")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	go func() {
		time.Sleep(50 * time.Millisecond)
		pool.ReconfigureRelayURLs([]string{"wss://r1.example"})
	}()

	err := pool.WaitForTopologyChange(ctx)
	require.NoError(t, err)
}

func TestWaitForTopologyChangeRespectsContextCancellation(t *testing.T) {
	pool := newRelayPoolWithManagedRelays("wss://r1.example")
	ctx, cancel := context.WithCancel(t.Context())

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	err := pool.WaitForTopologyChange(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGaveUpConsumerSurvivesAfterTopologyChange(t *testing.T) {
	const relayURL = "wss://gave-up-survives.example"
	pool := newRelayPoolWithManagedRelays(relayURL)
	WithRetryableClosedBudget(0)(pool)
	markRelayConnectedForSubscribeTest(pool, relayURL)
	fastResubscribeBackoff(pool)
	reqs := newScriptedSubscribes(t)

	// First subscription: make the pool give up immediately.
	merged, err := pool.SubscribeAllWithEOSE(t.Context(), []gonostr.Filter{{Kinds: []gonostr.Kind{1}}})
	require.NoError(t, err)
	first := reqs.next(t).sub
	close(first.EndOfStoredEvents)
	<-merged.EndOfStoredEvents
	closeScripted(first, "error: overloaded")
	require.True(t, (<-merged.Closed).Terminal)
	for range merged.Events {
	}
	require.ErrorIs(t, merged.GaveUp(), ErrSubscriptionGaveUp)
	merged.Close()

	// Mark relay as disconnected so the next reconnect triggers signalRelayConnected.
	pool.recordRelayConnectionState(relayURL, false)

	// Simulate what a consumer does: wait for topology change rather than dying.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	go func() {
		time.Sleep(50 * time.Millisecond)
		pool.recordRelayConnectionState(relayURL, true)
	}()

	err = pool.WaitForTopologyChange(ctx)
	require.NoError(t, err, "topology change should unblock the consumer")

	// Consumer resubscribes successfully.
	markRelayConnectedForSubscribeTest(pool, relayURL)
	merged2, err := pool.SubscribeAllWithEOSE(t.Context(), []gonostr.Filter{{Kinds: []gonostr.Kind{1}}})
	require.NoError(t, err)
	defer merged2.Close()
	second := reqs.next(t).sub
	close(second.EndOfStoredEvents)
	<-merged2.EndOfStoredEvents
	require.NoError(t, merged2.GaveUp(), "new subscription should not inherit old give-up")
}

// The operator CLI's intent publisher builds its pool with no logger. The
// pool logs on both outcomes of a connection attempt, so both must be safe.
func TestRelayPoolNilLoggerDoesNotPanicOnConnect(t *testing.T) {
	for name, connect := range map[string]func(context.Context, string, gonostr.RelayOptions) (*gonostr.Relay, error){
		"connect error": func(context.Context, string, gonostr.RelayOptions) (*gonostr.Relay, error) {
			return nil, errors.New("refused")
		},
		"connect success": func(ctx context.Context, url string, _ gonostr.RelayOptions) (*gonostr.Relay, error) {
			return gonostr.NewRelay(ctx, url, gonostr.RelayOptions{}), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := NewRelayPool([]string{"wss://relay.invalid"}, nil)
			defer pool.Close()
			if pool.logger == nil {
				t.Fatal("a nil logger must be replaced")
			}
			pool.connectRelay = connect
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			pool.Connect(ctx)
		})
	}
}
