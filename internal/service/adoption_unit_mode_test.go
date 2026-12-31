package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/domain"
)

// The canonical auto-apply executor refuses adopted runtime configuration, so
// a unit created for an adopted service must not be auto_apply.
func TestAdoptionPlansAnObserveOnlyUnitAndKeepsAnExistingOne(t *testing.T) {
	envID := uuid.New()
	plan := &adoptionPlan{env: domain.Environment{ID: envID}, svc: domain.Service{Name: "web"}}
	planDeploymentUnit(plan, "", time.Now())
	if plan.unit.ReconcileMode != domain.ReconcileModeObserveOnly {
		t.Fatalf("new adopted unit has reconcile mode %q, want observe_only", plan.unit.ReconcileMode)
	}
	if plan.unit.OwnershipMode != domain.OwnershipModeBahiaManaged || len(plan.envUnits) != 1 {
		t.Fatalf("unexpected unit %+v in %d units", plan.unit, len(plan.envUnits))
	}

	kept := domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: envID, Key: "web", ReconcileMode: domain.ReconcileModeApprovalRequired}
	plan = &adoptionPlan{env: domain.Environment{ID: envID}, svc: domain.Service{Name: "web"}, envUnits: []domain.DeploymentUnit{kept}}
	planDeploymentUnit(plan, "", time.Now())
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
	planDeploymentUnit(created, "", time.Now())
	if created.env.Targeting.DefaultUnitKey != created.unit.Key || created.unit.Key != "web" {
		t.Fatalf("default unit key %q, unit key %q", created.env.Targeting.DefaultUnitKey, created.unit.Key)
	}
	units := []*domain.DeploymentUnit{&created.envUnits[0]}
	if err := normalizeAndValidateEnvironmentMutation(&created.env, units); err != nil {
		t.Fatalf("the environment the import creates does not validate for an update: %v", err)
	}

	existing := &adoptionPlan{env: domain.Environment{ID: envID, Targeting: domain.EnvironmentTargeting{DefaultUnitKey: "api"}}, svc: domain.Service{Name: "web"}}
	planDeploymentUnit(existing, "", time.Now())
	if existing.env.Targeting.DefaultUnitKey != "api" {
		t.Fatalf("an existing environment's default unit key was changed to %q", existing.env.Targeting.DefaultUnitKey)
	}
}

// Bahia writes the files it renders into a Compose unit's directory and owns
// it. The directory the workload was started from holds a Compose file kept by
// hand, and is not even present inside a daemon that runs in a container, so
// an adopted unit never takes it: each gets its own under the adoption root.
func TestAdoptedComposeUnitGetsItsOwnDirectoryNotTheHandKeptOne(t *testing.T) {
	const handKept = "/srv/data/bahia-controlplane"
	root := filepath.Join("/var/lib/bahia", "managed")
	compose := runtime.DiscoveredContainer{SourceRuntime: "compose", Compose: &domain.ComposeMetadata{WorkingDir: handKept}}

	relay := &adoptionPlan{env: domain.Environment{ID: uuid.New()}, svc: domain.Service{Name: "bahia-relay"}, discovered: compose}
	planDeploymentUnit(relay, root, time.Now())
	if relay.unit.RuntimeType != domain.RuntimeTypeCompose {
		t.Fatalf("runtime type %q, want compose", relay.unit.RuntimeType)
	}
	if want := filepath.Join(root, relay.env.ID.String(), "bahia-relay"); relay.unit.ComposeDir != want {
		t.Fatalf("compose directory %q, want %q", relay.unit.ComposeDir, want)
	}
	if strings.HasPrefix(relay.unit.ComposeDir, handKept) {
		t.Fatalf("the unit took the hand-kept directory: %q", relay.unit.ComposeDir)
	}

	// The same service name in another environment, and another service of
	// the same hand-kept project, each get a different directory.
	staging := &adoptionPlan{env: domain.Environment{ID: uuid.New()}, svc: domain.Service{Name: "bahia-relay"}, discovered: compose}
	planDeploymentUnit(staging, root, time.Now())
	web := &adoptionPlan{env: relay.env, svc: domain.Service{Name: "web"}, discovered: compose}
	planDeploymentUnit(web, root, time.Now())
	if staging.unit.ComposeDir == relay.unit.ComposeDir || web.unit.ComposeDir == relay.unit.ComposeDir {
		t.Fatalf("units share a directory: %q %q %q", relay.unit.ComposeDir, staging.unit.ComposeDir, web.unit.ComposeDir)
	}

	// A container that Compose did not start needs no directory.
	plain := &adoptionPlan{env: domain.Environment{ID: uuid.New()}, svc: domain.Service{Name: "api"}, discovered: runtime.DiscoveredContainer{SourceRuntime: "docker"}}
	planDeploymentUnit(plain, root, time.Now())
	if plain.unit.RuntimeType != domain.RuntimeTypeDocker || plain.unit.ComposeDir != "" {
		t.Fatalf("docker unit: type %q directory %q", plain.unit.RuntimeType, plain.unit.ComposeDir)
	}
}

// The index rebuild at every start writes each adoption's canonical observation
// inside the binding's transaction. Once the reconciler has recorded a later
// observation the canonical one is no longer the latest, and inserting it again
// is a duplicate key that ends the transaction and the rest of that binding's
// index. An observation already in the index is not inserted again.
func TestIndexedObservationIsNotInsertedAgainOnceALaterOneFollows(t *testing.T) {
	serviceID, envID := uuid.New(), uuid.New()
	canonical := domain.RuntimeObservation{ID: uuid.New(), ServiceID: serviceID, EnvironmentID: envID, ObservedAt: time.Now().Add(-time.Hour)}
	later := domain.RuntimeObservation{ID: uuid.New(), ServiceID: serviceID, EnvironmentID: envID, ObservedAt: time.Now()}
	repo := &countingObsRepo{mockObsRepo: newMockObsRepo()}
	repo.observations[canonical.ID] = &canonical
	repo.observations[later.ID] = &later

	if err := insertIndexObservation(context.Background(), repo, canonical); err != nil {
		t.Fatal(err)
	}
	if repo.creates != 0 {
		t.Fatalf("an observation already in the index was inserted %d more time(s)", repo.creates)
	}

	fresh := domain.RuntimeObservation{ID: uuid.New(), ServiceID: serviceID, EnvironmentID: envID, ObservedAt: time.Now()}
	if err := insertIndexObservation(context.Background(), repo, fresh); err != nil {
		t.Fatal(err)
	}
	if repo.creates != 1 || repo.observations[fresh.ID] == nil {
		t.Fatalf("a new observation was not indexed (creates=%d)", repo.creates)
	}
}

type countingObsRepo struct {
	*mockObsRepo
	creates int
}

func (r *countingObsRepo) Create(ctx context.Context, obs *domain.RuntimeObservation) error {
	r.creates++
	return r.mockObsRepo.Create(ctx, obs)
}

func TestADeployEndedByTheDaemonStoppingIsLoggedInterruptedNotFailed(t *testing.T) {
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if got := deployLogResult(stopped, "failed"); got != "interrupted" {
		t.Fatalf("result %q, want interrupted", got)
	}
	if got := deployLogResult(context.Background(), "failed"); got != "failed" {
		t.Fatalf("a failure while running is %q, want failed", got)
	}
	if got := deployLogResult(stopped, "success"); got != "success" {
		t.Fatalf("a success is %q", got)
	}
}
