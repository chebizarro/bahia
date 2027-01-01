//go:build integration

package runtime

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// TestSDKApplyOnDockerNeedsNoComposeFiles drives a unit through its whole
// life on the local Docker daemon in SDK mode: applied with a secret, observed,
// restarted, read, stopped, applied again and removed. Between the steps the
// unit's directory holds the record of the last apply and nothing else, so
// every step works from memory, the record and the Docker API.
func TestSDKApplyOnDockerNeedsNoComposeFiles(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dir, err := filepath.EvalSymlinks(setupBahiaOwnedDir(t))
	if err != nil {
		t.Fatal(err)
	}
	project := fmt.Sprintf("bahia-memory-%d", time.Now().UnixNano())
	name := project + "-api"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
		_ = exec.Command("docker", "network", "rm", project+"_default").Run()
	})

	rt := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, logger: zap.NewNop()}
	t.Cleanup(func() { _ = rt.Close() })
	applier := NewComposeDesiredStateApplier(rt, zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	apply := func(secret string) {
		t.Helper()
		spec := domain.DesiredServiceSpec{SchemaVersion: domain.DesiredStateSchemaVersion, ServiceID: uuid.New(), StableServiceKey: name,
			ImageRef: "alpine:3.20", Command: []string{"sh", "-c", "echo hello-from-the-unit; trap 'exit 0' TERM; sleep 600 & wait"},
			Env:              map[string]string{"PLAIN": "1"},
			SecretRefs:       []domain.DesiredSecretRef{{EnvVar: "API_TOKEN", RedactedValue: "<redacted>"}},
			ComposeExtension: &domain.ComposeExtension{ProjectName: project}}
		spec.DesiredHash = spec.ComputeDesiredHash() + secret
		plan := &domain.DesiredEnvironmentPlan{EnvironmentID: uuid.New(), Services: []domain.DesiredServiceSpec{spec}}
		if _, err := applier.ApplyDesiredState(ctx, DesiredStateApplyRequest{EnvironmentPlan: plan, TargetService: &plan.Services[0],
			Secrets: map[string]string{"API_TOKEN": secret}}); err != nil {
			t.Fatalf("apply: %v", err)
		}
		if env := docker("inspect", "--format", "{{range .Config.Env}}{{println .}}{{end}}", name); !strings.Contains(env, "API_TOKEN="+secret+"\n") || !strings.Contains(env, "PLAIN=1\n") {
			t.Fatalf("the container's environment lacks the secret or the plain variable")
		}
		if left := filesUnder(t, dir); len(left) != 1 || left[0] != filepath.Join(".bahia", "render-state.json") {
			t.Fatalf("after the apply the unit's directory holds %v, want only the record", left)
		}
	}
	started := func() string { return docker("inspect", "--format", "{{.Id}} {{.State.StartedAt}}", name) }

	apply("first-secret")
	first := started()
	key := domain.ManagedInstanceKey{ServiceID: uuid.New(), EnvironmentID: uuid.New(), RuntimeTargetName: name}

	observed, err := rt.Observe(ctx, key.ServiceID, key.EnvironmentID, name)
	if err != nil || observed.ObservedContainerID == "" || !strings.HasPrefix(first, observed.ObservedContainerID) {
		t.Fatalf("observe = %+v, %v; want the unit's container", observed, err)
	}

	logs, err := rt.StreamLogs(ctx, name, LogOptions{Tail: 10})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	var read []string
	for entry := range logs {
		read = append(read, entry.Message)
	}
	if !strings.Contains(strings.Join(read, "\n"), "hello-from-the-unit") {
		t.Fatalf("logs = %q, want the container's output", read)
	}

	if err := rt.RestartInstance(ctx, key); err != nil {
		t.Fatalf("restart: %v", err)
	}
	restarted := started()
	if restarted == first || strings.Fields(restarted)[0] != strings.Fields(first)[0] {
		t.Fatalf("after the restart the container is %q (was %q), want the same container started anew", restarted, first)
	}
	if err := rt.StopInstance(ctx, key); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if state := docker("inspect", "--format", "{{.State.Status}}", name); state != "exited" {
		t.Fatalf("after the stop the container is %q", state)
	}

	apply("second-secret")
	if again := started(); strings.Fields(again)[0] == strings.Fields(first)[0] {
		t.Fatal("a changed secret did not recreate the container")
	}
	if state := docker("inspect", "--format", "{{.State.Status}}", name); state != "running" {
		t.Fatalf("after the second apply the container is %q", state)
	}

	if err := rt.Undeploy(ctx, name); err != nil {
		t.Fatalf("undeploy: %v", err)
	}
	if left := docker("ps", "-aq", "--filter", "name=^"+name+"$"); left != "" {
		t.Fatalf("after the undeploy container %s is still there", left)
	}
}
