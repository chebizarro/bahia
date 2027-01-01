package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/stretchr/testify/require"
)

type gatewayAdminStore struct {
	secretstore.SecretStore
	resolve func(context.Context, domain.SecretCredentialRef, secretstore.Scope) (*secretstore.Value, error)
}

func (s gatewayAdminStore) Resolve(ctx context.Context, r domain.SecretCredentialRef, scope secretstore.Scope) (*secretstore.Value, error) {
	return s.resolve(ctx, r, scope)
}

func adminConfig() (config.LLMGatewayEndpointConfig, config.SecretStoreConfig, string) {
	return config.LLMGatewayEndpointConfig{Type: "http", BaseURL: "http://gateway.internal", Timeout: time.Second,
			AdminCredential: &config.SystemKeyConfig{KeyID: "fleet", CredentialID: "cred_" + strings.Repeat("a", 64), Version: 3}},
		config.SecretStoreConfig{Backend: "signet", Signet: config.SecretStoreSignetConfig{Pubkey: nostr.Generate().Public().Hex(), Owner: "operator-vault", Relays: []string{"wss://signet.internal/"}, RequestTimeout: time.Second}}, nostr.Generate().Public().Hex()
}

func TestSignetGatewayPerRequestLeaseAndCleanup(t *testing.T) {
	ep, authority, requester := adminConfig()
	calls := 0
	var values []*secretstore.Value
	var buffers [][]byte
	store := gatewayAdminStore{resolve: func(ctx context.Context, ref domain.SecretCredentialRef, scope secretstore.Scope) (*secretstore.Value, error) {
		require.NoError(t, ctx.Err())
		require.Equal(t, domain.SecretCredentialRef{Store: "signet", CredentialID: ep.AdminCredential.CredentialID, Version: 3}, ref)
		require.Equal(t, "bahia-system/gateway-admin/fleet", scope.Want())
		require.False(t, scope.Admits("bahia-system/gateway-admin/fleet/suffix"))
		calls++
		b := []byte(fmt.Sprintf("token-%d", calls))
		buffers = append(buffers, b)
		v := secretstore.NewValue(b, time.Now().Add(time.Minute))
		values = append(values, v)
		return v, nil
	}}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		require.Equal(t, fmt.Sprintf("Bearer token-%d", requests), r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/routes/chat":
			_, _ = w.Write([]byte(`{"route_name":"chat"}`))
		case "/api/v1/namespace":
			_, _ = w.Write([]byte(`{"namespace_id":"physical","complete":true,"routes":[]}`))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	ep.BaseURL = server.URL
	bound, revision, err := SignetGatewayEndpoint(ep, authority, requester, store)
	require.NoError(t, err)
	require.NotEmpty(t, revision)
	// The closure must not follow mutable config pointers after snapshot pinning.
	ep.AdminCredential.Version = 4
	manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": bound}}, server.Client())
	for range 2 {
		_, err = manager.InspectNamespace(t.Context(), "fleet")
		require.NoError(t, err)
		_, err = manager.GetRoute(t.Context(), "fleet", "chat")
		require.NoError(t, err)
	}
	require.Equal(t, 4, calls)
	require.Equal(t, 4, requests)
	for i, v := range values {
		require.Empty(t, v.Bytes())
		require.Equal(t, make([]byte, len(buffers[i])), buffers[i])
	}
}

func TestSignetGatewayRefusalsBeforeHTTPAndNoLeak(t *testing.T) {
	for _, namespace := range []bool{false, true} {
		for _, kind := range []string{"denied", "version", "expired", "empty", "invalid-header", "unknown", "canceled", "transport", "body", "decode", "identity", "redirect"} {
			t.Run(fmt.Sprintf("namespace=%t/%s", namespace, kind), func(t *testing.T) {
				const secret = "admin-canary-never-report"
				ep, authority, requester := adminConfig()
				requests := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					switch kind {
					case "body":
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(secret))
					case "decode":
						_, _ = w.Write([]byte(`{"status":"` + secret + `","route_name":[]}`))
					case "identity":
						_, _ = w.Write([]byte(`{"route_name":"` + secret + `"}`))
					case "redirect":
						w.Header().Set("Location", "/secret/"+secret)
						w.WriteHeader(http.StatusFound)
					default:
						t.Error("request must fail before HTTP")
					}
				}))
				defer server.Close()
				ep.BaseURL = server.URL
				var v *secretstore.Value
				store := gatewayAdminStore{resolve: func(ctx context.Context, _ domain.SecretCredentialRef, _ secretstore.Scope) (*secretstore.Value, error) {
					switch kind {
					case "denied":
						return nil, fmt.Errorf("%w: %s", secretstore.ErrDenied, secret)
					case "version":
						return nil, fmt.Errorf("%w: %s", secretstore.ErrVersionMismatch, secret)
					case "unknown":
						return nil, errors.New(secret)
					case "canceled":
						return nil, ctx.Err()
					}
					data := []byte(secret)
					lease := time.Now().Add(time.Minute)
					if kind == "empty" {
						data = nil
					}
					if kind == "expired" {
						lease = time.Now().Add(-time.Minute)
					}
					if kind == "invalid-header" {
						data = []byte(secret + "\r\n")
					}
					v = secretstore.NewValue(data, lease)
					return v, nil
				}}
				bound, _, err := SignetGatewayEndpoint(ep, authority, requester, store)
				require.NoError(t, err)
				client := server.Client()
				if kind == "transport" {
					client = &http.Client{Transport: gatewayErrorTransport{secret}}
				}
				manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": bound}}, client)
				ctx := t.Context()
				if kind == "canceled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				if namespace {
					_, err = manager.InspectNamespace(ctx, "fleet")
					require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
				} else {
					_, err = manager.GetRoute(ctx, "fleet", "chat")
				}
				require.Error(t, err)
				require.NotContains(t, err.Error(), secret)
				if kind == "denied" {
					require.ErrorIs(t, err, secretstore.ErrDenied)
				}
				if kind == "version" {
					require.ErrorIs(t, err, secretstore.ErrVersionMismatch)
				}
				if v != nil {
					require.Empty(t, v.Bytes())
				}
				if kind == "body" || kind == "decode" || kind == "identity" || kind == "redirect" {
					require.Equal(t, 1, requests)
				} else {
					require.Zero(t, requests)
				}
			})
		}
	}
}

type gatewayErrorTransport struct{ secret string }

func (r gatewayErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("client URL and credential: %s", r.secret)
}

func TestSignetGatewayAdminRevisionPinsAuthorityNotPathsOrValues(t *testing.T) {
	ep, authority, requester := adminConfig()
	store := gatewayAdminStore{resolve: func(context.Context, domain.SecretCredentialRef, secretstore.Scope) (*secretstore.Value, error) {
		t.Fatal("revision must never resolve a credential")
		return nil, nil
	}}
	_, original, err := SignetGatewayEndpoint(ep, authority, requester, store)
	require.NoError(t, err)
	for _, change := range []string{"endpoint", "type", "timeout", "requester", "signet", "owner", "relay", "request-timeout", "label", "id", "version", "key-path", "relay-normalization"} {
		t.Run(change, func(t *testing.T) {
			e, a, r := ep, authority, requester
			key := *ep.AdminCredential
			e.AdminCredential = &key
			switch change {
			case "endpoint":
				e.BaseURL += "/admin"
			case "type":
				e.Type = ""
			case "timeout":
				e.Timeout++
			case "requester":
				r = nostr.Generate().Public().Hex()
			case "signet":
				a.Signet.Pubkey = nostr.Generate().Public().Hex()
			case "owner":
				a.Signet.Owner = "other-owner"
			case "relay":
				a.Signet.Relays = []string{"wss://other-signet.internal"}
			case "request-timeout":
				a.Signet.RequestTimeout++
			case "label":
				e.AdminCredential.KeyID = "other"
			case "id":
				e.AdminCredential.CredentialID = "cred_" + strings.Repeat("b", 64)
			case "version":
				e.AdminCredential.Version++
			case "key-path":
				a.Signet.ClientKeyFile = "/a/different/file"
			case "relay-normalization":
				a.Signet.Relays = []string{"wss://SIGNET.internal", "wss://signet.internal/"}
			}
			_, revision, err := SignetGatewayEndpoint(e, a, r, store)
			require.NoError(t, err)
			if change == "key-path" || change == "relay-normalization" {
				require.Equal(t, original, revision)
			} else {
				require.NotEqual(t, original, revision)
			}
		})
	}
}
