//go:build integration

package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// composeTestProject is a throwaway Compose project on the local Docker
// daemon. Its containers and network are removed when the test ends.
type composeTestProject struct {
	t    *testing.T
	Dir  string
	Name string
}

// newComposeTestProject skips the test when no Docker daemon answers.
func newComposeTestProject(t *testing.T, prefix string) *composeTestProject {
	t.Helper()
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker daemon not available: %v", err)
	}
	p := &composeTestProject{t: t, Dir: t.TempDir(), Name: fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())}
	t.Cleanup(func() {
		if ids := strings.Fields(p.docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+p.Name)); len(ids) > 0 {
			p.docker(append([]string{"rm", "-f"}, ids...)...)
		}
		p.docker("network", "rm", p.Name+"_default")
	})
	return p
}

// docker runs the docker CLI and returns its trimmed output; a failing
// command fails the test.
func (p *composeTestProject) docker(args ...string) string {
	p.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// service is the Compose text of a service that stays up. A different
// revision changes its configuration, so an apply recreates its container.
func (p *composeTestProject) service(name, revision string) string {
	return "  " + name + ":\n    image: alpine:3.20\n    command: [\"tail\", \"-f\", \"/dev/null\"]\n" +
		"    environment:\n      REVISION: \"" + revision + "\"\n"
}

// write stores a project file holding services and returns its path.
func (p *composeTestProject) write(file string, services ...string) string {
	p.t.Helper()
	path := filepath.Join(p.Dir, file)
	if err := os.WriteFile(path, []byte("name: "+p.Name+"\nservices:\n"+strings.Join(services, "")), 0o644); err != nil {
		p.t.Fatal(err)
	}
	return path
}

// running lists the project's services that have a running container,
// sorted and comma-separated.
func (p *composeTestProject) running() string {
	p.t.Helper()
	names := strings.Fields(p.docker("ps", "--filter", "label=com.docker.compose.project="+p.Name,
		"--format", `{{.Label "com.docker.compose.service"}}`))
	sort.Strings(names)
	return strings.Join(names, ",")
}

// container is the ID of the service's one container, running or not.
func (p *composeTestProject) container(service string) string {
	p.t.Helper()
	return p.docker("ps", "-aq", "--filter", "label=com.docker.compose.project="+p.Name, "--filter", "label=com.docker.compose.service="+service)
}
