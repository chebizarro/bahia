package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

// The spec of a service adopted from a Compose project and placed in a Compose
// unit names that project and the service's name in it, whatever runtime type
// the service record carries. A Docker service in a Docker unit gets no
// Compose extension.
func TestDesiredStateOfAnAdoptedComposeServiceNamesItsProjectAndService(t *testing.T) {
	for _, serviceType := range []domain.RuntimeType{domain.RuntimeTypeDocker, domain.RuntimeTypeCompose} {
		svc := &domain.Service{ID: uuid.New(), Name: "bahia-web", RuntimeType: serviceType, ArtifactRepo: "registry.example/web",
			RuntimeConfig: &domain.ServiceRuntimeConfig{Adopted: &domain.AdoptedRuntimeConfig{TargetName: "bahia-web", SourceRuntime: "docker", HostAlias: "edge",
				Compose: &domain.ComposeMetadata{ProjectName: "bahia-controlplane", ServiceName: "web"}}}}
		env := &domain.Environment{ID: uuid.New(), Name: "edge"}
		artifact := &domain.Artifact{ID: uuid.New(), ServiceID: svc.ID, ImageRepo: "registry.example/web", ImageDigest: "sha256:" + strings.Repeat("a", 64)}
		build := func(unitType domain.RuntimeType) *domain.DesiredServiceSpec {
			t.Helper()
			unit := &domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: env.ID, Key: "bahia-controlplane-web", RuntimeType: unitType}
			spec, err := NewDesiredStateBuilder().Build(BuildInput{Service: svc, Environment: env, Artifact: artifact, RuntimeConfig: svc.RuntimeConfig, DeploymentUnit: unit})
			if err != nil {
				t.Fatal(err)
			}
			return spec
		}
		spec := build(domain.RuntimeTypeCompose)
		if spec.ComposeExtension == nil || spec.ComposeExtension.ProjectName != "bahia-controlplane" || spec.ComposeExtension.ServiceName != "web" {
			t.Fatalf("service type %s in a compose unit: compose extension %+v", serviceType, spec.ComposeExtension)
		}
		if spec.StableServiceKey != "bahia-web" {
			t.Fatalf("stable service key %q", spec.StableServiceKey)
		}
		if serviceType == domain.RuntimeTypeDocker && build(domain.RuntimeTypeDocker).ComposeExtension != nil {
			t.Fatal("a docker service in a docker unit got a compose extension")
		}
	}
}
