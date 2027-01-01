//go:build integration

package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestComposeApplyLeavesStoppedContainersOfTheProjectStopped runs the real
// Compose SDK against the local Docker daemon. A project holds a stopped
// container of a service Bahia does not apply (a finished one-shot job, a
// retired service). Every way Bahia brings a service up must leave it
// stopped: Compose, left to itself, starts every container that carries the
// project's name.
func TestComposeApplyLeavesStoppedContainersOfTheProjectStopped(t *testing.T) {
	p := newComposeTestProject(t, "bahia-stopped")
	e := NewSDKComposeExecutor(NewComposeRuntime(p.Dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Logf("closing the Compose executor: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	rendered := func(services ...string) composeApply {
		return composeApply{WorkingDir: p.Dir, ComposeYAML: []byte("name: " + p.Name + "\nservices:\n" + strings.Join(services, ""))}
	}
	if err := e.applyRendered(ctx, rendered(p.service("applied", "1"), p.service("halted", "1")), false); err != nil {
		t.Fatalf("first up: %v", err)
	}
	halted := p.container("halted")
	p.docker("kill", halted)
	leftStopped := func(after string) {
		t.Helper()
		if state := p.docker("inspect", "-f", "{{.State.Status}}", halted); state != "exited" {
			t.Fatalf("after %s the stopped container is %q, want it left exited", after, state)
		}
	}

	// The project now holds the applied service alone, changed, as when
	// Bahia renders the one service it took over.
	if err := e.applyRendered(ctx, rendered(p.service("applied", "2")), false); err != nil {
		t.Fatalf("whole-unit up: %v", err)
	}
	leftStopped("a whole-unit up")

	single := rendered(p.service("applied", "3"))
	single.Service = "applied"
	if err := e.applyRendered(ctx, single, false); err != nil {
		t.Fatalf("service up: %v", err)
	}
	leftStopped("a single-service up")

	// The two ways Bahia brings up a project that is kept in Compose files
	// (a service deployed directly, the edge deployer).
	p.write(composeFileName, p.service("applied", "3"))
	if err := e.DeployService(ctx, p.Dir, "applied", "", DeployOptions{}); err != nil {
		t.Fatalf("deploy service: %v", err)
	}
	leftStopped("a service deploy")

	loaded, err := e.LoadProjectFiles(ctx, filepath.Join(p.Dir, composeFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ApplyProject(ctx, loaded, "applied"); err != nil {
		t.Fatalf("apply project: %v", err)
	}
	leftStopped("a project apply")
}
