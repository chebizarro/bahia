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
