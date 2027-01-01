package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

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
