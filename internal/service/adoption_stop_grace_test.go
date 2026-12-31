package service

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/domain"
)

// An adopted container keeps the time it is given to stop when Bahia
// recreates it. Without it the next container is killed after Docker's ten
// seconds, in the middle of closing its store.
func TestAdoptedStopGracePeriodReachesTheRenderedComposeService(t *testing.T) {
	discovered := runtime.DiscoveredContainer{TargetName: "khatru-relay", SourceRuntime: "compose", StopGracePeriod: "45s",
		Compose: &domain.ComposeMetadata{ProjectName: "bahia-managed", ServiceName: "khatru-relay"}}
	adopted := adoptedRuntimeConfig(AdoptionTarget{Name: "edge"}, discovered, sensitiveDataClassification{})
	if adopted.StopGracePeriod != "45s" {
		t.Fatalf("adopted stop grace period = %q, want 45s", adopted.StopGracePeriod)
	}

	svc := &domain.Service{ID: uuid.New(), Name: "khatru-relay", RuntimeType: domain.RuntimeTypeDocker, ArtifactRepo: "registry.example/relay",
		RuntimeConfig: &domain.ServiceRuntimeConfig{Adopted: adopted}}
	env := &domain.Environment{ID: uuid.New(), Name: "edge"}
	artifact := &domain.Artifact{ID: uuid.New(), ServiceID: svc.ID, ImageRepo: "registry.example/relay", ImageDigest: "sha256:" + strings.Repeat("a", 64)}
	unit := &domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: env.ID, Key: "khatru-relay", RuntimeType: domain.RuntimeTypeCompose}
	build := func() *domain.DesiredServiceSpec {
		t.Helper()
		spec, err := NewDesiredStateBuilder().Build(BuildInput{Service: svc, Environment: env, Artifact: artifact, RuntimeConfig: svc.RuntimeConfig, DeploymentUnit: unit})
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	render := func(spec *domain.DesiredServiceSpec) string {
		t.Helper()
		rendered, err := runtime.NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{*spec}})
		if err != nil {
			t.Fatal(err)
		}
		return string(rendered.ComposeYAML)
	}

	spec := build()
	if spec.StopGracePeriod != "45s" {
		t.Fatalf("spec stop grace period = %q, want 45s", spec.StopGracePeriod)
	}
	if yaml := render(spec); !strings.Contains(yaml, "stop_grace_period: 45s") {
		t.Fatalf("rendered service lacks stop_grace_period: 45s:\n%s", yaml)
	}

	// The time is part of what was reviewed: changing it changes the hash,
	// and a service without one renders and hashes as it did before.
	with := spec.DesiredHash
	adopted.StopGracePeriod = ""
	without := build()
	if without.DesiredHash == with {
		t.Fatal("the stop grace period is not part of the desired hash")
	}
	if yaml := render(without); strings.Contains(yaml, "stop_grace_period") {
		t.Fatalf("a service without a stop grace period renders one:\n%s", yaml)
	}
}
