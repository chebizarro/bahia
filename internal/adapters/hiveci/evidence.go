package hiveci

import (
	"context"
	"fmt"
	"iter"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
)

type ReleaseObjectResolver interface {
	ResolveReleaseObject(context.Context, domain.HiveCIReleaseArtifact) (ResolvedReleaseArtifact, error)
}

// EvidenceStore is the local event store: the verified relay copy of the
// signed events release admission is decided on. *localstore.Store satisfies
// it.
type EvidenceStore interface {
	SaveEvent(nostr.Event) (bool, error)
	QueryEvents(nostr.Filter) iter.Seq[nostr.Event]
}

// PipelinePolicySource lists the canonical pipeline policies.
type PipelinePolicySource interface {
	ListPolicies(context.Context) ([]domain.HiveCIPipelinePolicy, error)
}

// LocalReleaseEvidence resolves everything release admission checks from the
// local event store: the signed 5401 run, the signed 5402 result, and the
// canonical pipeline policies. No SQL mirror is read, so a missing or stale
// row can neither reject evidence the relays hold nor admit evidence they do
// not.
type LocalReleaseEvidence struct {
	events   EvidenceStore
	policies PipelinePolicySource
	objects  ReleaseObjectResolver
}

// NewLocalReleaseEvidence returns release evidence over the local event store.
func NewLocalReleaseEvidence(events EvidenceStore, policies PipelinePolicySource, objects ReleaseObjectResolver) *LocalReleaseEvidence {
	return &LocalReleaseEvidence{events: events, policies: policies, objects: objects}
}

func (e *LocalReleaseEvidence) GetWorkflowResultEvent(_ context.Context, eventID string) (*nostr.Event, error) {
	if e == nil || e.events == nil {
		return nil, fmt.Errorf("local evidence store is not configured")
	}
	return storedEvent(e.events, eventID, kinds.HiveCIWorkflowResult)
}

func (e *LocalReleaseEvidence) GetWorkflowRunEvent(_ context.Context, eventID string) (*nostr.Event, error) {
	if e == nil || e.events == nil {
		return nil, fmt.Errorf("local evidence store is not configured")
	}
	return storedEvent(e.events, eventID, kinds.HiveCIWorkflowRun)
}

// storedEvent returns the stored event with id and kind, or nil. The caller
// validates its signature: the store is a cache, not a trust boundary.
func storedEvent(store EvidenceStore, eventID string, kind int) (*nostr.Event, error) {
	id, err := nostr.IDFromHex(strings.TrimSpace(eventID))
	if err != nil {
		return nil, nil
	}
	for ev := range store.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}, Kinds: []nostr.Kind{nostr.Kind(kind)}}) {
		// The store answers an id whatever kind is asked for.
		if int(ev.Kind) != kind {
			continue
		}
		found := ev
		return &found, nil
	}
	return nil, nil
}

func (e *LocalReleaseEvidence) ListPipelinePolicies(ctx context.Context) ([]domain.HiveCIPipelinePolicy, error) {
	if e == nil || e.policies == nil {
		return nil, fmt.Errorf("Hive-CI pipeline policy view is not configured")
	}
	return e.policies.ListPolicies(ctx)
}

func (e *LocalReleaseEvidence) ResolveArtifact(ctx context.Context, descriptor domain.HiveCIReleaseArtifact) (ResolvedReleaseArtifact, error) {
	if e == nil || e.objects == nil {
		return ResolvedReleaseArtifact{}, fmt.Errorf("release object resolver is not configured")
	}
	return e.objects.ResolveReleaseObject(ctx, descriptor)
}

var _ ReleaseEvidence = (*LocalReleaseEvidence)(nil)
