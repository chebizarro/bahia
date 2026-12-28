package openclawcontrol

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/soulfactory"
)

func fleetFixture(t *testing.T) (*fleetWorkerBackend, soulfactory.OpenClawControlInvocation, string) {
	t.Helper()
	key := nostr.Generate()
	pub := nostr.Generate().Public().Hex()
	dir := t.TempDir()
	path := filepath.Join(dir, "client")
	if err := os.WriteFile(path, []byte(key.Hex()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b := &fleetWorkerBackend{Root: filepath.Join(dir, "deploy"), Image: testImageDigest, SourceCommit: testSourceCommit, CPUs: "1", Memory: "1g", PIDsLimit: 128, User: "1000:1000",
		BoardRole: fleetBoardRole{Role: "worker", Relay: "wss://board.example.invalid", Owner: pub, GrantAuthor: pub, Model: "gpt-4o", TheteBinary: "/usr/local/bin/thete", ForgeTemplate: "https://forge.example.invalid/{owner}/{name}", GitAuthorName: "Worker", GitAuthorEmail: "worker@example.invalid"},
		Remotes:   map[string]string{"origin": "https://forge.example.invalid/team/repo"},
	}
	contract := soulfactory.OpenClawSignetIdentityContract{Schema: soulfactory.OpenClawSignetIdentityContractSchema, AgentID: "agent", ManagedPubkey: pub, ClientPubkey: key.Public().Hex(), ClientKeyRef: path, BunkerURL: "bunker://" + pub + "?relay=wss%3A%2F%2Fsignet.example.invalid", Relays: []string{"wss://signet.example.invalid"}, ControllerPubkey: pub, RuntimePubkey: pub}
	in := soulfactory.OpenClawControlInvocation{Method: soulfactory.RuntimeMethodProvision, AgentID: "agent", SoulID: "soul", SpecHash: "hash",
		Envelope: soulfactory.RuntimeControlEnvelope{IdempotencyKey: "run", Operator: soulfactory.RuntimeOperatorRef{RequestEvent: "request"}, Controller: soulfactory.RuntimeControllerRef{Pubkey: pub}, Target: soulfactory.RuntimeTargetRef{Runtime: domain.RuntimeTargetFleetWorker, RuntimePubkey: pub}},
		Params:   map[string]interface{}{"runtime": map[string]interface{}{"image": b.Image}, "soul_md": "# Role skill\n", "bahia": map[string]interface{}{"signet_identity": contract}, "permissions": map[string]interface{}{"tool_grants": []domain.ToolGrant{{MCPServer: "thete", Scopes: []string{"read_file", "git_push"}}}}},
	}
	return b, in, key.Hex()
}

func TestFleetWorkerProvisionComposeAndReplay(t *testing.T) {
	b, in, key := fleetFixture(t)
	spec, _, _, err := b.render(in)
	if err != nil {
		t.Fatal(err)
	}
	runner := &dockerStateRunner{spec: spec}
	b.orchestrator = DockerComposeOrchestrator{DockerBin: "docker", Runner: runner}
	for range 2 {
		out := b.execute(t.Context(), in)
		if out.Status != "success" || out.Result["readiness_verified"] != true || out.Result["model"] != "gpt-4o" || out.Result["provider"] != "openai" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
	}
	starts := 0
	for _, call := range runner.calls {
		if containsArgSequence(call.args, "up", "--detach", "--wait") {
			starts++
		}
		for _, arg := range call.args {
			if strings.Contains(arg, key) {
				t.Fatal("secret in argv")
			}
		}
	}
	if starts != 1 {
		t.Fatalf("compose up called %d times", starts)
	}
	err = fs.WalkDir(os.DirFS(spec.ConfigDir), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(filepath.Join(spec.ConfigDir, path))
		if strings.Contains(string(data), key) {
			t.Fatal("secret copied into generated file")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	skill, err := os.ReadFile(filepath.Join(spec.ConfigDir, "SKILL.md"))
	if err != nil || string(skill) != in.Params["soul_md"] {
		t.Fatal("skill not installed from draft")
	}
	policy, err := os.ReadFile(filepath.Join(spec.ConfigDir, "thete-policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Tools    []string
		Remotes  map[string]string
		Settings struct{ Git map[string]string } `json:"tool_settings"`
	}
	if err := json.Unmarshal(policy, &p); err != nil || strings.Join(p.Tools, ",") != "read_file,git_push" ||
		p.Remotes["origin"] != b.Remotes["origin"] || p.Settings.Git["branch"] != "task/*" {
		t.Fatalf("unexpected policy: %s", policy)
	}
	data, err := os.ReadFile(spec.ComposePath)
	if err != nil || !strings.Contains(string(data), fleetClientKey) || !strings.Contains(string(data), spec.SecretFiles["signet-client-key"]) ||
		!strings.Contains(string(data), `"target": "/var/lib/fleet-worker"`) || strings.Count(string(data), `"read_only": true`) != 5 {
		t.Fatal("unexpected compose mounts")
	}
}

// A role agent may run on a model the operator serves itself. Thete takes any
// model ID together with an OpenAI-compatible base URL, and such a model
// needs its context window passed to the worker.
func TestFleetWorkerAcceptsAnOperatorServedModelWithTurnLimits(t *testing.T) {
	b, in, _ := fleetFixture(t)
	b.BoardRole.Model = "qwen3.8-27b"
	if _, _, _, err := b.render(in); err == nil {
		t.Fatal("a model outside the hosted families was accepted without a provider base URL")
	}
	b.BoardRole.ProviderBaseURL = "http://192.0.2.10:8082/v1"
	b.BoardRole.TurnTimeout, b.BoardRole.MaxSteps, b.BoardRole.ContextWindowTokens = "30m", 50, 65536
	spec, provider, files, err := b.render(in)
	if err != nil || provider != fleetCompatibleProvider || spec.Model != "qwen3.8-27b" {
		t.Fatalf("render = %q, %q, %v", spec.Model, provider, err)
	}
	var config struct {
		BoardRole struct {
			Model               string `json:"model"`
			ProviderBaseURL     string `json:"provider_base_url"`
			TurnTimeout         string `json:"turn_timeout"`
			MaxSteps            int    `json:"max_steps"`
			ContextWindowTokens int    `json:"context_window_tokens"`
		} `json:"board_role"`
	}
	if err := json.Unmarshal(files["fleet-worker.json"], &config); err != nil {
		t.Fatal(err)
	}
	if got := config.BoardRole; got.Model != "qwen3.8-27b" || got.ProviderBaseURL != b.BoardRole.ProviderBaseURL ||
		got.TurnTimeout != "30m" || got.MaxSteps != 50 || got.ContextWindowTokens != 65536 {
		t.Fatalf("worker config = %+v", got)
	}
	// The draft may not claim another provider for it.
	in.Params["runtime"].(map[string]interface{})["provider"] = "openai"
	if _, _, _, err := b.render(in); err == nil {
		t.Fatal("a draft provider that contradicts the operator's endpoint was accepted")
	}
	delete(in.Params["runtime"].(map[string]interface{}), "provider")
	for name, change := range map[string]func(){
		"endpoint that is not http(s)": func() { b.BoardRole.ProviderBaseURL = "file:///etc/passwd" },
		"endpoint with credentials":    func() { b.BoardRole.ProviderBaseURL = "https://user:pw@model.example.invalid/v1" },
		"timeout that is not positive": func() { b.BoardRole.TurnTimeout = "-5m" },
		"negative step limit":          func() { b.BoardRole.MaxSteps = -1 },
	} {
		saved := b.BoardRole
		change()
		if _, _, _, err := b.render(in); err == nil {
			t.Fatalf("%s was accepted", name)
		}
		b.BoardRole = saved
	}
}

type fleetUnhealthyRunner struct{ *dockerStateRunner }

func (r fleetUnhealthyRunner) Run(ctx context.Context, cmd string, args ...string) ([]byte, error) {
	out, err := r.dockerStateRunner.Run(ctx, cmd, args...)
	return []byte(strings.ReplaceAll(string(out), `"healthy"`, `"unhealthy"`)), err
}

func TestFleetWorkerRejectsUnknownToolAndDoesNotClaimUnhealthy(t *testing.T) {
	b, in, _ := fleetFixture(t)
	spec, _, _, err := b.render(in)
	if err != nil {
		t.Fatal(err)
	}
	runner := &dockerStateRunner{spec: spec}
	b.orchestrator = DockerComposeOrchestrator{DockerBin: "docker", Runner: fleetUnhealthyRunner{runner}}
	original := in.Params["permissions"]
	in.Params["permissions"] = map[string]interface{}{"tool_grants": []domain.ToolGrant{{MCPServer: "thete", Scopes: []string{"unknown_tool"}}}}
	out := b.execute(t.Context(), in)
	if out.Status != "rejected" || out.Error == nil || !strings.Contains(out.Error.Message, "unknown_tool") || len(runner.calls) != 0 {
		t.Fatalf("unknown tool not rejected: %+v", out)
	}
	in.Params["permissions"] = original
	out = b.execute(t.Context(), in)
	if out.Status == "success" || out.Result["readiness_verified"] == true {
		t.Fatal("unhealthy container reported ready")
	}
	in.Method = soulfactory.RuntimeMethodRevoke
	if out = b.execute(t.Context(), in); out.Status != "rejected" {
		t.Fatal("unsupported lifecycle method was accepted")
	}
}
