package signet

import (
	"context"
	"fmt"
	"os"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"go.uber.org/zap"
)

// secretStoreClientKeyEnv is refused: the requester key comes only from a
// mounted file (secret_store.signet.client_key_file).
const secretStoreClientKeyEnv = "BAHIA_SECRET_STORE_SIGNET_CLIENT_KEY"

// OpenConfiguredCredentialStore opens the external secret store selected by
// secret_store.backend, or returns nil when none is configured. The store's
// requester identity must differ from the service identity: a leaked
// service key must not be able to request secret values
// (docs/architecture/secret-store.md). A missing or invalid service public key
// refuses before the requester is loaded or a relay client is constructed.
func OpenConfiguredCredentialStore(ctx context.Context, cfg *config.Config, servicePubkey string, admission *nostrout.Admission, logger *zap.Logger) (*CredentialStore, error) {
	if cfg.SecretStore.Backend != config.SecretStoreBackendSignet {
		return nil, nil
	}
	serviceIdentity, err := nostr.PubKeyFromHex(servicePubkey)
	if err != nil || serviceIdentity == nostr.ZeroPK {
		return nil, fmt.Errorf("secret store requires a known service public key to establish requester identity separation")
	}
	sc := cfg.SecretStore.Signet
	info, err := os.Lstat(sc.ClientKeyFile)
	if err != nil {
		return nil, fmt.Errorf("secret_store.signet.client_key_file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("secret_store.signet.client_key_file must be a regular file, not a symlink or device")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("secret_store.signet.client_key_file must not be accessible by group or others (mode %#o)", info.Mode().Perm())
	}
	raw, err := config.LoadPrivateKey(sc.ClientKeyFile, secretStoreClientKeyEnv)
	if err != nil {
		return nil, fmt.Errorf("read secret_store.signet.client_key_file: %w", err)
	}
	clientKey, err := nostrutil.SecretKeyFromHex(raw)
	if err != nil {
		return nil, fmt.Errorf("secret_store.signet.client_key_file: %w", err)
	}
	if clientKey.Public() == serviceIdentity {
		return nil, fmt.Errorf("secret_store.signet.client_key_file holds the service key; the secret store requester must be a separate identity")
	}
	signetPK, err := nostr.PubKeyFromHex(sc.Pubkey)
	if err != nil {
		return nil, fmt.Errorf("secret_store.signet.pubkey: %w", err)
	}
	store, err := OpenCredentialStore(ctx, CredentialStoreConfig{
		SignetPubkey:      signetPK,
		Relays:            sc.Relays,
		ClientKey:         clientKey,
		Owner:             sc.Owner,
		RequestTimeout:    sc.RequestTimeout,
		ClosedRetryBudget: cfg.Nostr.ClosedRetryBudget,
		OutboundAdmission: admission,
	}, logger)
	if err != nil {
		return nil, err
	}
	logger.Info("secret store configured", zap.String("backend", cfg.SecretStore.Backend),
		zap.String("requester_pubkey", clientKey.Public().Hex()), zap.String("owner", sc.Owner))
	return store, nil
}

// RequesterPubkey is the actual identity of this open store, not its key-file path.
func (s *CredentialStore) RequesterPubkey() string { return s.clientPK.Hex() }
