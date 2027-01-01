//go:build integration

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// A container that asks for its own Compose service to be brought up is
// replaced by a helper container running the server binary, not by the
// asking process: the new container runs the new definition, and asking
// again changes nothing.
func TestComposeServiceReplacesItsOwnContainerThroughAHelper(t *testing.T) {
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	// Docker Desktop shares the resolved path, not the /var symlink.
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	managed, bin := filepath.Join(work, "managed"), filepath.Join(work, "bahia-server")
	if err := os.MkdirAll(managed, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", bin, "../../../cmd/server")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build server binary: %v\n%s", err, out)
	}

	project := fmt.Sprintf("bahia-self-%d", time.Now().UnixNano())
	containerName := project + "-daemon"
	// The rendered project, whole each time: nothing of it is on disk.
	base := "name: " + project + "\nservices:\n  daemon:\n    image: alpine:3.20\n    container_name: " + containerName +
		"\n    volumes:\n      - /var/run/docker.sock:/var/run/docker.sock\n      - " +
		managed + ":" + managed + "\n      - " + bin + ":/usr/local/bin/bahia-server:ro\n"
	sleeping := func(seconds string) string { return "    command: [\"sleep\", \"" + seconds + "\"]\n" }
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	helperName := "bahia-self-replace-" + project
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", containerName, helperName).Run()
		_ = exec.Command("docker", "network", "rm", project+"_default").Run()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	core, logs := observer.New(zap.InfoLevel)
	executor := NewSDKComposeExecutor(NewComposeRuntime(managed, zap.NewNop()), zap.New(core))
	t.Cleanup(func() { _ = executor.Close() })
	// up applies the project with the daemon service defined as given: the
	// one service when service is named, the whole project otherwise.
	up := func(ctx context.Context, service, definition string) error {
		return executor.applyRendered(ctx, composeApply{WorkingDir: managed, ComposeYAML: []byte(base + definition), Service: service}, true)
	}
	if err := up(ctx, "", "    command: [\"sh\", \"-c\", \"trap 'echo and-this-while-it-was-stopped; exit 0' TERM; echo the-previous-daemon-said-this; sleep 600 & wait\"]\n"); err != nil {
		t.Fatalf("project up: %v", err)
	}
	original := docker("inspect", "--format", "{{.Id}}", containerName)
	// This test process stands in for the daemon running in that container.
	executor.ownContainerID = func() string { return docker("inspect", "--format", "{{.Id}}", containerName) }

	if err := up(ctx, "daemon", sleeping("601")); err != nil {
		t.Fatalf("up of the own service: %v", err)
	}
	replaced := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName)
	if strings.HasPrefix(replaced, original) || !strings.HasSuffix(replaced, " true sleep 601") {
		t.Fatalf("own container after the up = %q, want a new running container with the new command (was %s)", replaced, original)
	}
	if left := docker("ps", "-aq", "--filter", "name="+helperName); left != "" {
		t.Fatalf("helper container %s was left behind", left)
	}
	// The replaced container's log went with it; the helper kept its end.
	kept, err := filepath.Glob(filepath.Join(managed, ".bahia", "self-deploy", "*-"+original[:12]+".log"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept logs of the replaced container = %v, %v; want one file", kept, err)
	}
	if body, err := os.ReadFile(kept[0]); err != nil || !strings.Contains(string(body), "the-previous-daemon-said-this") || !strings.Contains(string(body), "and-this-while-it-was-stopped") {
		t.Fatalf("kept log = %q, %v; want the replaced container's output, up to what it said while stopping", body, err)
	}
	// The helper was handed the project on its standard input: the kept log
	// is all the swap left in the directory.
	if entries, err := os.ReadDir(managed); err != nil || len(entries) != 1 || entries[0].Name() != ".bahia" {
		t.Fatalf("the unit's directory holds %v, %v; want only .bahia", entries, err)
	}
	if entries, err := os.ReadDir(filepath.Join(managed, ".bahia")); err != nil || len(entries) != 1 || entries[0].Name() != "self-deploy" {
		t.Fatalf(".bahia holds %v, %v; want only the kept logs", entries, err)
	}

	if err := up(ctx, "daemon", sleeping("601")); err != nil {
		t.Fatalf("second up of the own service: %v", err)
	}
	if again := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName); again != replaced {
		t.Fatalf("an up with nothing to change gave %q, want %q", again, replaced)
	}

	// A whole-unit up takes the same road: the first apply of a unit is one.
	if err := up(ctx, "", sleeping("602")); err != nil {
		t.Fatalf("project up that includes the own service: %v", err)
	}
	if whole := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName); strings.HasPrefix(whole, strings.Fields(replaced)[0]) || !strings.HasSuffix(whole, " true sleep 602") {
		t.Fatalf("own container after the project up = %q, want a new running container with the new command", whole)
	}
	if logged := logs.FilterMessageSnippet("running up in a helper container").Len(); logged != 3 {
		t.Fatalf("ups that went through the helper = %d, want all 3", logged)
	}

	// A helper that is still running is in the middle of a swap. A second up
	// waits for it; it does not remove it.
	docker("run", "-d", "--name", helperName, "alpine:3.20", "sh", "-c", "sleep 4; touch /finished; sleep 1")
	if err := up(ctx, "daemon", sleeping("603")); err != nil {
		t.Fatalf("up while another helper was running: %v", err)
	}
	if waited := logs.FilterMessageSnippet("already bringing this project up").Len(); waited != 1 {
		t.Fatalf("waited for the running helper %d times, want 1", waited)
	}
	if after := docker("inspect", "--format", "{{join .Config.Cmd \" \"}}", containerName); after != "sleep 603" {
		t.Fatalf("after the wait the own container runs %q, want the new definition", after)
	}

	// A daemon that already is the desired container is not replaced again,
	// and a run found unfinished at start never replaces the daemon at all.
	hashed := func(seconds, hash string) string {
		return sleeping(seconds) + "    labels:\n      bahia.desired_hash: " + hash + "\n"
	}
	helperRuns := func() int { return logs.FilterMessageSnippet("running up in a helper container").Len() }
	if err := up(ctx, "daemon", hashed("605", "hash-a")); err != nil {
		t.Fatalf("up to hash-a: %v", err)
	}
	swapped, runs := docker("inspect", "--format", "{{.Id}}", containerName), helperRuns()
	recovered := domain.WithRecoveredDeploymentRun(ctx)
	for _, c := range []context.Context{ctx, recovered} {
		if err := up(c, "daemon", hashed("605", "hash-a")); err != nil {
			t.Fatalf("up when already the desired container: %v", err)
		}
	}
	if helperRuns() != runs || docker("inspect", "--format", "{{.Id}}", containerName) != swapped {
		t.Fatal("a daemon that already was the desired container was sent through the helper again")
	}
	if err := up(recovered, "daemon", hashed("606", "hash-b")); !errors.Is(err, ErrSelfDeployNotResumed) {
		t.Fatalf("recovered run that would replace the daemon = %v, want it refused", err)
	}
	if err := up(recovered, "", hashed("606", "hash-b")); !errors.Is(err, ErrSelfDeployNotResumed) {
		t.Fatalf("recovered whole-unit up that would replace the daemon = %v, want it refused", err)
	}
	if helperRuns() != runs || docker("inspect", "--format", "{{.Id}}", containerName) != swapped {
		t.Fatal("a recovered run replaced the daemon")
	}

	// The helper waits for Docker's verdict on the new container. One that
	// Docker reports healthy stays.
	state := func() string {
		return docker("inspect", "--format", "{{.State.Running}} {{join .Config.Cmd \" \"}}", containerName)
	}
	if err := up(ctx, "daemon", sleeping("608")+"    healthcheck:\n      test: [\"CMD\", \"true\"]\n      interval: 1s\n"); err != nil {
		t.Fatalf("up to a definition with a passing health check: %v", err)
	}
	if health := docker("inspect", "--format", "{{.State.Health.Status}}", containerName); health != "healthy" {
		t.Fatalf("the helper returned while the new container was %q, want it to wait for healthy", health)
	}

	// One that exits, or that Docker reports unhealthy, is removed and the
	// previous container is put back as it was.
	for want, bad := range map[string]string{
		"exited with code 3":     "    command: [\"sh\", \"-c\", \"exit 3\"]\n    restart: \"no\"\n",
		"its health check fails": sleeping("609") + "    healthcheck:\n      test: [\"CMD\", \"false\"]\n      interval: 1s\n      retries: 2\n",
	} {
		err := up(ctx, "daemon", bad)
		if err == nil || !strings.Contains(err.Error(), "the previous container was restored") {
			t.Fatalf("up to a definition that does not come up (%s) = %v, want the previous container restored", want, err)
		}
		if !strings.Contains(err.Error(), want) && !strings.Contains(err.Error(), "it is not running") {
			t.Fatalf("restore reason = %v, want %q", err, want)
		}
		if got := state(); got != "true sleep 608" {
			t.Fatalf("after the restore the own container is %q, want the previous definition running", got)
		}
		restored := docker("inspect", "--format", "{{range .Mounts}}{{.Destination}} {{end}}|{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}|{{.Config.Healthcheck.Test}}", containerName)
		if !strings.Contains(restored, "/var/run/docker.sock") || !strings.Contains(restored, "|"+project+"_default|") || !strings.Contains(restored, "true") {
			t.Fatalf("restored container = %q, want its mounts, network and health check back", restored)
		}
		// The restored daemon finds the run unfinished: it is refused, with
		// the helper's reason.
		err = up(recovered, "daemon", bad)
		if !errors.Is(err, ErrSelfDeployNotResumed) || !strings.Contains(err.Error(), "the last self-deploy failed") {
			t.Fatalf("recovered run after a restore = %v, want it refused with the helper's reason", err)
		}
	}

	// A helper that fails reports why.
	err = up(ctx, "daemon", sleeping("610")+"    network_mode: \"container:does-not-exist-"+project+"\"\n")
	if err == nil || !strings.Contains(err.Error(), "helper exited") {
		t.Fatalf("up with a definition that cannot start = %v, want the helper's failure", err)
	}
}
