package service

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"go.uber.org/zap"
)

// A service adopted from a Compose project is applied under its name in that
// project, so that is where its health has to be read after a deploy. Reading
// it under the adopted container name finds nothing and fails a deploy that
// worked.
func TestDeployObservesAnAdoptedComposeServiceUnderItsComposeName(t *testing.T) {
	ctx := context.Background()
	registry, svcRepo, envRepo, buildRepo, artifactRepo, _, _, _, stateRepo := newTestRegistryAll()
	rt := &desiredStateLifecycleMockRuntime{}
	lifecycle := NewRuntimeLifecycleService(registry, svcRepo, envRepo, artifactRepo, stateRepo, &mockRuntimeResolver{rt: rt}, &events.NoopPublisher{}, zap.NewNop())

	env := &domain.Environment{Name: "edge", RuntimeConfig: map[string]any{"type": "compose", "host_alias": "local", "management_mode": "direct_runtime"}}
	if err := registry.CreateEnvironment(ctx, env); err != nil {
		t.Fatal(err)
	}
	svc := &domain.Service{Name: "bahia-web", ArtifactRepo: "registry.example/web", RuntimeType: domain.RuntimeTypeCompose,
		RuntimeConfig: &domain.ServiceRuntimeConfig{Adopted: &domain.AdoptedRuntimeConfig{TargetName: "bahia-web", HostAlias: "local",
			Compose: &domain.ComposeMetadata{ProjectName: "bahia-controlplane", ServiceName: "web"}}}}
	if err := registry.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	build := &domain.Build{ServiceID: svc.ID, GitSHA: "abc", GitRef: "master", CISystem: "test", CIRunID: uuid.NewString(), Status: domain.BuildStatusSucceeded}
	if err := buildRepo.Create(ctx, build); err != nil {
		t.Fatal(err)
	}
	artifact := &domain.Artifact{BuildID: build.ID, ServiceID: svc.ID, ImageRepo: "registry.example/web", ImageTag: "v1", ImageDigest: "sha256:" + strings.Repeat("a", 64), ScanStatus: domain.ScanStatusUnknown}
	if err := registry.artifacts.Create(ctx, artifact); err != nil {
		t.Fatal(err)
	}
	if err := stateRepo.Upsert(ctx, &domain.EnvironmentServiceState{ServiceID: svc.ID, EnvironmentID: env.ID, DesiredArtifactID: &artifact.ID, DriftStatus: domain.DriftStatusUnknown}); err != nil {
		t.Fatal(err)
	}

	obs, err := lifecycle.Deploy(ctx, svc.ID, env.ID, &artifact.ID)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	// The mock runtime names the container after the service it was asked for.
	if obs.ObservedContainerID != "web-container" {
		t.Fatalf("deploy observed %q, want the Compose service \"web\"", obs.ObservedContainerID)
	}
}
