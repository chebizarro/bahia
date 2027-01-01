package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"go.uber.org/zap"
)

// deploymentUnitKeyLabel marks a container with the deployment unit Bahia
// rendered it for.
const deploymentUnitKeyLabel = "bahia.deployment_unit_key"

// composeApply is one apply of a rendered deployment unit, held in memory:
// everything the Compose SDK needs to converge the unit. Nothing of it is
// written to disk. It is also what a daemon hands the helper that replaces it,
// on the helper's standard input.
type composeApply struct {
	// WorkingDir is the unit's directory: relative bind mounts resolve
	// against it, and Compose labels the unit's containers with it.
	WorkingDir string `json:"working_dir"`
	// ComposeYAML is the rendered project.
	ComposeYAML []byte `json:"compose_yaml"`
	// EnvMaterial is the environment of each service that has secrets, in
	// dotenv form, keyed by stable service key. It holds secret values.
	EnvMaterial map[string]string `json:"env_material,omitempty"`
	// UnitKey is the deployment unit the project was rendered for.
	UnitKey string `json:"unit_key,omitempty"`
	// Service is the one Compose service to bring up, without its
	// dependencies. Empty brings up the whole unit.
	Service string `json:"service,omitempty"`
	// PullPolicy is the Compose pull policy; empty leaves each service's own.
	PullPolicy string `json:"pull_policy,omitempty"`
	// Dropped names the Compose services this unit declared at its last
	// apply and no longer does. Their containers are removed.
	Dropped []string `json:"dropped,omitempty"`
}

// composeProject resolves a rendered unit into the Compose project the SDK
// applies, the in-memory equivalent of loading docker-compose.yml and its env
// files from the unit's directory.
//
// A service with secrets refers, in the rendered project, to an env file under
// .bahia/env. That reference is replaced here by the environment itself, taken
// from EnvMaterial; as with an env file, a variable the service sets itself
// wins. Env files a service names on its own are still read from disk.
func composeProject(ctx context.Context, in composeApply) (*types.Project, error) {
	workingDir, err := filepath.Abs(in.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("compose project: resolve working dir: %w", err)
	}
	project, err := loader.LoadWithContext(ctx, types.ConfigDetails{
		WorkingDir:  workingDir,
		ConfigFiles: []types.ConfigFile{{Filename: "bahia-rendered.yml", Content: in.ComposeYAML}},
		Environment: types.Mapping{},
	}, func(options *loader.Options) {
		options.SkipResolveEnvironment = true
	})
	if err != nil {
		return nil, fmt.Errorf("compose project: %w", err)
	}
	if project.Name == "" {
		return nil, fmt.Errorf("compose project: the rendered project has no name")
	}

	generated := make(map[string]string, len(in.EnvMaterial))
	for key := range in.EnvMaterial {
		generated[filepath.Join(workingDir, bahiaMarkerDir, bahiaEnvDir, key+".env")] = key
	}
	for name, service := range project.Services {
		kept := service.EnvFiles[:0:0]
		for _, file := range service.EnvFiles {
			key, ok := generated[file.Path]
			if !ok {
				if filepath.Dir(file.Path) == filepath.Join(workingDir, bahiaMarkerDir, bahiaEnvDir) {
					return nil, fmt.Errorf("compose project: service %q has no environment material", name)
				}
				kept = append(kept, file)
				continue
			}
			values, err := dotenv.UnmarshalBytesWithLookup([]byte(in.EnvMaterial[key]), nil)
			if err != nil {
				return nil, fmt.Errorf("compose project: environment of service %q: %w", name, err)
			}
			if service.Environment == nil {
				service.Environment = types.MappingWithEquals{}
			}
			for variable, value := range values {
				if _, set := service.Environment[variable]; !set {
					service.Environment[variable] = &value
				}
			}
		}
		service.EnvFiles = kept
		service.CustomLabels = map[string]string{
			api.ProjectLabel:     project.Name,
			api.ServiceLabel:     name,
			api.VersionLabel:     api.ComposeVersion,
			api.WorkingDirLabel:  workingDir,
			api.ConfigFilesLabel: "",
			api.OneoffLabel:      "False",
		}
		project.Services[name] = service
	}
	project.ComposeFiles = nil
	project, err = project.WithServicesEnvironmentResolved(true)
	if err != nil {
		return nil, fmt.Errorf("compose project: resolve environment: %w", err)
	}
	return project.WithoutUnnecessaryResources(), nil
}

// applyRendered converges a rendered unit from memory. With viaHelper, an
// apply that would replace this process's own container runs in a helper
// container instead (see upThroughHelper).
func (e *SDKComposeExecutor) applyRendered(ctx context.Context, in composeApply, viaHelper bool) error {
	svc, err := e.service()
	if err != nil {
		return err
	}
	project, err := composeProject(ctx, in)
	if err != nil {
		return err
	}
	in.PullPolicy = normalizeComposePullPolicy(in.PullPolicy)
	applyComposePullPolicy(project, in.PullPolicy)

	// Containers of the project that this apply does not name are never
	// removed or warned about: other units may share the project's name.
	create := api.CreateOptions{IgnoreOrphans: true, QuietPull: true}
	if in.Service != "" {
		// One service, without its dependencies.
		project, err = project.WithSelectedServices([]string{in.Service}, types.IgnoreDependencies)
		if err != nil {
			return fmt.Errorf("compose apply: select service %q: %w", in.Service, err)
		}
		create.Services = []string{in.Service}
	}

	if err := e.ensureNamedVolumes(ctx, project, in.UnitKey); err != nil {
		return err
	}
	if viaHelper {
		if handled, err := e.upThroughHelper(ctx, svc, project, in); handled {
			return err
		}
	}

	e.logger.Info("compose apply: running up (sdk, in memory)",
		zap.String("working_dir", in.WorkingDir),
		zap.String("project", project.Name),
		zap.String("service", in.Service),
		zap.String("pull_policy", in.PullPolicy),
		zap.Strings("dropped", in.Dropped),
	)
	if err := composeApplies.apply(func() error {
		return svc.Up(ctx, project, api.UpOptions{Create: create, Start: startOnly(project)})
	}); err != nil {
		return fmt.Errorf("compose apply: up: %w", err)
	}
	return e.removeDropped(ctx, project.Name, in)
}

// removeDropped removes the containers of the services a unit no longer
// declares: those that carry the project's name, one of the dropped service
// names and this unit's key. It is what `up --remove-orphans` did, narrowed to
// the unit, so a unit can never remove a container of another unit that shares
// its project name.
func (e *SDKComposeExecutor) removeDropped(ctx context.Context, projectName string, in composeApply) error {
	if len(in.Dropped) == 0 {
		return nil
	}
	if strings.TrimSpace(in.UnitKey) == "" {
		return fmt.Errorf("compose apply: dropped services %v cannot be removed without the unit's key", in.Dropped)
	}
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return fmt.Errorf("compose apply: docker client: %w", err)
	}
	for _, service := range in.Dropped {
		found, err := docker.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
			filters.Arg("label", api.ProjectLabel+"="+projectName),
			filters.Arg("label", api.ServiceLabel+"="+service),
			filters.Arg("label", deploymentUnitKeyLabel+"="+in.UnitKey),
		)})
		if err != nil {
			return fmt.Errorf("compose apply: find containers of dropped service %q: %w", service, err)
		}
		for _, dropped := range found {
			if err := docker.ContainerRemove(ctx, dropped.ID, container.RemoveOptions{Force: true}); err != nil {
				return fmt.Errorf("compose apply: remove container %s of dropped service %q: %w", dropped.ID, service, err)
			}
			e.logger.Info("compose apply: removed the container of a dropped service",
				zap.String("project", projectName), zap.String("service", service), zap.String("container", dropped.ID))
		}
	}
	return nil
}
