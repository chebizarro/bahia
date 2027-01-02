package pipeline

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func workflowRunStep(t *testing.T, path, name string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ Name, Run string } }
	}
	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if step.Name == name {
				return step.Run
			}
		}
	}
	t.Fatalf("step %q missing from %s", name, path)
	return ""
}

// Both release workflows build the backend image; one reports it for the
// backend service, the other for the relay sidecar that runs from it.
func TestReleaseWorkflowEmitsOnlyVerifiedArtifact(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	other := "other.example/bahia@sha256:" + strings.Repeat("c", 64)
	t.Run("backend", func(t *testing.T) {
		script := workflowRunStep(t, "../../.gitea/workflows/release.yml", "Build and publish immutable backend artifact")
		assertReleaseStepEmitsOnlyVerifiedArtifact(t, script, digest, "registry.example/bahia@"+digest)
	})
	t.Run("relay sidecar", func(t *testing.T) {
		script := workflowRunStep(t, "../../.gitea/workflows/release-relay.yml", "Build and publish the immutable artifact the relay sidecar runs from")
		// The image carries another repository's digest first; the artifact
		// must name this repository's.
		assertReleaseStepEmitsOnlyVerifiedArtifact(t, script, digest, other+"\n"+"registry.example/bahia@"+digest)
		t.Run("only another repository's digest", func(t *testing.T) {
			output, err := runReleaseStep(t, script, digest, other, "", "")
			if err != nil {
				t.Fatalf("error=%v output=%s", err, output)
			}
			assertArtifactMarker(t, output, "registry.example/bahia", "master-aaaaaaa", digest)
		})
	})
}

// runReleaseStep runs a release workflow's build step against stand-ins for
// git and docker. inspect is what `docker image inspect` prints for the image;
// the registry (`docker buildx imagetools`) always answers digest.
func runReleaseStep(t *testing.T, script, digest, inspect, mode, secret string) (string, error) {
	t.Helper()
	sha := strings.Repeat("a", 40)
	dir := t.TempDir()
	for name, contents := range map[string]string{
		// Hive CI checks out a commit and passes its ID as LOOM_CI_REF;
		// the workflow asks the server for the tip of master.
		"git": "#!/bin/sh\nif [ \"$1\" = ls-remote ] && [ \"$MODE\" = not-tip ]; then printf 'cccccccccccccccccccccccccccccccccccccccc\\trefs/heads/master\\n'; elif [ \"$MODE\" = wrong-checkout ] && [ \"$2\" != HEAD ]; then echo wrong; elif [ \"$2\" = 'HEAD^{tree}' ]; then echo dddddddddddddddddddddddddddddddddddddddd; else echo \"$SHA\"; fi\n",
		"docker": `#!/bin/sh
case "$1 $2" in
  "version ") [ "$MODE" != no-runtime ] ;;
  "build "*)
    # Only the build of the released image is kept for comparison.
    case "$*" in
      *"--target test"*) ;;
      *release-evidence.Dockerfile*) [ "$MODE" != no-sbom ] ;;
      *) printf '%s\n' "$*" > docker-build-args ;;
    esac ;;
  "create "*) echo container ;;
  "cp "*)
    case "$2" in
      *:/report/.) mkdir -p "$3" && cp "$TESTS" "$3/summary" && echo "$TESTS_EXIT" > "$3/exit" && echo "FAILED p TestC" > "$3/failures" ;;
      *:/sbom.cdx.json) echo '{"bomFormat":"CycloneDX"}' > "$3" ;;
      *) cp "$2/provenance.intoto.json" provenance-stored ;;
    esac ;;
  "start "*) [ "$MODE" != attach-refused ] ;;
  "rm "*) ;;
  "image rm") shift 3; printf '%s\n' "$@" >> docker-images-removed ;;
  "push "*) [ "$MODE" != push-failed ] ;;
  "image inspect")
    case "$MODE" in
      fallback) exit 1 ;;
      bad-digest) echo "$IMAGE_REPO@sha256:invalid" ;;
      *) printf '%s\n' "$INSPECT" ;;
    esac ;;
  "buildx imagetools") echo "$DIGEST" ;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The release steps call scripts/hive-release.sh from the checkout.
	for _, file := range []string{"scripts/hive-release.sh", "scripts/release-evidence.Dockerfile", "Dockerfile", releaseWorkflowPath} {
		body, err := os.ReadFile(filepath.Join("../..", file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(file)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), body, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tests, testsExit := "pass=1\nfail=0\nskip=1\n", "0"
	if mode == "tests-failed" {
		tests, testsExit = "pass=1\nfail=1\nskip=1\n", "1"
	}
	if err := os.WriteFile(filepath.Join(dir, "tests-summary"), []byte(tests), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + dir + ":/usr/bin:/bin", "SHA=" + sha, "DIGEST=" + digest, "INSPECT=" + inspect, "MODE=" + mode,
		"IMAGE_REPO=registry.example/bahia", "LOOM_CI_REF=" + sha, "TMPDIR=" + t.TempDir(),
		"REPO_ADDRESS=30617:" + strings.Repeat("e", 64) + ":bahia", "WORKFLOW_PATH=" + releaseWorkflowPath,
		"TESTS=" + filepath.Join(dir, "tests-summary"), "TESTS_EXIT=" + testsExit,
	}
	if secret != "" {
		cmd.Env = append(cmd.Env, secret+"=must-not-leak")
	}
	output, err := cmd.CombinedOutput()
	if built, readErr := os.ReadFile(filepath.Join(dir, "docker-build-args")); readErr == nil {
		lastReleaseBuildArgs = string(built)
	}
	removed, _ := os.ReadFile(filepath.Join(dir, "docker-images-removed"))
	lastRemovedImages = strings.Fields(string(removed))
	lastStoredProvenance = nil
	if stored, readErr := os.ReadFile(filepath.Join(dir, "provenance-stored")); readErr == nil {
		lastStoredProvenance = stored
	}
	return string(output), err
}

// lastReleaseBuildArgs is the argument list of the last `docker build` of a
// released image that a release step ran against the stand-in.
var lastReleaseBuildArgs string

// lastStoredProvenance is the provenance statement the last release step
// stored beside its image, if it stored one.
var lastStoredProvenance []byte

// lastRemovedImages lists the images the last release step removed from the
// build machine.
var lastRemovedImages []string

const releaseWorkflowPath = ".gitea/workflows/release.yml"

// Bahia binds one immutable artifact, a digest, to one service and refuses a
// second registration of it. Both workflows build the same Dockerfile with the
// same arguments, which gives the same digest whenever the layer cache is
// warm; the service whose result arrives second is then never deployed. The
// sidecar's build carries a label the backend's does not, so the two images
// always differ.
func TestRelaySidecarArtifactIsNeverTheBackendImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	buildArgs := func(path, step string) string {
		t.Helper()
		lastReleaseBuildArgs = ""
		if output, err := runReleaseStep(t, workflowRunStep(t, path, step), digest, "registry.example/bahia@"+digest, "", ""); err != nil {
			t.Fatalf("%s: %v: %s", path, err, output)
		}
		if lastReleaseBuildArgs == "" {
			t.Fatalf("%s ran no docker build", path)
		}
		return lastReleaseBuildArgs
	}
	backend := buildArgs("../../.gitea/workflows/release.yml", "Build and publish immutable backend artifact")
	relay := buildArgs("../../.gitea/workflows/release-relay.yml", "Build and publish the immutable artifact the relay sidecar runs from")
	const label = "--label bahia.component=relay-sidecar"
	if !strings.Contains(relay, label) {
		t.Fatalf("the sidecar's build lacks %q, so it can produce the backend's digest: %s", label, relay)
	}
	if strings.Contains(backend, "bahia.component") {
		t.Fatalf("the backend's build carries a component label too: %s", backend)
	}
	if strings.ReplaceAll(relay, " "+label, "") != backend {
		t.Fatalf("the two builds differ in more than the label:\n backend: %s\n sidecar: %s", backend, relay)
	}
}

func assertReleaseStepEmitsOnlyVerifiedArtifact(t *testing.T, script, digest, inspect string) {
	for _, tc := range []struct {
		name, mode, secret string
		success            bool
	}{
		{name: "repo digest", success: true},
		{name: "registry fallback", mode: "fallback", success: true},
		{name: "no runtime", mode: "no-runtime"},
		{name: "push rejected", mode: "push-failed"},
		{name: "invalid digest", mode: "bad-digest"},
		{name: "not the tip of master", mode: "not-tip"},
		{name: "tests failed", mode: "tests-failed"},
		{name: "no bill of materials", mode: "no-sbom"},
		{name: "registry refused the evidence", mode: "attach-refused"},
		{name: "wrong checkout", mode: "wrong-checkout"},
		{name: "clone secret", secret: "HIVE_CI_GIT_PASSWORD"},
		{name: "result signer secret", secret: "HIVE_CI_NSEC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := runReleaseStep(t, script, digest, inspect, tc.mode, tc.secret)
			if (err == nil) != tc.success {
				t.Fatalf("success=%t error=%v output=%s", tc.success, err, output)
			}
			if strings.Contains(output, "must-not-leak") {
				t.Fatal("workflow leaked a credential")
			}
			if !tc.success {
				if strings.Contains(output, "BAHIA_ARTIFACT=") {
					t.Fatalf("failed build advertised artifact: %s", output)
				}
				return
			}
			assertArtifactMarker(t, output, "registry.example/bahia", "master-aaaaaaa", digest)
		})
	}
}

func assertArtifactMarker(t *testing.T, output, repo, tag, digest string) {
	t.Helper()
	var markers []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "BAHIA_ARTIFACT=") {
			markers = append(markers, strings.TrimPrefix(line, "BAHIA_ARTIFACT="))
		}
	}
	if len(markers) != 1 {
		t.Fatalf("expected exactly one marker: %s", output)
	}
	var artifact map[string]string
	if err := json.Unmarshal([]byte(markers[0]), &artifact); err != nil {
		t.Fatal(err)
	}
	if artifact["image_repo"] != repo || artifact["image_tag"] != tag || artifact["image_digest"] != digest {
		t.Fatalf("unexpected artifact: %+v", artifact)
	}
}

func TestHiveCIBuildRetainsResultFileAndEmitsLoomMarker(t *testing.T) {
	script := workflowRunStep(t, "../../.github/workflows/hive-ci-build.yml", "Write .hiveci-result.json")
	digest := "sha256:" + strings.Repeat("b", 64)
	script = strings.NewReplacer("${{ steps.meta.outputs.tag }}", "master-aaaaaaa", "${{ steps.meta.outputs.sha }}", strings.Repeat("a", 40), "${{ steps.digest.outputs.digest }}", digest).Replace(script)
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "IMAGE_REPO=registry.example/bahia"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("result step failed: %v: %s", err, output)
	}
	assertArtifactMarker(t, string(output), "registry.example/bahia", "master-aaaaaaa", digest)
	if _, err := os.Stat(filepath.Join(cmd.Dir, ".hiveci-result.json")); err != nil {
		t.Fatal(err)
	}
}

func TestWebBootstrapEntrypoint(t *testing.T) {
	// The image carries no baked trust roots: the entrypoint must write the
	// validated runtime seed, or fail without touching the existing seed file.
	script, err := filepath.Abs("../../web/docker-entrypoint.d/40-bahia-bootstrap-env.sh")
	if err != nil {
		t.Fatal(err)
	}
	envsubst, err := exec.LookPath("envsubst")
	if err != nil {
		t.Fatalf("web entrypoint contract requires envsubst: %v", err)
	}
	const untouched = "// seed from the image build\n"
	key := strings.Repeat("c", 64)
	widget := strings.Repeat("d", 64)
	for _, tc := range []struct {
		name, relays, keys, widgets, serviceID, root, inventory string
		want                                                    string // empty: startup must fail and leave the seed untouched
	}{
		{name: "no runtime env fails closed"},
		{name: "missing explicit identity", relays: "wss://relay.example"},
		{name: "missing relays", keys: key},
		{name: "invalid relay URL", relays: "wss://relay.example/path|3", keys: key},
		{name: "invalid service pubkey", relays: "wss://relay.example", keys: "not-a-pubkey"},
		{name: "invalid widget pubkey", relays: "wss://relay.example", keys: key, widgets: "not-a-pubkey"},
		{name: "trust epoch missing root", relays: "wss://relay.example", keys: key, serviceID: "deployment-a"},
		{name: "operator root equals service key", relays: "wss://relay.example", keys: key, serviceID: "deployment-a", root: key},
		{name: "runtime seed", relays: "wss://relay.example/path?a=1&b=2,ws://localhost:3334/relay", keys: key,
			want: `window.__BAHIA_BOOTSTRAP__ = {schema:"bahia.bootstrap.v1",relay_urls:["wss://relay.example/path?a=1&b=2","ws://localhost:3334/relay"],service_pubkeys:["` + key + `"],widget_pubkeys:[],service_id:"",operator_root_pubkey:"",accepted_inventory_ids:[],profile_relay_urls:[]};` + "\n"},
		{name: "runtime seed with widget publishers", relays: "wss://relay.example", keys: key, widgets: widget,
			want: `window.__BAHIA_BOOTSTRAP__ = {schema:"bahia.bootstrap.v1",relay_urls:["wss://relay.example"],service_pubkeys:["` + key + `"],widget_pubkeys:["` + widget + `"],service_id:"",operator_root_pubkey:"",accepted_inventory_ids:[],profile_relay_urls:[]};` + "\n"},
		{name: "runtime trust epoch seed", relays: "wss://relay.example", keys: key, serviceID: "deployment-a", root: widget, inventory: strings.Repeat("a", 64),
			want: `window.__BAHIA_BOOTSTRAP__ = {schema:"bahia.bootstrap.v1",relay_urls:["wss://relay.example"],service_pubkeys:["` + key + `"],widget_pubkeys:[],service_id:"deployment-a",operator_root_pubkey:"` + widget + `",accepted_inventory_ids:["` + strings.Repeat("a", 64) + `"],profile_relay_urls:[]};` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bahia-bootstrap.js")
			if err := os.WriteFile(path, []byte(untouched), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", script)
			cmd.Env = []string{"PATH=/usr/bin:/bin:" + filepath.Dir(envsubst), "BAHIA_BOOTSTRAP_SCRIPT_PATH=" + path}
			for name, value := range map[string]string{
				"PUBLIC_BAHIA_BOOTSTRAP_RELAYS":       tc.relays,
				"PUBLIC_BAHIA_SERVICE_PUBKEYS":        tc.keys,
				"PUBLIC_WHEELHOUSE_ALLOWED_PUBKEYS":   tc.widgets,
				"PUBLIC_BAHIA_SERVICE_ID":             tc.serviceID,
				"PUBLIC_BAHIA_OPERATOR_ROOT_PUBKEY":   tc.root,
				"PUBLIC_BAHIA_ACCEPTED_INVENTORY_IDS": tc.inventory,
			} {
				if value != "" {
					cmd.Env = append(cmd.Env, name+"="+value)
				}
			}
			output, err := cmd.CombinedOutput()
			if (err == nil) != (tc.want != "") {
				t.Fatalf("error=%v output=%s", err, output)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = untouched
			}
			if string(got) != want {
				t.Fatalf("got %q want %q", got, want)
			}
		})
	}
}

// The web image serves web/static as the build copied it. A checkout with a
// private umask gave the favicon and the branding images owner-only modes and
// nginx answered 403 for them in production. The image makes what it serves
// readable itself, after the copy.
func TestWebImageMakesItsStaticFilesReadable(t *testing.T) {
	body, err := os.ReadFile("../../web/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(body)
	copied := strings.Index(dockerfile, "COPY --from=builder /app/build /usr/share/nginx/html")
	readable := strings.Index(dockerfile, "RUN chmod -R a+rX /usr/share/nginx/html")
	if copied < 0 || readable < copied {
		t.Fatalf("web/Dockerfile does not make the served files readable after copying them (copy at %d, chmod at %d)", copied, readable)
	}
}

func releaseMarker(t *testing.T, output string) map[string]string {
	t.Helper()
	var artifact map[string]string
	for _, line := range strings.Split(output, "\n") {
		if marker, found := strings.CutPrefix(line, "BAHIA_ARTIFACT="); found {
			if err := json.Unmarshal([]byte(marker), &artifact); err != nil {
				t.Fatal(err)
			}
		}
	}
	if artifact == nil {
		t.Fatalf("no artifact marker: %s", output)
	}
	return artifact
}

// A release is checked from the signed result, so the step must report the
// tests it ran and the SBOM and provenance it stored beside the image, and
// the stored provenance must say the same as the marker.
func TestReleaseStepReportsTheEvidenceItStored(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	script := workflowRunStep(t, "../../"+releaseWorkflowPath, "Build and publish immutable backend artifact")
	output, err := runReleaseStep(t, script, digest, "registry.example/bahia@"+digest, "", "")
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	artifact := releaseMarker(t, output)
	for field, want := range map[string]string{"tests_total": "2", "tests_passed": "1", "tests_failed": "0", "tests_skipped": "1"} {
		if artifact[field] != want {
			t.Errorf("%s = %q, want %q", field, artifact[field], want)
		}
	}
	for _, field := range []string{"sbom_digest", "provenance_digest", "build_image"} {
		if !strings.HasPrefix(artifact[field], "sha256:") || len(artifact[field]) != 71 {
			t.Errorf("%s = %q, want a sha256 digest", field, artifact[field])
		}
	}
	var statement struct {
		PredicateType string `json:"predicateType"`
		Subject       []struct {
			Name   string
			Digest map[string]string
		}
		Predicate struct {
			RepoAddress string `json:"repo_address"`
			Ref, Commit string
			Tree        string
			Workflow    string
			SBOMDigest  string `json:"sbom_digest"`
			BuildImage  string `json:"build_environment_image_digest"`
			Tests       struct{ Total, Passed, Failed, Skipped int }
		}
	}
	if err := json.Unmarshal(lastStoredProvenance, &statement); err != nil {
		t.Fatalf("stored provenance: %v: %s", err, lastStoredProvenance)
	}
	predicate := statement.Predicate
	if statement.PredicateType != "https://sharegap.net/hiveci/release-provenance/v2" ||
		len(statement.Subject) != 1 || statement.Subject[0].Name != "registry.example/bahia" ||
		"sha256:"+statement.Subject[0].Digest["sha256"] != digest ||
		predicate.RepoAddress != "30617:"+strings.Repeat("e", 64)+":bahia" || predicate.Ref != "refs/heads/master" ||
		predicate.Commit != strings.Repeat("a", 40) || predicate.Tree != strings.Repeat("d", 40) ||
		predicate.Workflow != releaseWorkflowPath || predicate.SBOMDigest != artifact["sbom_digest"] ||
		predicate.BuildImage != artifact["build_image"] || predicate.Tests.Total != 2 || predicate.Tests.Passed != 1 ||
		predicate.Tests.Failed != 0 || predicate.Tests.Skipped != 1 {
		t.Fatalf("stored provenance does not match the release: %s", lastStoredProvenance)
	}
}

// The test image is several gigabytes. A release must not leave it, or the
// SBOM image, on the build machine, whether it succeeds or stops.
func TestReleaseStepLeavesNoScratchImagesBehind(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	script := workflowRunStep(t, "../../"+releaseWorkflowPath, "Build and publish immutable backend artifact")
	for mode, want := range map[string][]string{
		"":               {"registry.example/bahia:master-aaaaaaa-tests", "registry.example/bahia:master-aaaaaaa-sbom"},
		"tests-failed":   {"registry.example/bahia:master-aaaaaaa-tests"},
		"attach-refused": {"registry.example/bahia:master-aaaaaaa-tests", "registry.example/bahia:master-aaaaaaa-sbom"},
	} {
		output, _ := runReleaseStep(t, script, digest, "registry.example/bahia@"+digest, mode, "")
		if strings.Join(lastRemovedImages, " ") != strings.Join(want, " ") {
			t.Errorf("mode %q removed %v, want %v: %s", mode, lastRemovedImages, want, output)
		}
	}
}

// The provenance names the workflow that built the image; a workflow that
// names another file could never have its release attested.
func TestReleaseWorkflowsNameThemselves(t *testing.T) {
	for _, path := range []string{".gitea/workflows/release.yml", ".gitea/workflows/release-relay.yml"} {
		body, err := os.ReadFile(filepath.Join("../..", path))
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			Jobs map[string]struct{ Env map[string]string }
		}
		if err := yaml.Unmarshal(body, &workflow); err != nil {
			t.Fatal(err)
		}
		for name, job := range workflow.Jobs {
			if job.Env["WORKFLOW_PATH"] != path || !strings.HasSuffix(job.Env["REPO_ADDRESS"], ":bahia") {
				t.Errorf("%s job %s: WORKFLOW_PATH=%q REPO_ADDRESS=%q", path, name, job.Env["WORKFLOW_PATH"], job.Env["REPO_ADDRESS"])
			}
		}
	}
}

// A failed release must say what failed: the report script counts tests, not
// packages, and keeps each failure's output.
func TestGoTestReportCountsTestsAndKeepsFailures(t *testing.T) {
	dir := t.TempDir()
	events := `{"Action":"output","Package":"p","Test":"TestBad","Output":"    bad_test.go:7: got 1, want 2\n"}
{"Action":"fail","Package":"p","Test":"TestBad"}
{"Action":"pass","Package":"p","Test":"TestGood"}
{"Action":"skip","Package":"p","Test":"TestSkipped"}
{"Action":"fail","Package":"p"}
{"Action":"pass","Package":"q"}
q/broken.go:3:1: syntax error
`
	if err := os.WriteFile(filepath.Join(dir, "tests.json"), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("python3", "../../scripts/go-test-report.py", filepath.Join(dir, "tests.json"), dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	summary, err := os.ReadFile(filepath.Join(dir, "summary"))
	if err != nil || string(summary) != "pass=1\nfail=1\nskip=1\n" {
		t.Fatalf("summary = %q, %v", summary, err)
	}
	failures, err := os.ReadFile(filepath.Join(dir, "failures"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FAILED p TestBad\n    bad_test.go:7: got 1, want 2\n", "FAILED p (package)\n", "q/broken.go:3:1: syntax error\n"} {
		if !strings.Contains(string(failures), want) {
			t.Errorf("failures lack %q:\n%s", want, failures)
		}
	}
}
