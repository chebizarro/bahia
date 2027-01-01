package soulfactory

import (
	"context"
	"fmt"
	"testing"
	"testing/fstest"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/soulfactory/saga"
)

func TestFleetWorkerGovernedProvisionAndReplay(t *testing.T) {
	req := openClawRequest("fleet-worker")
	req.Runtime = domain.RuntimeTargetFleetWorker
	dir := t.TempDir()
	steps, projection := newFakeProvisioningPort(), newFakeProjectionPort()
	for range 2 {
		provisioner, _ := newGovernedProvisioner(t, dir, req, steps, projection)
		if report := performProvision(t, provisioner); report.Stage != saga.StageRunning {
			t.Fatalf("stage = %s", report.Stage)
		}
	}
	if steps.count(StepDeployViaBahia) != 1 || !projection.activePublished() {
		t.Fatal("expected one deployment and an active Soul")
	}
}

func TestFleetWorkerSidecarCapabilityProvisionAndReplay(t *testing.T) {
	runtime, controller := newFakeSigner(t), newFakeSigner(t)
	transport := &fakeOpenClawSidecarTransport{}
	driver := &fakeOpenClawDriver{methods: []string{RuntimeMethodProvision}, outcome: &OpenClawControlOutcome{Status: "success", Result: map[string]interface{}{"readiness_verified": true, "model": "gpt-4o", "provider": "openai"}}}
	sidecar, err := NewOpenClawSidecar(OpenClawSidecarConfig{Runtime: domain.RuntimeTargetFleetWorker, RuntimePubkey: runtime.pubkey, Signer: runtime, TrustedControllerPubkeys: []string{controller.pubkey}, Transport: transport, Driver: driver})
	if err != nil {
		t.Fatal(err)
	}
	cap, err := sidecar.BuildCapabilityEvent(t.Context())
	if err != nil || cap.Kind != nostr.Kind(domain.KindRuntimeCapability) || tagValue(cap.Tags, tagRuntime) != "fleet-worker" {
		t.Fatalf("invalid capability: %v", err)
	}
	req := signedOpenClawControlRequest(t, controller, runtime.pubkey, RuntimeMethodProvision, openClawProvisionParams(), func(event *nostr.Event, env *RuntimeControlEnvelope) {
		env.Target.Runtime = domain.RuntimeTargetFleetWorker
		for i, tag := range event.Tags {
			if tag[0] == tagRuntime {
				event.Tags[i][1] = "fleet-worker"
			}
		}
	})
	result, err := sidecar.HandleControlEvent(t.Context(), req)
	if err != nil || result == nil || result.Status != "success" || result.Result["runtime_binding"] != "fleet-worker://agents/agent-alice" || result.Result["readiness_verified"] != true || result.RequestEvent != req.ID.Hex() {
		t.Fatalf("invalid result: %+v %v", result, err)
	}
	// A relay delivers the same request again on every reconnect. It was
	// answered once; a second delivery publishes nothing and provisions nothing.
	if again, err := sidecar.HandleControlEvent(t.Context(), req); err != nil || again != nil {
		t.Fatalf("second delivery = %+v %v, want no new result", again, err)
	}
	if len(driver.calls) != 1 || len(transport.published) != 1 {
		t.Fatalf("calls = %d, published = %d, want one of each", len(driver.calls), len(transport.published))
	}
}

func TestFleetRoleTemplateEvents(t *testing.T) {
	skills := fstest.MapFS{}
	for _, role := range []string{"worker", "ops", "foreman", "reviewer", "clerk"} {
		skills["roles/"+role+"/SKILL.md"] = &fstest.MapFile{Data: []byte("# " + role)}
	}
	events, err := fleetRoleTemplateEvents(skills)
	if err != nil || len(events) != 5 {
		t.Fatalf("templates = %d: %v", len(events), err)
	}
	for _, event := range events {
		template := ParseTemplateEvent(event)
		role := template.Runtime.BoardRole
		if template.Runtime.Target != domain.RuntimeTargetFleetWorker || template.Runtime.Model == "" || template.BasePrompt != "# "+role || len(template.DefaultTools) != 1 || template.DefaultTools[0].MCPServer != "thete" {
			t.Fatal("invalid template")
		}
		tools := template.DefaultTools[0].Scopes
		if (role == "worker" && len(tools) != 7) || (role != "worker" && (len(tools) != 1 || tools[0] != "read_file")) {
			t.Fatalf("wrong tools for %s: %v", role, tools)
		}
	}
}

func TestFleetWorkerProductionRequestSnapshot(t *testing.T) {
	signer := newFakeSigner(t)
	reactor := NewReactor(Config{SoulFactoryPubkey: signer.pubkey}, nil, signer, slogDefaultLogger())
	draft := &domain.SoulDraft{AgentID: "fleet", EventID: "draft-event", Content: domain.SoulDraftContent{
		Brief: "Work the board", SoulMD: "# Role instructions", SpecHash: "sha256:draft",
		Runtime:     domain.SoulRuntimeSpec{Target: domain.RuntimeTargetFleetWorker, BoardRole: "worker", RuntimeReleaseID: uuid.NewString(), Model: "gpt-4o"},
		Permissions: domain.SoulPermissionSpec{AllowedKinds: []int{1111}, ToolGrants: []domain.ToolGrant{{MCPServer: "thete", Scopes: []string{"read_file"}}}},
	}}
	reactor.getDraftFn = func(context.Context, string, string) (*domain.SoulDraft, error) { return draft, nil }
	stateDir := t.TempDir()
	registry, _, _, _, _, _ := newSoulFactoryRegistryHarness()
	integration, err := NewBahiaIntegration(registry, BahiaIntegrationConfig{}, slogDefaultLogger())
	if err != nil {
		t.Fatal(err)
	}
	full := &FullProvisioner{reactor: reactor, bahiaIntegration: integration}
	req := &domain.ProvisioningRequest{AgentID: "fleet", EventID: "fleet-request", Requester: signer.pubkey, DraftEventID: draft.EventID}
	for i := range 2 {
		provisioner, err := NewProductionGovernedProvisioner(full, ProductionGovernedProvisionerConfig{StateDir: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		run := &domain.ProvisioningRun{ID: uuid.New(), RequestID: req.EventID, RequesterPubkey: req.Requester}
		state, err := provisioner.prepareRequest(t.Context(), req, run)
		if err != nil {
			t.Fatal(err)
		}
		state.Resolved.RuntimeImage = "example.invalid/worker@sha256:example"
		params := state.Resolved.provisionRuntimeParams(&domain.AgentSoul{AgentID: "fleet"})
		runtime := params["runtime"].(map[string]interface{})
		if state.Runtime != domain.RuntimeTargetFleetWorker || params["soul_md"] != "# Role instructions" ||
			runtime["board_role"] != "worker" || runtime["model"] != "gpt-4o" || runtime["image"] != state.Resolved.RuntimeImage {
			t.Fatalf("wrong fleet-worker runtime params on attempt %d", i+1)
		}
		reactor.getDraftFn = func(context.Context, string, string) (*domain.SoulDraft, error) {
			return nil, fmt.Errorf("replay must use captured draft")
		}
	}
}
