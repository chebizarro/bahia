package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/signet"
)

type framingClient struct {
	calls  int
	closed bool
	err    error
}

func (c *framingClient) Call(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
	c.calls++
	return json.RawMessage(`{"accepted":true}`), c.err
}
func (c *framingClient) Close() { c.closed = true }

func commandFrame(t *testing.T, id, command string, params any) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := writeFrame(&b, map[string]any{"id": id, "command": command, "params": params}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestFramingSplitAndBounded(t *testing.T) {
	frame := commandFrame(t, uuid.NewString(), "close", map[string]any{})
	body, err := readFrame(&oneByteReader{data: frame})
	if err != nil || !json.Valid(body) {
		t.Fatal(err)
	}
	for _, n := range []uint32{0, signet.BackendAdmissionMaxFrame + 1, ^uint32(0)} {
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], n)
		if _, err := readFrame(bytes.NewReader(header[:])); err == nil {
			t.Fatalf("accepted size %d", n)
		}
	}
	for _, raw := range [][]byte{frame[:2], frame[:len(frame)-1]} {
		if _, err := readFrame(bytes.NewReader(raw)); err == nil {
			t.Fatal("truncated frame accepted")
		}
	}
	if err := writeFrame(io.Discard, strings.Repeat("x", signet.BackendAdmissionMaxFrame)); err == nil {
		t.Fatal("oversized result accepted")
	}
	if err := writeFrame(zeroWriter{}, map[string]bool{"x": true}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

type oneByteReader struct{ data []byte }

func (r *oneByteReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }

func TestHelperFramingRefusesMalformedAndDuplicateCorrelation(t *testing.T) {
	id := uuid.NewString()
	for _, raw := range []string{
		`{"id":"` + id + `","id":"` + id + `","command":"offer","params":{}}`,
		`{"id":"` + id + `","command":"offer","params":{},"secret":"never-forward"}`,
		`{"id":"` + id + `","command":"offer","params":null}`,
		`{"id":"` + id + `","command":"offer"}`,
		`{"id":"INVALID","command":"offer","params":{}}`,
		`{"id":"` + id + `","command":"offer","params":{"a":1,"a":2}}`,
	} {
		var input bytes.Buffer
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], uint32(len(raw)))
		input.Write(header[:])
		input.WriteString(raw)
		client := &framingClient{}
		if err := serve(t.Context(), &input, io.Discard, client); err == nil || client.calls != 0 || !client.closed {
			t.Fatalf("accepted malformed request %s", raw)
		}
	}
	input := append(commandFrame(t, id, "offer", map[string]any{}), commandFrame(t, id, "offer", map[string]any{})...)
	client := &framingClient{}
	if err := serve(t.Context(), bytes.NewReader(input), io.Discard, client); err == nil || client.calls != 1 {
		t.Fatal("duplicate IPC correlation accepted", err)
	}
}

func TestHelperTransportFailureTerminatesWithoutSecretEcho(t *testing.T) {
	id := uuid.NewString()
	client := &framingClient{err: errors.New("secret-must-not-escape")}
	input := append(commandFrame(t, id, "begin", map[string]any{}), commandFrame(t, uuid.NewString(), "begin", map[string]any{})...)
	var output bytes.Buffer
	if err := serve(t.Context(), bytes.NewReader(input), &output, client); err == nil || client.calls != 1 || !client.closed {
		t.Fatal("transport did not terminate")
	}
	body, err := readFrame(&output)
	if err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.ID != id || reply.OK || reply.Error.Kind != "transport" || strings.Contains(string(body), "secret") {
		t.Fatalf("unsafe error %s", body)
	}
}

func TestHelperCloseAndEOFJoinClient(t *testing.T) {
	for _, input := range [][]byte{nil, commandFrame(t, uuid.NewString(), "close", map[string]any{})} {
		client := &framingClient{}
		var out bytes.Buffer
		if err := serve(t.Context(), bytes.NewReader(input), &out, client); err != nil || !client.closed || client.calls != 0 {
			t.Fatal(err)
		}
	}
}

func TestHelperProductionRunOfferRetainsFreshRAMKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/nostr+json")
		_, _ = w.Write([]byte(`{"supported_nips":[1,42,59]}`))
	}))
	defer server.Close()
	config := signet.BackendAdmissionConfig{AuthorityID: uuid.NewString(), SignetPubkey: nostr.Generate().Public().Hex(), Relays: []string{"ws" + strings.TrimPrefix(server.URL, "http")}, ProfileHash: "sha256:" + strings.Repeat("a", 64), TimeoutMS: 1000}
	body, _ := json.Marshal(config)
	path := filepath.Join(t.TempDir(), "admission.json")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"backend_uuid": uuid.NewString(), "generation": "9223372036854775807", "namespace_digest": "sha256:" + strings.Repeat("b", 64)}
	var previous string
	for range 2 {
		first, second := uuid.NewString(), uuid.NewString()
		input := append(commandFrame(t, first, "offer", params), commandFrame(t, second, "offer", params)...)
		input = append(input, commandFrame(t, uuid.NewString(), "close", map[string]any{})...)
		var output bytes.Buffer
		if err := run(t.Context(), []string{"--config", path}, bytes.NewReader(input), &output); err != nil {
			t.Fatal(err)
		}
		var boot string
		for i, id := range []string{first, second} {
			raw, err := readFrame(&output)
			if err != nil {
				t.Fatal(err)
			}
			var reply response
			if err := json.Unmarshal(raw, &reply); err != nil || !reply.OK || reply.ID != id {
				t.Fatal("uncorrelated offer", err)
			}
			var offer map[string]any
			if err := json.Unmarshal(reply.Result, &offer); err != nil {
				t.Fatal(err)
			}
			if len(offer) != 7 || offer["generation"] != params["generation"] {
				t.Fatalf("unsafe public offer %s", raw)
			}
			if i == 0 {
				boot = offer["boot_pubkey"].(string)
			} else if boot != offer["boot_pubkey"] {
				t.Fatal("key changed while awaiting activation")
			}
		}
		if previous == boot {
			t.Fatal("new helper lifecycle reused boot key")
		}
		previous = boot
	}
}

func TestHelperConfigRejectsSecretsAndArbitraryArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"--secret", "not-accepted"}, {"--config", "missing", "extra"}} {
		if err := run(t.Context(), args, bytes.NewReader(nil), io.Discard); err == nil {
			t.Fatal(args)
		}
	}
}
