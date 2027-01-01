package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// applyInMemory converges the target's deployment unit through the Compose
// SDK without writing a Compose project to disk:
//
//  1. Render the unit and resolve its secrets, in memory.
//  2. Resolve the rendered project through the Compose loader; that is the
//     validation.
//  3. Bring up the target service alone when nothing else of the unit changed
//     since the last apply, and the whole unit otherwise. Containers of
//     services the unit dropped are removed, and only those.
//  4. Record the apply in .bahia/render-state.json. The record marks the
//     directory as Bahia's, is the baseline the next apply is compared with,
//     and names the unit's Compose services; it holds no secret.
//
// The Compose file, env files, fragments and staging copies that earlier
// versions kept in the directory are removed after the first such apply.
func (a *ComposeDesiredStateApplier) applyInMemory(ctx context.Context, req DesiredStateApplyRequest, unitPlan *domain.DesiredDeploymentUnitPlan) (*DesiredStateApplyResult, error) {
	composeDir, err := filepath.Abs(a.runtime.projectDir)
	if err != nil {
		return nil, fmt.Errorf("compose desired-state apply: resolve compose dir: %w", err)
	}
	baseline, err := LoadRenderMetadata(composeDir)
	if err != nil {
		return nil, fmt.Errorf("compose desired-state apply: %w", err)
	}

	rendered, err := a.renderer.RenderDeploymentUnitPlan(ctx, req.EnvironmentPlan.EnvironmentID.String(), unitPlan)
	if err != nil {
		return nil, fmt.Errorf("compose desired-state apply: render failed: %w", err)
	}
	serviceSecrets := make(map[string]map[string]string, len(req.ServiceSecrets)+1)
	for serviceKey, values := range req.ServiceSecrets {
		serviceSecrets[serviceKey] = values
	}
	if _, ok := serviceSecrets[req.TargetService.StableServiceKey]; !ok {
		serviceSecrets[req.TargetService.StableServiceKey] = req.Secrets
	}
	if err := resolveComposeEnvMaterial(rendered, unitPlan, serviceSecrets); err != nil {
		return nil, fmt.Errorf("compose desired-state apply: resolve env material: %w", err)
	}

	apply := composeApply{
		WorkingDir:  composeDir,
		ComposeYAML: rendered.ComposeYAML,
		EnvMaterial: rendered.EnvMaterial,
		UnitKey:     unitPlan.DeploymentUnitKey,
		PullPolicy:  req.PullPolicy,
	}
	if _, err := composeProject(ctx, apply); err != nil {
		return nil, fmt.Errorf("compose desired-state apply: validation failed: %w", err)
	}

	serviceKeys := composeUnitServiceKeys(unitPlan)
	result := &DesiredStateApplyResult{
		Renderer:            "compose",
		ExecutionMode:       ExecutionModeSDK,
		DesiredHash:         req.TargetService.DesiredHash,
		EnvironmentRevision: unitPlan.RevisionHash,
		ResourceNames:       serviceKeys,
	}
	if req.DryRun {
		result.Warnings = []string{"dry-run: rendered and validated but not applied"}
		return result, nil
	}

	checker := a.fragmentEligibilityFn
	if checker == nil {
		checker = CheckFragmentEligibility
	}
	unit := &domain.DesiredEnvironmentPlan{EnvironmentID: req.EnvironmentPlan.EnvironmentID, Services: unitPlan.Services}
	if scope := checker(unit, req.TargetService, baseline); scope.Eligible {
		apply.Service = composeServiceName(*req.TargetService)
	} else {
		apply.Dropped = droppedComposeServices(baseline, unitPlan)
		a.logger.Info("compose desired-state apply: applying the whole unit",
			zap.String("reason", scope.Reason), zap.String("reason_code", string(scope.ReasonCode)),
			zap.Strings("dropped", apply.Dropped))
	}
	if err := a.sdk.applyRendered(ctx, apply, true); err != nil {
		return nil, fmt.Errorf("compose desired-state apply: %w", err)
	}

	if err := recordComposeApply(composeDir, &rendered.Metadata); err != nil {
		return nil, fmt.Errorf("compose desired-state apply: the unit is up, but its record was not written: %w", err)
	}
	if err := removeRenderedFiles(composeDir, baseline); err != nil {
		a.logger.Warn("compose desired-state apply: files of earlier versions not removed", zap.String("compose_dir", composeDir), zap.Error(err))
	}

	a.logger.Info("compose desired-state apply: completed",
		zap.String("compose_dir", composeDir),
		zap.String("revision_hash", req.EnvironmentPlan.RevisionHash),
		zap.String("service", apply.Service),
		zap.Int("services_in_unit", len(serviceKeys)),
	)
	result.ObservationHints = &ObservationHints{}
	return result, nil
}

// droppedComposeServices names the Compose services the unit's last apply
// declared and this plan no longer does.
func droppedComposeServices(baseline *RenderMetadata, unitPlan *domain.DesiredDeploymentUnitPlan) []string {
	if baseline == nil {
		return nil
	}
	current := make(map[string]struct{}, len(unitPlan.Services))
	for _, svc := range unitPlan.Services {
		current[svc.StableServiceKey] = struct{}{}
	}
	var dropped []string
	for _, key := range baseline.ServiceKeys {
		if _, ok := current[key]; ok {
			continue
		}
		// A service's container is named after its key; its Compose service
		// has another name only when it was adopted from a Compose project.
		dropped = append(dropped, composeServiceForTarget(baseline.ComposeServices, key))
	}
	return dropped
}

// recordComposeApply replaces the unit's record with metadata, atomically.
func recordComposeApply(composeDir string, metadata *RenderMetadata) error {
	body, err := metadata.MetadataJSON()
	if err != nil {
		return fmt.Errorf("encode record: %w", err)
	}
	marker := filepath.Join(composeDir, bahiaMarkerDir)
	if err := os.MkdirAll(marker, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", marker, err)
	}
	pending, err := os.CreateTemp(marker, bahiaRenderStateFile+".*")
	if err != nil {
		return fmt.Errorf("create record: %w", err)
	}
	_, err = pending.Write(body)
	err = errors.Join(err, pending.Chmod(0o644), pending.Close())
	if err == nil {
		err = os.Rename(pending.Name(), filepath.Join(marker, bahiaRenderStateFile))
	}
	if err != nil {
		return errors.Join(fmt.Errorf("write record: %w", err), os.Remove(pending.Name()))
	}
	return nil
}

// removeRenderedFiles removes what earlier versions rendered into a unit's
// directory: the env files (which hold secrets), the fragments, the staging
// copies, and the Compose file. The Compose file goes only when it is
// byte for byte the one the last record describes, so a file someone else
// put there is never touched.
func removeRenderedFiles(composeDir string, baseline *RenderMetadata) error {
	var failed error
	for _, dir := range []string{bahiaEnvDir, bahiaFragmentsDir, bahiaStagingDir} {
		failed = errors.Join(failed, os.RemoveAll(filepath.Join(composeDir, bahiaMarkerDir, dir)))
	}
	if baseline == nil || baseline.ContentHash == "" {
		return failed
	}
	composeFile := filepath.Join(composeDir, composeFileName)
	body, err := os.ReadFile(composeFile)
	if errors.Is(err, os.ErrNotExist) {
		return failed
	}
	if err != nil {
		return errors.Join(failed, err)
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(body)) == baseline.ContentHash {
		failed = errors.Join(failed, os.Remove(composeFile))
	}
	return failed
}
