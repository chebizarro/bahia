//go:build integration

package runtime

import (
	"context"
	"os"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestComposeApplyRemovesOnlyItsOwnDroppedServices runs the real Compose SDK
// against the local Docker daemon. Two deployment units share one project
// name, as Bahia's own daemon, web and relay do. An apply never removes a
// container it does not name; a service a unit dropped is removed, and only
// when the container carries that unit's key.
func TestComposeApplyRemovesOnlyItsOwnDroppedServices(t *testing.T) {
	p := newComposeTestProject(t, "bahia-orphans")
	e := NewSDKComposeExecutor(NewComposeRuntime(p.Dir, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Logf("closing the Compose executor: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	of := func(unit string, names ...string) composeApply {
		body := "name: " + p.Name + "\nservices:\n"
		for _, name := range names {
			body += p.service(name, "1") + "    labels:\n      " + deploymentUnitKeyLabel + ": " + unit + "\n"
		}
		return composeApply{WorkingDir: p.Dir, ComposeYAML: []byte(body), UnitKey: unit}
	}

	if err := e.applyRendered(ctx, of("unit-a", "taken", "retired"), false); err != nil {
		t.Fatalf("up unit-a: %v", err)
	}
	if err := e.applyRendered(ctx, of("unit-b", "sibling"), false); err != nil {
		t.Fatalf("up unit-b: %v", err)
	}
	if got := p.running(); got != "retired,sibling,taken" {
		t.Fatalf("after the first ups: running %q, want all three", got)
	}

	if err := e.applyRendered(ctx, of("unit-a", "taken"), false); err != nil {
		t.Fatalf("up unit-a without its retired service: %v", err)
	}
	if got := p.running(); got != "retired,sibling,taken" {
		t.Fatalf("an apply that names no dropped service: running %q, want nothing removed", got)
	}

	dropping := of("unit-a", "taken")
	// "sibling" is named by mistake: it is unit-b's and must survive.
	dropping.Dropped = []string{"retired", "sibling"}
	if err := e.applyRendered(ctx, dropping, false); err != nil {
		t.Fatalf("up unit-a, dropping its retired service: %v", err)
	}
	if got := p.running(); got != "sibling,taken" {
		t.Fatalf("after dropping: running %q, want the retired service gone and the other unit's left alone", got)
	}
	if entries, err := os.ReadDir(p.Dir); err != nil || len(entries) != 0 {
		t.Fatalf("the unit's directory holds %v, %v; want nothing", entries, err)
	}
}
