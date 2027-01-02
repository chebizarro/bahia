package hiveci

import (
	"context"
	"path/filepath"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
)

func openTestStore(t *testing.T) *localstore.Store {
	t.Helper()
	store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// The signed run and the signed result are read from the local event store by
// id, each only as its own kind: a result's id never answers for a run.
func TestLocalReleaseEvidenceReadsRunAndResultFromTheLocalStore(t *testing.T) {
	store := openTestStore(t)
	run := &nostr.Event{Kind: kinds.HiveCIWorkflowRun, CreatedAt: 1_800_000_000, Tags: nostr.Tags{{"t", "hive-ci"}}}
	require.NoError(t, run.Sign(nostr.Generate()))
	result := &nostr.Event{Kind: kinds.HiveCIWorkflowResult, CreatedAt: 1_800_000_060, Tags: nostr.Tags{{"e", run.ID.Hex()}}}
	require.NoError(t, result.Sign(nostr.Generate()))
	for _, event := range []*nostr.Event{run, result} {
		_, err := store.SaveEvent(*event)
		require.NoError(t, err)
	}
	evidence := NewLocalReleaseEvidence(store, nil, nil)
	ctx := context.Background()

	gotRun, err := evidence.GetWorkflowRunEvent(ctx, run.ID.Hex())
	require.NoError(t, err)
	require.NotNil(t, gotRun)
	require.Equal(t, run.ID, gotRun.ID)

	gotResult, err := evidence.GetWorkflowResultEvent(ctx, result.ID.Hex())
	require.NoError(t, err)
	require.NotNil(t, gotResult)
	require.Equal(t, result.ID, gotResult.ID)
	require.True(t, gotResult.VerifySignature())

	crossed, err := evidence.GetWorkflowResultEvent(ctx, run.ID.Hex())
	require.NoError(t, err)
	require.Nil(t, crossed)
	missing, err := evidence.GetWorkflowRunEvent(ctx, nostr.Generate().Public().Hex())
	require.NoError(t, err)
	require.Nil(t, missing)
}
