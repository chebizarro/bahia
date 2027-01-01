package signet

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

const (
	testAdmissionAuthority = "00000000-0000-4000-8000-000000000001"
	testAdmissionBackend   = "00000000-0000-4000-8000-000000000002"
	testAdmissionSession   = "00000000-0000-4000-8000-000000000003"
	testAdmissionNonce     = "00000000-0000-4000-8000-000000000004"
	testAdmissionOp        = "00000000-0000-4000-8000-000000000005"
)

func testAdmissionHash() string { return "sha256:" + strings.Repeat("a", 64) }
func admissionTestState() *BackendAdmissionClient {
	identity := &ramManagementIdentity{key: nostr.Generate()}
	return &BackendAdmissionClient{
		config:   BackendAdmissionConfig{AuthorityID: testAdmissionAuthority, ProfileHash: testAdmissionHash()},
		identity: identity,
		offer:    &admissionOffer{1, testAdmissionAuthority, testAdmissionBackend, identity.key.Public().Hex(), testAdmissionHash(), "0", testAdmissionHash()},
		ops:      make(map[string]cachedAdmissionOperation),
	}
}

func validAdmissionResult(c *BackendAdmissionClient, command string) admissionResult {
	session, pk := testAdmissionSession, c.offer.BootPubkey
	return admissionResult{ProtocolVersion: 1, AuthorityID: testAdmissionAuthority, BackendUUID: testAdmissionBackend, CorrelationNonce: testAdmissionNonce, Method: "backend/" + command, Revision: "2", Epoch: "1", SessionID: &session, Phase: "STARTING", BootPubkey: &pk, ProfileHash: testAdmissionHash(), Generation: "0", NamespaceDigest: testAdmissionHash()}
}

func TestAdmissionStrictJSON(t *testing.T) {
	for _, raw := range []string{
		`{"id":"x","id":"y"}`, `{"id":"x","nested":{"k":1,"k":2}}`, `{} {}`, `null`, `{"unknown":1}`, `{"id":"x"}` + string([]byte{0xff}), strings.Repeat("[", 18) + "0" + strings.Repeat("]", 18),
	} {
		t.Run(raw[:min(len(raw), 40)], func(t *testing.T) {
			var out struct {
				ID string `json:"id"`
			}
			err := DecodeBackendAdmissionJSON([]byte(raw), &out)
			// A JSON null is syntactically valid, but never a valid object envelope.
			if raw == "null" {
				_, err = admissionFields([]byte(raw), "id")
			}
			if err == nil {
				t.Fatalf("accepted %q", raw)
			}
		})
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := DecodeBackendAdmissionJSON([]byte(`{"id":"valid"}`), &out); err != nil || out.ID != "valid" {
		t.Fatal(err)
	}
	if err := DecodeBackendAdmissionJSON(make([]byte, BackendAdmissionMaxFrame+1), &out); err == nil {
		t.Fatal("oversized JSON accepted")
	}
}

func TestAdmissionFrozenRequestVectors(t *testing.T) {
	body, err := os.ReadFile("testdata/backend-admission-v1-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Requests       []signetJSONRPCRequest `json:"valid_requests"`
		ValidDecimal   []string               `json:"valid_decimal"`
		InvalidDecimal []string               `json:"invalid_decimal"`
	}
	if err := json.Unmarshal(body, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, value := range vectors.ValidDecimal {
		if !admissionDecimal(value) {
			t.Fatal("valid frozen decimal refused", value)
		}
	}
	for _, value := range vectors.InvalidDecimal {
		if admissionDecimal(value) {
			t.Fatal("invalid frozen decimal accepted", value)
		}
	}
	for _, request := range vectors.Requests {
		t.Run(request.Method, func(t *testing.T) {
			c := admissionTestState()
			c.config.AuthorityID = request.Params["authority_id"].(string)
			c.config.ProfileHash = "sha256:" + strings.Repeat("a", 64)
			c.offer.AuthorityID = c.config.AuthorityID
			c.offer.BackendUUID = request.Params["backend_uuid"].(string)
			c.offer.ProfileHash = c.config.ProfileHash
			c.offer.NamespaceDigest = "sha256:" + strings.Repeat("b", 64)
			session := "44444444-4444-4444-4444-444444444444"
			c.session = &admissionResult{Epoch: "1", SessionID: &session, Revision: "0", Generation: "0", NamespaceDigest: c.offer.NamespaceDigest}
			c.ops[session] = cachedAdmissionOperation{admissionOperation: admissionOperation{OpID: session, Class: "READ", ArgumentDigest: "sha256:" + strings.Repeat("d", 64), State: "ADMITTED"}, begin: &admissionSnapshot{"0", c.offer.NamespaceDigest}}
			command := strings.TrimPrefix(request.Method, "backend/")
			params := make(map[string]any)
			for key, value := range request.Params {
				switch key {
				case "protocol_version", "authority_id", "backend_uuid", "correlation_nonce", "epoch", "session_id", "profile_hash":
					continue
				}
				if (command == "open" || command == "begin") && (key == "generation" || key == "namespace_digest") {
					continue
				}
				params[key] = value
			}
			raw, _ := json.Marshal(params)
			actual, err := c.parameters(command, raw)
			if command == "enroll" || command == "activate" || command == "seal" {
				if err == nil {
					t.Fatal("operator method exposed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			actual["protocol_version"] = 1
			actual["authority_id"] = c.config.AuthorityID
			actual["backend_uuid"] = c.offer.BackendUUID
			actual["correlation_nonce"] = request.ID
			got, _ := json.Marshal(actual)
			want, _ := json.Marshal(request.Params)
			if !bytes.Equal(got, want) {
				t.Fatalf("frozen wire mismatch\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestAdmissionDecimalBounds(t *testing.T) {
	for _, value := range []string{"0", "1", "9007199254740992", "9223372036854775807"} {
		if !admissionDecimal(value) {
			t.Fatal(value)
		}
	}
	for _, value := range []string{"", "00", "01", "-1", "+1", "1.0", "1e2", "9223372036854775808", " 1"} {
		if admissionDecimal(value) {
			t.Fatal(value)
		}
	}
}

func TestAdmissionConfigClosed(t *testing.T) {
	base := BackendAdmissionConfig{testAdmissionAuthority, nostr.Generate().Public().Hex(), []string{"ws://127.0.0.1:1"}, testAdmissionHash(), 1000}
	body, _ := json.Marshal(base)
	if _, err := ParseBackendAdmissionConfig(body); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(map[string]any){
		func(m map[string]any) { m["secret"] = "not-allowed" },
		func(m map[string]any) { delete(m, "timeout_ms") },
		func(m map[string]any) { m["timeout_ms"] = 0 },
		func(m map[string]any) { m["relays"] = []string{"wss://user:pass@example.invalid"} },
		func(m map[string]any) { m["relays"] = []string{"https://example.invalid"} },
		func(m map[string]any) { m["relays"] = []string{"ws://127.0.0.1:1", "ws://127.0.0.1:1"} },
	} {
		var fields map[string]any
		_ = json.Unmarshal(body, &fields)
		mutate(fields)
		raw, _ := json.Marshal(fields)
		if _, err := ParseBackendAdmissionConfig(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestAdmissionIdentityAndOfferRemainRAMOnly(t *testing.T) {
	c := admissionTestState()
	c.offer = nil
	raw := json.RawMessage(`{"backend_uuid":"` + testAdmissionBackend + `","generation":"0","namespace_digest":"` + testAdmissionHash() + `"}`)
	offer, err := c.makeOffer(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(offer), c.identity.key.Hex()) || strings.Contains(string(offer), "secret") {
		t.Fatal("secret in offer")
	}
	first := *c.offer
	if _, err := c.makeOffer(t.Context(), raw); err != nil || *c.offer != first {
		t.Fatal("same live key not retained")
	}
	changed := strings.Replace(string(raw), `"generation":"0"`, `"generation":"1"`, 1)
	if _, err := c.makeOffer(t.Context(), []byte(changed)); err == nil {
		t.Fatal("offer rebound")
	}
	other := admissionTestState()
	if other.offer.BootPubkey == c.offer.BootPubkey {
		t.Fatal("boot key reused")
	}
	c.identity.close()
	if c.identity.key != (nostr.SecretKey{}) {
		t.Fatal("owned key not cleared")
	}
	if _, err := c.identity.GetPublicKey(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Fatal(err)
	}
}

func TestAdmissionResultBindings(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"authority":            func(m map[string]any) { m["authority_id"] = testAdmissionBackend },
		"backend":              func(m map[string]any) { m["backend_uuid"] = testAdmissionAuthority },
		"nonce":                func(m map[string]any) { m["correlation_nonce"] = testAdmissionSession },
		"method":               func(m map[string]any) { m["method"] = "backend/begin" },
		"pubkey":               func(m map[string]any) { m["boot_pubkey"] = nostr.Generate().Public().Hex() },
		"profile":              func(m map[string]any) { m["profile_hash"] = "sha256:" + strings.Repeat("b", 64) },
		"generation_number":    func(m map[string]any) { m["generation"] = 0 },
		"generation_binding":   func(m map[string]any) { m["generation"] = "1" },
		"namespace":            func(m map[string]any) { m["namespace_digest"] = "sha256:" + strings.Repeat("b", 64) },
		"counter_overflow":     func(m map[string]any) { m["revision"] = "9223372036854775808" },
		"counter_noncanonical": func(m map[string]any) { m["epoch"] = "01" },
		"missing_created":      func(m map[string]any) { delete(m, "created") },
		"null_created":         func(m map[string]any) { m["created"] = nil },
		"created_on_open":      func(m map[string]any) { m["created"] = true },
		"extra":                func(m map[string]any) { m["other"] = true },
		"session_null":         func(m map[string]any) { m["session_id"] = nil },
		"invalid_phase":        func(m map[string]any) { m["phase"] = "ENROLLED" },
	} {
		t.Run(name, func(t *testing.T) {
			c := admissionTestState()
			valid, _ := json.Marshal(validAdmissionResult(c, "open"))
			if _, err := c.validateResult(testAdmissionNonce, "open", nil, valid); err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			_ = json.Unmarshal(valid, &fields)
			mutate(fields)
			raw, _ := json.Marshal(fields)
			if _, err := c.validateResult(testAdmissionNonce, "open", nil, raw); err == nil {
				t.Fatalf("accepted %s", raw)
			}
		})
	}
}

func TestAdmissionConfirmedSnapshotDoesNotRebindPublicOffer(t *testing.T) {
	c := admissionTestState()
	original := *c.offer
	r := validAdmissionResult(c, "finish")
	r.Generation = "1"
	r.NamespaceDigest = "sha256:" + strings.Repeat("b", 64)
	outcome, proof := "CONFIG_CONFIRMED", testAdmissionHash()
	r.Phase = "ACTIVE"
	r.Op = &admissionOperation{OpID: testAdmissionOp, Class: "CONFIG", ArgumentDigest: testAdmissionHash(), State: "TERMINAL", Outcome: &outcome, ProofDigest: &proof}
	c.ops[testAdmissionOp] = cachedAdmissionOperation{admissionOperation: admissionOperation{OpID: testAdmissionOp, Class: "CONFIG", ArgumentDigest: testAdmissionHash(), State: "ADMITTED"}, begin: &admissionSnapshot{"0", c.offer.NamespaceDigest}}
	p := map[string]interface{}{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash(), "outcome": outcome, "proof_digest": proof, "generation": r.Generation, "namespace_digest": r.NamespaceDigest}
	body, _ := json.Marshal(r)
	validated, err := c.validateResult(testAdmissionNonce, "finish", p, body)
	if err != nil {
		t.Fatal(err)
	}
	c.session = &validated
	if *c.offer != original {
		t.Fatal("initial public offer rebound")
	}
	begin, err := c.parameters("begin", []byte(`{"op_id":"`+testAdmissionNonce+`","class":"READ","argument_digest":"`+testAdmissionHash()+`"}`))
	if err != nil || begin["generation"] != "1" || begin["namespace_digest"] != r.NamespaceDigest {
		t.Fatal("Begin not bound to confirmed snapshot", err)
	}
}

func TestAdmissionDuplicateBeginNeverRearms(t *testing.T) {
	c := admissionTestState()
	r := validAdmissionResult(c, "begin")
	r.Created = true
	r.Op = &admissionOperation{OpID: testAdmissionOp, Class: "STARTUP", ArgumentDigest: testAdmissionHash(), State: "ADMITTED"}
	p := map[string]interface{}{"op_id": testAdmissionOp, "class": "STARTUP", "argument_digest": testAdmissionHash()}
	body, _ := json.Marshal(r)
	if _, err := c.validateResult(testAdmissionNonce, "begin", p, body); err != nil {
		t.Fatal(err)
	}
	c.ops[testAdmissionOp] = cachedAdmissionOperation{admissionOperation: *r.Op, begin: &admissionSnapshot{"0", c.offer.NamespaceDigest}}
	if _, err := c.validateResult(testAdmissionNonce, "begin", p, body); err == nil {
		t.Fatal("duplicate created:true accepted")
	}
	r.Created = false
	body, _ = json.Marshal(r)
	if got, err := c.validateResult(testAdmissionNonce, "begin", p, body); err != nil || got.Created {
		t.Fatal("non-authorizing duplicate rejected", err)
	}
	var object map[string]any
	_ = json.Unmarshal(body, &object)
	op := object["op"].(map[string]any)
	op["unknown"] = true
	body, _ = json.Marshal(object)
	if _, err := c.validateResult(testAdmissionNonce, "begin", p, body); err == nil {
		t.Fatal("nested unknown field accepted")
	}
}

func TestAdmissionClosedCommandsAndFinishBindings(t *testing.T) {
	c := admissionTestState()
	r := validAdmissionResult(c, "open")
	c.session = &r
	for _, command := range []string{"enroll", "activate", "seal", "sign", "credential/resolve", "backend/begin"} {
		if _, err := c.parameters(command, []byte(`{}`)); err == nil {
			t.Fatal(command)
		}
	}
	c.ops[testAdmissionOp] = cachedAdmissionOperation{admissionOperation: admissionOperation{OpID: testAdmissionOp, Class: "READ", ArgumentDigest: testAdmissionHash(), State: "ADMITTED"}, begin: &admissionSnapshot{"0", c.offer.NamespaceDigest}}
	finish := map[string]any{"op_id": testAdmissionOp, "argument_digest": testAdmissionHash(), "outcome": "READ_DONE", "proof_digest": testAdmissionHash(), "generation": "0", "namespace_digest": testAdmissionHash()}
	body, _ := json.Marshal(finish)
	if _, err := c.parameters("finish", body); err != nil {
		t.Fatal(err)
	}
	finish["outcome"] = "PROVIDER_TERMINAL"
	body, _ = json.Marshal(finish)
	if _, err := c.parameters("finish", body); err == nil {
		t.Fatal("wrong class outcome accepted")
	}
	finish["outcome"] = "READ_DONE"
	finish["generation"] = "1"
	body, _ = json.Marshal(finish)
	if _, err := c.parameters("finish", body); err == nil {
		t.Fatal("read changed snapshot")
	}
}

func TestAdmissionRewrappedAndUnsolicitedRepliesDoNotSpendReserve(t *testing.T) {
	client := admissionTestState()
	authority := &ramManagementIdentity{key: nostr.Generate()}
	s := &managementReplyStream{identity: client.identity, signetPK: authority.key.Public(), provisioner: client.identity.key.Public(), strict: true, seen: make(map[string]struct{}), pending: make(map[string]chan managementReply)}
	_, unregister, err := s.register(t.Context(), testAdmissionNonce)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": testAdmissionNonce, "result": validAdmissionResult(client, "open")})
	gift, err := newManagementGiftWrap(t.Context(), authority, s.provisioner, authority.key.Public(), body)
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := s.admitReply(t.Context(), &gift); err != nil || !fresh {
		t.Fatal(err)
	}
	// Distinct outer IDs exercise the post-pool authentication/correlation
	// layer; real validated wrappers are exercised by the relay tests.
	for i := 0; i <= admissionMaxExchanges; i++ {
		binary.BigEndian.PutUint64(gift.ID[:8], uint64(i))
		if _, fresh, err := s.admitReply(t.Context(), &gift); err != nil || fresh {
			t.Fatal("rewrapped reply spent reserve", err)
		}
	}
	unregister()
	if _, fresh, err := s.admitReply(t.Context(), &gift); err != nil || fresh {
		t.Fatal("unsolicited reply spent reserve", err)
	}
	if len(s.seen) != 1 {
		t.Fatal("more than one event retained for one correlation")
	}
	id := budgetNonce(admissionMaxExchanges + 500)
	_, unregister, err = s.register(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	result := validAdmissionResult(client, "finish")
	result.CorrelationNonce = id
	result.Phase = "ACTIVE"
	outcome, proof := "STARTUP_CONFIRMED", testAdmissionHash()
	result.Op = &admissionOperation{OpID: testAdmissionOp, Class: "STARTUP", ArgumentDigest: testAdmissionHash(), State: "TERMINAL", Outcome: &outcome, ProofDigest: &proof}
	body, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	gift, err = newManagementGiftWrap(t.Context(), authority, s.provisioner, authority.key.Public(), body)
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := s.admitReply(t.Context(), &gift); err != nil || !fresh {
		t.Fatal("completion reply blocked", err)
	}
	if len(s.seen) != 2 {
		t.Fatal("completion correlation not retained")
	}
}

func TestAdmissionForeignSealsCannotConsumeHistoryQuota(t *testing.T) {
	client := admissionTestState()
	authority := &ramManagementIdentity{key: nostr.Generate()}
	foreign := &ramManagementIdentity{key: nostr.Generate()}
	s := &managementReplyStream{identity: client.identity, signetPK: authority.key.Public(), provisioner: client.identity.key.Public(), strict: true, seen: make(map[string]struct{}), pending: map[string]chan managementReply{testAdmissionNonce: make(chan managementReply, 1)}}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": testAdmissionNonce, "result": validAdmissionResult(client, "open")})
	gift, err := newManagementGiftWrap(t.Context(), foreign, s.provisioner, foreign.key.Public(), body)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the post-pool authentication layer with distinct IDs. Outer event
	// validation is covered by the real relay test; the foreign seal is real.
	for i := 0; i <= admissionMaxExchanges; i++ {
		binary.BigEndian.PutUint64(gift.ID[:8], uint64(i))
		if _, fresh, err := s.admitReply(t.Context(), &gift); fresh || err == nil || errors.Is(err, errAdmissionJSON) {
			t.Fatal("foreign seal charged trusted history", err)
		}
	}
	if len(s.seen) != 0 {
		t.Fatal("foreign traffic retained in trusted history")
	}
	legitimate, err := newManagementGiftWrap(t.Context(), authority, s.provisioner, authority.key.Public(), body)
	if err != nil {
		t.Fatal(err)
	}
	if response, fresh, err := s.admitReply(t.Context(), &legitimate); err != nil || !fresh || response.ID != testAdmissionNonce {
		t.Fatal("legitimate reply blocked after foreign traffic", err)
	}
	if len(s.seen) != 1 {
		t.Fatal("authenticated reply not deduplicated")
	}
}

func TestAdmissionReplyEnvelopeAndHistoryBounds(t *testing.T) {
	for _, raw := range []string{
		`{"jsonrpc":"2.0","id":"` + testAdmissionNonce + `","result":{},"error":null}`,
		`{"jsonrpc":"2.0","id":"` + testAdmissionNonce + `","result":{},"result":{}}`,
		`{"jsonrpc":"2.0","id":"` + testAdmissionNonce + `","error":{"code":-32010,"message":"backend admission refused","data":"not_active","extra":1}}`,
	} {
		var out signetJSONRPCResponse
		if err := decodeAdmissionResponse([]byte(raw), &out); err == nil {
			t.Fatal(raw)
		}
	}
	s := &managementReplyStream{seen: make(map[string]struct{}), strict: true}
	for i := 0; i < admissionMaxExchanges; i++ {
		s.seen[string(rune(i))] = struct{}{}
	}
	if _, err := s.markSeen("new-id"); err == nil {
		t.Fatal("dedupe evicted or grew history")
	}
	if seen, err := s.markSeen(string(rune(0))); seen || err != nil {
		t.Fatal("duplicate consumed capacity")
	}
}
