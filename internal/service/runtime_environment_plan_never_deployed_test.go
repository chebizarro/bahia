package service

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

type fakeIntentLoader map[uuid.UUID]domain.DeploymentIntentStatus

func (f fakeIntentLoader) GetDeploymentIntent(_ context.Context, id uuid.UUID) (*domain.DeploymentIntent, error) {
	status, ok := f[id]
	if !ok {
		return nil, nil
	}
	return &domain.DeploymentIntent{ID: id, Status: status}, nil
}

// Creating an intent writes the service's state row for the environment
// before anything is applied. When that first deployment fails (here: a
// pipeline policy aimed a service at another service's environment), the row
// must not make the service part of every later deployment there.
func TestAssembleLeavesOutASiblingWhoseOnlyDeploymentHereFailed(t *testing.T) {
	failed, rejected, deploying := uuid.New(), uuid.New(), uuid.New()
	run := uuid.New()
	strayFailed, strayRejected, rollingOut, running, adopted :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	row := func(service uuid.UUID, key string, intent *uuid.UUID, lastRun *uuid.UUID) domain.EnvironmentServiceState {
		spec := makeSiblingSpec(service, key)
		return domain.EnvironmentServiceState{ServiceID: service, EnvironmentID: planEnvID,
			DesiredRuntimeState: spec, DesiredHash: spec.DesiredHash, DesiredIntentID: intent, LastSuccessfulRunID: lastRun}
	}
	loader := &fakeStateLoader{states: map[uuid.UUID][]domain.EnvironmentServiceState{planEnvID: {
		row(strayFailed, "stray-failed", &failed, nil),
		row(strayRejected, "stray-rejected", &rejected, nil),
		row(rollingOut, "rolling-out", &deploying, nil),
		// Deployed here before; its latest intent failed. It still runs here.
		row(running, "running", &failed, &run),
		row(adopted, "adopted", nil, nil),
	}}}
	services := &fakeServiceLoader{services: map[uuid.UUID]*domain.Service{}}
	for _, id := range []uuid.UUID{strayFailed, strayRejected, rollingOut, running, adopted} {
		services.services[id] = &domain.Service{ID: id}
	}
	asm := NewEnvironmentPlanAssembler(EnvironmentPlanAssemblerDeps{
		StateLoader: loader, StateWriter: &fakeStateWriter{}, Services: services,
		Artifacts: &fakeArtifactLoader{}, Secrets: &fakeSecretLister{},
		Units:   &fakeUnitLister{units: map[uuid.UUID][]domain.DeploymentUnit{}},
		Intents: fakeIntentLoader{failed: domain.IntentStatusFailed, rejected: domain.IntentStatusRejected, deploying: domain.IntentStatusDeploying},
		Builder: NewDesiredStateBuilder(),
	})

	plan, err := asm.Assemble(context.Background(), planEnvID, planTargetSvcID, makeTargetSpec())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, svc := range plan.Services {
		got[svc.StableServiceKey] = true
	}
	for key, want := range map[string]bool{"target-app": true, "rolling-out": true, "running": true, "adopted": true, "stray-failed": false, "stray-rejected": false} {
		if got[key] != want {
			t.Errorf("service %q in the plan = %v, want %v (plan: %v)", key, got[key], want, got)
		}
	}
}
