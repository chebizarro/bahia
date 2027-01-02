package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/auth"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// An operator changing a pipeline policy has to send the whole document
// back. The tool returns exactly what is stored, metadata included, from the
// encrypted canonical records; nobody but a fleet operator reads it; a
// deleted policy is gone from it.
func TestHiveCIPolicyListReturnsCompleteStoredDocumentsToFleetOperators(t *testing.T) {
	ctx := authorizedMCPContext()
	server := newTestServerWithOptions(nil, zap.NewNop(), ServerDeps{})
	fixture := attachCanonicalMCPFixture(t, server)
	publisher := nostrpool.NewHiveCICanonicalPublisher(fixture.projector, fixture.confidentialEncryptor(t, server), zap.NewNop())
	stamp := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	newID := func() uuid.UUID {
		id, err := uuid.NewV7()
		require.NoError(t, err)
		return id
	}
	backend := domain.HiveCIPipelinePolicy{ID: newID(), RepoCoordinate: "30617:owner:bahia", WorkflowPath: ".gitea/workflows/release.yml", BranchPattern: "master",
		ServiceID: uuid.New(), EnvironmentID: uuid.New(), Enabled: true, CreatedAt: stamp, UpdatedAt: stamp,
		Metadata: map[string]any{"image_repository": "harbor.example/cascadia/bahia", "release_evidence": map[string]any{"required": true}}}
	relay := domain.HiveCIPipelinePolicy{ID: newID(), RepoCoordinate: "30617:owner:bahia", WorkflowPath: ".gitea/workflows/release-relay.yml",
		ServiceID: uuid.New(), EnvironmentID: backend.EnvironmentID, Enabled: false, CreatedAt: stamp, UpdatedAt: stamp, Metadata: map[string]any{}}
	require.NoError(t, publisher.PublishPipelinePolicy(ctx, backend))
	require.NoError(t, publisher.PublishPipelinePolicy(ctx, relay))

	records, err := server.readStateFamily(ctx, nostrpool.KindHiveCIPolicyRecord)
	require.NoError(t, err)
	require.Len(t, records, 2)
	for _, record := range records {
		require.NotContains(t, record.Event.Content, "harbor.example", "the stored record must stay encrypted")
	}

	call := func(ctx context.Context, args map[string]any) *ToolResult {
		t.Helper()
		result, err := server.CallTool(ctx, "bahia_hiveci_policy_list", args)
		require.NoError(t, err)
		require.NotEmpty(t, result.Content)
		return result
	}
	wantJSON := func(policies ...domain.HiveCIPipelinePolicy) string {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{"policies": policies, "total": len(policies)})
		require.NoError(t, err)
		return string(encoded)
	}

	all := call(ctx, map[string]any{})
	require.False(t, all.IsError, "%v", all.Content)
	require.JSONEq(t, wantJSON(relay, backend), all.Content[0].Text, "ordered by repository, then workflow path")

	one := call(ctx, map[string]any{"policy_id": backend.ID.String()})
	require.False(t, one.IsError, "%v", one.Content)
	require.JSONEq(t, wantJSON(backend), one.Content[0].Text)

	require.True(t, call(ctx, map[string]any{"policy_id": newID().String()}).IsError)
	require.True(t, call(ctx, map[string]any{"policy_id": "not-a-uuid"}).IsError)

	stranger := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "stranger", PubKey: "ab" + backend.ID.String(), Method: auth.MethodNIP98})
	refused, err := server.CallTool(stranger, "bahia_hiveci_policy_list", map[string]any{})
	require.NoError(t, err)
	require.True(t, refused.IsError)
	require.NotContains(t, refused.Content[0].Text, "harbor.example")

	require.NoError(t, publisher.DeletePipelinePolicy(ctx, backend.ID))
	after := call(ctx, map[string]any{})
	require.JSONEq(t, wantJSON(relay), after.Content[0].Text)
}
