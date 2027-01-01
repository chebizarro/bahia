package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openagentsinc/bahia/internal/relayguard"
)

// SecretStoreBackendSignet selects Signet's generic secret store.
const SecretStoreBackendSignet = "signet"

const defaultSecretStoreRequestTimeout = 30 * time.Second

// SecretStoreConfig selects the external store that holds secret values
// (docs/architecture/secret-store.md). An empty backend leaves secret values
// in Bahia's legacy store and refuses reference-only secret intents.
type SecretStoreConfig struct {
	// Backend is "" or "signet".
	Backend string                  `koanf:"backend" yaml:"backend" secret:"false"`
	Signet  SecretStoreSignetConfig `koanf:"signet" yaml:"signet"`
	// SystemKeys references the daemon's own data keys, held in the store
	// under bahia-system/<purpose>/<key-id> labels and resolved at startup.
	SystemKeys SystemKeysConfig `koanf:"system_keys" yaml:"system_keys"`
}

// SystemKeysConfig lists, per purpose, the store credentials holding the
// daemon's data keys. The first entry of a purpose is its active key; later
// entries are read-only keys that still decrypt older data.
type SystemKeysConfig struct {
	// AssistantTranscript encrypts assistant transcripts and execution
	// checkpoints. Required when assistant.enabled is true.
	AssistantTranscript []SystemKeyConfig `koanf:"assistant_transcript" yaml:"assistant_transcript"`
	// ConfidentialDedupe keys the state_hash HMAC of confidential cp-state
	// records; at most one. Without it confidential records are not
	// published.
	ConfidentialDedupe []SystemKeyConfig `koanf:"confidential_dedupe" yaml:"confidential_dedupe"`
}

// SystemKeyConfig references one system data key: Signet credential
// CredentialID at Version, labelled bahia-system/<purpose>/<KeyID>.
type SystemKeyConfig struct {
	KeyID        string `koanf:"key_id" yaml:"key_id" secret:"false"`
	CredentialID string `koanf:"credential_id" yaml:"credential_id" secret:"false"`
	Version      int    `koanf:"version" yaml:"version" secret:"false"`
}

var (
	systemKeyIDPattern        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	signetCredentialIDPattern = regexp.MustCompile(`^cred_[0-9a-f]{64}$`)
)

func (s *SystemKeysConfig) validate(backend string) error {
	if backend == "" && (len(s.AssistantTranscript) > 0 || len(s.ConfidentialDedupe) > 0) {
		return fmt.Errorf("config validation failed: secret_store.system_keys require secret_store.backend=signet")
	}
	if len(s.ConfidentialDedupe) > 1 {
		return fmt.Errorf("config validation failed: secret_store.system_keys.confidential_dedupe takes one key; replacing it republishes each confidential record once")
	}
	for purpose, keys := range map[string][]SystemKeyConfig{"assistant_transcript": s.AssistantTranscript, "confidential_dedupe": s.ConfidentialDedupe} {
		seen := map[string]struct{}{}
		for i := range keys {
			key := &keys[i]
			key.KeyID = strings.TrimSpace(key.KeyID)
			key.CredentialID = strings.ToLower(strings.TrimSpace(key.CredentialID))
			if !systemKeyIDPattern.MatchString(key.KeyID) {
				return fmt.Errorf("config validation failed: secret_store.system_keys.%s[%d].key_id must match %s", purpose, i, systemKeyIDPattern)
			}
			if _, dup := seen[key.KeyID]; dup {
				return fmt.Errorf("config validation failed: secret_store.system_keys.%s key_id %q is listed twice", purpose, key.KeyID)
			}
			seen[key.KeyID] = struct{}{}
			if !signetCredentialIDPattern.MatchString(key.CredentialID) {
				return fmt.Errorf("config validation failed: secret_store.system_keys.%s[%d].credential_id must be a Signet credential id (cred_ and 64 hex)", purpose, i)
			}
			if key.Version < 1 {
				return fmt.Errorf("config validation failed: secret_store.system_keys.%s[%d].version must be >= 1", purpose, i)
			}
		}
	}
	return nil
}

// SecretStoreSignetConfig addresses Signet's credential management plane.
type SecretStoreSignetConfig struct {
	// Pubkey is Signet's management identity (its [nostr] bunker_pubkey).
	Pubkey string `koanf:"pubkey" yaml:"pubkey" secret:"false"`
	// Relays carry the gift-wrapped requests and Signet's replies. They are
	// this store's own explicit allowlist: relays Signet and the daemon both
	// use, never a well-known public relay. They need not be control-plane
	// relays (nostr.controlled_relays); the store never publishes the
	// control plane.
	Relays []string `koanf:"relays" yaml:"relays" secret:"false"`
	// ClientKeyFile is an absolute path to the dedicated requester key (64
	// hex) Signet authorizes for delivery. It must not be the service key;
	// startup refuses a key whose pubkey is the service pubkey.
	ClientKeyFile string `koanf:"client_key_file" yaml:"client_key_file" secret:"false"`
	// Owner is the Signet agent id that owns Bahia's credentials.
	Owner string `koanf:"owner" yaml:"owner" secret:"false"`
	// RequestTimeout bounds each Signet round trip. Zero uses 30s.
	RequestTimeout time.Duration `koanf:"request_timeout" yaml:"request_timeout" secret:"false"`
}

func (s *SecretStoreConfig) validate() error {
	s.Backend = strings.ToLower(strings.TrimSpace(s.Backend))
	sig := &s.Signet
	sig.Pubkey = strings.ToLower(strings.TrimSpace(sig.Pubkey))
	sig.Relays = normalizeRelayList(sig.Relays)
	sig.ClientKeyFile = strings.TrimSpace(sig.ClientKeyFile)
	sig.Owner = strings.TrimSpace(sig.Owner)
	if err := s.SystemKeys.validate(s.Backend); err != nil {
		return err
	}
	switch s.Backend {
	case "":
		if sig.Pubkey != "" || len(sig.Relays) > 0 || sig.ClientKeyFile != "" || sig.Owner != "" || sig.RequestTimeout != 0 {
			return fmt.Errorf("config validation failed: secret_store.signet settings require secret_store.backend=signet")
		}
		return nil
	case SecretStoreBackendSignet:
	default:
		return fmt.Errorf("config validation failed: secret_store.backend must be empty or %q", SecretStoreBackendSignet)
	}
	if !isHexKey(sig.Pubkey) {
		return fmt.Errorf("config validation failed: secret_store.signet.pubkey must be 64 hex characters")
	}
	if len(sig.Relays) == 0 {
		return fmt.Errorf("config validation failed: secret_store.signet.relays must name at least one relay")
	}
	for _, relay := range sig.Relays {
		u, err := url.Parse(relay)
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
			return fmt.Errorf("config validation failed: secret_store.signet.relays: %q is not a ws:// or wss:// URL", relay)
		}
		// Secret requests and deliveries never touch a public relay, even
		// encrypted; nostr.allowed_public_relays does not apply here.
		if relayguard.IsWellKnownPublic(relay) {
			return fmt.Errorf("config validation failed: secret_store.signet.relays: %q is a public relay; secret delivery uses only relays you operate", relay)
		}
	}
	if sig.ClientKeyFile == "" || !filepath.IsAbs(sig.ClientKeyFile) {
		return fmt.Errorf("config validation failed: secret_store.signet.client_key_file must be an absolute path")
	}
	if sig.Owner == "" || len(sig.Owner) > 128 {
		return fmt.Errorf("config validation failed: secret_store.signet.owner must name the Signet agent that owns Bahia's credentials (at most 128 characters)")
	}
	if sig.RequestTimeout < 0 {
		return fmt.Errorf("config validation failed: secret_store.signet.request_timeout must not be negative")
	}
	if sig.RequestTimeout == 0 {
		sig.RequestTimeout = defaultSecretStoreRequestTimeout
	}
	return nil
}

// ValidateAdminCredential checks configured gateway references even when LLM
// reconciliation is disabled, since the offline ownership CLI uses them too.
func (g LLMGatewayEndpointConfig) ValidateAdminCredential(backend string) error {
	if g.AdminCredential == nil {
		return nil
	}
	if backend != SecretStoreBackendSignet {
		return fmt.Errorf("admin_credential requires secret_store.backend=signet")
	}
	if g.AuthToken != "" || g.AuthTokenFile != "" {
		return fmt.Errorf("admin_credential excludes auth_token and auth_token_file")
	}
	c := g.AdminCredential
	if !systemKeyIDPattern.MatchString(c.KeyID) {
		return fmt.Errorf("admin_credential.key_id must match %s", systemKeyIDPattern)
	}
	if !signetCredentialIDPattern.MatchString(c.CredentialID) || c.Version < 1 {
		return fmt.Errorf("admin_credential requires a Signet credential_id and positive version")
	}
	return nil
}
