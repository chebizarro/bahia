package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

type desiredStateThatFails struct{ err error }

func (d desiredStateThatFails) BuildDesiredStateSnapshot(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, *uuid.UUID) (*domain.DesiredServiceSpec, error) {
	return nil, d.err
}

// refusedBridge is a bridge whose policy deploys every release and whose
// service cannot be planned, with the registry it records into.
func refusedBridge(t *testing.T, cause error) (*Bridge, *mockCanonicalRegistry, *mockHiveRepo) {
	t.Helper()
	h := newMockHiveRepo()
	seedRunResult(h, "success", "trusted-pub", "trusted-pub")
	armed := time.Date(2026, 12, 30, 20, 30, 0, 0, time.UTC)
	h.runs["run-1"].EventCreatedAt = armed.Add(time.Hour)
	envID := uuid.New()
	h.policy = &domain.HiveCIPipelinePolicy{
		ServiceID: uuid.New(), EnvironmentID: envID, UpdatedAt: armed,
		Metadata: map[string]any{"auto_deploy_staging": true},
	}
	o := newMockOCIRepo()
	o.manifests[artifactKey("ghcr.io/acme/api", "main")] = &domain.OCIManifest{
		Digest:    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		MediaType: "application/vnd.oci.image.manifest.v1+json",
		SizeBytes: 123,
	}
	e := newMockEnvRepo()
	e.byID[envID] = &domain.Environment{ID: envID, Name: "edge"}
	bridge := newBridgeForTest(h, newMockBuildRepo(), newMockArtifactRepo(), newMockIntentRepo(), e, o)
	bridge.SetDesiredStateBuilder(desiredStateThatFails{err: cause})
	return bridge, bridge.registry.(*mockCanonicalRegistry), h
}

// A release that is built, that its policy says to deploy, and that cannot be
// planned used to leave a log line and nothing else. It is a failed
// deployment and is recorded as one, once.
func TestBridge_AReleaseThatCannotBePlannedIsRecordedAsAFailedDeploymentOnce(t *testing.T) {
	cause := errors.New(`managed secret reference for "API_TOKEN" is not effective for this service and environment`)
	bridge, registry, h := refusedBridge(t, cause)

	if err := bridge.ProcessResult(context.Background(), "res-1"); err != nil {
		t.Fatalf("ProcessResult: %v, want the refusal recorded and the result finished", err)
	}
	if len(registry.refused) != 1 {
		t.Fatalf("refused deployments recorded = %d, want 1", len(registry.refused))
	}
	got := registry.refused[0]
	if got.phase != "desired_state" || !errors.Is(got.cause, cause) || !strings.Contains(got.cause.Error(), "API_TOKEN") {
		t.Fatalf("recorded phase %q cause %q, want desired_state and the builder's own reason", got.phase, got.cause)
	}
	if got.intent.ServiceID != h.policy.ServiceID || got.intent.EnvironmentID != h.policy.EnvironmentID || got.intent.ArtifactID == uuid.Nil {
		t.Fatalf("recorded intent %+v does not name the policy's service, environment and the release's artifact", got.intent)
	}
	if got.intent.Metadata["hive_ci_result_event_id"] != "res-1" {
		t.Fatalf("recorded intent metadata = %v, want it bound to the release result", got.intent.Metadata)
	}
	if h.updated["res-1"] != domain.HiveCIProcessingStateProcessed {
		t.Fatalf("result state = %q, want processed: the refusal is the outcome", h.updated["res-1"])
	}

	if err := bridge.ProcessResult(context.Background(), "res-1"); err != nil {
		t.Fatalf("ProcessResult again: %v", err)
	}
	if len(registry.refused) != 1 {
		t.Fatalf("refused deployments recorded after a second pass = %d, want still 1", len(registry.refused))
	}
}

// Bahia stopping is not a refusal: nothing is recorded and the result stays
// to be tried at the next start.
func TestBridge_StoppingWhilePlanningRecordsNoRefusal(t *testing.T) {
	bridge, registry, h := refusedBridge(t, context.Canceled)
	ctx, cancel := context.WithCancel(context.Background())
	bridge.SetDesiredStateBuilder(cancelsThenFails{cancel: cancel})

	if err := bridge.ProcessResult(ctx, "res-1"); err == nil {
		t.Fatal("ProcessResult = nil, want the error so the result is tried again")
	}
	if len(registry.refused) != 0 {
		t.Fatalf("refused deployments recorded = %d, want 0", len(registry.refused))
	}
	if h.updated["res-1"] == domain.HiveCIProcessingStateProcessed {
		t.Fatal("result marked processed though Bahia was stopping")
	}
}

type cancelsThenFails struct{ cancel context.CancelFunc }

func (c cancelsThenFails) BuildDesiredStateSnapshot(ctx context.Context, _, _, _ uuid.UUID, _ *uuid.UUID) (*domain.DesiredServiceSpec, error) {
	c.cancel()
	return nil, ctx.Err()
}
