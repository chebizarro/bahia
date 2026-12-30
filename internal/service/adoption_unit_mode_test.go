package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

// The canonical auto-apply executor refuses adopted runtime configuration, so
// a unit created for an adopted service must not be auto_apply.
func TestAdoptionPlansAnObserveOnlyUnitAndKeepsAnExistingOne(t *testing.T) {
	envID := uuid.New()
	plan := &adoptionPlan{env: domain.Environment{ID: envID}, svc: domain.Service{Name: "web"}}
	planDeploymentUnit(plan, time.Now())
	if plan.unit.ReconcileMode != domain.ReconcileModeObserveOnly {
		t.Fatalf("new adopted unit has reconcile mode %q, want observe_only", plan.unit.ReconcileMode)
	}
	if plan.unit.OwnershipMode != domain.OwnershipModeBahiaManaged || len(plan.envUnits) != 1 {
		t.Fatalf("unexpected unit %+v in %d units", plan.unit, len(plan.envUnits))
	}

	kept := domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: envID, Key: "web", ReconcileMode: domain.ReconcileModeApprovalRequired}
	plan = &adoptionPlan{env: domain.Environment{ID: envID}, svc: domain.Service{Name: "web"}, envUnits: []domain.DeploymentUnit{kept}}
	planDeploymentUnit(plan, time.Now())
	if plan.unit.ID != kept.ID || plan.unit.ReconcileMode != domain.ReconcileModeApprovalRequired || len(plan.envUnits) != 1 {
		t.Fatalf("existing unit was not kept as it is: %+v", plan.unit)
	}
}

// An environment whose default unit key names none of its explicit units is
// refused by every later update (registry validation), so an environment the
// import creates takes the adopted unit as its default.
func TestAdoptionMakesTheUnitTheDefaultOfAnEnvironmentItCreates(t *testing.T) {
	envID := uuid.New()
	created := &adoptionPlan{newEnvironment: true, env: domain.Environment{ID: envID, Name: "edge", Targeting: domain.EnvironmentTargeting{DefaultUnitKey: domain.DefaultDeploymentUnitKey}}, svc: domain.Service{Name: "web"}}
	planDeploymentUnit(created, time.Now())
	if created.env.Targeting.DefaultUnitKey != created.unit.Key || created.unit.Key != "web" {
		t.Fatalf("default unit key %q, unit key %q", created.env.Targeting.DefaultUnitKey, created.unit.Key)
	}
	units := []*domain.DeploymentUnit{&created.envUnits[0]}
	if err := normalizeAndValidateEnvironmentMutation(&created.env, units); err != nil {
		t.Fatalf("the environment the import creates does not validate for an update: %v", err)
	}

	existing := &adoptionPlan{env: domain.Environment{ID: envID, Targeting: domain.EnvironmentTargeting{DefaultUnitKey: "api"}}, svc: domain.Service{Name: "web"}}
	planDeploymentUnit(existing, time.Now())
	if existing.env.Targeting.DefaultUnitKey != "api" {
		t.Fatalf("an existing environment's default unit key was changed to %q", existing.env.Targeting.DefaultUnitKey)
	}
}
