package runtime

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// A fragment is the service's whole desired definition. Loaded over the
// project file it must replace the service, not merge with it: Compose merges
// maps and lists of an overlay by default, and a label, variable, port or
// volume removed from the desired state would then stay on the container.
func TestFragmentReplacesTheServiceItIsLoadedOver(t *testing.T) {
	dir := t.TempDir()
	spec := func(labels, env map[string]string, ports, volumes []string) domain.DesiredServiceSpec {
		return domain.DesiredServiceSpec{ServiceID: uuid.New(), StableServiceKey: "api",
			ImageRef: "registry.example/api@sha256:" + strings.Repeat("a", 64), Labels: labels, Env: env, Ports: ports, Volumes: volumes}
	}
	before := spec(map[string]string{"keep": "1", "org.opencontainers.image.revision": "old"}, map[string]string{"KEEP": "1", "DROPPED": "1"},
		[]string{"8080:8080", "9090:9090"}, []string{"/srv/a:/a", "/srv/b:/b"})
	after := spec(map[string]string{"keep": "1"}, map[string]string{"KEEP": "1"}, []string{"8080:8080"}, []string{"/srv/a:/a"})

	full, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{before}})
	if err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(dir, composeFileName)
	if err := os.WriteFile(mainFile, full.ComposeYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	project := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(string(full.ComposeYAML), "\n", 2)[0], "name:"))
	fragment, err := NewComposeFragmentRenderer().RenderServiceFragment(project, after)
	if err != nil {
		t.Fatal(err)
	}
	fragmentFile := filepath.Join(dir, "api.yml")
	if err := os.WriteFile(fragmentFile, fragment.FragmentYAML, 0o644); err != nil {
		t.Fatal(err)
	}

	executor := NewSDKComposeExecutor(NewComposeRuntime(dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = executor.Close() })
	loaded, err := executor.loadProject(context.Background(), dir, []string{mainFile, fragmentFile})
	if err != nil {
		t.Fatalf("load project with fragment: %v\n%s", err, fragment.FragmentYAML)
	}
	svc, ok := loaded.Services["api"]
	if !ok {
		t.Fatalf("services = %v", loaded.ServiceNames())
	}
	if _, stale := svc.Labels["org.opencontainers.image.revision"]; stale || svc.Labels["keep"] != "1" {
		t.Fatalf("labels after the fragment = %v, want the removed label gone", svc.Labels)
	}
	if _, stale := svc.Environment["DROPPED"]; stale || svc.Environment["KEEP"] == nil {
		t.Fatalf("environment after the fragment = %v, want the removed variable gone", svc.Environment)
	}
	var ports, volumes []string
	for _, p := range svc.Ports {
		ports = append(ports, p.Published)
	}
	for _, v := range svc.Volumes {
		volumes = append(volumes, v.Target)
	}
	sort.Strings(ports)
	if strings.Join(ports, ",") != "8080" || strings.Join(volumes, ",") != "/a" {
		t.Fatalf("after the fragment ports = %v volumes = %v, want only what the fragment names", ports, volumes)
	}
}
