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

// TestSDKApplyCreatesTheNamedVolumeANewServiceMounts applies a new service
// that mounts a named volume nobody created. The apply makes the volume under
// its own name, the service writes a line to it and exits, and a second apply
// of the unit finds the volume and the first line as they were.
func TestSDKApplyCreatesTheNamedVolumeANewServiceMounts(t *testing.T) {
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
	project := fmt.Sprintf("bahia-volume-%d", time.Now().UnixNano())
	name, data := project+"-api", project+"-data"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()
		_ = exec.Command("docker", "network", "rm", project+"_default").Run()
		_ = exec.Command("docker", "volume", "rm", data).Run()
	})

	rt := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, logger: zap.NewNop()}
	t.Cleanup(func() { _ = rt.Close() })
	applier := NewComposeDesiredStateApplier(rt, zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	apply := func(revision string) {
		t.Helper()
		spec := domain.DesiredServiceSpec{SchemaVersion: domain.DesiredStateSchemaVersion, ServiceID: uuid.New(), StableServiceKey: name,
			ImageRef: "alpine:3.20", Command: []string{"sh", "-c", "echo " + revision + " >> /data/applies"},
			Volumes:          []string{data + ":/data"},
			ComposeExtension: &domain.ComposeExtension{ProjectName: project}}
		spec.DesiredHash = spec.ComputeDesiredHash()
		plan := &domain.DesiredEnvironmentPlan{EnvironmentID: uuid.New(), Services: []domain.DesiredServiceSpec{spec}}
		if _, err := applier.ApplyDesiredState(ctx, DesiredStateApplyRequest{EnvironmentPlan: plan, TargetService: &plan.Services[0]}); err != nil {
			t.Fatalf("apply %s: %v", revision, err)
		}
		// The service writes its line and exits; wait for that.
		if code := docker("wait", name); code != "0" {
			t.Fatalf("the service of apply %s exited with %s", revision, code)
		}
	}

	apply("first")
	if mount := docker("inspect", "--format", "{{range .Mounts}}{{.Name}}{{end}}", name); mount != data {
		t.Fatalf("the service mounts volume %q, want %q", mount, data)
	}
	created := docker("volume", "inspect", "--format", "{{.CreatedAt}}", data)

	apply("second")
	if again := docker("volume", "inspect", "--format", "{{.CreatedAt}}", data); again != created {
		t.Fatalf("the second apply replaced the volume: created %s, then %s", created, again)
	}
	if kept := docker("run", "--rm", "-v", data+":/data", "alpine:3.20", "cat", "/data/applies"); kept != "first\nsecond" {
		t.Fatalf("the volume holds %q, want both applies' lines", kept)
	}
}
