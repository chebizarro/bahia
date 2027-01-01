package signet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	"github.com/openagentsinc/bahia/internal/nostrout"
)

// managementIdentity supplies authenticated private management transport without
// coupling the wire representation to a remote NIP-46 bunker.
type managementIdentity interface {
	GetPublicKey(context.Context) (nostr.PubKey, error)
	SignEvent(context.Context, *nostr.Event) error
	NIP44Encrypt(context.Context, nostr.PubKey, string) (string, error)
	NIP44Decrypt(context.Context, nostr.PubKey, string) (string, error)
}

var _ managementIdentity = (*nostrout.Bunker)(nil)

func newManagementGiftWrap(ctx context.Context, identity managementIdentity, recipient, sender nostr.PubKey, body []byte) (nostr.Event, error) {
	var none nostr.Event
	rumor := nostr.Event{
		// Signet carries ContextVM JSON inside a NIP-17 private direct
		// message, then NIP-59 gift-wraps that event. The outer subscription
		// includes kind 25910 for direct intents, but gift-wrapped intents must
		// use the NIP-17 inner kind or Signet's decoder rejects them.
		Kind:      nostr.KindDirectMessage,
		Content:   string(body),
		Tags:      nostr.Tags{nostr.Tag{"p", recipient.Hex()}},
		CreatedAt: nostr.Now(),
		PubKey:    sender,
	}
	rumor.ID = rumor.GetID()
	rumorCiphertext, err := identity.NIP44Encrypt(ctx, recipient, rumor.String())
	if err != nil {
		return none, fmt.Errorf("encrypt Signet management rumor: %w", err)
	}
	seal := nostr.Event{
		Kind:      nostr.KindSeal,
		Content:   rumorCiphertext,
		CreatedAt: nostr.Now(),
		Tags:      nostr.Tags{},
	}
	if err := identity.SignEvent(ctx, &seal); err != nil {
		return none, fmt.Errorf("sign Signet management seal: %w", err)
	}
	nonceKey := nostr.Generate()
	conversationKey, err := nip44.GenerateConversationKey(recipient, nonceKey)
	if err != nil {
		return none, fmt.Errorf("derive Signet gift-wrap key: %w", err)
	}
	sealCiphertext, err := nip44.Encrypt(seal.String(), conversationKey)
	if err != nil {
		return none, fmt.Errorf("encrypt Signet management seal: %w", err)
	}
	gift := nostr.Event{
		Kind:      signetKindGiftWrap,
		Content:   sealCiphertext,
		CreatedAt: nostr.Now(),
		Tags:      nostr.Tags{nostr.Tag{"p", recipient.Hex()}},
	}
	if err := gift.Sign(nonceKey); err != nil {
		return none, fmt.Errorf("sign Signet management gift-wrap: %w", err)
	}
	return gift, nil
}

// exchangeManagement requires both an actual relay OK/duplicate and a verified
// correlated authority reply. Neither a fast reply nor EOSE is a publish receipt.
func exchangeManagement(ctx context.Context, pool *nostrpool.RelayPool, replies *managementReplyStream, identity managementIdentity, id string, body []byte) (signetJSONRPCResponse, error) {
	var none signetJSONRPCResponse
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	response, unregister, err := replies.register(ctx, id)
	if err != nil {
		return none, err
	}
	defer unregister()
	gift, err := newManagementGiftWrap(ctx, identity, replies.signetPK, replies.provisioner, body)
	if err != nil {
		return none, err
	}
	published := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		results, err := pool.PublishWithResults(ctx, gift)
		for _, result := range results {
			if result.Error == nil && !result.Cached && (result.Accepted || result.IsDuplicate()) && !result.IsRateLimited() && !nostrout.IsAuthRequiredReason(result.Reason) && !nostrout.IsBlockedReason(result.Reason) && !strings.HasPrefix(strings.TrimSpace(result.Reason), "invalid:") {
				published <- nil
				return
			}
		}
		if err == nil {
			err = errors.New("no relay accepted Signet management request")
		}
		published <- err
	}()
	defer func() { cancel(); <-done }()
	var reply *signetJSONRPCResponse
	accepted := false
	for {
		if accepted && reply != nil {
			return *reply, nil
		}
		select {
		case r := <-response:
			if r.err != nil {
				return none, r.err
			}
			if r.response.ID != id {
				return none, errAdmissionJSON
			}
			reply = &r.response
			response = nil
		case err := <-published:
			if err != nil {
				return none, err
			}
			accepted = true
			published = nil
		case <-replies.done:
			return none, ErrNotConnected
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
}

func decodeAdmissionResponse(data []byte, out *signetJSONRPCResponse) error {
	var fields map[string]json.RawMessage
	if err := DecodeBackendAdmissionJSON(data, &fields); err != nil || len(fields) != 3 {
		return errAdmissionJSON
	}
	if _, ok := fields["jsonrpc"]; !ok {
		return errAdmissionJSON
	}
	if _, ok := fields["id"]; !ok {
		return errAdmissionJSON
	}
	result, hasResult := fields["result"]
	errorBody, hasError := fields["error"]
	if hasResult == hasError || hasResult && string(result) == "null" {
		return errAdmissionJSON
	}
	if hasError {
		if _, err := admissionFields(errorBody, "code", "message", "data"); err != nil {
			return errAdmissionJSON
		}
	}
	if err := DecodeBackendAdmissionJSON(data, out); err != nil || out.JSONRPC != "2.0" || !admissionUUID.MatchString(out.ID) || hasError && out.Error == nil {
		return errAdmissionJSON
	}
	return nil
}
