package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/domain"
)

// An adopted container keeps the user it runs as and its health check when
// Bahia recreates it. Without the user, a container that needs root for the
// Docker socket comes back as the image's default user.
func TestAdoptedUserAndHealthcheckReachTheRenderedComposeService(t *testing.T) {
	check := &domain.HealthcheckConfig{Test: []string{"CMD", "wget", "-q", "http://bahia:8080/health"}, Interval: "10s", Timeout: "5s", StartPeriod: "15s", Retries: 5}
	discovered := runtime.DiscoveredContainer{TargetName: "bahia", SourceRuntime: "compose", User: "0:0", Healthcheck: check,
		Compose: &domain.ComposeMetadata{ProjectName: "bahia-controlplane", ServiceName: "bahia"}}
	adopted := adoptedRuntimeConfig(AdoptionTarget{Name: "edge"}, discovered, sensitiveDataClassification{})
	if adopted.User != "0:0" || !reflect.DeepEqual(adopted.Healthcheck, check) {
		t.Fatalf("adopted config user %q healthcheck %#v", adopted.User, adopted.Healthcheck)
	}

	svc := &domain.Service{ID: uuid.New(), Name: "bahia-controlplane-bahia", RuntimeType: domain.RuntimeTypeDocker, ArtifactRepo: "registry.example/bahia",
		RuntimeConfig: &domain.ServiceRuntimeConfig{Adopted: adopted}}
	env := &domain.Environment{ID: uuid.New(), Name: "edge"}
	artifact := &domain.Artifact{ID: uuid.New(), ServiceID: svc.ID, ImageRepo: "registry.example/bahia", ImageDigest: "sha256:" + strings.Repeat("a", 64)}
	unit := &domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: env.ID, Key: "bahia-controlplane-bahia", RuntimeType: domain.RuntimeTypeCompose}
	build := func() *domain.DesiredServiceSpec {
		t.Helper()
		spec, err := NewDesiredStateBuilder().Build(BuildInput{Service: svc, Environment: env, Artifact: artifact, RuntimeConfig: svc.RuntimeConfig, DeploymentUnit: unit})
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	spec := build()
	if spec.User != "0:0" || !reflect.DeepEqual(spec.Healthcheck, check) {
		t.Fatalf("spec user %q healthcheck %#v", spec.User, spec.Healthcheck)
	}

	rendered, err := runtime.NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{*spec}})
	if err != nil {
		t.Fatal(err)
	}
	yaml := string(rendered.ComposeYAML)
	for _, want := range []string{"user: \"0:0\"", "http://bahia:8080/health", "interval: 10s", "start_period: 15s", "retries: \"5\""} {
		if !strings.Contains(yaml, want) {
			t.Fatalf("rendered service lacks %q:\n%s", want, yaml)
		}
	}

	// The user is part of what was reviewed: changing it changes the hash,
	// and a service without one hashes as it did before the field existed.
	withUser := spec.DesiredHash
	adopted.User = ""
	without := build()
	if without.DesiredHash == withUser {
		t.Fatal("the desired hash ignores the user")
	}
	if strings.Contains(string(mustRender(t, without)), "user:") {
		t.Fatal("a service with no user was rendered with one")
	}
}

func mustRender(t *testing.T, spec *domain.DesiredServiceSpec) []byte {
	t.Helper()
	rendered, err := runtime.NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{*spec}})
	if err != nil {
		t.Fatal(err)
	}
	return rendered.ComposeYAML
}

// Labels that describe the adopted container's image are not set on the
// containers Bahia creates from later images: a container must not claim the
// revision of a build it no longer runs.
func TestAdoptedImageLabelsAreNotCarriedToLaterImages(t *testing.T) {
	adopted := &domain.AdoptedRuntimeConfig{TargetName: "bahia", SourceRuntime: "compose", Labels: map[string]string{
		"org.opencontainers.image.revision": "0989ccfe", "org.opencontainers.image.source": "https://example/bahia", "team": "edge"}}
	svc := &domain.Service{ID: uuid.New(), Name: "bahia", RuntimeType: domain.RuntimeTypeDocker, ArtifactRepo: "registry.example/bahia",
		RuntimeConfig: &domain.ServiceRuntimeConfig{Adopted: adopted}}
	env := &domain.Environment{ID: uuid.New(), Name: "edge"}
	artifact := &domain.Artifact{ID: uuid.New(), ServiceID: svc.ID, ImageRepo: "registry.example/bahia", ImageDigest: "sha256:" + strings.Repeat("b", 64)}
	unit := &domain.DeploymentUnit{ID: uuid.New(), EnvironmentID: env.ID, Key: "bahia", RuntimeType: domain.RuntimeTypeCompose}
	spec, err := NewDesiredStateBuilder().Build(BuildInput{Service: svc, Environment: env, Artifact: artifact, RuntimeConfig: svc.RuntimeConfig, DeploymentUnit: unit})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Labels["team"] != "edge" {
		t.Fatalf("the adopted container's own label was dropped: %v", spec.Labels)
	}
	rendered := string(mustRender(t, spec))
	if strings.Contains(rendered, "org.opencontainers.image.") {
		t.Fatalf("image labels of the adopted container were rendered:\n%s", rendered)
	}
	if got := deployOptionsFromServiceRuntimeConfig(svc).Labels; len(got) != 1 || got["team"] != "edge" {
		t.Fatalf("direct deploy labels = %v, want only the container's own", got)
	}
	if len(adopted.Labels) != 3 {
		t.Fatal("the adopted record itself was changed")
	}
}
