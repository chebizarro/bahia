package signet

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type replayConfig struct {
	id, argument, proof, generation, namespace string
}

func (c replayConfig) beginParams() map[string]any {
	return map[string]any{"op_id": c.id, "class": "CONFIG", "argument_digest": c.argument}
}

func (c replayConfig) finishParams() map[string]any {
	return map[string]any{"op_id": c.id, "argument_digest": c.argument, "outcome": "CONFIG_CONFIRMED", "proof_digest": c.proof, "generation": c.generation, "namespace_digest": c.namespace}
}

func runReplayConfig(t *testing.T, client *BackendAdmissionClient, config replayConfig) admissionResult {
	t.Helper()
	if result := wireAdmissionCall(t, client, "begin", config.beginParams()); !result.Created {
		t.Fatal("new configuration not admitted")
	}
	return wireAdmissionCall(t, client, "finish", config.finishParams())
}

func admissionHistoryThroughConfigA(t *testing.T) (*admissionWireRelay, *BackendAdmissionClient, replayConfig) {
	t.Helper()
	wire := startAdmissionWireRelay(t)
	wire.active = true
	client := wireAdmissionClient(t, wire, 3000)
	wireAdmissionCall(t, client, "open", map[string]any{})
	if result := wireAdmissionCall(t, client, "begin", map[string]any{"op_id": testAdmissionOp, "class": "STARTUP", "argument_digest": testAdmissionHash()}); !result.Created {
		t.Fatal("startup not admitted")
	}
	wireAdmissionCall(t, client, "finish", map[string]any{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash(), "outcome": "STARTUP_CONFIRMED", "proof_digest": testAdmissionHash(), "generation": "0", "namespace_digest": testAdmissionHash()})
	a := replayConfig{uuid.NewString(), "sha256:" + strings.Repeat("c", 64), "sha256:" + strings.Repeat("d", 64), "1", "sha256:" + strings.Repeat("b", 64)}
	if result := runReplayConfig(t, client, a); result.Generation != "1" || result.NamespaceDigest != a.namespace {
		t.Fatal("CONFIG A did not advance backend to generation 1")
	}
	return wire, client, a
}

func TestAdmissionEncryptedWireReplaysPreserveOperationSnapshots(t *testing.T) {
	wire, client, a := admissionHistoryThroughConfigA(t)
	assertReplay := func(command string, params map[string]any, generation, namespace string) {
		t.Helper()
		result := wireAdmissionCall(t, client, command, params)
		if result.Created || result.Op == nil || result.Op.OpID != a.id || result.Op.State != "TERMINAL" || result.Generation != generation || result.NamespaceDigest != namespace {
			t.Fatalf("%s replay authorized or returned a historical backend snapshot: %+v", command, result)
		}
	}
	// A's Begin stays bound to generation 0 even before B exists.
	assertReplay("begin", a.beginParams(), "1", a.namespace)
	assertReplay("finish", a.finishParams(), "1", a.namespace)
	b := replayConfig{uuid.NewString(), "sha256:" + strings.Repeat("e", 64), "sha256:" + strings.Repeat("f", 64), "2", "sha256:" + strings.Repeat("c", 64)}
	if result := runReplayConfig(t, client, b); result.Generation != "2" || result.NamespaceDigest != b.namespace {
		t.Fatal("CONFIG B did not advance backend to generation 2")
	}
	revision := client.session.Revision
	assertReplay("begin", a.beginParams(), "2", b.namespace)
	assertReplay("finish", a.finishParams(), "2", b.namespace)
	assertReplay("status", map[string]any{"op_id": a.id}, "2", b.namespace)
	if client.session.Revision != revision || client.session.Generation != "2" || client.session.NamespaceDigest != b.namespace {
		t.Fatal("explicit replay rolled back the current backend observation")
	}
	cached := client.ops[a.id]
	if cached.begin == nil || *cached.begin != (admissionSnapshot{"0", testAdmissionHash()}) || cached.terminal == nil || *cached.terminal != (admissionSnapshot{"1", a.namespace}) {
		t.Fatal("Begin/terminal snapshots were overwritten by a current observation")
	}

	wire.mu.Lock()
	before := len(wire.requests)
	wire.mu.Unlock()
	changes := []struct {
		command, field string
		value          any
	}{
		{"begin", "class", "READ"},
		{"begin", "argument_digest", b.argument},
		{"finish", "argument_digest", b.argument},
		{"finish", "outcome", "CONFIG_NO_EFFECT"},
		{"finish", "proof_digest", b.proof},
		{"finish", "generation", "2"},
		{"finish", "namespace_digest", b.namespace},
	}
	for _, change := range changes {
		params := a.finishParams()
		if change.command == "begin" {
			params = a.beginParams()
		}
		params[change.field] = change.value
		body, _ := json.Marshal(params)
		_, err := client.Call(t.Context(), uuid.NewString(), change.command, body)
		var refusal *BackendAdmissionError
		if !errors.As(err, &refusal) || refusal.Kind != "invalid" || client.frozen {
			t.Fatalf("changed %s %s not locally refused: %v", change.command, change.field, err)
		}
	}
	wire.mu.Lock()
	after := len(wire.requests)
	wire.mu.Unlock()
	if after != before {
		t.Fatal("changed immutable bindings were published")
	}
	assertReplay("begin", a.beginParams(), "2", b.namespace)
	assertReplay("finish", a.finishParams(), "2", b.namespace)

	// A new operation must still use B's current snapshot, not A's terminal one.
	readID := uuid.NewString()
	read := wireAdmissionCall(t, client, "begin", map[string]any{"op_id": readID, "class": "READ", "argument_digest": testAdmissionHash()})
	if !read.Created || read.Generation != "2" || read.NamespaceDigest != b.namespace {
		t.Fatal("new operation used a historical replay snapshot")
	}
	wireAdmissionCall(t, client, "finish", map[string]any{"op_id": readID, "argument_digest": testAdmissionHash(), "outcome": "READ_DONE", "proof_digest": testAdmissionHash(), "generation": "2", "namespace_digest": b.namespace})
	if client.offer.Generation != "0" || client.offer.NamespaceDigest != testAdmissionHash() {
		t.Fatal("public offer changed")
	}

	wire.mu.Lock()
	defer wire.mu.Unlock()
	begins, finishes := 0, 0
	for _, request := range wire.requests {
		if request.Params["op_id"] != a.id {
			continue
		}
		switch request.Method {
		case "backend/begin":
			begins++
			if request.Params["generation"] != "0" || request.Params["namespace_digest"] != testAdmissionHash() {
				t.Fatal("Begin A replay lost its immutable generation-0 binding")
			}
		case "backend/finish":
			finishes++
			if request.Params["generation"] != "1" || request.Params["namespace_digest"] != a.namespace {
				t.Fatal("Finish A replay lost its immutable generation-1 binding")
			}
		}
	}
	if begins != 4 || finishes != 4 || len(wire.operations) != 4 || wire.revision != 10 {
		t.Fatalf("replay retried/rearmed effects or lost history: Begin A=%d Finish A=%d operations=%d revision=%d", begins, finishes, len(wire.operations), wire.revision)
	}
}

func TestAdmissionEncryptedWireHistoricalFinishCannotRollbackSnapshot(t *testing.T) {
	wire, client, a := admissionHistoryThroughConfigA(t)
	b := replayConfig{uuid.NewString(), "sha256:" + strings.Repeat("e", 64), "sha256:" + strings.Repeat("f", 64), "2", "sha256:" + strings.Repeat("c", 64)}
	runReplayConfig(t, client, b)
	revision := client.session.Revision
	wire.mu.Lock()
	wire.staleTerminalSnapshot = true
	wire.mu.Unlock()
	body, _ := json.Marshal(a.finishParams())
	_, err := client.Call(t.Context(), uuid.NewString(), "finish", body)
	var refusal *BackendAdmissionError
	if !errors.As(err, &refusal) || refusal.Kind != "transport" || !client.frozen {
		t.Fatal("accepted sealed historical backend snapshot instead of current generation 2", err)
	}
	if client.session.Generation != "2" || client.session.NamespaceDigest != b.namespace || client.session.Revision != revision {
		t.Fatal("malformed replay response rolled back client state")
	}
	wire.mu.Lock()
	before := len(wire.requests)
	wire.mu.Unlock()
	if _, err := client.Call(t.Context(), uuid.NewString(), "begin", mustReplayJSON(t, a.beginParams())); err == nil {
		t.Fatal("invalid replay response rearmed client")
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.requests) != before || wire.generation != "2" || wire.operations[a.id].op.State != "TERMINAL" || wire.operations[a.id].terminalGeneration != "1" {
		t.Fatal("bad replay caused a retry, rollback or second admission")
	}
}

func mustReplayJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAdmissionObservedTerminalCannotInventReplaySnapshots(t *testing.T) {
	client := admissionTestState()
	result := validAdmissionResult(client, "status")
	result.Generation = "2"
	client.session = &result
	outcome, proof := "CONFIG_CONFIRMED", testAdmissionHash()
	client.ops[testAdmissionOp] = cachedAdmissionOperation{admissionOperation: admissionOperation{OpID: testAdmissionOp, Class: "CONFIG", ArgumentDigest: testAdmissionHash(), State: "TERMINAL", Outcome: &outcome, ProofDigest: &proof}}
	a := replayConfig{testAdmissionOp, testAdmissionHash(), proof, "1", testAdmissionHash()}
	for _, request := range []struct {
		command string
		params  map[string]any
	}{{"begin", a.beginParams()}, {"finish", a.finishParams()}} {
		if _, err := client.parameters(request.command, mustReplayJSON(t, request.params)); err == nil {
			t.Fatal("invented an immutable request snapshot from a state observation")
		}
	}
}
