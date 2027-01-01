package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// filesUnder lists every regular file below dir, relative to it.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(dir, path)
		found = append(found, relative)
		return err
	}))
	sort.Strings(found)
	return found
}

// The project Compose is given from memory is the one it would have loaded
// from docker-compose.yml and the unit's env file: the same environment, with
// every awkward value intact and nothing taken from this process's own
// environment.
func TestComposeProjectFromMemoryIsTheProjectTheFilesGave(t *testing.T) {
	tricky := map[string]string{
		"DOLLAR":   "pa$$word$HOME${PATH}end",
		"HASH":     "abc #not-a-comment",
		"QUOTED":   `"double" and 'single'`,
		"JSON":     `{"a":"b c","n":1}`,
		"SPACES":   "  lead and trail  ",
		"EQUALS":   "a=b==",
		"BACKSLSH": `C:\path\n`,
		"MIXED":    `it's $HOME \ "x" ${Y} #z`,
		"EMPTYISH": " ",
	}
	env := map[string]string{}
	var refs []domain.DesiredSecretRef
	secrets := map[string]string{}
	for k, v := range tricky {
		env["LIT_"+k] = v
		refs = append(refs, domain.DesiredSecretRef{EnvVar: "SEC_" + k, RedactedValue: "<redacted:" + k + ">"})
		secrets["SEC_"+k] = v
	}
	spec := domain.DesiredServiceSpec{ServiceID: uuid.New(), StableServiceKey: "api",
		ImageRef: "registry.example/api@sha256:" + strings.Repeat("a", 64), Env: env, SecretRefs: refs,
		Volumes: []string{"./data:/data"}}
	unit := &domain.DesiredDeploymentUnitPlan{Services: []domain.DesiredServiceSpec{spec}}
	rendered, err := NewComposeRenderer().RenderEnvironmentPlan(context.Background(), &domain.DesiredEnvironmentPlan{Services: []domain.DesiredServiceSpec{spec}})
	require.NoError(t, err)
	require.NoError(t, resolveComposeEnvMaterial(rendered, unit, map[string]map[string]string{"api": secrets}))
	t.Setenv("HOME", "/host-home")

	// From files, as before.
	onDisk := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(onDisk, composeFileName), rendered.ComposeYAML, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(onDisk, ".bahia", "env"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(onDisk, ".bahia", "env", "api.env"), []byte(rendered.EnvMaterial["api"]), 0o600))
	executor := NewSDKComposeExecutor(NewComposeRuntime(onDisk, zap.NewNop()), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, executor.Close()) })
	fromFiles, err := executor.loadProject(context.Background(), onDisk, nil)
	require.NoError(t, err)

	// From memory, in a directory that stays empty.
	empty := t.TempDir()
	fromMemory, err := composeProject(context.Background(), composeApply{WorkingDir: empty, ComposeYAML: rendered.ComposeYAML, EnvMaterial: rendered.EnvMaterial})
	require.NoError(t, err)
	require.Empty(t, filesUnder(t, empty), "building the project writes nothing")

	got, want := fromMemory.Services["api"], fromFiles.Services["api"]
	require.Equal(t, fromFiles.Name, fromMemory.Name)
	require.Equal(t, want.Environment, got.Environment)
	for k, value := range tricky {
		require.Equal(t, value, *got.Environment["LIT_"+k], "LIT_"+k)
		require.Equal(t, value, *got.Environment["SEC_"+k], "SEC_"+k)
	}
	require.Empty(t, got.EnvFiles, "the env file reference is replaced by the environment itself")
	require.Equal(t, want.Image, got.Image)
	require.Equal(t, want.Labels, got.Labels)
	require.Equal(t, filepath.Join(empty, "data"), got.Volumes[0].Source, "relative mounts resolve against the unit's directory")
	require.Equal(t, fromMemory.Name, got.CustomLabels[api.ProjectLabel])
	require.Equal(t, "api", got.CustomLabels[api.ServiceLabel])
	require.Equal(t, empty, got.CustomLabels[api.WorkingDirLabel])

	_, err = composeProject(context.Background(), composeApply{WorkingDir: empty, ComposeYAML: rendered.ComposeYAML})
	require.ErrorContains(t, err, "no environment material", "a service with secrets is never applied without them")
	_, err = composeProject(context.Background(), composeApply{WorkingDir: empty, ComposeYAML: []byte("services:\n  api:\n    image: [broken\n")})
	require.Error(t, err, "a project Compose cannot read is refused")
}

// In SDK mode an apply hands Compose the project from memory. What it leaves
// in the unit's directory is the record of the apply and nothing else: no
// Compose file, no env file, no fragment, no staging copy, and no secret.
func TestSDKApplyLeavesOnlyItsRecordOnDisk(t *testing.T) {
	dir := setupBahiaOwnedDir(t)
	// What an earlier version left in the directory.
	for _, stale := range []string{".bahia/env/web-frontend.env", ".bahia/fragments/web-frontend.yml", ".bahia/staging/docker-compose.yml"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, stale)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, stale), []byte("API_TOKEN=an-older-secret\n"), 0o600))
	}

	executor, fake := newFakeSDKExecutor(t, dir)
	executor.ownContainerID = func() string { return "" }
	rt := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	applier := NewComposeDesiredStateApplier(rt, zap.NewNop())

	const secret = "s3cr3t-token-value"
	request := func(image string, dryRun bool) DesiredStateApplyRequest {
		plan := testEnvironmentPlan()
		plan.Services[0].ImageRef = image
		plan.Services[0].SecretRefs = []domain.DesiredSecretRef{{EnvVar: "API_TOKEN", RedactedValue: "<redacted>"}}
		plan.Services[0].DesiredHash = plan.Services[0].ComputeDesiredHash()
		plan.ComputeRevisionHash()
		return DesiredStateApplyRequest{EnvironmentPlan: plan, TargetService: &plan.Services[0], Secrets: map[string]string{"API_TOKEN": secret}, DryRun: dryRun}
	}

	result, err := applier.ApplyDesiredState(context.Background(), request("nginx:1.25", true))
	require.NoError(t, err)
	require.Contains(t, result.Warnings[0], "dry-run")
	require.Empty(t, fake.upCalls, "a dry run applies nothing")

	result, err = applier.ApplyDesiredState(context.Background(), request("nginx:1.25", false))
	require.NoError(t, err)
	require.Equal(t, ExecutionModeSDK, result.ExecutionMode)
	require.Len(t, fake.upCalls, 1)
	first := fake.upCalls[0]
	require.Empty(t, first.options.Create.Services, "a unit with no earlier apply is brought up whole")
	require.True(t, first.options.Create.IgnoreOrphans)
	require.False(t, first.options.Create.RemoveOrphans, "containers the apply does not name are never removed by Compose")
	service := first.project.Services["web-frontend"]
	require.Equal(t, "test-project", first.project.Name)
	require.Equal(t, secret, *service.Environment["API_TOKEN"], "the secret reaches Compose in memory")
	require.Equal(t, "production", *service.Environment["APP_ENV"])
	require.Empty(t, service.EnvFiles)

	require.Equal(t, []string{".bahia/render-state.json"}, filesUnder(t, dir), "only the record is left")
	record, err := os.ReadFile(filepath.Join(dir, ".bahia", "render-state.json"))
	require.NoError(t, err)
	require.NotContains(t, string(record), secret)
	require.NoError(t, rt.ValidateOwnership(ComposeOwnershipConfig{}), "the record still marks the directory as Bahia's")

	// The same unit again, its one service changed: that service alone.
	_, err = applier.ApplyDesiredState(context.Background(), request("nginx:1.26", false))
	require.NoError(t, err)
	require.Len(t, fake.upCalls, 2)
	require.Equal(t, []string{"web-frontend"}, fake.upCalls[1].options.Create.Services)
	require.Equal(t, "nginx:1.26", fake.upCalls[1].project.Services["web-frontend"].Image)
	require.Equal(t, []string{".bahia/render-state.json"}, filesUnder(t, dir))

	// The unit's containers are found again from the record alone.
	require.Equal(t, "web-frontend", rt.serviceForTarget(context.Background(), "web-frontend"))
	_, err = executor.Ps(context.Background(), dir, "web-frontend")
	require.NoError(t, err)
	require.Equal(t, "test-project", fake.psCalls[0].project)
	require.NoError(t, executor.RemoveService(context.Background(), dir, "web-frontend"))
	require.Equal(t, "test-project", fake.removeCalls[0].project)
	require.ErrorContains(t, executor.RemoveService(context.Background(), dir, "not-of-this-unit"), "is not in project")
}

// A failed up leaves the record of the last good apply in place.
func TestSDKApplyDoesNotRecordAFailedUp(t *testing.T) {
	dir := setupBahiaOwnedDir(t)
	before, err := os.ReadFile(filepath.Join(dir, ".bahia", "render-state.json"))
	require.NoError(t, err)
	executor, fake := newFakeSDKExecutor(t, dir)
	executor.ownContainerID = func() string { return "" }
	fake.upErr = fmt.Errorf("registry unreachable")
	rt := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	plan := testEnvironmentPlan()
	_, err = NewComposeDesiredStateApplier(rt, zap.NewNop()).ApplyDesiredState(context.Background(),
		DesiredStateApplyRequest{EnvironmentPlan: plan, TargetService: &plan.Services[0]})
	require.ErrorContains(t, err, "registry unreachable")
	after, err := os.ReadFile(filepath.Join(dir, ".bahia", "render-state.json"))
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
}

func TestDroppedComposeServices(t *testing.T) {
	unit := &domain.DesiredDeploymentUnitPlan{Services: []domain.DesiredServiceSpec{{StableServiceKey: "kept"}}}
	require.Nil(t, droppedComposeServices(nil, unit), "a first apply drops nothing")
	baseline := &RenderMetadata{ServiceKeys: []string{"kept", "retired", "bahia-old"}, ComposeServices: map[string]string{"kept": "kept", "retired": "retired", "old": "bahia-old"}}
	require.Equal(t, []string{"retired", "old"}, droppedComposeServices(baseline, unit), "an adopted service is dropped under its Compose name")
	require.Equal(t, []string{"retired", "bahia-old"}, droppedComposeServices(&RenderMetadata{ServiceKeys: baseline.ServiceKeys}, unit),
		"a record from before Compose names were kept falls back to the key")
}

// The Compose file of an earlier version is removed only when it is the one
// the last record describes.
func TestRemoveRenderedFilesKeepsAComposeFileItDidNotRender(t *testing.T) {
	rendered := []byte("name: p\nservices: {}\n")
	baseline := &RenderMetadata{ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(rendered))}
	ours, foreign := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ours, composeFileName), rendered, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(foreign, composeFileName), []byte("name: hand-made\n"), 0o644))
	require.NoError(t, removeRenderedFiles(ours, baseline))
	require.NoError(t, removeRenderedFiles(foreign, baseline))
	require.NoError(t, removeRenderedFiles(t.TempDir(), nil))
	require.Empty(t, filesUnder(t, ours))
	require.Equal(t, []string{composeFileName}, filesUnder(t, foreign))
}

func TestApplyRenderedScopesOneServiceWithoutItsDependencies(t *testing.T) {
	dir := t.TempDir()
	executor, fake := newFakeSDKExecutor(t, dir)
	executor.ownContainerID = func() string { return "" }
	in := composeApply{WorkingDir: dir, ComposeYAML: []byte(sdkTestComposeYAML), Service: "worker", PullPolicy: "missing"}
	require.NoError(t, executor.applyRendered(context.Background(), in, true))
	call := fake.upCalls[0]
	require.Equal(t, []string{"worker"}, call.options.Create.Services)
	require.Equal(t, []string{"worker"}, projectServiceNames(call.project), "the dependency is not selected")
	require.Equal(t, "missing", call.project.Services["worker"].PullPolicy)
	require.True(t, call.options.Create.IgnoreOrphans)
	require.False(t, call.options.Start.Wait)

	in.Service, in.Dropped = "", []string{"retired"}
	require.ErrorContains(t, executor.applyRendered(context.Background(), in, true), "without the unit's key",
		"containers are removed only under a unit's key")
}
