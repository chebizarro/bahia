package llm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/secretstore"
)

// SignetGatewayEndpoint binds an exact reference to an already-open store. It
// owns no client or cached secret. The revision pins nonsecret authority for the
// canonical snapshot/fence; neither a label nor this binding grants delivery.
func SignetGatewayEndpoint(ep config.LLMGatewayEndpointConfig, authority config.SecretStoreConfig, requester string, store secretstore.SecretStore) (GatewayHTTPEndpointConfig, string, error) {
	if err := ep.ValidateAdminCredential(authority.Backend); err != nil {
		return GatewayHTTPEndpointConfig{}, "", err
	}
	if ep.AdminCredential == nil || store == nil {
		return GatewayHTTPEndpointConfig{}, "", fmt.Errorf("gateway admin requires a configured Signet credential store and exact reference")
	}
	if _, err := nostr.PubKeyFromHex(requester); err != nil {
		return GatewayHTTPEndpointConfig{}, "", fmt.Errorf("gateway admin requires the actual requester pubkey")
	}
	key := *ep.AdminCredential
	scope, err := secretstore.SystemScope("gateway-admin", key.KeyID)
	if err != nil {
		return GatewayHTTPEndpointConfig{}, "", err
	}
	ref := domain.SecretCredentialRef{Store: secretstore.BackendSignet, CredentialID: key.CredentialID, Version: key.Version}
	if err := secretstore.ValidateRef(ref); err != nil {
		return GatewayHTTPEndpointConfig{}, "", err
	}
	relays := make([]string, 0, len(authority.Signet.Relays))
	for _, relay := range authority.Signet.Relays {
		relays = append(relays, nostrout.NormalizeRelayURL(relay))
	}
	slices.Sort(relays)
	relays = slices.Compact(relays)
	// Key-file paths are deliberately absent: the identity of the open client is
	// the authority, even if a file is replaced at the same path.
	pin := struct {
		Type, Endpoint                  string
		Timeout                         time.Duration
		Requester, Signet, Owner, Label string
		Relays                          []string
		RequestTimeout                  time.Duration
		Reference                       domain.SecretCredentialRef
	}{ep.Type, ep.BaseURL, ep.Timeout, requester, authority.Signet.Pubkey, authority.Signet.Owner, scope.Want(), relays, authority.Signet.RequestTimeout, ref}
	encoded, err := json.Marshal(pin)
	if err != nil {
		return GatewayHTTPEndpointConfig{}, "", fmt.Errorf("encode gateway admin authority")
	}
	endpoint := GatewayHTTPEndpointConfig{Type: ep.Type, BaseURL: ep.BaseURL, Timeout: ep.Timeout,
		TokenProvider: func(ctx context.Context) (*secretstore.Value, error) { return store.Resolve(ctx, ref, scope) },
	}
	if err := validateGatewayEndpoint("", endpoint); err != nil {
		return GatewayHTTPEndpointConfig{}, "", err
	}
	return endpoint, fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)), nil
}
