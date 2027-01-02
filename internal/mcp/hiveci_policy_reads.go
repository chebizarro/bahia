package mcp

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/google/uuid"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
)

// storeHiveCIPolicies returns the pipeline policies as the complete documents
// an update has to send back. A policy update replaces the whole document,
// and the stored one is encrypted on the relay, so without this read an
// operator could change a policy only from a remembered copy.
//
// Pipeline policies decide what a release deploys, fleet-wide, so only a
// fleet operator reads them.
func (s *Server) storeHiveCIPolicies(ctx context.Context, args map[string]any) (*ToolResult, error) {
	if !s.isFleetReader(ctx) {
		return errorResult("Hive-CI pipeline policies are readable by fleet operators only"), nil
	}
	wanted := uuid.Nil
	if raw := stringArg(args, "policy_id"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return errorResult("invalid policy_id: " + err.Error()), nil
		}
		wanted = parsed
	}
	records, err := s.readStateFamily(ctx, nostrpool.KindHiveCIPolicyRecord)
	if err != nil {
		return nil, err
	}
	policies := make([]domain.HiveCIPipelinePolicy, 0, len(records))
	for _, rec := range records {
		var policy domain.HiveCIPipelinePolicy
		if err := json.Unmarshal(rec.Content, &policy); err != nil {
			return nil, err
		}
		if wanted != uuid.Nil && policy.ID != wanted {
			continue
		}
		policies = append(policies, policy)
	}
	if wanted != uuid.Nil && len(policies) == 0 {
		return errorResult("pipeline policy not found"), nil
	}
	sort.SliceStable(policies, func(i, j int) bool {
		a, b := policies[i], policies[j]
		if a.RepoCoordinate != b.RepoCoordinate {
			return a.RepoCoordinate < b.RepoCoordinate
		}
		if a.WorkflowPath != b.WorkflowPath {
			return a.WorkflowPath < b.WorkflowPath
		}
		if a.BranchPattern != b.BranchPattern {
			return a.BranchPattern < b.BranchPattern
		}
		return a.ID.String() < b.ID.String()
	})
	return jsonResult(map[string]any{"policies": policies, "total": len(policies)})
}
