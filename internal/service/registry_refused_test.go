package service

import (
	"context"
	"errors"
	"testing"

	"github.com/openagentsinc/bahia/internal/domain"
)

// A refused deployment is a failed intent with one failed run that says why;
// the run is what a follower of failed deployments sees.
func TestRecordRefusedDeploymentLeavesAFailedIntentAndAFailedRunWithTheReason(t *testing.T) {
	registry, _, _, _, _, intents, runs := newTestRegistry()
	svc, env := seedServiceAndEnv(t, registry)
	cause := errors.New(`build staging desired state: managed secret reference for "API_TOKEN" is not effective for this service and environment`)
	intent := &domain.DeploymentIntent{ServiceID: svc.ID, EnvironmentID: env.ID, RequestedBy: "hive-ci-bridge"}

	run, err := registry.RecordRefusedDeployment(context.Background(), intent, "desired_state", cause)
	if err != nil {
		t.Fatalf("RecordRefusedDeployment: %v", err)
	}
	stored, _ := intents.GetByID(context.Background(), intent.ID)
	if stored == nil || stored.Status != domain.IntentStatusFailed {
		t.Fatalf("stored intent = %+v, want it kept with status failed", stored)
	}
	kept, _ := runs.GetByID(context.Background(), run.ID)
	if kept == nil || kept.DeploymentIntentID != intent.ID || kept.Status != domain.RunStatusFailed {
		t.Fatalf("stored run = %+v, want a failed run of the intent", kept)
	}
	if kept.ExitCode == nil || *kept.ExitCode != 1 || kept.StartedAt == nil || kept.FinishedAt == nil {
		t.Fatalf("stored run = %+v, want an exit code and both times, as a finished run has", kept)
	}
	failure, _ := kept.ApplyMetadata["failure"].(map[string]any)
	if failure["service"] != svc.Name || failure["environment"] != env.Name {
		t.Fatalf("failure = %v, want it to name the service %q and environment %q", failure, svc.Name, env.Name)
	}
	if failure["code"] != "deployment_refused" || failure["message"] != cause.Error() || kept.ApplyMetadata["phase"] != "desired_state" {
		t.Fatalf("run apply metadata = %v, want the phase and the reason where a failed run carries them", kept.ApplyMetadata)
	}

	if _, err := registry.RecordRefusedDeployment(context.Background(), intent, "desired_state", nil); err == nil {
		t.Fatal("a refusal without a cause was recorded")
	}
}
