package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/config"
	"go.uber.org/zap"
)

// fakeComposeService records Up calls. The embedded api.Compose interface is
// nil, so any unstubbed SDK method panics — tests only exercise LoadProject
// and Up.
type fakeComposeService struct {
	api.Compose
	real        api.Compose // delegate for LoadProject
	upCalls     []fakeUpCall
	psCalls     []fakePsCall
	psResults   []api.ContainerSummary
	psErr       error
	pullCalls   []*types.Project
	pullErr     error
	removeCalls []fakeRemoveCall
	upErr       error
	removeErr   error
}

type fakePsCall struct {
	project string
	options api.PsOptions
}

type fakeRemoveCall struct {
	project string
	options api.RemoveOptions
}

type fakeUpCall struct {
	project *types.Project
	options api.UpOptions
}

func (f *fakeComposeService) LoadProject(ctx context.Context, options api.ProjectLoadOptions) (*types.Project, error) {
	return f.real.LoadProject(ctx, options)
}

func (f *fakeComposeService) Up(ctx context.Context, project *types.Project, options api.UpOptions) error {
	f.upCalls = append(f.upCalls, fakeUpCall{project: project, options: options})
	return f.upErr
}

func (f *fakeComposeService) Ps(_ context.Context, project string, options api.PsOptions) ([]api.ContainerSummary, error) {
	f.psCalls = append(f.psCalls, fakePsCall{project: project, options: options})
	return f.psResults, f.psErr
}

func (f *fakeComposeService) Pull(_ context.Context, project *types.Project, _ api.PullOptions) error {
	f.pullCalls = append(f.pullCalls, project)
	return f.pullErr
}

func (f *fakeComposeService) Remove(_ context.Context, project string, options api.RemoveOptions) error {
	f.removeCalls = append(f.removeCalls, fakeRemoveCall{project: project, options: options})
	return f.removeErr
}

// newFakeSDKExecutor returns an executor whose SDK service records Up calls
// while delegating LoadProject to a real (offline) SDK service.
func newFakeSDKExecutor(t *testing.T, dir string) (*SDKComposeExecutor, *fakeComposeService) {
	t.Helper()
	rt := NewComposeRuntime(dir, zap.NewNop())
	real := NewSDKComposeExecutor(rt, zap.NewNop())
	realSvc, err := real.service()
	if err != nil {
		t.Fatalf("building real SDK service: %v", err)
	}
	t.Cleanup(func() { _ = real.Close() })
	fake := &fakeComposeService{real: realSvc}
	e := NewSDKComposeExecutor(rt, zap.NewNop())
	e.newService = func() (api.Compose, error) { return fake, nil }
	return e, fake
}

func writeSDKTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

const sdkTestComposeYAML = `name: sdk-exec-test
services:
  api:
    image: nginx:alpine
  worker:
    image: redis:alpine
    depends_on:
      - api
`

func TestComposeRuntimeSDKLegacyOperations(t *testing.T) {
	dir := t.TempDir()
	writeSDKTestFile(t, dir, composeFileName, `name: sdk-exec-test
services:
  api:
    image: nginx:alpine
  worker:
    image: ${WORKER_IMAGE:-redis:alpine}
    depends_on:
      - api
`)
	createBahiaMarker(t, dir)
	executor, fake := newFakeSDKExecutor(t, dir)
	r := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	if err := r.Deploy(context.Background(), "worker", "redis:7", DeployOptions{Environment: map[string]string{"WORKER_IMAGE": "redis:old"}}); err != nil {
		t.Fatal(err)
	}
	if len(fake.pullCalls) != 1 || len(fake.upCalls) != 1 {
		t.Fatalf("pull/up calls = %d/%d", len(fake.pullCalls), len(fake.upCalls))
	}
	up := fake.upCalls[0]
	if len(up.project.Services) != 1 || up.project.Services["worker"].Image != "redis:7" || up.options.Create.Recreate != api.RecreateForce || !up.options.Create.IgnoreOrphans || len(up.options.Create.Services) != 1 || up.options.Create.Services[0] != "worker" {
		t.Fatalf("SDK service up = %#v, project services = %#v", up.options, up.project.Services)
	}
	if err := r.Undeploy(context.Background(), "worker"); err != nil {
		t.Fatal(err)
	}
	if len(fake.removeCalls) != 1 || fake.removeCalls[0].project != "sdk-exec-test" || !fake.removeCalls[0].options.Stop || !fake.removeCalls[0].options.Force || len(fake.removeCalls[0].options.Services) != 1 || fake.removeCalls[0].options.Services[0] != "worker" {
		t.Fatalf("SDK remove = %#v", fake.removeCalls)
	}
}

func TestComposeRuntimeSDKDeployRejectsUnsupportedOptions(t *testing.T) {
	dir := t.TempDir()
	createBahiaMarker(t, dir)
	executor, fake := newFakeSDKExecutor(t, dir)
	r := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	for _, opts := range []DeployOptions{{Ports: []string{"8080:80"}}, {Labels: map[string]string{"k": "v"}}, {PullAlways: true}} {
		err := r.Deploy(context.Background(), "worker", "redis:7", opts)
		var unsupported *ComposeSDKUnsupportedOptionError
		if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), "execution_mode: cli") {
			t.Fatalf("Deploy(%#v) error = %v", opts, err)
		}
	}
	if len(fake.pullCalls) != 0 || len(fake.upCalls) != 0 {
		t.Fatalf("rejected deploy performed SDK mutation")
	}
}

func TestComposeRuntimeSDKTransportErrorsDoNotFallBackToCLI(t *testing.T) {
	dir := t.TempDir()
	writeSDKTestFile(t, dir, composeFileName, sdkTestComposeYAML)
	createBahiaMarker(t, dir)
	executor, fake := newFakeSDKExecutor(t, dir)
	r := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	fake.psErr = errors.New("SDK ps failure")
	if _, err := r.Observe(context.Background(), uuid.New(), uuid.New(), "worker"); err == nil || !strings.Contains(err.Error(), "SDK ps failure") {
		t.Fatalf("Observe error = %v", err)
	}
	fake.upErr = errors.New("SDK up failure")
	if err := r.Deploy(context.Background(), "worker", "", DeployOptions{}); err == nil || !strings.Contains(err.Error(), "SDK up failure") {
		t.Fatalf("Deploy error = %v", err)
	}
	fake.removeErr = errors.New("SDK remove failure")
	if err := r.Undeploy(context.Background(), "worker"); err == nil || !strings.Contains(err.Error(), "SDK remove failure") {
		t.Fatalf("Undeploy error = %v", err)
	}
}

func TestComposeRuntimeSDKRetireClosesExecutor(t *testing.T) {
	dir := t.TempDir()
	r := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, logger: zap.NewNop()}
	applier := NewComposeDesiredStateApplier(r, zap.NewNop())
	executor := applier.sdk
	if executor == nil || r.sdkExecutor != executor || applier.executor != nil {
		t.Fatal("desired-state applier must share the runtime-owned SDK executor")
	}
	executor.newService = func() (api.Compose, error) { return &fakeComposeService{}, nil }
	if _, err := executor.service(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if executor.svc != nil || r.sdkExecutor != nil {
		t.Fatal("SDK executor was not closed on runtime retirement")
	}
}

func TestSDKComposeExecutor_ExecutionMode(t *testing.T) {
	e := NewSDKComposeExecutor(NewComposeRuntime(t.TempDir(), zap.NewNop()), zap.NewNop())
	if got := e.ExecutionMode(); got != ExecutionModeSDK {
		t.Errorf("ExecutionMode() = %q, want %q", got, ExecutionModeSDK)
	}
}

func TestSDKComposeExecutor_LoadProjectSelectsNoDeps(t *testing.T) {
	// Verify the --no-deps selection semantics used by UpService: selecting
	// "worker" with IgnoreDependencies must exclude "api".
	dir := t.TempDir()
	writeSDKTestFile(t, dir, composeFileName, sdkTestComposeYAML)

	e := NewSDKComposeExecutor(NewComposeRuntime(dir, zap.NewNop()), zap.NewNop())
	project, err := e.loadProject(context.Background(), dir, []string{filepath.Join(dir, composeFileName)})
	if err != nil {
		t.Fatalf("loadProject: %v", err)
	}

	selected, err := project.WithSelectedServices([]string{"worker"}, types.IgnoreDependencies)
	if err != nil {
		t.Fatalf("WithSelectedServices: %v", err)
	}
	if _, ok := selected.Services["worker"]; !ok {
		t.Error("expected worker in selected services")
	}
	if _, ok := selected.Services["api"]; ok {
		t.Error("api must not be selected with IgnoreDependencies")
	}
}

func TestApplyComposePullPolicy(t *testing.T) {
	project := &types.Project{
		Services: types.Services{
			"api":    {Name: "api", Image: "api:v1"},
			"worker": {Name: "worker", Image: "worker:v1", PullPolicy: "never"},
		},
	}

	applyComposePullPolicy(project, "always")
	for name, svc := range project.Services {
		if svc.PullPolicy != "always" {
			t.Errorf("service %s pull policy = %q, want %q", name, svc.PullPolicy, "always")
		}
	}

	// Empty policy leaves the project untouched.
	applyComposePullPolicy(project, "")
	for name, svc := range project.Services {
		if svc.PullPolicy != "always" {
			t.Errorf("service %s pull policy changed by empty policy: %q", name, svc.PullPolicy)
		}
	}

	// Nil project must not panic.
	applyComposePullPolicy(nil, "always")
}

func TestSDKComposeExecutor_ApplyProjectWaitsAndKeepsScope(t *testing.T) {
	dir := t.TempDir()
	base := writeSDKTestFile(t, dir, composeFileName, `name: edge
services:
  bahia:
    image: bahia:old
    depends_on:
      - postgres
  web:
    image: web:old
  postgres:
    image: postgres:16
  unrelated:
    image: busybox:latest
`)
	writeSDKTestFile(t, dir, "docker-compose.override.yml", "services:\n  stale:\n    image: busybox:latest\n")
	e, fake := newFakeSDKExecutor(t, dir)
	project, err := e.LoadProjectFiles(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := project.Services["stale"]; ok {
		t.Fatal("explicit base load discovered stale override")
	}
	bahia := project.Services["bahia"]
	bahia.Image = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	project.Services["bahia"] = bahia
	if err := e.ApplyProject(context.Background(), project, "bahia", "web"); err != nil {
		t.Fatal(err)
	}
	if len(fake.upCalls) != 1 {
		t.Fatalf("up calls = %d", len(fake.upCalls))
	}
	call := fake.upCalls[0]
	if !call.options.Start.Wait || !call.options.Create.IgnoreOrphans || call.options.Create.RemoveOrphans {
		t.Fatalf("wait/scope options: %#v", call.options)
	}
	if _, ok := call.project.Services["unrelated"]; ok {
		t.Fatal("unrelated service included in apply")
	}
	if _, ok := call.project.Services["postgres"]; !ok {
		t.Fatal("dependency missing from apply")
	}
	if call.project.Services["bahia"].Image != bahia.Image {
		t.Fatal("typed image mutation lost before SDK Up")
	}
	fake.upErr = errors.New("wait failed")
	if err := e.ApplyProject(context.Background(), project, "bahia", "web"); !errors.Is(err, fake.upErr) {
		t.Fatalf("SDK error not propagated: %v", err)
	}
}

func TestSDKComposeExecutor_LoadProjectFilesNormalizesMappingAndListEnvironment(t *testing.T) {
	for _, env := range []string{
		"      PUBLIC_BAHIA_BOOTSTRAP_RELAYS: 'wss://relay.example/a?x=1&y=2|literal'\n",
		"      - 'PUBLIC_BAHIA_BOOTSTRAP_RELAYS=wss://relay.example/a?x=1&y=2|literal'\n",
	} {
		t.Run(env, func(t *testing.T) {
			dir := t.TempDir()
			base := writeSDKTestFile(t, dir, composeFileName, "name: edge\nservices:\n  web:\n    image: web:old\n    environment:\n"+env)
			e, _ := newFakeSDKExecutor(t, dir)
			project, err := e.LoadProjectFiles(context.Background(), base)
			if err != nil {
				t.Fatal(err)
			}
			got := project.Services["web"].Environment["PUBLIC_BAHIA_BOOTSTRAP_RELAYS"]
			if got == nil || *got != "wss://relay.example/a?x=1&y=2|literal" {
				t.Fatalf("environment lost delimiter-hostile value: %v", got)
			}
		})
	}
}

func TestSDKComposeExecutor_LoadProjectFilesNormalizesShortDocsMount(t *testing.T) {
	dir := t.TempDir()
	base := writeSDKTestFile(t, dir, composeFileName, "name: edge\nservices:\n  bahia:\n    image: bahia:old\n    volumes:\n      - /srv/data/bahia-controlplane/releases/github-0000000/docs:/docs:ro\n")
	e, _ := newFakeSDKExecutor(t, dir)
	project, err := e.LoadProjectFiles(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	volumes := project.Services["bahia"].Volumes
	if len(volumes) != 1 || volumes[0].Type != "bind" || volumes[0].Target != "/docs" || !volumes[0].ReadOnly {
		t.Fatalf("short docs mount not normalized: %#v", volumes)
	}
}

func projectServiceNames(p *types.Project) []string {
	names := make([]string, 0, len(p.Services))
	for name := range p.Services {
		names = append(names, name)
	}
	return names
}

func TestSDKClientOptions_TLS(t *testing.T) {
	dir := t.TempDir()
	ca := writeSDKTestFile(t, dir, "custom-ca.crt", "ca")
	cert := writeSDKTestFile(t, dir, "client.crt", "cert")
	key := writeSDKTestFile(t, dir, "client.key", "key")

	cases := []struct {
		name     string
		endpoint config.RuntimeEndpointConfig
		wantTLS  bool
		wantVfy  bool
		wantSkip bool
	}{
		{
			name:     "no TLS",
			endpoint: config.RuntimeEndpointConfig{DockerHost: "tcp://h:2375"},
		},
		{
			name:     "verified mTLS with arbitrary file names",
			endpoint: config.RuntimeEndpointConfig{DockerHost: "tcp://h:2376", CACertFile: ca, ClientCertFile: cert, ClientKeyFile: key},
			wantTLS:  true,
			wantVfy:  true,
		},
		{
			name:     "insecure skip verify",
			endpoint: config.RuntimeEndpointConfig{DockerHost: "tcp://h:2376", CACertFile: ca, InsecureSkipVerify: true},
			wantTLS:  true,
			wantVfy:  false,
			wantSkip: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := newComposeRuntimeWithEndpointForMode(dir, tc.endpoint, ExecutionModeSDK, zap.NewNop())
			if err != nil {
				t.Fatalf("newComposeRuntimeWithEndpointForMode: %v", err)
			}
			opts := sdkClientOptions(rt)
			if opts.TLS != tc.wantTLS {
				t.Errorf("TLS = %v, want %v", opts.TLS, tc.wantTLS)
			}
			if !tc.wantTLS {
				if opts.TLSOptions != nil {
					t.Error("TLSOptions must be nil without TLS")
				}
				return
			}
			if opts.TLSVerify != tc.wantVfy {
				t.Errorf("TLSVerify = %v, want %v", opts.TLSVerify, tc.wantVfy)
			}
			if opts.TLSOptions == nil {
				t.Fatal("TLSOptions must be set with TLS")
			}
			if opts.TLSOptions.InsecureSkipVerify != tc.wantSkip {
				t.Errorf("InsecureSkipVerify = %v, want %v", opts.TLSOptions.InsecureSkipVerify, tc.wantSkip)
			}
			if opts.TLSOptions.CAFile != tc.endpoint.CACertFile {
				t.Errorf("CAFile = %q, want %q", opts.TLSOptions.CAFile, tc.endpoint.CACertFile)
			}
		})
	}
}

func TestSDKModeAcceptsArbitraryCertPaths_CLIRejects(t *testing.T) {
	// The CLI path requires DOCKER_CERT_PATH naming (ca.pem/cert.pem/key.pem);
	// the SDK path must accept arbitrary certificate file paths.
	dir := t.TempDir()
	endpoint := config.RuntimeEndpointConfig{
		DockerHost:     "tcp://h:2376",
		CACertFile:     writeSDKTestFile(t, dir, "my-ca.crt", "ca"),
		ClientCertFile: writeSDKTestFile(t, dir, "my-cert.crt", "cert"),
		ClientKeyFile:  writeSDKTestFile(t, dir, "my-key.pem", "key"),
	}

	if _, err := newComposeRuntimeWithEndpointForMode(dir, endpoint, ExecutionModeSDK, zap.NewNop()); err != nil {
		t.Errorf("sdk mode must accept arbitrary cert paths: %v", err)
	}
	if _, err := newComposeRuntimeWithEndpointForMode(dir, endpoint, ExecutionModeCLI, zap.NewNop()); err == nil {
		t.Error("cli mode should reject non-DOCKER_CERT_PATH cert names")
	}
}

func TestSDKModeRejectsUnpairedClientCert(t *testing.T) {
	dir := t.TempDir()
	endpoint := config.RuntimeEndpointConfig{
		DockerHost:     "tcp://h:2376",
		ClientCertFile: writeSDKTestFile(t, dir, "client.crt", "cert"),
	}
	if _, err := newComposeRuntimeWithEndpointForMode(dir, endpoint, ExecutionModeSDK, zap.NewNop()); err == nil {
		t.Error("expected error for client cert without key")
	}
}

func TestSDKComposeExecutor_CloseBeforeUse(t *testing.T) {
	e := NewSDKComposeExecutor(NewComposeRuntime(t.TempDir(), zap.NewNop()), zap.NewNop())
	if err := e.Close(); err != nil {
		t.Errorf("Close before use: %v", err)
	}
}

func TestNewComposeExecutor_SelectsByExecutionMode(t *testing.T) {
	logger := zap.NewNop()
	runner := &execCommandRunner{}

	cliRT := NewComposeRuntime(t.TempDir(), logger)
	if files, memory := newComposeExecutor(cliRT, runner, logger); memory != nil || files == nil {
		t.Error("default execution mode must run the Compose CLI over rendered files")
	}

	sdkRT := NewComposeRuntime(t.TempDir(), logger)
	sdkRT.executionMode = ExecutionModeSDK
	if files, memory := newComposeExecutor(sdkRT, runner, logger); memory == nil || files != nil {
		t.Error("sdk execution mode must apply from memory, with no file executor")
	}
}
