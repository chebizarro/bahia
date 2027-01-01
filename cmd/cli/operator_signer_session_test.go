package main

import (
	"context"
	"testing"

	canonicalnostr "fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
)

// TestCommandOpensOneSignerSessionPerBunkerAndClientKey: a command that asks
// for its signer three times (relay AUTH, the intent, the trust-epoch read)
// opens one NIP-46 session, the handles it gets back do not end it, and the
// command's end does, once. A different client key is a different session.
func TestCommandOpensOneSignerSessionPerBunkerAndClientKey(t *testing.T) {
	prior := dialCLINIP46Signer
	priorSessions := cliSignerSessions
	t.Cleanup(func() { dialCLINIP46Signer, cliSignerSessions = prior, priorSessions })
	cliSignerSessions = &cliSignerSessionSet{}
	dials, closes := map[string]int{}, map[string]int{}
	dialCLINIP46Signer = func(_ context.Context, bunkerURI, clientKey string) (canonicalnostr.Signer, string, func() error, error) {
		dials[clientKey]++
		return &cliNIP46Signer{pubkey: "pub-" + clientKey}, "pub-" + clientKey, func() error { closes[clientKey]++; return nil }, nil
	}

	var first canonicalnostr.Signer
	for i := range 3 {
		signer, pubkey, closeSigner, err := newCLINIP46Signer(t.Context(), "bunker-a", "client-1")
		require.NoError(t, err)
		require.Equal(t, "pub-client-1", pubkey)
		if i == 0 {
			first = signer
		}
		require.Same(t, first, signer, "every request in one command gets the same session")
		require.NoError(t, closeSigner())
	}
	require.Equal(t, 1, dials["client-1"], "one session, not one per use")
	require.Zero(t, closes["client-1"], "a caller's close leaves the session open for the next caller")

	_, _, _, err := newCLINIP46Signer(t.Context(), "bunker-a", "client-2")
	require.NoError(t, err)
	require.Equal(t, 1, dials["client-2"], "another client key is another session")

	require.NoError(t, cliSignerSessions.closeAll())
	require.Equal(t, map[string]int{"client-1": 1, "client-2": 1}, closes)
	require.NoError(t, cliSignerSessions.closeAll())
	require.Equal(t, 1, closes["client-1"], "ending twice closes once")
}
