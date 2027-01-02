package app

import (
	"context"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	signetAdapter "github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type fakeAttestorClient struct {
	bunkerURI, clientKey string
	connected, closed    bool
}

func (c *fakeAttestorClient) Connect(context.Context) error { c.connected = true; return nil }
func (c *fakeAttestorClient) Ping(context.Context) error    { return nil }
func (c *fakeAttestorClient) IsConnected() bool             { return c.connected && !c.closed }
func (c *fakeAttestorClient) Close() error                  { c.closed = true; return nil }
func (c *fakeAttestorClient) GetPublicKey(context.Context) (string, error) {
	return "pubkey-of-" + c.bunkerURI, nil
}
func (c *fakeAttestorClient) Sign(_ context.Context, ev *nostr.Event) error {
	ev.Content = "signed-with-" + c.clientKey
	return nil
}

// The attestor's Signet credentials named by secret id are read from the
// secret store when a connection is made. The daemon has a signer that signs
// nothing while the store is unavailable, connects once it answers, and uses
// a re-pointed credential from the next connection on.
func TestReleaseAttestorSignerReadsItsCredentialsWhenItConnects(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	records := &heldRecords{org: uuid.New(), secret: &domain.SecretRef{ID: id, ServiceID: uuid.New(), Name: "ATTESTOR", Version: 1,
		CredentialRef: &domain.SecretCredentialRef{Store: secretstore.BackendSignet, CredentialID: "cred_a", Version: 1}}}
	store := &heldStore{down: true}
	resolver := secretstore.NewResolver(store)
	resolver.UseRecords(records)
	held := newHeldSecret(secretstore.NewTextResolver(resolver, nil, nil), id.String(), "release attestor Signet credential")

	var built []*fakeAttestorClient
	signer := &releaseAttestorSigner{
		bunkerURI: held.get,
		clientKey: func(context.Context) (string, error) { return "client-key", nil },
		build: func(bunkerURI, clientKey string) (releaseAttestorClient, error) {
			client := &fakeAttestorClient{bunkerURI: bunkerURI, clientKey: clientKey}
			built = append(built, client)
			return client, nil
		},
	}

	require.ErrorIs(t, signer.Connect(ctx), secretstore.ErrUnavailable)
	require.Empty(t, built, "no client is built without the credential")
	require.False(t, signer.IsConnected())
	require.ErrorIs(t, signer.Sign(ctx, &nostr.Event{}), signetAdapter.ErrNotConnected)
	_, err := signer.GetPublicKey(ctx)
	require.ErrorIs(t, err, signetAdapter.ErrNotConnected)
	require.ErrorIs(t, signer.Ping(ctx), signetAdapter.ErrNotConnected)
	require.NoError(t, signer.Close())

	store.mu.Lock()
	store.down = false
	store.mu.Unlock()
	require.NoError(t, signer.Connect(ctx))
	require.True(t, signer.IsConnected())
	pubkey, err := signer.GetPublicKey(ctx)
	require.NoError(t, err)
	require.Equal(t, "pubkey-of-value-v1", pubkey)
	ev := &nostr.Event{}
	require.NoError(t, signer.Sign(ctx, ev))
	require.Equal(t, "signed-with-client-key", ev.Content)

	// The connection ends; the credential has been re-pointed meanwhile.
	require.NoError(t, signer.Close())
	require.True(t, built[0].closed)
	require.ErrorIs(t, signer.Sign(ctx, &nostr.Event{}), signetAdapter.ErrNotConnected)
	records.secret.CredentialRef = &domain.SecretCredentialRef{Store: secretstore.BackendSignet, CredentialID: "cred_a", Version: 2}
	require.NoError(t, signer.Connect(ctx))
	pubkey, err = signer.GetPublicKey(ctx)
	require.NoError(t, err)
	require.Equal(t, "pubkey-of-value-v2", pubkey)
	require.Len(t, built, 2)
}

// A credential named by secret id cannot be honoured without a secret store:
// the daemon says so at startup instead of running an attestor that never
// connects.
func TestReleaseAttestorSignerRefNeedsASecretStore(t *testing.T) {
	cfg := &config.Config{}
	cfg.HiveCI.ReleaseAttestor.SignetBunkerURIRef = uuid.NewString()
	_, _, err := newReleaseAttestorSigner(cfg, nil, nil, zap.NewNop())
	require.ErrorContains(t, err, "hiveci.release_attestor.signet_bunker_uri_ref requires a secret store")
}
