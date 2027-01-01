package signet

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// admissionWireRelay exercises the actual relay pool, NIP-42 and encrypted
// NIP-17/59 transport. Its authority is a fixture, not Signet's durable C store.
type admissionWireRecord struct {
	op                 *admissionOperation
	beginGeneration    string
	beginNamespace     string
	terminalGeneration string
	terminalNamespace  string
}

type admissionWireRelay struct {
	identity              *ramManagementIdentity
	url                   string
	mu                    sync.Mutex
	connection            *websocket.Conn
	active                bool
	phase                 string
	op                    *admissionOperation
	operations            map[string]*admissionWireRecord
	generation            string
	namespace             string
	revision              uint64
	requests              []signetJSONRPCRequest
	ready                 chan *websocket.Conn
	ctx                   context.Context
	auths                 atomic.Int32
	rejectPublish         bool
	dropReply             bool
	badBinding            bool
	badSeal               bool
	terminalClosed        bool
	staleTerminalSnapshot bool
}

func startAdmissionWireRelay(t *testing.T) *admissionWireRelay {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	s := &admissionWireRelay{identity: &ramManagementIdentity{key: nostr.Generate()}, phase: "STARTING", ready: make(chan *websocket.Conn, 16), ctx: ctx, operations: make(map[string]*admissionWireRecord), generation: "0", namespace: testAdmissionHash(), revision: 2}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.Header().Set("Content-Type", "application/nostr+json")
			_, _ = w.Write([]byte(`{"supported_nips":[1,11,42,59]}`))
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		s.mu.Lock()
		s.connection = conn
		s.mu.Unlock()
		ctx := r.Context()
		send := func(v any) error {
			body, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return conn.Write(ctx, websocket.MessageText, body)
		}
		if err := send([]any{"AUTH", "admission-test-challenge"}); err != nil {
			return
		}
		var authed nostr.PubKey
		var subID string
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame []json.RawMessage
			if json.Unmarshal(msg, &frame) != nil || len(frame) < 2 {
				t.Error("invalid relay frame")
				return
			}
			var verb string
			_ = json.Unmarshal(frame[0], &verb)
			switch verb {
			case "REQ":
				_ = json.Unmarshal(frame[1], &subID)
				s.mu.Lock()
				terminalClosed := s.terminalClosed
				s.mu.Unlock()
				if terminalClosed {
					_ = send([]any{"CLOSED", subID, "blocked: admission fixture"})
					continue
				}
				if authed == (nostr.PubKey{}) {
					_ = send([]any{"CLOSED", subID, "auth-required: boot recipient required"})
					continue
				}
				var f nostr.Filter
				if len(frame) != 3 || json.Unmarshal(frame[2], &f) != nil || len(f.Kinds) != 1 || f.Kinds[0] != signetKindGiftWrap || len(f.Tags["p"]) != 1 || f.Tags["p"][0] != authed.Hex() {
					t.Error("reply filter not scoped to boot")
					return
				}
				if err := send([]any{"EOSE", subID}); err != nil {
					return
				}
				s.ready <- conn
			case "AUTH":
				var ev nostr.Event
				if json.Unmarshal(frame[1], &ev) != nil || !ev.CheckID() || !ev.VerifySignature() || ev.Kind != 22242 {
					t.Error("invalid NIP-42 signature")
					return
				}
				challenge, relay := false, false
				for _, tag := range ev.Tags {
					if len(tag) >= 2 {
						challenge = challenge || tag[0] == "challenge" && tag[1] == "admission-test-challenge"
						relay = relay || tag[0] == "relay" && tag[1] == s.url
					}
				}
				if !challenge || !relay {
					t.Error("invalid NIP-42 binding")
					return
				}
				authed = ev.PubKey
				s.auths.Add(1)
				if err := send([]any{"OK", ev.ID.Hex(), true, ""}); err != nil {
					return
				}
			case "EVENT":
				var gift nostr.Event
				if json.Unmarshal(frame[1], &gift) != nil || !gift.CheckID() || !gift.VerifySignature() {
					t.Error("invalid gift signature")
					return
				}
				seal, rumor, err := openAdmissionWireGift(ctx, s.identity, &gift)
				if err != nil || seal.PubKey != authed || rumor.PubKey != authed {
					t.Errorf("boot identity not used in encrypted wire: %v", err)
					return
				}
				var req signetJSONRPCRequest
				if err := DecodeBackendAdmissionJSON([]byte(rumor.Content), &req); err != nil || req.ID != req.Params["correlation_nonce"] {
					t.Error("invalid JSON-RPC wire bindings")
					return
				}
				s.mu.Lock()
				s.requests = append(s.requests, req)
				result := s.answer(req, authed)
				dropReply, badSeal, rejectPublish := s.dropReply, s.badSeal, s.rejectPublish
				s.mu.Unlock()
				if !dropReply {
					body, _ := json.Marshal(result)
					identity := s.identity
					if badSeal {
						identity = &ramManagementIdentity{key: nostr.Generate()}
					}
					reply, err := newManagementGiftWrap(ctx, identity, authed, identity.key.Public(), body)
					if err != nil {
						t.Error(err)
						return
					}
					// Reply precedes OK deliberately: a reply alone cannot admit.
					if err := send([]any{"EVENT", subID, reply}); err != nil {
						return
					}
				}
				if rejectPublish {
					err = send([]any{"OK", gift.ID.Hex(), false, "blocked: admission fixture"})
				} else {
					err = send([]any{"OK", gift.ID.Hex(), true, ""})
				}
				if err != nil {
					return
				}
			case "CLOSE":
			default:
				t.Errorf("unexpected relay verb %q", verb)
				return
			}
		}
	}))
	s.url = "ws" + strings.TrimPrefix(server.URL, "http")
	t.Cleanup(server.Close)
	return s
}

func openAdmissionWireGift(ctx context.Context, identity *ramManagementIdentity, gift *nostr.Event) (nostr.Event, nostr.Event, error) {
	var seal, rumor nostr.Event
	body, err := identity.NIP44Decrypt(ctx, gift.PubKey, gift.Content)
	if err != nil {
		return seal, rumor, err
	}
	if err := json.Unmarshal([]byte(body), &seal); err != nil {
		return seal, rumor, err
	}
	if seal.Kind != nostr.KindSeal || !seal.CheckID() || !seal.VerifySignature() {
		return seal, rumor, fmt.Errorf("invalid seal")
	}
	body, err = identity.NIP44Decrypt(ctx, seal.PubKey, seal.Content)
	if err != nil {
		return seal, rumor, err
	}
	if err := json.Unmarshal([]byte(body), &rumor); err != nil {
		return seal, rumor, err
	}
	if rumor.Kind != nostr.KindDirectMessage || !rumor.CheckID() {
		return seal, rumor, fmt.Errorf("invalid rumor")
	}
	return seal, rumor, nil
}

func (s *admissionWireRelay) answer(req signetJSONRPCRequest, boot nostr.PubKey) any {
	refuse := func(reason string) any {
		return map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32010, "message": "backend admission refused", "data": reason}}
	}
	if !s.active {
		return refuse("not_active")
	}
	p := req.Params
	if req.Method != "backend/open" && req.Method != "backend/drain" && (p["epoch"] != "1" || p["session_id"] != testAdmissionSession) {
		return refuse("conflict")
	}
	pk, session := boot.Hex(), testAdmissionSession
	r := admissionResult{ProtocolVersion: 1, AuthorityID: testAdmissionAuthority, BackendUUID: testAdmissionBackend, CorrelationNonce: req.ID, Method: req.Method, Epoch: "1", SessionID: &session, BootPubkey: &pk, ProfileHash: testAdmissionHash()}
	switch req.Method {
	case "backend/open":
		if p["profile_hash"] != testAdmissionHash() || p["generation"] != s.generation || p["namespace_digest"] != s.namespace {
			return refuse("conflict")
		}
	case "backend/begin":
		id := p["op_id"].(string)
		record := s.operations[id]
		if record != nil {
			if p["class"] != record.op.Class || p["argument_digest"] != record.op.ArgumentDigest || p["profile_hash"] != testAdmissionHash() || p["generation"] != record.beginGeneration || p["namespace_digest"] != record.beginNamespace {
				return refuse("conflict")
			}
		} else {
			if p["profile_hash"] != testAdmissionHash() || p["generation"] != s.generation || p["namespace_digest"] != s.namespace {
				return refuse("conflict")
			}
			if s.phase != "STARTING" && s.phase != "ACTIVE" || s.phase == "STARTING" && p["class"] != "STARTUP" || s.phase == "ACTIVE" && p["class"] == "STARTUP" {
				return refuse("not_active")
			}
			if s.op != nil && s.op.State != "TERMINAL" {
				return refuse("busy")
			}
			record = &admissionWireRecord{op: &admissionOperation{OpID: id, Class: p["class"].(string), ArgumentDigest: p["argument_digest"].(string), State: "ADMITTED"}, beginGeneration: s.generation, beginNamespace: s.namespace}
			s.operations[id] = record
			s.op = record.op
			s.revision++
			r.Created = true
		}
		op := *record.op
		r.Op = &op
	case "backend/finish":
		record := s.operations[p["op_id"].(string)]
		if record == nil {
			return refuse("unknown_operation")
		}
		outcome, proof := p["outcome"].(string), p["proof_digest"].(string)
		if p["argument_digest"] != record.op.ArgumentDigest {
			return refuse("conflict")
		}
		if record.op.State == "TERMINAL" {
			if record.op.Outcome == nil || *record.op.Outcome != outcome || record.op.ProofDigest == nil || *record.op.ProofDigest != proof || p["generation"] != record.terminalGeneration || p["namespace_digest"] != record.terminalNamespace {
				return refuse("conflict")
			}
		} else {
			if outcome != "CONFIG_CONFIRMED" && (p["generation"] != s.generation || p["namespace_digest"] != s.namespace) {
				return refuse("conflict")
			}
			if outcome == "CONFIG_CONFIRMED" {
				if record.op.Class != "CONFIG" {
					return refuse("conflict")
				}
				s.generation = p["generation"].(string)
				s.namespace = p["namespace_digest"].(string)
			}
			record.terminalGeneration = p["generation"].(string)
			record.terminalNamespace = p["namespace_digest"].(string)
			record.op.State = "TERMINAL"
			record.op.Outcome = &outcome
			record.op.ProofDigest = &proof
			if outcome == "STARTUP_CONFIRMED" && s.phase == "STARTING" {
				s.phase = "ACTIVE"
			}
			s.revision++
		}
		op := *record.op
		r.Op = &op
	case "backend/status":
		if p["op_id"] != nil {
			record := s.operations[p["op_id"].(string)]
			if record == nil {
				return refuse("unknown_operation")
			}
			op := *record.op
			r.Op = &op
		}
	case "backend/uncertain":
		record := s.operations[p["op_id"].(string)]
		if record == nil {
			return refuse("unknown_operation")
		}
		if p["argument_digest"] != record.op.ArgumentDigest || record.op.State == "TERMINAL" {
			return refuse("conflict")
		}
		if record.op.State != "UNCERTAIN" {
			record.op.State = "UNCERTAIN"
			s.phase = "QUARANTINED"
			s.revision++
		}
		op := *record.op
		r.Op = &op
	case "backend/drain", "backend/detach":
		if p["expected_revision"] != fmt.Sprint(s.revision) {
			return refuse("conflict")
		}
		if req.Method == "backend/drain" {
			s.phase = "DRAINING"
		}
		s.revision++
	}
	r.Revision = fmt.Sprint(s.revision)
	r.Phase = s.phase
	r.Generation = s.generation
	r.NamespaceDigest = s.namespace
	if s.badBinding {
		r.BackendUUID = testAdmissionAuthority
	}
	if s.staleTerminalSnapshot && req.Method == "backend/finish" && p["generation"] != s.generation {
		r.Generation = p["generation"].(string)
		r.NamespaceDigest = p["namespace_digest"].(string)
	}
	return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": r}
}

func wireAdmissionClient(t *testing.T, wire *admissionWireRelay, timeout int) *BackendAdmissionClient {
	t.Helper()
	c, err := NewBackendAdmissionClient(wire.ctx, BackendAdmissionConfig{testAdmissionAuthority, wire.identity.key.Public().Hex(), []string{wire.url}, testAdmissionHash(), timeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if _, err := c.Call(t.Context(), uuid.NewString(), "offer", json.RawMessage(`{"backend_uuid":"`+testAdmissionBackend+`","generation":"0","namespace_digest":"`+testAdmissionHash()+`"}`)); err != nil {
		t.Fatal(err)
	}
	return c
}

func wireAdmissionCall(t *testing.T, c *BackendAdmissionClient, command string, params any) admissionResult {
	t.Helper()
	body, _ := json.Marshal(params)
	raw, err := c.Call(t.Context(), uuid.NewString(), command, body)
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	var result admissionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAdmissionEncryptedWireActivationLifecycleAndReconnect(t *testing.T) {
	wire := startAdmissionWireRelay(t)
	client := wireAdmissionClient(t, wire, 3000)
	boot := client.offer.BootPubkey
	_, err := client.Call(t.Context(), uuid.NewString(), "open", json.RawMessage(`{}`))
	var refusal *BackendAdmissionError
	if !errorsAsAdmission(err, &refusal) || refusal.Kind != "refused" || refusal.Reason != "not_active" {
		t.Fatalf("open before activation: %v", err)
	}
	wire.mu.Lock()
	wire.active = true
	wire.mu.Unlock()
	opened := wireAdmissionCall(t, client, "open", map[string]any{})
	if *opened.BootPubkey != boot {
		t.Fatal("activation replaced live boot key")
	}
	params := map[string]any{"op_id": testAdmissionOp, "class": "STARTUP", "argument_digest": testAdmissionHash()}
	first := wireAdmissionCall(t, client, "begin", params)
	second := wireAdmissionCall(t, client, "begin", params)
	if !first.Created || second.Created {
		t.Fatal("duplicate Begin authorized")
	}
	finish := map[string]any{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash(), "outcome": "STARTUP_CONFIRMED", "proof_digest": testAdmissionHash(), "generation": "0", "namespace_digest": testAdmissionHash()}
	if got := wireAdmissionCall(t, client, "finish", finish); got.Phase != "ACTIVE" {
		t.Fatal(got)
	}
	wireAdmissionCall(t, client, "status", map[string]any{"op_id": testAdmissionOp})
	// Wait on actual REQ/EOSE milestones, not elapsed time, before reconnecting.
	select {
	case <-wire.ready:
	case <-wire.ctx.Done():
		t.Fatal("initial EOSE missing")
	}
	wire.mu.Lock()
	conn := wire.connection
	wire.mu.Unlock()
	if err := conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	reconnected := false
	for !reconnected {
		select {
		case ready := <-wire.ready:
			reconnected = ready != conn
		case <-wire.ctx.Done():
			t.Fatal("reconnect EOSE missing")
		}
	}
	if got := wireAdmissionCall(t, client, "open", map[string]any{}); *got.BootPubkey != boot {
		t.Fatal("reconnect replaced boot key")
	}
	if wire.auths.Load() < 2 {
		t.Fatal("NIP-42 AUTH not repeated after reconnect")
	}
	readOp := uuid.NewString()
	wireAdmissionCall(t, client, "begin", map[string]any{"op_id": readOp, "class": "READ", "argument_digest": testAdmissionHash()})
	wireAdmissionCall(t, client, "uncertain", map[string]any{"op_id": readOp, "argument_digest": testAdmissionHash()})
	wireAdmissionCall(t, client, "drain", map[string]any{"command_id": uuid.NewString(), "expected_revision": client.session.Revision})
	wireAdmissionCall(t, client, "detach", map[string]any{"command_id": uuid.NewString(), "expected_revision": client.session.Revision})
	wire.mu.Lock()
	defer wire.mu.Unlock()
	for _, request := range wire.requests {
		if request.Params["authority_id"] != testAdmissionAuthority || request.Params["backend_uuid"] != testAdmissionBackend {
			t.Fatal("wire base binding omitted")
		}
		if request.Method == "backend/begin" && request.Params["generation"] != "0" {
			t.Fatal("wire generation not canonical string")
		}
	}
}

func errorsAsAdmission(err error, out **BackendAdmissionError) bool {
	value, ok := err.(*BackendAdmissionError)
	*out = value
	return ok
}

func TestAdmissionEncryptedWireFailsClosed(t *testing.T) {
	for _, mode := range []string{"publish_rejected", "reply_lost", "bad_binding", "forged_seal", "terminal_closed"} {
		t.Run(mode, func(t *testing.T) {
			wire := startAdmissionWireRelay(t)
			wire.active = true
			switch mode {
			case "publish_rejected":
				wire.rejectPublish = true
			case "reply_lost":
				wire.dropReply = true
			case "bad_binding":
				wire.badBinding = true
			case "forged_seal":
				wire.badSeal = true
			case "terminal_closed":
				wire.terminalClosed = true
			}
			client := wireAdmissionClient(t, wire, 250)
			_, err := client.Call(t.Context(), uuid.NewString(), "open", json.RawMessage(`{}`))
			if err == nil || !client.frozen {
				t.Fatalf("accepted ambiguous/invalid transport: %v", err)
			}
			wire.mu.Lock()
			before := len(wire.requests)
			wire.mu.Unlock()
			if _, err := client.Call(t.Context(), uuid.NewString(), "open", json.RawMessage(`{}`)); err == nil {
				t.Fatal("frozen client resumed")
			}
			wire.mu.Lock()
			after := len(wire.requests)
			wire.mu.Unlock()
			if after != before || before > 1 {
				t.Fatal("automatic retry after ambiguity")
			}
		})
	}
}

func TestAdmissionHelperFinishesAndClosesAtCorrelationExhaustion(t *testing.T) {
	binaryPath := filepath.Join(t.TempDir(), "signet-backend-admission")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binaryPath, "../../../cmd/signet-backend-admission")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build actual helper: %v\n%s", err, output)
	}
	wire := startAdmissionWireRelay(t)
	wire.active = true
	config := BackendAdmissionConfig{testAdmissionAuthority, wire.identity.key.Public().Hex(), []string{wire.url}, testAdmissionHash(), 3000}
	configJSON, _ := json.Marshal(config)
	configPath := filepath.Join(t.TempDir(), "public-admission.json")
	if err := os.WriteFile(configPath, configJSON, 0600); err != nil {
		t.Fatal(err)
	}
	type expectedReply struct {
		id, command string
		quota       bool
	}
	var expected []expectedReply
	var input bytes.Buffer
	frame := func(command string, params any, quota bool) {
		id := uuid.NewString()
		body, _ := json.Marshal(map[string]any{"id": id, "command": command, "params": params})
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], uint32(len(body)))
		input.Write(header[:])
		input.Write(body)
		expected = append(expected, expectedReply{id, command, quota})
	}
	offer := map[string]any{"backend_uuid": testAdmissionBackend, "generation": "0", "namespace_digest": testAdmissionHash()}
	// Local immutable offers preload both real IPC/client budgets without
	// replacing either production caller or issuing thousands of relay calls.
	for i := 0; i < admissionOrdinaryCalls-2; i++ {
		frame("offer", offer, false)
	}
	frame("open", map[string]any{}, false)
	begin := map[string]any{"op_id": testAdmissionOp, "class": "STARTUP", "argument_digest": testAdmissionHash()}
	frame("begin", begin, false) // final ordinary correlation; work is admitted
	frame("begin", begin, true)  // permanent no-new-Begin policy, not a replay
	controls := []struct {
		command string
		params  map[string]any
	}{
		{"status", map[string]any{"op_id": testAdmissionOp}},
		{"uncertain", map[string]any{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash()}},
		{"finish", map[string]any{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash(), "outcome": "STARTUP_CONFIRMED", "proof_digest": testAdmissionHash(), "generation": "0", "namespace_digest": testAdmissionHash()}},
		{"drain", map[string]any{"command_id": uuid.NewString(), "expected_revision": "5"}},
		{"detach", map[string]any{"command_id": uuid.NewString(), "expected_revision": "6"}},
	}
	for _, control := range controls {
		calls := 1
		if control.command == "status" {
			calls = admissionRecoveryCalls
		}
		for i := 0; i < calls; i++ {
			frame(control.command, control.params, false)
		}
		if control.command == "status" {
			frame(control.command, control.params, true)
		} // cannot spend Finish's reserve
	}
	frame("begin", begin, true)
	frame("open", map[string]any{}, true)
	frame("close", map[string]any{}, false) // both real budgets are recovery-only
	child := exec.CommandContext(wire.ctx, binaryPath, "--config", configPath)
	child.Stdin = &input
	var output, stderr bytes.Buffer
	child.Stdout = &output
	child.Stderr = &stderr
	if err := child.Run(); err != nil {
		t.Fatalf("actual helper quota lifecycle: %v; stderr %s", err, &stderr)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", &stderr)
	}
	var boot string
	for _, want := range expected {
		var header [4]byte
		if _, err := io.ReadFull(&output, header[:]); err != nil {
			t.Fatalf("%s reply header: %v", want.command, err)
		}
		length := binary.BigEndian.Uint32(header[:])
		if length == 0 || length > BackendAdmissionMaxFrame {
			t.Fatal("invalid helper frame")
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(&output, body); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			ID     string                 `json:"id"`
			OK     bool                   `json:"ok"`
			Result json.RawMessage        `json:"result"`
			Error  *BackendAdmissionError `json:"error"`
		}
		if err := DecodeBackendAdmissionJSON(body, &reply); err != nil || reply.ID != want.id {
			t.Fatalf("uncorrelated %s: %v", want.command, err)
		}
		if want.quota {
			if reply.OK || reply.Error == nil || reply.Error.Kind != "refused" || reply.Error.Reason != "quota" {
				t.Fatalf("%s did not refuse quota: %s", want.command, body)
			}
			continue
		}
		if !reply.OK || reply.Error != nil {
			t.Fatalf("%s blocked by quota: %s", want.command, body)
		}
		switch want.command {
		case "offer":
			var got admissionOffer
			if err := json.Unmarshal(reply.Result, &got); err != nil {
				t.Fatal(err)
			}
			if boot == "" {
				boot = got.BootPubkey
			} else if boot != got.BootPubkey {
				t.Fatal("helper replaced its live RAM key")
			}
		case "begin", "finish":
			var got admissionResult
			if err := json.Unmarshal(reply.Result, &got); err != nil || got.Op == nil {
				t.Fatal("missing operation result", err)
			}
			if want.command == "begin" && (!got.Created || got.Op.State != "ADMITTED") {
				t.Fatal("last ordinary Begin not admitted")
			}
			if want.command == "finish" && (got.Created || got.Op.State != "TERMINAL") {
				t.Fatal("Finish did not establish terminal record")
			}
		case "close":
			if string(reply.Result) != `{"closed":true}` {
				t.Fatal("Close not acknowledged at full bound")
			}
		}
	}
	if output.Len() != 0 {
		t.Fatal("unframed helper output")
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	begins := 0
	for _, request := range wire.requests {
		if request.Method == "backend/begin" {
			begins++
		}
	}
	if begins != 1 || len(wire.requests) != 2+admissionRecoveryCalls+4 || wire.op == nil || wire.op.State != "TERMINAL" {
		t.Fatal("quota bypassed, Begin replayed or admitted operation stranded")
	}
}

func TestAdmissionLostBeginIsNotRetried(t *testing.T) {
	wire := startAdmissionWireRelay(t)
	wire.active = true
	client := wireAdmissionClient(t, wire, 300)
	wireAdmissionCall(t, client, "open", map[string]any{})
	wire.mu.Lock()
	wire.dropReply = true
	wire.mu.Unlock()
	_, err := client.Call(t.Context(), uuid.NewString(), "begin", json.RawMessage(`{"op_id":"`+testAdmissionOp+`","class":"STARTUP","argument_digest":"`+testAdmissionHash()+`"}`))
	if err == nil {
		t.Fatal("lost Begin authorized")
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	begins := 0
	for _, r := range wire.requests {
		if r.Method == "backend/begin" {
			begins++
		}
	}
	if begins != 1 {
		t.Fatalf("Begin publications = %d", begins)
	}
}
