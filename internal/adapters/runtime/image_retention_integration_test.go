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

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// TestRetainImagesAgainstDocker builds five images of one repository and one
// of a repository whose name merely starts the same way, runs a container from
// one of the five, and asks the local Docker daemon to keep two unused ones.
func TestRetainImagesAgainstDocker(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	repo := "bahia-retention-test-" + id + "/app"
	other := repo + "-web"
	dir := t.TempDir()
	build := func(ref, label string) {
		t.Helper()
		dockerfile := filepath.Join(dir, "Dockerfile."+label)
		if err := os.WriteFile(dockerfile, []byte("FROM alpine:3.20\nLABEL bahia.retention.test="+label+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("docker", "build", "-q", "-f", dockerfile, "-t", ref, dir).CombinedOutput(); err != nil {
			t.Fatalf("docker build %s: %v: %s", ref, err, out)
		}
	}
	var refs []string
	for i := 1; i <= 5; i++ {
		ref := fmt.Sprintf("%s:v%d", repo, i)
		build(ref, fmt.Sprintf("%s-%d", id, i))
		refs = append(refs, ref)
	}
	otherRef := other + ":v1"
	build(otherRef, id+"-other")
	containerName := "bahia-retention-test-" + id
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", containerName).Run()
		for _, ref := range append(refs, otherRef) {
			_ = exec.Command("docker", "image", "rm", "-f", ref).Run()
		}
	})
	// A stopped container still holds its image.
	if out, err := exec.Command("docker", "create", "--name", containerName, refs[0], "true").CombinedOutput(); err != nil {
		t.Fatalf("docker create: %v: %s", err, out)
	}
	exists := func(ref string) bool {
		return exec.Command("docker", "image", "inspect", ref).Run() == nil
	}

	rt := NewComposeRuntime(dir, zap.NewNop())
	done, err := rt.RetainImages(context.Background(), repo, 2)
	if err != nil {
		t.Fatal(err)
	}
	if done.Removed != 2 || len(done.Refused) != 0 {
		t.Fatalf("removed %d, refused %v; want 2 removed of the 4 unused", done.Removed, done.Refused)
	}
	left := 0
	for _, ref := range refs {
		if exists(ref) {
			left++
		}
	}
	if left != 3 || !exists(refs[0]) {
		t.Fatalf("%d of the repository's images are left (want 3), the container's image present: %t", left, exists(refs[0]))
	}
	if !exists(otherRef) {
		t.Fatalf("an image of %s was removed while retaining %s", other, repo)
	}

	// Again: nothing more to do, and the container's image is never taken
	// even when no unused image may stay.
	if done, err = rt.RetainImages(context.Background(), repo, 2); err != nil || done.Removed != 0 {
		t.Fatalf("second run removed %d (err %v)", done.Removed, err)
	}
	if done, err = rt.RetainImages(context.Background(), repo, 0); err != nil || done.Removed != 2 || !exists(refs[0]) {
		t.Fatalf("keep 0: removed %d (err %v), the container's image present: %t", done.Removed, err, exists(refs[0]))
	}
}
