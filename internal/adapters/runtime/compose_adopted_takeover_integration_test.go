//go:build integration

package runtime

import (
	"bufio"
	"context"
	"fmt"
	"github.com/google/uuid"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// TestComposeAdoptedServiceIsRecreatedInPlace runs the real renderer and the
// real Compose SDK against the local Docker daemon. A hand-kept project runs a
// service "web" whose container is named "<project>-web" (as bahia-web is in
// its project) next to a sibling. Bahia then renders that one service, from a
// different directory, into the same project.
//
// Rendered under its stable service key, Compose takes it for a new service
// and the create fails on the container name already in use. Rendered under
// the service name it was adopted with, Compose recreates the container in
// place and leaves the sibling alone.
func TestComposeAdoptedServiceIsRecreatedInPlace(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	project := fmt.Sprintf("bahia-takeover-%d", time.Now().UnixNano())
	containerName := project + "-web"
	handKept, managed := t.TempDir(), t.TempDir()

	recipe := "name: " + project + "\nservices:\n" +
		"  web:\n    image: alpine:3.20\n    container_name: " + containerName + "\n    command: [\"sleep\", \"600\"]\n" +
		"  sibling:\n    image: alpine:3.20\n    command: [\"sleep\", \"600\"]\n"
	if err := os.WriteFile(filepath.Join(handKept, composeFileName), []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=com.docker.compose.project="+project).Output()
		if ids := strings.Fields(string(out)); len(ids) > 0 {
			_ = exec.Command("docker", append([]string{"rm", "-f"}, ids...)...).Run()
		}
		_ = exec.Command("docker", "network", "rm", project+"_default").Run()
	})
	inspect := func(name, format string) string {
		t.Helper()
		out, err := exec.Command("docker", "inspect", "--format", format, name).Output()
		if err != nil {
			t.Fatalf("inspect %s: %v", name, err)
		}
		return strings.TrimSpace(string(out))
	}
	siblingID := func() string {
		t.Helper()
		out, err := exec.Command("docker", "ps", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project="+project,
			"--filter", "label=com.docker.compose.service=sibling").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	owner := NewSDKComposeExecutor(NewComposeRuntime(handKept, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = owner.Close() })
	kept, err := owner.LoadProjectFiles(ctx, filepath.Join(handKept, composeFileName))
	if err != nil {
		t.Fatalf("hand-kept project: %v", err)
	}
	if err := owner.ApplyProject(ctx, kept, "web", "sibling"); err != nil {
		t.Fatalf("hand-kept project up: %v", err)
	}
	originalWeb, originalSibling := inspect(containerName, "{{.Id}}"), siblingID()
	if originalSibling == "" {
		t.Fatal("sibling is not running")
	}

	bahia := NewSDKComposeExecutor(NewComposeRuntime(managed, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { _ = bahia.Close() })
	render := func(ext *domain.ComposeExtension) *RenderResult {
		t.Helper()
		plan := &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{{
			SchemaVersion: domain.DesiredStateSchemaVersion, StableServiceKey: containerName,
			ImageRef: "alpine:3.20", Command: []string{"sleep", "601"}, ComposeExtension: ext,
			// As adopted from the running container: its user and health check.
			User:            "65534:65534",
			StopGracePeriod: "45s",
			Healthcheck:     &domain.HealthcheckConfig{Test: []string{"CMD", "true"}, Interval: "1s", Timeout: "1s", StartPeriod: "1s", Retries: 5},
		}}}
		result, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), plan)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		return result
	}
	up := func(result *RenderResult) error {
		return bahia.applyRendered(ctx, composeApply{WorkingDir: managed, ComposeYAML: result.ComposeYAML}, false)
	}
	err = up(render(&domain.ComposeExtension{ProjectName: project}))
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("up under the stable service key = %v, want the container-name conflict", err)
	}
	if got := inspect(containerName, "{{.Id}} {{.State.Running}}"); got != originalWeb+" true" {
		t.Fatalf("after the refused up the adopted container is %q, want it untouched and running", got)
	}

	adopted := render(&domain.ComposeExtension{ProjectName: project, ServiceName: "web"})
	// The up does not wait for the health check. Docker's own event says when
	// it first passes; asked for from before the up, it cannot be missed.
	healthy := exec.CommandContext(ctx, "docker", "events", "--since", strconv.FormatInt(time.Now().Unix(), 10),
		"--filter", "container="+containerName, "--filter", "event=health_status: healthy", "--format", "{{.Action}}")
	passed, err := healthy.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := healthy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = healthy.Process.Kill(); _ = healthy.Wait() })
	if err := up(adopted); err != nil {
		t.Fatalf("up under the adopted service name: %v", err)
	}
	if line, err := bufio.NewReader(passed).ReadString('\n'); err != nil {
		t.Fatalf("waiting for the recreated container's health check: %q, %v", line, err)
	}
	if err := recordComposeApply(managed, &adopted.Metadata); err != nil {
		t.Fatal(err)
	}
	if left := filesUnder(t, managed); len(left) != 1 || left[0] != filepath.Join(".bahia", "render-state.json") {
		t.Fatalf("Bahia's directory holds %v, want only the record of the apply", left)
	}
	if got := inspect(containerName, "{{.State.Running}}"); got != "true" {
		t.Fatalf("recreated container running = %s", got)
	}
	if got := inspect(containerName, "{{.Id}}"); got == originalWeb {
		t.Fatal("the adopted container was not recreated")
	}
	if got := inspect(containerName, `{{join .Config.Cmd " "}}`); got != "sleep 601" {
		t.Fatalf("recreated container runs %q, want the rendered command", got)
	}
	if got := inspect(containerName, `{{.Config.User}} {{join .Config.Healthcheck.Test " "}} {{.Config.Healthcheck.Retries}}`); got != "65534:65534 CMD true 5" {
		t.Fatalf("recreated container user and health check = %q", got)
	}
	if got := inspect(containerName, `{{.Config.StopTimeout}}`); got != "45" {
		t.Fatalf("recreated container stop timeout = %q, want the adopted 45 seconds", got)
	}
	if got := inspect(containerName, `{{index .Config.Labels "com.docker.compose.service"}}`); got != "web" {
		t.Fatalf("recreated container belongs to service %q, want web", got)
	}
	if got := inspect(containerName, `{{range $name, $_ := .NetworkSettings.Networks}}{{$name}} {{end}}`); got != project+"_default" {
		t.Fatalf("recreated container is on networks %q, want the project's own default network", got)
	}
	if got := siblingID(); got != originalSibling {
		t.Fatalf("sibling container changed from %s to %q", originalSibling, got)
	}

	// The recreated container is found under the Compose service name and
	// under the container name the adoption recorded as its target: the
	// reconciler observes by that target, and a service it cannot find is
	// recorded as stopped and drifted.
	observer := &ComposeRuntime{projectDir: managed, executionMode: ExecutionModeSDK, logger: zap.NewNop()}
	t.Cleanup(func() { _ = observer.Close() })
	byTarget, err := observer.Observe(ctx, uuid.New(), uuid.New(), containerName)
	if err != nil {
		t.Fatalf("observe by container name: %v", err)
	}
	if byTarget.ObservedContainerID == "" || !strings.HasPrefix(inspect(containerName, "{{.Id}}"), byTarget.ObservedContainerID) || byTarget.HealthStatus != domain.HealthStatusHealthy {
		t.Fatalf("observing by container name = %q %s, want the recreated container, healthy", byTarget.ObservedContainerID, byTarget.HealthStatus)
	}
	byService, err := observer.Observe(ctx, uuid.New(), uuid.New(), "web")
	if err != nil {
		t.Fatalf("observe by service name: %v", err)
	}
	if byService.ObservedContainerID == "" || !strings.HasPrefix(inspect(containerName, "{{.Id}}"), byService.ObservedContainerID) || byService.HealthStatus != domain.HealthStatusHealthy {
		t.Fatalf("observing by service name = %s %s, want the recreated container, healthy", byService.ObservedContainerID, byService.HealthStatus)
	}
}
