// Package gatewayadmin provides a local encrypted Signet protocol fixture for
// configured CLI/app gateway tests. It is not deployed Signet acceptance.
package gatewayadmin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip44"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Signet owns a single exact-version credential for one explicit requester.
type Signet struct {
	Pubkey     nostr.PubKey
	RelayURL   string
	Deliveries atomic.Int32
}

// NewSignet starts the recipient-authenticated relay and a one-credential vault.
func NewSignet(t *testing.T, requester nostr.PubKey, owner, id, label, token string) *Signet {
	t.Helper()
	relay := khatru.NewRelay()
	store := &slicestore.SliceStore{}
	require.NoError(t, store.Init())
	t.Cleanup(store.Close)
	relay.UseEventstore(store, 100)
	relay.OnRequest = func(ctx context.Context, filter nostr.Filter) (bool, string) {
		authed, ok := khatru.GetAuthed(ctx)
		if !ok || len(filter.Tags["p"]) != 1 || filter.Tags["p"][0] != authed.Hex() {
			return true, "auth-required: recipient authentication required"
		}
		return false, ""
	}
	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	key := nostr.Generate()
	f := &Signet{Pubkey: key.Public(), RelayURL: "ws" + strings.TrimPrefix(server.URL, "http")}
	budget := nostrout.PurposeBudget{RatePerMinute: 600000, Burst: 10000}
	admission := nostrout.New(nostrout.Config{Aggregate: budget, RelayWire: budget, RelayWirePriority: budget,
		PurposeBudgets:        map[nostrout.Purpose]nostrout.PurposeBudget{nostrout.PurposePriority: budget, nostrout.PurposeState: budget, nostrout.PurposeGeneral: budget},
		MaxActivePublications: 1000, MaxRelayIdentities: 1000, MaxOpaqueWaiters: 1000})
	pool := nostrpool.NewRelayPool([]string{f.RelayURL}, zap.NewNop(), nostrpool.WithAuthSigner(keyer.NewPlainKeySigner(key)), nostrpool.WithOutboundAdmission(admission))
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	sub, err := pool.SubscribeWithOptions(ctx, []nostr.Filter{{Kinds: []nostr.Kind{nostr.KindGiftWrap}, Tags: nostr.TagMap{"p": []string{key.Public().Hex()}}}}, nostrpool.SubscribeOptions{})
	require.NoError(t, err)
	select {
	case <-sub.EndOfStoredEvents:
	case <-time.After(10 * time.Second):
		t.Fatal("Signet fixture did not reach EOSE")
	}
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); sub.Close(); <-done })
	go func() {
		defer close(done)
		for gift := range sub.Events {
			if ctx.Err() != nil {
				return
			}
			var seal, rumor nostr.Event
			decrypt := func(from nostr.PubKey, content string, into *nostr.Event) bool {
				conversation, err := nip44.GenerateConversationKey(from, key)
				if err != nil {
					return false
				}
				plain, err := nip44.Decrypt(content, conversation)
				return err == nil && json.Unmarshal([]byte(plain), into) == nil
			}
			if !decrypt(gift.PubKey, gift.Content, &seal) || !seal.CheckID() || !seal.VerifySignature() || seal.PubKey != requester ||
				!decrypt(seal.PubKey, seal.Content, &rumor) || rumor.PubKey != requester {
				continue
			}
			var request struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal([]byte(rumor.Content), &request) != nil {
				continue
			}
			var result any
			switch request.Method {
			case "credential/inspect":
				if request.Params["credential_id"] != id {
					t.Error("unexpected credential reference")
					continue
				}
				result = map[string]any{"credential_id": id, "agent_id": owner, "label": label, "secret_type": "credential", "version": 1, "active_version": 1, "status": "active", "created_at": 1700000000}
			case "credential/deliver":
				if request.Params["credential_id"] != id || request.Params["agent_id"] != owner || request.Params["expected_version"] != float64(1) {
					t.Error("unexpected delivery authority")
					continue
				}
				f.Deliveries.Add(1)
				result = map[string]any{"credential_id": id, "agent_id": owner, "version": 1, "payload_b64": base64.StdEncoding.EncodeToString([]byte(token)), "lease_id": strings.Repeat("e", 32), "lease_expires_at": time.Now().Add(time.Minute).Unix()}
			default:
				t.Errorf("unexpected credential method: %s", request.Method)
				continue
			}
			content, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			if err != nil {
				t.Error(err)
				continue
			}
			at := nostr.Timestamp(time.Now().Add(-47 * time.Hour).Unix())
			reply := nostr.Event{PubKey: key.Public(), Kind: nostr.KindDirectMessage, CreatedAt: at, Content: string(content), Tags: nostr.Tags{{"p", requester.Hex()}}}
			reply.ID = reply.GetID()
			conversation, err := nip44.GenerateConversationKey(requester, key)
			if err != nil {
				t.Error(err)
				continue
			}
			sealed, err := nip44.Encrypt(reply.String(), conversation)
			if err != nil {
				t.Error(err)
				continue
			}
			replySeal := nostr.Event{Kind: nostr.KindSeal, CreatedAt: at, Content: sealed, Tags: nostr.Tags{}}
			if err := replySeal.Sign(key); err != nil {
				t.Error(err)
				continue
			}
			ephemeral := nostr.Generate()
			conversation, err = nip44.GenerateConversationKey(requester, ephemeral)
			if err != nil {
				t.Error(err)
				continue
			}
			wrapped, err := nip44.Encrypt(replySeal.String(), conversation)
			if err != nil {
				t.Error(err)
				continue
			}
			replyGift := nostr.Event{Kind: nostr.KindGiftWrap, CreatedAt: at, Content: wrapped, Tags: nostr.Tags{{"p", requester.Hex()}}}
			if err := replyGift.Sign(ephemeral); err != nil {
				t.Error(err)
				continue
			}
			if _, err := pool.Publish(ctx, replyGift); err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		}
	}()
	return f
}
