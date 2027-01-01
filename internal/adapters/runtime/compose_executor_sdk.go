package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/flags"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/go-connections/tlsconfig"
	"go.uber.org/zap"
)

// SDKComposeExecutor executes Compose in-process through the embedded Docker
// Compose v5 Go SDK (github.com/docker/compose/v5). All operations talk to the
// Docker-compatible Engine API directly — no docker compose CLI shell-out.
//
// A unit Bahia applies is rendered and handed to the SDK in memory
// (applyRendered, compose_inmemory.go); no Compose file is kept for it. The
// operations below serve that and the projects that are kept in Compose files:
//
//   - applyRendered       a rendered unit, whole or one service, from memory
//   - Ps                  ≙ docker compose ps --format json <svc>
//   - RemoveService       ≙ docker compose rm -s -f <svc>
//   - DeployService       ≙ docker compose pull <svc>; docker compose up -d --force-recreate --no-deps <svc>
//   - LoadProjectFiles / ApplyProject   an explicit set of Compose files (the edge deployer)
//
// The SDK returns rich Go errors instead of process stdout/stderr, so the
// stdout/stderr return values are always empty strings.
type SDKComposeExecutor struct {
	runtime *ComposeRuntime
	logger  *zap.Logger

	mu        sync.Mutex
	svc       api.Compose
	dockerCli command.Cli

	// newService overrides SDK service construction in tests.
	newService func() (api.Compose, error)
	// ownContainerID overrides, in tests, how this process finds the
	// container it runs in.
	ownContainerID func() string
}

// NewSDKComposeExecutor creates a Compose executor backed by the embedded
// Compose v5 SDK, bound to the runtime's Docker endpoint.
func NewSDKComposeExecutor(rt *ComposeRuntime, logger *zap.Logger) *SDKComposeExecutor {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &SDKComposeExecutor{runtime: rt, logger: logger}
}

func (e *SDKComposeExecutor) ExecutionMode() RuntimeExecutionMode {
	return ExecutionModeSDK
}

// service lazily constructs (and caches) the SDK compose service so that
// executor construction never dials or depends on the Docker environment.
func (e *SDKComposeExecutor) service() (api.Compose, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.svc != nil {
		return e.svc, nil
	}
	build := e.newService
	if build == nil {
		build = e.buildService
	}
	svc, err := build()
	if err != nil {
		return nil, err
	}
	e.svc = svc
	return svc, nil
}

// sdkClientTLSConfig returns the TLS options for a runtime's endpoint.
// This is the single source of truth for TLS policy — used by the embedded
// Compose SDK path (via sdkClientOptions) and the Engine API inspection path
// (via getDockerClient).
func sdkClientTLSConfig(rt *ComposeRuntime) *tlsconfig.Options {
	if rt == nil || !dockerEndpointUsesTLS(rt.endpoint) {
		return nil
	}
	return &tlsconfig.Options{
		CAFile:             strings.TrimSpace(rt.endpoint.CACertFile),
		CertFile:           strings.TrimSpace(rt.endpoint.ClientCertFile),
		KeyFile:            strings.TrimSpace(rt.endpoint.ClientKeyFile),
		InsecureSkipVerify: rt.endpoint.InsecureSkipVerify,
	}
}

// newDockerCommandCli creates and initialises a Docker CLI from the runtime's
// endpoint configuration.
func newDockerCommandCli(rt *ComposeRuntime) (command.Cli, error) {
	dockerCli, err := command.NewDockerCli(command.WithCombinedStreams(io.Discard))
	if err != nil {
		return nil, fmt.Errorf("new docker cli: %w", err)
	}
	if err := dockerCli.Initialize(sdkClientOptions(rt)); err != nil {
		return nil, fmt.Errorf("initialize docker cli: %w", err)
	}
	return dockerCli, nil
}

// buildService wires a docker CLI client from the runtime's endpoint
// configuration (host + TLS material) and constructs the SDK service.
// Progress output is discarded; failures surface as Go errors.
func (e *SDKComposeExecutor) buildService() (api.Compose, error) {
	if e.runtime == nil {
		return nil, fmt.Errorf("compose sdk executor runtime is nil")
	}
	dockerCli, err := newDockerCommandCli(e.runtime)
	if err != nil {
		return nil, fmt.Errorf("compose sdk: %w", err)
	}
	svc, err := compose.NewComposeService(dockerCli)
	if err != nil {
		if apiClient := dockerCli.Client(); apiClient != nil {
			_ = apiClient.Close()
		}
		return nil, fmt.Errorf("compose sdk: new compose service: %w", err)
	}
	e.dockerCli = dockerCli
	return svc, nil
}

// sdkClientOptions maps the runtime's endpoint configuration (Docker host +
// TLS material) onto docker CLI client options. Unlike the CLI compatibility
// path, certificate files are consumed at their configured paths — no
// DOCKER_CERT_PATH naming convention applies.
func sdkClientOptions(rt *ComposeRuntime) *flags.ClientOptions {
	opts := flags.NewClientOptions()
	if rt == nil {
		return opts
	}
	if host := strings.TrimSpace(rt.dockerHost); host != "" {
		opts.Hosts = []string{host}
	}
	endpoint := rt.endpoint
	tlsOpts := sdkClientTLSConfig(rt)
	if tlsOpts != nil {
		opts.TLS = true
		opts.TLSVerify = !endpoint.InsecureSkipVerify
		opts.TLSOptions = tlsOpts
	}
	return opts
}

// Close releases the cached docker client connection, if any. Safe to call
// multiple times and before first use.
func (e *SDKComposeExecutor) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.svc = nil
	if e.dockerCli == nil {
		return nil
	}
	var err error
	if apiClient := e.dockerCli.Client(); apiClient != nil {
		err = apiClient.Close()
	}
	e.dockerCli = nil
	return err
}

// loadProject loads and validates a Compose project through the SDK. Offline
// mode is always set: Bahia renders its own project files and must never
// resolve remote (OCI) includes during apply.
func (e *SDKComposeExecutor) loadProject(ctx context.Context, workingDir string, configPaths []string) (*types.Project, error) {
	return e.loadProjectWithEnv(ctx, workingDir, configPaths, nil)
}

func (e *SDKComposeExecutor) loadProjectWithEnv(ctx context.Context, workingDir string, configPaths []string, env []string) (*types.Project, error) {
	svc, err := e.service()
	if err != nil {
		return nil, err
	}
	opts := api.ProjectLoadOptions{
		WorkingDir:  workingDir,
		ConfigPaths: configPaths,
		Offline:     true,
	}
	if len(env) > 0 {
		opts.ProjectOptionsFns = []cli.ProjectOptionsFn{cli.WithEnv(env)}
	}
	return svc.LoadProject(ctx, opts)
}

// LoadProjectFiles resolves an explicit host Compose file set without applying it.
// Passing explicit paths avoids discovery of stale deploy overrides.
func (e *SDKComposeExecutor) LoadProjectFiles(ctx context.Context, configPaths ...string) (*types.Project, error) {
	if len(configPaths) == 0 || strings.TrimSpace(configPaths[0]) == "" {
		return nil, fmt.Errorf("compose sdk: base config path is required")
	}
	return e.loadProject(ctx, filepath.Dir(configPaths[0]), configPaths)
}

// ApplyProject converges only the requested services and their dependencies.
// The project is already resolved and may have been mutated in memory; no
// Compose files are read during this operation.
func (e *SDKComposeExecutor) ApplyProject(ctx context.Context, project *types.Project, services ...string) error {
	if project == nil || strings.TrimSpace(project.Name) == "" || len(services) == 0 {
		return fmt.Errorf("compose sdk: resolved project and services are required")
	}
	for _, name := range services {
		if _, ok := project.Services[name]; !ok {
			return fmt.Errorf("compose sdk: missing service %q", name)
		}
	}
	selected, err := project.WithSelectedServices(services, types.IncludeDependencies)
	if err != nil {
		return fmt.Errorf("compose sdk: select services: %w", err)
	}
	svc, err := e.service()
	if err != nil {
		return fmt.Errorf("compose sdk: %w", err)
	}
	start := startOnly(selected)
	start.Wait, start.Services = true, services
	if err := composeApplies.apply(func() error {
		return svc.Up(ctx, selected, api.UpOptions{
			Create: api.CreateOptions{Services: services, QuietPull: true, IgnoreOrphans: true},
			Start:  start,
		})
	}); err != nil {
		return fmt.Errorf("compose sdk: up with wait: %w", err)
	}
	return nil
}

// Ps uses the same project discovery and endpoint as SDK apply.
func (e *SDKComposeExecutor) Ps(ctx context.Context, composeDir, serviceName string) ([]composePSEntry, error) {
	svc, err := e.service()
	if err != nil {
		return nil, fmt.Errorf("compose sdk ps: %w", err)
	}
	projectName, _, err := e.projectServices(ctx, composeDir)
	if err != nil {
		return nil, fmt.Errorf("compose sdk ps: %w", err)
	}
	containers, err := svc.Ps(ctx, projectName, api.PsOptions{Services: []string{serviceName}})
	if err != nil {
		return nil, fmt.Errorf("compose sdk ps: %w", err)
	}
	entries := make([]composePSEntry, 0, len(containers))
	for _, container := range containers {
		if container.Service != serviceName {
			continue
		}
		entries = append(entries, composePSEntry{ID: container.ID, Service: container.Service, Image: container.Image, State: string(container.State), Status: container.Status, Health: string(container.Health)})
	}
	return entries, nil
}

// ComposeSDKUnsupportedOptionError identifies a legacy deploy option which
// SDK mode cannot faithfully apply. Operators must remove it or select CLI mode.
type ComposeSDKUnsupportedOptionError struct{ Option string }

func (e *ComposeSDKUnsupportedOptionError) Error() string {
	return fmt.Sprintf("compose sdk deploy does not support option %s; remove it or configure execution_mode: cli", e.Option)
}

func unsupportedSDKDeployOption(opts DeployOptions) string {
	switch {
	case len(opts.Labels) != 0:
		return "labels"
	case len(opts.Ports) != 0:
		return "ports"
	case len(opts.Volumes) != 0:
		return "volumes"
	case opts.Restart != "":
		return "restart"
	case len(opts.Command) != 0:
		return "command"
	case len(opts.Entrypoint) != 0:
		return "entrypoint"
	case opts.WorkingDir != "":
		return "working_dir"
	case opts.NetworkMode != "":
		return "network_mode"
	case opts.PullAlways:
		return "pull_always"
	default:
		return ""
	}
}

// DeployService mirrors legacy pull followed by forced service-scoped up.
func (e *SDKComposeExecutor) DeployService(ctx context.Context, composeDir, serviceName, image string, opts DeployOptions) error {
	if option := unsupportedSDKDeployOption(opts); option != "" {
		return &ComposeSDKUnsupportedOptionError{Option: option}
	}
	serviceName, err := validateComposeServiceName(serviceName)
	if err != nil {
		return err
	}
	var env []string
	for key, value := range opts.Environment {
		env = append(env, key+"="+value)
	}
	if image = strings.TrimSpace(image); image != "" {
		env = append(env, composeImageEnvKey(serviceName)+"="+image)
	}
	svc, err := e.service()
	if err != nil {
		return fmt.Errorf("compose sdk deploy: %w", err)
	}
	project, err := e.loadProjectWithEnv(ctx, composeDir, nil, append(os.Environ(), env...))
	if err != nil {
		return fmt.Errorf("compose sdk deploy: load project: %w", err)
	}
	project, err = project.WithSelectedServices([]string{serviceName}, types.IgnoreDependencies)
	if err != nil {
		return fmt.Errorf("compose sdk deploy: select service %q: %w", serviceName, err)
	}
	if err := svc.Pull(ctx, project, api.PullOptions{}); err != nil {
		e.logger.Warn("compose sdk pull failed, continuing", zap.Error(err))
	}
	if err := composeApplies.apply(func() error {
		return svc.Up(ctx, project, api.UpOptions{Create: api.CreateOptions{
			Services: []string{serviceName}, Recreate: api.RecreateForce, IgnoreOrphans: true,
		}, Start: startOnly(project)})
	}); err != nil {
		return fmt.Errorf("compose sdk up: %w", err)
	}
	return nil
}

// projectServices returns the name of the project in composeDir and its
// Compose services, each with its container name ("" when Compose names it).
// For a unit Bahia applies, both come from the record of the unit's last apply
// (render-state.json): Bahia keeps no Compose file for it. A project Bahia has
// not applied is read from its own Compose files.
func (e *SDKComposeExecutor) projectServices(ctx context.Context, composeDir string) (string, map[string]string, error) {
	record, err := LoadRenderMetadata(composeDir)
	if err != nil {
		return "", nil, err
	}
	if record != nil && record.ProjectName != "" && len(record.ComposeServices) > 0 {
		return record.ProjectName, record.ComposeServices, nil
	}
	project, err := e.loadProject(ctx, composeDir, nil)
	if err != nil {
		return "", nil, fmt.Errorf("load project: %w", err)
	}
	services := make(map[string]string, len(project.Services))
	for name, service := range project.Services {
		services[name] = service.ContainerName
	}
	return project.Name, services, nil
}

// composeServiceForTarget returns the project service a target name means: a
// service of that name, or else the one service whose container_name it is.
// An adopted container keeps its own name while Bahia recreates it under the
// Compose service name it was adopted with ("bahia-web" in service "web").
// Looked up by the container's name alone such a service was never found, so
// it was recorded as stopped and drifted while it ran.
func composeServiceForTarget(services map[string]string, target string) string {
	if _, ok := services[target]; ok {
		return target
	}
	match := ""
	for name, containerName := range services {
		if containerName != target {
			continue
		}
		if match != "" {
			return target
		}
		match = name
	}
	if match == "" {
		return target
	}
	return match
}

// RemoveService mirrors compose rm -s -f for one configured service.
func (e *SDKComposeExecutor) RemoveService(ctx context.Context, composeDir, serviceName string) error {
	serviceName, err := validateComposeServiceName(serviceName)
	if err != nil {
		return err
	}
	svc, err := e.service()
	if err != nil {
		return fmt.Errorf("compose sdk rm: %w", err)
	}
	projectName, services, err := e.projectServices(ctx, composeDir)
	if err != nil {
		return fmt.Errorf("compose sdk rm: %w", err)
	}
	if _, ok := services[serviceName]; !ok {
		return fmt.Errorf("compose sdk rm: service %q is not in project %q", serviceName, projectName)
	}
	if err := composeApplies.apply(func() error {
		return svc.Remove(ctx, projectName, api.RemoveOptions{Stop: true, Force: true, Services: []string{serviceName}})
	}); err != nil {
		return fmt.Errorf("compose sdk rm: %w", err)
	}
	return nil
}

// startOnly scopes the start phase of an up to the project being applied.
// Without it Compose rebuilds "the project" from every container that carries
// the project's name and starts them all: in a project Bahia took one service
// of, each apply would start the stopped containers of the other services.
func startOnly(project *types.Project) api.StartOptions {
	return api.StartOptions{Project: project}
}

// applyComposePullPolicy sets the pull policy on every service, mirroring how
// the upstream CLI maps `--pull <policy>` onto the loaded project. An empty
// (normalized) policy leaves the project untouched, matching CLI behaviour of
// omitting the flag.
func applyComposePullPolicy(project *types.Project, normalizedPolicy string) {
	if project == nil || normalizedPolicy == "" {
		return
	}
	for name, svc := range project.Services {
		svc.PullPolicy = normalizedPolicy
		project.Services[name] = svc
	}
}
