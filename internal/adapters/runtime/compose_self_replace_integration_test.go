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
	recipe := "name: " + project + "\nservices:\n  daemon:\n    image: alpine:3.20\n    container_name: " + containerName +
		"\n    command: [\"sleep\", \"600\"]\n    volumes:\n      - /var/run/docker.sock:/var/run/docker.sock\n      - " +
		managed + ":" + managed + "\n      - " + bin + ":/usr/local/bin/bahia-server:ro\n"
	if err := os.WriteFile(filepath.Join(managed, composeFileName), []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	fragment := filepath.Join(managed, "daemon.yml")
	writeFragment := func(seconds string) {
		t.Helper()
		if err := os.WriteFile(fragment, []byte("services:\n  daemon:\n    command: [\"sleep\", \""+seconds+"\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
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
	if _, _, err := executor.Up(ctx, managed, "", false); err != nil {
		t.Fatalf("project up: %v", err)
	}
	original := docker("inspect", "--format", "{{.Id}}", containerName)
	// This test process stands in for the daemon running in that container.
	executor.ownContainerID = func() string { return docker("inspect", "--format", "{{.Id}}", containerName) }

	writeFragment("601")
	if _, _, err := executor.UpService(ctx, managed, fragment, "daemon", ""); err != nil {
		t.Fatalf("up of the own service: %v", err)
	}
	replaced := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName)
	if strings.HasPrefix(replaced, original) || !strings.HasSuffix(replaced, " true sleep 601") {
		t.Fatalf("own container after the up = %q, want a new running container with the new command (was %s)", replaced, original)
	}
	if left := docker("ps", "-aq", "--filter", "name="+helperName); left != "" {
		t.Fatalf("helper container %s was left behind", left)
	}

	if _, _, err := executor.UpService(ctx, managed, fragment, "daemon", ""); err != nil {
		t.Fatalf("second up of the own service: %v", err)
	}
	if again := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName); again != replaced {
		t.Fatalf("an up with nothing to change gave %q, want %q", again, replaced)
	}

	// A whole-project up takes the same road: the first apply of a unit, and
	// the fall-back after a failed service up, are whole-project ups.
	recipe = strings.Replace(recipe, `"600"`, `"602"`, 1)
	if err := os.WriteFile(filepath.Join(managed, composeFileName), []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fragment); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executor.Up(ctx, managed, "", false); err != nil {
		t.Fatalf("project up that includes the own service: %v", err)
	}
	if whole := docker("inspect", "--format", "{{.Id}} {{.State.Running}} {{join .Config.Cmd \" \"}}", containerName); strings.HasPrefix(whole, strings.Fields(replaced)[0]) || !strings.HasSuffix(whole, " true sleep 602") {
		t.Fatalf("own container after the project up = %q, want a new running container with the new command", whole)
	}
	if logged := logs.FilterMessageSnippet("running up in a helper container").Len(); logged != 3 {
		t.Fatalf("ups that went through the helper = %d, want all 3", logged)
	}

	// A helper that fails reports why.
	if err := os.WriteFile(fragment, []byte("services:\n  daemon:\n    image: alpine:3.20\n    container_name: "+containerName+"\n    network_mode: \"container:does-not-exist-"+project+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = executor.UpService(ctx, managed, fragment, "daemon", "")
	if err == nil || !strings.Contains(err.Error(), "helper exited") {
		t.Fatalf("up with a definition that cannot start = %v, want the helper's failure", err)
	}
}
