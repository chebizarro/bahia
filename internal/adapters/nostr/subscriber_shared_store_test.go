package nostr

import (
	"context"
	"path/filepath"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// TestOperatorIntentReachesItsSubscriberWhenTheDaemonSubscriberHearsItFirst:
// the daemon's subscriber and the intent subscriber share one local store and
// both receive every operator intent. Whichever order the relay delivers them
// in, the intent subscriber's handler runs once and the daemon subscriber's
// does not; control state that is not an intent still reaches the daemon
// subscriber.
func TestOperatorIntentReachesItsSubscriberWhenTheDaemonSubscriberHearsItFirst(t *testing.T) {
	store, err := localstore.Open(filepath.Join(t.TempDir(), "events.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	var daemonHandled, intentHandled []string
	daemon := NewSubscriber(nil, nil, zap.NewNop(), WithLocalStore(store),
		WithEventsLeftTo(IsOperatorIntent),
		WithHandler(func(_ context.Context, ev *nostr.Event) { daemonHandled = append(daemonHandled, ev.ID.Hex()) }))
	intents := NewSubscriber(nil, nil, zap.NewNop(), WithLocalStore(store),
		WithHandler(func(_ context.Context, ev *nostr.Event) { intentHandled = append(intentHandled, ev.ID.Hex()) }))

	operator := nostr.Generate()
	signed := func(d string, topics ...string) *nostr.Event {
		ev := nostr.Event{Kind: nostr.Kind(KindCASControlState), CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", d}}}
		for _, topic := range topics {
			ev.Tags = append(ev.Tags, nostr.Tag{"t", topic})
		}
		require.NoError(t, ev.Sign(operator))
		return &ev
	}

	intent := signed("service-a:env-a", kinds.IntentTopic, "runtime")
	require.Equal(t, ingestLeft, daemon.handleEvent(t.Context(), intent), "the daemon subscriber hears the intent first and leaves it")
	require.Equal(t, ingestNew, intents.handleEvent(t.Context(), intent))
	require.Equal(t, []string{intent.ID.Hex()}, intentHandled, "the intent reaches the subscriber that owns it")
	require.Empty(t, daemonHandled)

	other := signed("service:web", "service-state")
	require.Equal(t, ingestNew, daemon.handleEvent(t.Context(), other), "control state that is not an intent is still the daemon subscriber's")
	require.Equal(t, []string{other.ID.Hex()}, daemonHandled)
}
