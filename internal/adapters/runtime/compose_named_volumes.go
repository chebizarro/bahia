package runtime

import (
	"context"
	"fmt"
	"sort"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/errdefs"
	"go.uber.org/zap"
)

// ensureNamedVolumes creates the volumes the project uses under their own
// names and that do not exist yet. The renderer declares such a volume
// external, so Compose neither creates nor removes it: one that exists (an
// adopted container's data) is used as it is, and one made here for a new
// service outlives every apply of its unit.
func (e *SDKComposeExecutor) ensureNamedVolumes(ctx context.Context, project *types.Project, unitKey string) error {
	names := make([]string, 0, len(project.Volumes))
	for _, declared := range project.Volumes {
		if bool(declared.External) {
			names = append(names, declared.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return fmt.Errorf("compose apply: docker client: %w", err)
	}
	for _, name := range names {
		_, err := docker.VolumeInspect(ctx, name)
		if err == nil {
			continue
		}
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("compose apply: inspect volume %q: %w", name, err)
		}
		if _, err := docker.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: map[string]string{deploymentUnitKeyLabel: unitKey}}); err != nil {
			return fmt.Errorf("compose apply: create volume %q: %w", name, err)
		}
		e.logger.Info("compose apply: created a named volume", zap.String("project", project.Name), zap.String("volume", name))
	}
	return nil
}
