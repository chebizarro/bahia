package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A unit Bahia applied is found through the record of that apply: the
// directory here holds no Compose file at all, so a lookup that still read one
// would fail.
func TestUnitServicesAreFoundFromTheApplyRecord(t *testing.T) {
	dir := t.TempDir()
	record := &RenderMetadata{SchemaVersion: 1, Renderer: "compose", ProjectName: "bahia-controlplane",
		ServiceKeys: []string{"bahia-web"}, ComposeServices: map[string]string{"web": "bahia-web"}}
	body, err := record.MetadataJSON()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, bahiaMarkerDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, bahiaMarkerDir, bahiaRenderStateFile), body, 0o644))

	executor, fake := newFakeSDKExecutor(t, dir)
	rt := &ComposeRuntime{projectDir: dir, executionMode: ExecutionModeSDK, sdkExecutor: executor, logger: zap.NewNop()}
	require.Equal(t, "web", rt.serviceForTarget(context.Background(), "bahia-web"))
	require.Equal(t, "web", rt.serviceForTarget(context.Background(), "web"))
	_, err = executor.Ps(context.Background(), dir, "web")
	require.NoError(t, err)
	require.Equal(t, "bahia-controlplane", fake.psCalls[0].project)
	require.Equal(t, []string{"web"}, fake.psCalls[0].options.Services)
}
