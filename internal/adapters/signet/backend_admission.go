package signet

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"go.uber.org/zap"
)

// BackendAdmissionConfig contains only public pins and bounded transport settings.
type BackendAdmissionConfig struct {
	AuthorityID  string   `json:"authority_id"`
	SignetPubkey string   `json:"signet_pubkey"`
	Relays       []string `json:"relays"`
	ProfileHash  string   `json:"profile_hash"`
	TimeoutMS    int      `json:"timeout_ms"`
}

// ParseBackendAdmissionConfig validates a closed public helper configuration.
func ParseBackendAdmissionConfig(data []byte) (BackendAdmissionConfig, error) {
	var c BackendAdmissionConfig
	if _, err := admissionFields(data, "authority_id", "signet_pubkey", "relays", "profile_hash", "timeout_ms"); err != nil {
		return c, err
	}
	if err := DecodeBackendAdmissionJSON(data, &c); err != nil {
		return c, err
	}
	return c, c.validate()
}

func (c BackendAdmissionConfig) validate() error {
	if !admissionUUID.MatchString(c.AuthorityID) || !admissionKey.MatchString(c.SignetPubkey) || !admissionDigest.MatchString(c.ProfileHash) || c.TimeoutMS < 100 || c.TimeoutMS > 120000 || len(c.Relays) < 1 || len(c.Relays) > 8 {
		return errAdmissionJSON
	}
	seen := make(map[string]bool)
	for _, relay := range c.Relays {
		u, err := url.Parse(relay)
		if err != nil || len(relay) > 2048 || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Scheme != "ws" && u.Scheme != "wss" || seen[relay] {
			return errAdmissionJSON
		}
		seen[relay] = true
	}
	return nil
}

// BackendAdmissionError is safe for IPC: it carries fixed codes, not relay or request content.
type BackendAdmissionError struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

func (e *BackendAdmissionError) Error() string {
	return "backend admission " + e.Kind + ": " + e.Reason
}
func admissionInvalid() error {
	return &BackendAdmissionError{Kind: "invalid", Reason: "invalid_request"}
}
func admissionTransport() error {
	return &BackendAdmissionError{Kind: "transport", Reason: "unavailable"}
}

type ramManagementIdentity struct {
	mu     sync.RWMutex
	key    nostr.SecretKey
	closed bool
}

func (r *ramManagementIdentity) GetPublicKey(ctx context.Context) (nostr.PubKey, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || ctx.Err() != nil {
		return nostr.PubKey{}, ErrNotConnected
	}
	return r.key.Public(), nil
}
func (r *ramManagementIdentity) SignEvent(ctx context.Context, e *nostr.Event) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || ctx.Err() != nil {
		return ErrNotConnected
	}
	return e.Sign(r.key)
}
func (r *ramManagementIdentity) crypt(ctx context.Context, peer nostr.PubKey, text string, decrypt bool) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || ctx.Err() != nil {
		return "", ErrNotConnected
	}
	key, err := nip44.GenerateConversationKey(peer, r.key)
	if err != nil {
		return "", err
	}
	defer clear(key[:])
	if decrypt {
		return nip44.Decrypt(text, key)
	}
	return nip44.Encrypt(text, key)
}
func (r *ramManagementIdentity) NIP44Encrypt(ctx context.Context, peer nostr.PubKey, text string) (string, error) {
	return r.crypt(ctx, peer, text, false)
}
func (r *ramManagementIdentity) NIP44Decrypt(ctx context.Context, peer nostr.PubKey, text string) (string, error) {
	return r.crypt(ctx, peer, text, true)
}
func (r *ramManagementIdentity) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.key[:])
	r.closed = true
}

type admissionOffer struct {
	ProtocolVersion int    `json:"protocol_version"`
	AuthorityID     string `json:"authority_id"`
	BackendUUID     string `json:"backend_uuid"`
	BootPubkey      string `json:"boot_pubkey"`
	ProfileHash     string `json:"profile_hash"`
	Generation      string `json:"generation"`
	NamespaceDigest string `json:"namespace_digest"`
}

type admissionOperation struct {
	OpID           string  `json:"op_id"`
	Class          string  `json:"class"`
	ArgumentDigest string  `json:"argument_digest"`
	State          string  `json:"state"`
	Outcome        *string `json:"outcome"`
	ProofDigest    *string `json:"proof_digest"`
}

// Operation request snapshots are immutable; result snapshots observe the
// current backend and can advance after this operation becomes terminal.
type admissionSnapshot struct {
	generation string
	namespace  string
}

type cachedAdmissionOperation struct {
	admissionOperation
	begin    *admissionSnapshot
	terminal *admissionSnapshot
}

type admissionResult struct {
	ProtocolVersion  int                 `json:"protocol_version"`
	AuthorityID      string              `json:"authority_id"`
	BackendUUID      string              `json:"backend_uuid"`
	CorrelationNonce string              `json:"correlation_nonce"`
	Method           string              `json:"method"`
	Revision         string              `json:"revision"`
	Epoch            string              `json:"epoch"`
	SessionID        *string             `json:"session_id"`
	Phase            string              `json:"phase"`
	BootPubkey       *string             `json:"boot_pubkey"`
	ProfileHash      string              `json:"profile_hash"`
	Generation       string              `json:"generation"`
	NamespaceDigest  string              `json:"namespace_digest"`
	Op               *admissionOperation `json:"op"`
	Created          bool                `json:"created"`
}

// BackendAdmissionClient owns one fresh process-local boot identity. It exposes
// only backend-runtime operations, never operator enrollment/activation/sealing.
// Calls are serialized; a transport ambiguity permanently freezes the client.
type BackendAdmissionClient struct {
	mu       sync.Mutex
	config   BackendAdmissionConfig
	identity *ramManagementIdentity
	pool     *nostrpool.RelayPool
	replies  *managementReplyStream
	cancel   context.CancelFunc
	offer    *admissionOffer
	session  *admissionResult
	budget   BackendAdmissionBudget
	ops      map[string]cachedAdmissionOperation
	frozen   bool
}

// NewBackendAdmissionClient creates a RAM-only identity and an admitted relay
// pool. It does not enroll, activate, begin work, read credentials or persist keys.
func NewBackendAdmissionClient(ctx context.Context, config BackendAdmissionConfig) (*BackendAdmissionClient, error) {
	if err := config.validate(); err != nil {
		return nil, admissionInvalid()
	}
	remote, err := nostr.PubKeyFromHex(config.SignetPubkey)
	if err != nil {
		return nil, admissionInvalid()
	}
	ctx, cancel := context.WithCancel(ctx)
	identity := &ramManagementIdentity{key: nostr.Generate()}
	local, err := identity.GetPublicKey(ctx)
	if err != nil {
		cancel()
		identity.close()
		return nil, admissionTransport()
	}
	pool := nostrpool.NewRelayPool(config.Relays, zap.NewNop(), nostrpool.WithAuthSignFunc(identity.SignEvent), nostrpool.WithOutboundAdmission(nostrout.New(nostrout.DefaultConfig())))
	replies := newManagementReplyStreamWithLimits(ctx, pool, identity, remote, local, zap.NewNop(), true)
	return &BackendAdmissionClient{config: config, identity: identity, pool: pool, replies: replies, cancel: cancel, ops: make(map[string]cachedAdmissionOperation)}, nil
}

// Close permanently disarms the client, closes subscriptions and clears the
// owned key buffer. This is not proof of remote provider terminality or a seal.
func (c *BackendAdmissionClient) Close() {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.replies != nil {
		c.replies.Close()
		c.replies = nil
	}
	if c.pool != nil {
		c.pool.Close()
		c.pool = nil
	}
	c.identity.close()
	c.frozen = true
}

// Call implements the closed helper command interface. The IPC id is also the
// authority correlation nonce. It never retries any authority request.
func (c *BackendAdmissionClient) Call(ctx context.Context, id, command string, raw json.RawMessage) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frozen {
		return nil, admissionTransport()
	}
	if err := c.budget.Admit(id, command); err != nil {
		return nil, err
	}
	if command == "offer" {
		return c.makeOffer(ctx, raw)
	}
	if c.offer == nil {
		return nil, admissionInvalid()
	}
	params, err := c.parameters(command, raw)
	if err != nil {
		return nil, err
	}
	params["protocol_version"] = 1
	params["authority_id"] = c.config.AuthorityID
	params["backend_uuid"] = c.offer.BackendUUID
	params["correlation_nonce"] = id
	body, err := json.Marshal(signetJSONRPCRequest{JSONRPC: "2.0", ID: id, Method: "backend/" + command, Params: params})
	if err != nil || len(body) > BackendAdmissionMaxFrame {
		return nil, admissionInvalid()
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.config.TimeoutMS)*time.Millisecond)
	defer cancel()
	response, err := exchangeManagement(ctx, c.pool, c.replies, c.identity, id, body)
	if err != nil {
		c.frozen = true
		return nil, admissionTransport()
	}
	if response.Error != nil {
		if err := validateAdmissionRefusal(response); err != nil {
			c.frozen = true
			return nil, admissionTransport()
		}
		return nil, &BackendAdmissionError{Kind: "refused", Reason: response.Error.Data}
	}
	result, err := c.validateResult(id, command, params, response.Result)
	if err != nil {
		c.frozen = true
		return nil, admissionTransport()
	}
	c.session = &result
	if result.Op != nil {
		cached := c.ops[result.Op.OpID]
		cached.admissionOperation = *result.Op
		if command == "begin" && cached.begin == nil {
			cached.begin = &admissionSnapshot{params["generation"].(string), params["namespace_digest"].(string)}
		}
		if command == "finish" && cached.terminal == nil {
			cached.terminal = &admissionSnapshot{params["generation"].(string), params["namespace_digest"].(string)}
		}
		c.ops[result.Op.OpID] = cached
	}
	return response.Result, nil
}

func (c *BackendAdmissionClient) makeOffer(ctx context.Context, raw []byte) (json.RawMessage, error) {
	if _, err := admissionFields(raw, "backend_uuid", "generation", "namespace_digest"); err != nil {
		return nil, admissionInvalid()
	}
	var p struct {
		BackendUUID     string `json:"backend_uuid"`
		Generation      string `json:"generation"`
		NamespaceDigest string `json:"namespace_digest"`
	}
	if err := DecodeBackendAdmissionJSON(raw, &p); err != nil || !admissionUUID.MatchString(p.BackendUUID) || !admissionDecimal(p.Generation) || !admissionDigest.MatchString(p.NamespaceDigest) {
		return nil, admissionInvalid()
	}
	pk, err := c.identity.GetPublicKey(ctx)
	if err != nil {
		return nil, admissionTransport()
	}
	offer := admissionOffer{1, c.config.AuthorityID, p.BackendUUID, pk.Hex(), c.config.ProfileHash, p.Generation, p.NamespaceDigest}
	if c.offer != nil && *c.offer != offer {
		return nil, admissionInvalid()
	}
	c.offer = &offer
	result, err := json.Marshal(offer)
	return result, err
}

func (c *BackendAdmissionClient) currentSnapshot() (string, string) {
	if c.session != nil {
		return c.session.Generation, c.session.NamespaceDigest
	}
	return c.offer.Generation, c.offer.NamespaceDigest
}

func (c *BackendAdmissionClient) parameters(command string, raw []byte) (map[string]interface{}, error) {
	generation, namespace := c.currentSnapshot()
	fields := map[string][]string{
		"open": {}, "begin": {"op_id", "class", "argument_digest"}, "status": {"op_id"},
		"finish":    {"op_id", "argument_digest", "outcome", "proof_digest", "generation", "namespace_digest"},
		"uncertain": {"op_id", "argument_digest"}, "drain": {"command_id", "expected_revision"}, "detach": {"command_id", "expected_revision"},
	}
	names, ok := fields[command]
	if !ok {
		return nil, admissionInvalid()
	}
	if _, err := admissionFields(raw, names...); err != nil {
		return nil, admissionInvalid()
	}
	var p map[string]interface{}
	if err := DecodeBackendAdmissionJSON(raw, &p); err != nil {
		return nil, admissionInvalid()
	}
	for name, value := range p {
		s, ok := value.(string)
		if name == "op_id" && command == "status" && value == nil {
			continue
		}
		if !ok {
			return nil, admissionInvalid()
		}
		switch name {
		case "op_id", "command_id":
			if !admissionUUID.MatchString(s) {
				return nil, admissionInvalid()
			}
		case "argument_digest", "proof_digest", "namespace_digest":
			if !admissionDigest.MatchString(s) {
				return nil, admissionInvalid()
			}
		case "generation", "expected_revision":
			if !admissionDecimal(s) {
				return nil, admissionInvalid()
			}
		case "class":
			if !admissionClass(s) {
				return nil, admissionInvalid()
			}
		case "outcome":
			if !admissionOutcome(s) {
				return nil, admissionInvalid()
			}
		}
	}
	if command != "open" {
		if c.session == nil || c.session.SessionID == nil {
			return nil, admissionInvalid()
		}
		if command != "drain" {
			p["epoch"] = c.session.Epoch
			p["session_id"] = *c.session.SessionID
		}
	}
	if command == "open" || command == "begin" {
		if command == "begin" {
			if op, known := c.ops[p["op_id"].(string)]; known {
				if op.begin == nil || op.Class != p["class"] || op.ArgumentDigest != p["argument_digest"] {
					return nil, admissionInvalid()
				}
				generation, namespace = op.begin.generation, op.begin.namespace
			}
		}
		p["profile_hash"] = c.config.ProfileHash
		p["generation"] = generation
		p["namespace_digest"] = namespace
	}
	if command == "finish" {
		op, known := c.ops[p["op_id"].(string)]
		if !known || op.ArgumentDigest != p["argument_digest"] || !admissionOutcomeForClass(p["outcome"].(string), op.Class) {
			return nil, admissionInvalid()
		}
		if op.State == "TERMINAL" {
			if op.terminal == nil || op.Outcome == nil || *op.Outcome != p["outcome"] || op.ProofDigest == nil || *op.ProofDigest != p["proof_digest"] || p["generation"] != op.terminal.generation || p["namespace_digest"] != op.terminal.namespace {
				return nil, admissionInvalid()
			}
		} else if p["outcome"] != "CONFIG_CONFIRMED" && (p["generation"] != generation || p["namespace_digest"] != namespace) {
			return nil, admissionInvalid()
		}
	}
	if command == "uncertain" {
		op, known := c.ops[p["op_id"].(string)]
		if !known || op.ArgumentDigest != p["argument_digest"] {
			return nil, admissionInvalid()
		}
	}
	if command == "drain" || command == "detach" {
		if p["expected_revision"] != c.session.Revision {
			return nil, admissionInvalid()
		}
	}
	return p, nil
}

func admissionClass(s string) bool {
	return s == "STARTUP" || s == "READ" || s == "CONFIG" || s == "INFER"
}
func admissionOutcome(s string) bool {
	return s == "NEVER_STARTED" || s == "READ_DONE" || s == "CONFIG_NO_EFFECT" || s == "STARTUP_CONFIRMED" || s == "CONFIG_CONFIRMED" || s == "PROVIDER_TERMINAL"
}
func admissionOutcomeForClass(outcome, class string) bool {
	return outcome == "NEVER_STARTED" || class == "READ" && outcome == "READ_DONE" || class == "CONFIG" && (outcome == "CONFIG_NO_EFFECT" || outcome == "CONFIG_CONFIRMED") || class == "STARTUP" && outcome == "STARTUP_CONFIRMED" || class == "INFER" && outcome == "PROVIDER_TERMINAL"
}

func validateAdmissionRefusal(resp signetJSONRPCResponse) error {
	if resp.Error == nil || len(resp.Result) != 0 || resp.Error.Message != "backend admission refused" {
		return errAdmissionJSON
	}
	codes := map[string]int{"invalid_request": -32602, "unauthorized": -32002, "authority_mismatch": -32010, "conflict": -32010, "not_active": -32010, "busy": -32010, "unknown_operation": -32010, "quota": -32010, "unavailable": -32000, "gift_wrap_required": -32010}
	code, ok := codes[resp.Error.Data]
	if !ok || resp.Error.Code != code {
		return errAdmissionJSON
	}
	return nil
}

func (c *BackendAdmissionClient) validateResult(id, command string, p map[string]interface{}, raw []byte) (admissionResult, error) {
	var r admissionResult
	fields, err := admissionFields(raw, "protocol_version", "authority_id", "backend_uuid", "correlation_nonce", "method", "revision", "epoch", "session_id", "phase", "boot_pubkey", "profile_hash", "generation", "namespace_digest", "op", "created")
	if err != nil {
		return r, err
	}
	if err := DecodeBackendAdmissionJSON(raw, &r); err != nil {
		return r, err
	}
	if string(fields["created"]) != "true" && string(fields["created"]) != "false" {
		return r, errAdmissionJSON
	}
	if r.ProtocolVersion != 1 || r.AuthorityID != c.config.AuthorityID || r.BackendUUID != c.offer.BackendUUID || r.CorrelationNonce != id || r.Method != "backend/"+command || r.ProfileHash != c.config.ProfileHash || !admissionDecimal(r.Revision) || !admissionDecimal(r.Epoch) || r.Epoch == "0" || r.SessionID == nil || !admissionUUID.MatchString(*r.SessionID) || r.BootPubkey == nil || *r.BootPubkey != c.offer.BootPubkey || !admissionDecimal(r.Generation) || !admissionDigest.MatchString(r.NamespaceDigest) {
		return r, errAdmissionJSON
	}
	if !strings.Contains("|STARTING|ACTIVE|DRAINING|QUARANTINED|SEALED|", "|"+r.Phase+"|") || r.Phase == "" {
		return r, errAdmissionJSON
	}
	if c.session != nil && (!admissionAtLeast(r.Revision, c.session.Revision) || r.Epoch != c.session.Epoch || *r.SessionID != *c.session.SessionID) {
		return r, errAdmissionJSON
	}
	generation, namespace := c.currentSnapshot()
	if command == "finish" {
		op, known := c.ops[p["op_id"].(string)]
		if !known || op.State == "TERMINAL" && op.terminal == nil {
			return r, errAdmissionJSON
		}
		// A first Finish establishes its requested terminal snapshot. Exact
		// repeats observe the current backend, not that historical snapshot.
		if op.terminal == nil {
			generation = p["generation"].(string)
			namespace = p["namespace_digest"].(string)
		}
	}
	if r.Generation != generation || r.NamespaceDigest != namespace {
		return r, errAdmissionJSON
	}
	if command != "begin" && r.Created {
		return r, errAdmissionJSON
	}
	wantsOp := command == "begin" || command == "finish" || command == "uncertain" || command == "status" && p["op_id"] != nil
	if !wantsOp {
		if r.Op != nil {
			return r, errAdmissionJSON
		}
		return r, nil
	}
	if r.Op == nil {
		return r, errAdmissionJSON
	}
	if _, err := admissionFields(fields["op"], "op_id", "class", "argument_digest", "state", "outcome", "proof_digest"); err != nil {
		return r, err
	}
	op := r.Op
	if op.OpID != p["op_id"] || !admissionClass(op.Class) || !admissionDigest.MatchString(op.ArgumentDigest) {
		return r, errAdmissionJSON
	}
	if argument, ok := p["argument_digest"]; ok && op.ArgumentDigest != argument {
		return r, errAdmissionJSON
	}
	if class, ok := p["class"]; ok && op.Class != class {
		return r, errAdmissionJSON
	}
	if known, ok := c.ops[op.OpID]; ok {
		if known.Class != op.Class || known.ArgumentDigest != op.ArgumentDigest || r.Created || known.State == "TERMINAL" && (op.State != "TERMINAL" || known.Outcome == nil || op.Outcome == nil || *known.Outcome != *op.Outcome || known.ProofDigest == nil || op.ProofDigest == nil || *known.ProofDigest != *op.ProofDigest) || known.State == "UNCERTAIN" && op.State == "ADMITTED" {
			return r, errAdmissionJSON
		}
	}
	switch op.State {
	case "ADMITTED", "UNCERTAIN":
		if op.Outcome != nil || op.ProofDigest != nil {
			return r, errAdmissionJSON
		}
	case "TERMINAL":
		if op.Outcome == nil || !admissionOutcomeForClass(*op.Outcome, op.Class) || op.ProofDigest == nil || !admissionDigest.MatchString(*op.ProofDigest) {
			return r, errAdmissionJSON
		}
	default:
		return r, errAdmissionJSON
	}
	if r.Created && (op.State != "ADMITTED" || op.Class == "STARTUP" && r.Phase != "STARTING" || op.Class != "STARTUP" && r.Phase != "ACTIVE") {
		return r, errAdmissionJSON
	}
	if command == "finish" && (op.State != "TERMINAL" || op.Outcome == nil || *op.Outcome != p["outcome"] || op.ProofDigest == nil || *op.ProofDigest != p["proof_digest"]) {
		return r, errAdmissionJSON
	}
	if command == "uncertain" && (op.State != "UNCERTAIN" || r.Phase != "QUARANTINED") {
		return r, errAdmissionJSON
	}
	return r, nil
}

var _ managementIdentity = (*ramManagementIdentity)(nil)
var _ error = (*BackendAdmissionError)(nil)
