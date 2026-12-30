//go:build integration

package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestComposeUpLeavesSiblingsLive runs the real Compose SDK against the local
// Docker daemon. A project has two containers; the file is then reduced to
// one, as when Bahia takes over a single service of a project it did not
// create. Up without orphan removal must leave the other container running;
// Up with it removes that container.
func TestComposeUpLeavesSiblingsLive(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	dir := t.TempDir()
	project := fmt.Sprintf("bahia-orphans-%d", time.Now().UnixNano())
	service := func(name string) string {
		return "  " + name + ":\n    image: alpine:3.20\n    command: [\"sleep\", \"600\"]\n"
	}
	write := func(services ...string) {
		t.Helper()
		body := "name: " + project + "\nservices:\n" + strings.Join(services, "")
		if err := os.WriteFile(filepath.Join(dir, composeFileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	running := func() string {
		t.Helper()
		out, err := exec.Command("docker", "ps", "--filter", "label=com.docker.compose.project="+project,
			"--format", `{{.Label "com.docker.compose.service"}}`).Output()
		if err != nil {
			t.Fatal(err)
		}
		names := strings.Fields(string(out))
		for i := range names {
			for j := i + 1; j < len(names); j++ {
				if names[j] < names[i] {
					names[i], names[j] = names[j], names[i]
				}
			}
		}
		return strings.Join(names, ",")
	}
	t.Cleanup(func() {
		out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=com.docker.compose.project="+project).Output()
		if ids := strings.Fields(string(out)); len(ids) > 0 {
			_ = exec.Command("docker", append([]string{"rm", "-f"}, ids...)...).Run()
		}
		_ = exec.Command("docker", "network", "rm", project+"_default").Run()
	})

	e := NewSDKComposeExecutor(NewComposeRuntime(dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = e.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	write(service("taken"), service("sibling"))
	if _, _, err := e.Up(ctx, dir, "", false); err != nil {
		t.Fatalf("up both: %v", err)
	}
	if got := running(); got != "sibling,taken" {
		t.Fatalf("after first up: running %q, want both", got)
	}

	write(service("taken"))
	if _, _, err := e.Up(ctx, dir, "", false); err != nil {
		t.Fatalf("up one, keeping orphans: %v", err)
	}
	if got := running(); got != "sibling,taken" {
		t.Fatalf("up without orphan removal: running %q, want the sibling left alone", got)
	}

	if _, _, err := e.Up(ctx, dir, "", true); err != nil {
		t.Fatalf("up one, removing orphans: %v", err)
	}
	if got := running(); got != "taken" {
		t.Fatalf("up with orphan removal: running %q, want only the declared service", got)
	}
}
