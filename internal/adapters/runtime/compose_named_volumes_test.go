package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// An adopted container can keep its data in a named Docker volume. The
// rendered project must declare that volume, as one that exists already, or
// Compose refuses the file ("refers to undefined volume") and the service
// cannot be deployed.
func TestComposeProjectDeclaresTheNamedVolumesItsServicesMount(t *testing.T) {
	spec := domain.DesiredServiceSpec{ServiceID: uuid.New(), StableServiceKey: "bridge",
		ImageRef: "registry.example/bridge@sha256:" + strings.Repeat("a", 64),
		Volumes: []string{
			"old-project_gitea_data:/gitea-data",
			"declared:/declared",
			"/srv/data/bridge:/data",
			"/etc/bridge/conf.yml:/etc/bridge/conf.yml:ro",
		},
		ComposeExtension: &domain.ComposeExtension{VolumeDeclarations: []string{"declared"}}}
	result, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{spec}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, composeFileName), result.ComposeYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	executor := NewSDKComposeExecutor(NewComposeRuntime(dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = executor.Close() })
	loaded, err := executor.loadProject(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Compose refuses the rendered project: %v\n%s", err, result.ComposeYAML)
	}
	if len(loaded.Volumes) != 2 {
		t.Fatalf("project volumes = %v, want the two named ones\n%s", loaded.Volumes, result.ComposeYAML)
	}
	existing := loaded.Volumes["old-project_gitea_data"]
	if !bool(existing.External) || existing.Name != "old-project_gitea_data" {
		t.Errorf("the undeclared volume = %+v, want external under its own name", existing)
	}
	if bool(loaded.Volumes["declared"].External) {
		t.Errorf("a volume the service declares must stay the project's own, got external")
	}
}
