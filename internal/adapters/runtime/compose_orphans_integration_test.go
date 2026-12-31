//go:build integration

package runtime

import (
	"context"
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
	p := newComposeTestProject(t, "bahia-orphans")
	e := NewSDKComposeExecutor(NewComposeRuntime(p.Dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Logf("closing the Compose executor: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	p.write(composeFileName, p.service("taken", "1"), p.service("sibling", "1"))
	if _, _, err := e.Up(ctx, p.Dir, "", false); err != nil {
		t.Fatalf("up both: %v", err)
	}
	if got := p.running(); got != "sibling,taken" {
		t.Fatalf("after first up: running %q, want both", got)
	}

	p.write(composeFileName, p.service("taken", "1"))
	if _, _, err := e.Up(ctx, p.Dir, "", false); err != nil {
		t.Fatalf("up one, keeping orphans: %v", err)
	}
	if got := p.running(); got != "sibling,taken" {
		t.Fatalf("up without orphan removal: running %q, want the sibling left alone", got)
	}

	if _, _, err := e.Up(ctx, p.Dir, "", true); err != nil {
		t.Fatalf("up one, removing orphans: %v", err)
	}
	if got := p.running(); got != "taken" {
		t.Fatalf("up with orphan removal: running %q, want only the declared service", got)
	}
}
