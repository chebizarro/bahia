package app

import (
	"context"
	"fmt"
	"sync"

	"fiatjaf.com/nostr"
	hiveciAdapter "github.com/openagentsinc/bahia/internal/adapters/hiveci"
	signetAdapter "github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"go.uber.org/zap"
)

// newReleaseAttestorSigner connects the release attestor to its own Signet
// identity. The service key never signs a release attestation.
func newReleaseAttestorSigner(cfg *config.Config, relays []string, secrets *secretstore.TextResolver, logger *zap.Logger) (hiveciAdapter.ReleaseAttestationSigner, *signetAdapter.ConnectionManager, error) {
	attestor := cfg.HiveCI.ReleaseAttestor
	credential := func(text, ref, name string) (func(context.Context) (string, error), error) {
		if ref == "" {
			return func(context.Context) (string, error) { return text, nil }, nil
		}
		if secrets == nil {
			return nil, fmt.Errorf("hiveci.release_attestor.%s_ref requires a secret store", name)
		}
		return newHeldSecret(secrets, ref, "release attestor Signet credential (hiveci.release_attestor."+name+"_ref)").get, nil
	}
	bunkerURI, err := credential(attestor.SignetBunkerURI, attestor.SignetBunkerURIRef, "signet_bunker_uri")
	if err != nil {
		return nil, nil, err
	}
	clientKey, err := credential(attestor.SignetClientSecretKey, attestor.SignetClientSecretKeyRef, "signet_client_secret_key")
	if err != nil {
		return nil, nil, err
	}
	signer := &releaseAttestorSigner{bunkerURI: bunkerURI, clientKey: clientKey,
		build: func(bunkerURI, clientKey string) (releaseAttestorClient, error) {
			return signetAdapter.NewClient(signetAdapter.Config{
				BunkerURI:         bunkerURI,
				Relays:            relays,
				ClientSecretKey:   clientKey,
				RequireReal:       !cfg.DevMode,
				AllowMock:         cfg.DevMode,
				ClosedRetryBudget: cfg.Nostr.ClosedRetryBudget,
			}, logger)
		}}
	manager := signetAdapter.NewConnectionManager(signer, signetAdapter.ConnectionManagerConfig{
		Name: "release-attestor", AttemptTimeout: attestor.SignetConnectTimeout, Logger: logger,
	})
	logger.Info("release attestor Signet client configured for asynchronous connection")
	return signer, manager, nil
}

type releaseAttestorClient interface {
	signetAdapter.ManagedClient
	hiveciAdapter.ReleaseAttestationSigner
}

// releaseAttestorSigner is the attestor's Signet connection. Its two
// credentials are read when a connection is made, not at startup: a
// credential kept in the secret store is not available until the store is,
// and the daemon must start without it. Each new connection reads them
// again, so a credential that was re-pointed or revoked takes effect at the
// next reconnect. Until a connection exists nothing is signed.
type releaseAttestorSigner struct {
	bunkerURI, clientKey func(context.Context) (string, error)
	build                func(bunkerURI, clientKey string) (releaseAttestorClient, error)

	mu     sync.Mutex
	client releaseAttestorClient
}

func (s *releaseAttestorSigner) current() releaseAttestorClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// Connect implements signetAdapter.ManagedClient.
func (s *releaseAttestorSigner) Connect(ctx context.Context) error {
	bunkerURI, err := s.bunkerURI(ctx)
	if err != nil {
		return err
	}
	clientKey, err := s.clientKey(ctx)
	if err != nil {
		return err
	}
	client, err := s.build(bunkerURI, clientKey)
	if err != nil {
		return fmt.Errorf("initialize release attestor Signet client: %w", err)
	}
	// The connection manager closes one connection before it makes the
	// next, so there is no earlier client here to replace.
	s.mu.Lock()
	if s.client != nil {
		s.mu.Unlock()
		return fmt.Errorf("release attestor Signet client is already connected")
	}
	s.client = client
	s.mu.Unlock()
	return client.Connect(ctx)
}

// Ping implements signetAdapter.ManagedClient.
func (s *releaseAttestorSigner) Ping(ctx context.Context) error {
	client := s.current()
	if client == nil {
		return signetAdapter.ErrNotConnected
	}
	return client.Ping(ctx)
}

// IsConnected implements signetAdapter.ManagedClient.
func (s *releaseAttestorSigner) IsConnected() bool {
	client := s.current()
	return client != nil && client.IsConnected()
}

// Close implements signetAdapter.ManagedClient. It drops the client, and
// with it the credential text the client holds.
func (s *releaseAttestorSigner) Close() error {
	s.mu.Lock()
	client := s.client
	s.client = nil
	s.mu.Unlock()
	if client == nil {
		return nil
	}
	return client.Close()
}

// GetPublicKey implements hiveciAdapter.ReleaseAttestationSigner.
func (s *releaseAttestorSigner) GetPublicKey(ctx context.Context) (string, error) {
	client := s.current()
	if client == nil {
		return "", signetAdapter.ErrNotConnected
	}
	return client.GetPublicKey(ctx)
}

// Sign implements hiveciAdapter.ReleaseAttestationSigner.
func (s *releaseAttestorSigner) Sign(ctx context.Context, event *nostr.Event) error {
	client := s.current()
	if client == nil {
		return signetAdapter.ErrNotConnected
	}
	return client.Sign(ctx, event)
}
