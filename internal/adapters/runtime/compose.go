package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/go-connections/tlsconfig"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// ComposeRuntime implements Runtime using Docker Compose. Compose operations
// execute either through the Compose CLI compatibility path
// (execution_mode: cli) or in-process through the embedded Compose v5 Go SDK
// (execution_mode: sdk).
type ComposeRuntime struct {
	projectDir      string // working directory with docker-compose.yml
	dockerHost      string // optional DOCKER_HOST override for compose commands
	dockerTLSEnv    []string
	endpoint        config.RuntimeEndpointConfig // server-managed endpoint (TLS material for the SDK path)
	ownershipConfig ComposeOwnershipConfig
	binary          string               // "docker-compose" or "docker compose"
	executionMode   RuntimeExecutionMode // cli (default) or sdk
	logger          *zap.Logger

	mu           sync.Mutex
	dockerClient *dockerclient.Client
	sdkExecutor  *SDKComposeExecutor
}

// ExecutionMode reports how this runtime executes mutating Compose
// operations. Empty defaults to CLI compatibility mode.
func (r *ComposeRuntime) ExecutionMode() RuntimeExecutionMode {
	if r.executionMode == "" {
		return ExecutionModeCLI
	}
	return r.executionMode
}

// NewComposeRuntime creates a new Docker Compose runtime.
// projectDir is the directory containing the docker-compose.yml file.
func NewComposeRuntime(projectDir string, logger *zap.Logger) *ComposeRuntime {
	return NewComposeRuntimeWithDockerHost(projectDir, "", logger)
}

// NewComposeRuntimeWithDockerHost creates a new Docker Compose runtime bound to an optional Docker host.
func NewComposeRuntimeWithDockerHost(projectDir, dockerHost string, logger *zap.Logger) *ComposeRuntime {
	binary := detectComposeBinary()
	return &ComposeRuntime{
		projectDir: projectDir,
		dockerHost: dockerHost,
		binary:     binary,
		logger:     logger,
	}
}

// NewComposeRuntimeWithEndpoint creates a Docker Compose runtime bound to a
// server-managed Docker endpoint, including CLI TLS environment wiring.
func NewComposeRuntimeWithEndpoint(projectDir string, endpoint config.RuntimeEndpointConfig, logger *zap.Logger) (*ComposeRuntime, error) {
	return newComposeRuntimeWithEndpointForMode(projectDir, endpoint, ExecutionModeCLI, logger)
}

// newComposeRuntimeWithEndpointForMode creates a Compose runtime whose TLS
// wiring matches the execution mode. The CLI path requires the Docker CLI
// DOCKER_CERT_PATH convention (ca.pem/cert.pem/key.pem in one directory); the
// SDK path consumes the endpoint's certificate file paths directly, so only
// coherence of the TLS material is validated.
func newComposeRuntimeWithEndpointForMode(projectDir string, endpoint config.RuntimeEndpointConfig, mode RuntimeExecutionMode, logger *zap.Logger) (*ComposeRuntime, error) {
	r := &ComposeRuntime{projectDir: projectDir, dockerHost: strings.TrimSpace(endpoint.DockerHost), endpoint: endpoint, executionMode: mode, logger: logger}
	if mode == ExecutionModeSDK {
		if err := validateEndpointTLSMaterial(endpoint); err != nil {
			return nil, err
		}
		return r, nil
	}
	r.binary = detectComposeBinary()
	tlsEnv, err := composeDockerTLSEnv(endpoint)
	if err != nil {
		return nil, err
	}
	r.dockerTLSEnv = tlsEnv
	return r, nil
}

// validateEndpointTLSMaterial checks TLS endpoint configuration coherence for
// the SDK execution path without imposing the DOCKER_CERT_PATH naming and
// shared-directory restrictions required by the CLI path.
func validateEndpointTLSMaterial(endpoint config.RuntimeEndpointConfig) error {
	if !dockerEndpointUsesTLS(endpoint) {
		return nil
	}
	certFile := strings.TrimSpace(endpoint.ClientCertFile)
	keyFile := strings.TrimSpace(endpoint.ClientKeyFile)
	if (certFile == "") != (keyFile == "") {
		return fmt.Errorf("docker endpoint client_cert_file and client_key_file must be configured together")
	}
	for _, file := range []string{strings.TrimSpace(endpoint.CACertFile), certFile, keyFile} {
		if file == "" {
			continue
		}
		if _, err := os.Stat(file); err != nil {
			return fmt.Errorf("checking docker cert file %q: %w", file, err)
		}
	}
	return nil
}

// getDockerClient lazily creates a Docker Engine API client from the
// runtime's endpoint configuration. TLS policy mirrors sdkClientTLSConfig
// — the single source of truth for the SDK executor path.
func (r *ComposeRuntime) getDockerClient() (*dockerclient.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dockerClient != nil {
		return r.dockerClient, nil
	}
	opts := []dockerclient.Opt{dockerclient.WithAPIVersionNegotiation()}
	if host := strings.TrimSpace(r.dockerHost); host != "" {
		opts = append(opts, dockerclient.WithHost(host))
	} else {
		opts = append(opts, dockerclient.FromEnv)
	}
	if tlsOpts := sdkClientTLSConfig(r); tlsOpts != nil {
		if tlsOpts.InsecureSkipVerify {
			tlsCfg, tlsErr := tlsconfig.Client(*tlsOpts)
			if tlsErr != nil {
				return nil, tlsErr
			}
			opts = append(opts, dockerclient.WithHTTPClient(&http.Client{
				Transport: &http.Transport{TLSClientConfig: tlsCfg},
			}))
		} else {
			opts = append(opts, dockerclient.WithTLSClientConfig(
				tlsOpts.CAFile, tlsOpts.CertFile, tlsOpts.KeyFile,
			))
		}
	}
	c, err := dockerclient.NewClientWithOpts(opts...)
	if err != nil {
		return nil, err
	}
	r.dockerClient = c
	return c, nil
}

// Close releases the runtime-owned SDK executor and Docker Engine API client.
func (r *ComposeRuntime) Close() error {
	r.mu.Lock()
	executor := r.sdkExecutor
	r.sdkExecutor = nil
	client := r.dockerClient
	r.dockerClient = nil
	r.mu.Unlock()
	var err error
	if executor != nil {
		err = executor.Close()
	}
	if client != nil {
		err = errors.Join(err, client.Close())
	}
	return err
}

func (r *ComposeRuntime) composeSDK() *SDKComposeExecutor {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sdkExecutor == nil {
		r.sdkExecutor = NewSDKComposeExecutor(r, r.logger)
	}
	return r.sdkExecutor
}

// detectComposeBinary checks if "docker compose" (v2) or "docker-compose" (v1) is available.
func detectComposeBinary() string {
	if _, err := exec.LookPath("docker"); err == nil {
		// Try "docker compose" subcommand (v2).
		cmd := exec.Command("docker", "compose", "version")
		if err := cmd.Run(); err == nil {
			return "docker compose"
		}
	}
	// Fall back to standalone docker-compose.
	return "docker-compose"
}

func (r *ComposeRuntime) Type() domain.RuntimeType {
	return domain.RuntimeTypeCompose
}

// Observe queries service state through the selected Compose transport.
func (r *ComposeRuntime) Observe(ctx context.Context, serviceID, envID uuid.UUID, serviceName string) (*domain.RuntimeObservation, error) {
	serviceName, err := validateComposeServiceName(serviceName)
	if err != nil {
		return nil, err
	}
	serviceName = r.serviceForTarget(ctx, serviceName)
	var entries []composePSEntry
	if r.ExecutionMode() == ExecutionModeSDK {
		entries, err = r.composeSDK().Ps(ctx, r.projectDir, serviceName)
		if err != nil {
			return nil, err
		}
	} else {
		args := r.composeArgs("ps", "--format", "json", "--", serviceName)
		output, stderr, runErr := r.runCommandStdout(ctx, nil, args...)
		if runErr != nil {
			if strings.TrimSpace(stderr) != "" {
				return nil, fmt.Errorf("compose ps: %w: %s", runErr, strings.TrimSpace(stderr))
			}
			return nil, fmt.Errorf("compose ps: %w", runErr)
		}
		entries, err = parseComposePSOutput(output)
		if err != nil {
			if strings.TrimSpace(stderr) != "" {
				return nil, fmt.Errorf("parse compose ps output: %w: %s", err, strings.TrimSpace(stderr))
			}
			return nil, fmt.Errorf("parse compose ps output: %w", err)
		}
	}

	health := domain.HealthStatusStopped
	containerID := ""
	image := ""
	imageDigest := ""
	normalizedHash := ""
	if len(entries) > 0 {
		representative := entries[0]
		for _, entry := range entries {
			if composeEntryHealth(entry) == domain.HealthStatusHealthy {
				representative = entry
				health = domain.HealthStatusHealthy
				break
			}
		}
		if health != domain.HealthStatusHealthy {
			health = composeEntryHealth(representative)
		}
		containerID = representative.ID
		image = representative.Image
		observedRepo, observedDigest, desiredHash := r.resolveObservedComposeImage(ctx, containerID, image)
		if observedRepo != "" {
			image = observedRepo
		}
		imageDigest = observedDigest
		normalizedHash = desiredHash
	}

	return &domain.RuntimeObservation{
		ServiceID:           serviceID,
		EnvironmentID:       envID,
		ObservedImageRepo:   image,
		ObservedImageDigest: imageDigest,
		ObservedContainerID: containerID,
		HealthStatus:        health,
		Source:              "compose",
		NormalizedHash:      normalizedHash,
		ObservedAt:          time.Now().UTC(),
	}, nil
}

func composeEntryHealth(entry composePSEntry) domain.HealthStatus {
	if entry.Health != "" && strings.EqualFold(entry.State, "running") {
		switch strings.ToLower(entry.Health) {
		case "healthy":
			return domain.HealthStatusHealthy
		case "unhealthy":
			return domain.HealthStatusUnhealthy
		case "starting":
			return domain.HealthStatusStarting
		}
	}
	return mapDockerState(entry.State)
}

// ObserveInstance resolves the concrete container ID with compose ps and reuses Docker's exact-container inspect path.
func (r *ComposeRuntime) ObserveInstance(ctx context.Context, key domain.ManagedInstanceKey) (*InstanceObservation, error) {
	containerID, err := r.composeContainerID(ctx, key.RuntimeTargetName)
	if err != nil {
		return nil, err
	}
	if containerID == "" {
		return &InstanceObservation{Key: key, Status: domain.InstanceHealthStatusStopped, ObservedAt: time.Now().UTC()}, nil
	}
	observer, err := r.dockerHealthObserver()
	if err != nil {
		return nil, err
	}
	return observer.observeContainerByID(ctx, key, containerID)
}

// RestartInstance restarts exactly the service resolved by compose ps.
func (r *ComposeRuntime) RestartInstance(ctx context.Context, key domain.ManagedInstanceKey) error {
	serviceName, err := validateComposeServiceName(key.RuntimeTargetName)
	if err != nil {
		return err
	}
	containerID, err := r.composeContainerID(ctx, serviceName)
	if err != nil {
		return err
	}
	if containerID == "" {
		return fmt.Errorf("no compose container found for target %s", serviceName)
	}
	if r.ExecutionMode() == ExecutionModeSDK {
		docker, err := r.getDockerClient()
		if err != nil {
			return err
		}
		// No timeout of our own: the container's stop grace period applies.
		if err := docker.ContainerRestart(ctx, containerID, container.StopOptions{}); err != nil {
			return fmt.Errorf("docker restart: %w", err)
		}
		return nil
	}
	_, stderr, err := r.runCommandStdout(ctx, nil, r.composeArgs("restart", "--", serviceName)...)
	if err != nil {
		return fmt.Errorf("compose restart: %w: %s", err, domain.SanitizeEvidence(stderr))
	}
	return nil
}

// StopInstance stops exactly the service resolved by compose ps.
func (r *ComposeRuntime) StopInstance(ctx context.Context, key domain.ManagedInstanceKey) error {
	serviceName, err := validateComposeServiceName(key.RuntimeTargetName)
	if err != nil {
		return err
	}
	containerID, err := r.composeContainerID(ctx, serviceName)
	if err != nil {
		return err
	}
	if containerID == "" {
		return fmt.Errorf("no compose container found for target %s", serviceName)
	}
	if r.ExecutionMode() == ExecutionModeSDK {
		docker, err := r.getDockerClient()
		if err != nil {
			return err
		}
		// No timeout of our own: the container's stop grace period applies.
		if err := docker.ContainerStop(ctx, containerID, container.StopOptions{}); err != nil {
			return fmt.Errorf("docker stop: %w", err)
		}
		return nil
	}
	_, stderr, err := r.runCommandStdout(ctx, nil, r.composeArgs("stop", "--", serviceName)...)
	if err != nil {
		return fmt.Errorf("compose stop: %w: %s", err, domain.SanitizeEvidence(stderr))
	}
	return nil
}

// serviceForTarget resolves a target name against the project in projectDir
// (see composeServiceForTarget). A project that cannot be loaded leaves the
// name as it is, and the lookup that follows reports the failure.
func (r *ComposeRuntime) serviceForTarget(ctx context.Context, target string) string {
	_, services, err := r.composeSDK().projectServices(ctx, r.projectDir)
	if err != nil {
		return target
	}
	return composeServiceForTarget(services, target)
}

func (r *ComposeRuntime) composeContainerID(ctx context.Context, serviceName string) (string, error) {
	serviceName, err := validateComposeServiceName(serviceName)
	if err != nil {
		return "", err
	}
	serviceName = r.serviceForTarget(ctx, serviceName)
	var entries []composePSEntry
	if r.ExecutionMode() == ExecutionModeSDK {
		entries, err = r.composeSDK().Ps(ctx, r.projectDir, serviceName)
		if err != nil {
			return "", err
		}
	} else {
		args := r.composeArgs("ps", "--format", "json", "--", serviceName)
		stdout, stderr, runErr := r.runCommandStdout(ctx, nil, args...)
		if runErr != nil {
			return "", fmt.Errorf("compose ps: %w: %s", runErr, domain.SanitizeEvidence(stderr))
		}
		entries, err = parseComposePSOutput(stdout)
		if err != nil {
			return "", fmt.Errorf("parse compose ps output: %w", err)
		}
	}
	if len(entries) == 0 {
		return "", nil
	}
	matching := make([]composePSEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Service == serviceName {
			matching = append(matching, entry)
		}
	}
	if len(matching) == 0 {
		return "", fmt.Errorf("compose target %q did not exactly match any returned service", serviceName)
	}
	for _, entry := range matching {
		if strings.EqualFold(entry.State, "running") {
			return strings.TrimSpace(entry.ID), nil
		}
	}
	return strings.TrimSpace(matching[0].ID), nil
}

func validateComposeServiceName(serviceName string) (string, error) {
	serviceName = strings.TrimSpace(serviceName)
	if serviceName == "" || strings.HasPrefix(serviceName, "-") {
		return "", fmt.Errorf("invalid compose service name %q", serviceName)
	}
	return serviceName, nil
}

func (r *ComposeRuntime) dockerHealthObserver() (*DockerObserver, error) {
	logger := r.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	if !r.endpoint.Empty() {
		return NewDockerObserverWithEndpoint(r.endpoint, logger)
	}
	return NewDockerObserver(r.dockerHost, logger), nil
}

// ValidateOwnership checks whether this Compose runtime's project directory
// is Bahia-owned and safe for authoritative writes. It returns nil if owned,
// or a *ComposeOwnershipError with a machine-readable reason code if not.
func (r *ComposeRuntime) ValidateOwnership(cfg ComposeOwnershipConfig) error {
	status := ValidateComposeOwnership(r.projectDir, r.effectiveOwnershipConfig(cfg))
	if status.Owned {
		return nil
	}
	return NewComposeOwnershipError(status)
}

func (r *ComposeRuntime) effectiveOwnershipConfig(override ComposeOwnershipConfig) ComposeOwnershipConfig {
	if override.BahiaOwned != nil {
		return override
	}
	return r.ownershipConfig
}

// Deploy updates a Compose service with a new image and restarts it.
func (r *ComposeRuntime) Deploy(ctx context.Context, serviceName, image string, opts DeployOptions) error {
	// Ownership gate: block all mutating operations if the compose directory
	// is not Bahia-owned. This runs BEFORE any staging, file writes,
	// validation, pull, or up operations.
	if err := r.ValidateOwnership(ComposeOwnershipConfig{}); err != nil {
		return fmt.Errorf("compose deploy blocked: %w", err)
	}
	if r.ExecutionMode() == ExecutionModeSDK {
		return r.composeSDK().DeployService(ctx, r.projectDir, serviceName, image, opts)
	}

	// Set environment variables for the image override.
	envVars := make([]string, 0, len(opts.Environment)+1)
	for k, v := range opts.Environment {
		envVars = append(envVars, k+"="+v)
	}
	if image = strings.TrimSpace(image); image != "" {
		envVars = append(envVars, composeImageEnvKey(serviceName)+"="+image)
	}

	// Pull the new image.
	args := r.composeArgs("pull", serviceName)
	if _, err := r.runCommand(ctx, envVars, args...); err != nil {
		r.logger.Warn("compose pull failed, continuing", zap.Error(err))
	}

	// Recreate the service with the new image.
	args = r.composeArgs("up", "-d", "--force-recreate", "--no-deps", serviceName)
	if _, err := r.runCommand(ctx, envVars, args...); err != nil {
		return fmt.Errorf("compose up: %w", err)
	}

	r.logger.Info("compose service deployed",
		zap.String("service", serviceName),
		zap.String("image", image),
	)
	return nil
}

// Undeploy stops and removes a Compose service.
func (r *ComposeRuntime) Undeploy(ctx context.Context, serviceName string) error {
	if r.ExecutionMode() == ExecutionModeSDK {
		return r.composeSDK().RemoveService(ctx, r.projectDir, serviceName)
	}
	args := r.composeArgs("rm", "-s", "-f", serviceName)
	if _, err := r.runCommand(ctx, nil, args...); err != nil {
		return fmt.Errorf("compose rm: %w", err)
	}
	return nil
}

// StreamLogs streams Compose service logs.
func (r *ComposeRuntime) StreamLogs(ctx context.Context, serviceName string, opts LogOptions) (<-chan LogEntry, error) {
	if r.ExecutionMode() == ExecutionModeSDK {
		containerID, err := r.composeContainerID(ctx, serviceName)
		if err != nil {
			return nil, err
		}
		if containerID == "" {
			return nil, fmt.Errorf("no compose container found for target %s", serviceName)
		}
		observer, err := r.dockerHealthObserver()
		if err != nil {
			return nil, err
		}
		return observer.streamContainerLogs(ctx, containerID, opts)
	}
	logArgs := []string{"logs", "--no-log-prefix"}
	if opts.Follow {
		logArgs = append(logArgs, "-f")
	}
	if opts.Tail > 0 {
		logArgs = append(logArgs, fmt.Sprintf("--tail=%d", opts.Tail))
	} else {
		logArgs = append(logArgs, "--tail=100")
	}
	logArgs = append(logArgs, serviceName)

	args := r.composeArgs(logArgs...)
	cmd := r.buildCommand(ctx, nil, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("getting stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting compose logs: %w", err)
	}

	ch := make(chan LogEntry, 64)
	go func() {
		defer close(ch)
		defer func() {
			if waitErr := cmd.Wait(); waitErr != nil {
				return
			}
		}()

		buf := make([]byte, 8192)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				for _, line := range strings.Split(string(buf[:n]), "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					select {
					case ch <- LogEntry{
						Timestamp: time.Now().UTC(),
						Stream:    "stdout",
						Message:   line,
					}:
					case <-ctx.Done():
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	return ch, nil
}

// composeArgs builds the full command arguments for docker compose.
func (r *ComposeRuntime) composeArgs(subArgs ...string) []string {
	if r.binary == "docker compose" {
		args := []string{"docker", "compose"}
		if r.projectDir != "" {
			args = append(args, "--project-directory", r.projectDir)
		}
		return append(args, subArgs...)
	}
	// docker-compose v1.
	args := []string{r.binary}
	if r.projectDir != "" {
		args = append(args, "--project-directory", r.projectDir)
	}
	return append(args, subArgs...)
}

func (r *ComposeRuntime) buildCommand(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if r.projectDir != "" {
		cmd.Dir = r.projectDir
	}
	cmd.Env = r.commandEnv(extraEnv)
	return cmd
}

func (r *ComposeRuntime) runCommand(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	cmd := r.buildCommand(ctx, extraEnv, args...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func (r *ComposeRuntime) runCommandStdout(ctx context.Context, extraEnv []string, args ...string) (string, string, error) {
	cmd := r.buildCommand(ctx, extraEnv, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (r *ComposeRuntime) resolveObservedComposeImage(ctx context.Context, containerID, image string) (string, string, string) {
	image = strings.TrimSpace(image)
	logger := r.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	if strings.TrimSpace(containerID) != "" {
		if imageID, configuredImage, desiredHash, ok := r.inspectComposeContainerImage(ctx, logger, containerID); ok {
			repo, digest := r.inspectDockerImage(ctx, logger, imageID, firstNonEmptyString(configuredImage, image))
			return repo, digest, desiredHash
		}
	}
	if image == "" {
		return "", "", ""
	}
	if repo, digest := splitRepoDigest(image); digest != "" {
		return repo, digest, ""
	}
	repo, digest := r.inspectDockerImage(ctx, logger, image, image)
	return repo, digest, ""
}

func (r *ComposeRuntime) inspectComposeContainerImage(ctx context.Context, logger *zap.Logger, containerID string) (string, string, string, bool) {
	dockerCli, err := r.getDockerClient()
	if err != nil {
		logger.Debug("docker client not available for container inspect", zap.String("container_id", containerID), zap.Error(err))
		return "", "", "", false
	}
	inspected, err := dockerCli.ContainerInspect(ctx, containerID)
	if err != nil {
		logger.Debug("failed to inspect compose container for image digest", zap.String("container_id", containerID), zap.Error(err))
		return "", "", "", false
	}
	configuredImage := ""
	desiredHash := ""
	if inspected.Config != nil {
		configuredImage = strings.TrimSpace(inspected.Config.Image)
		if inspected.Config.Labels != nil {
			desiredHash = strings.TrimSpace(inspected.Config.Labels["bahia.desired_hash"])
		}
	}
	return strings.TrimSpace(inspected.Image), configuredImage, desiredHash, strings.TrimSpace(inspected.Image) != ""
}

func (r *ComposeRuntime) inspectDockerImage(ctx context.Context, logger *zap.Logger, inspectRef, fallbackRepo string) (string, string) {
	inspectRef = strings.TrimSpace(inspectRef)
	fallbackRepo = strings.TrimSpace(fallbackRepo)
	preferredRepo, _, _ := parseDockerImageReference(fallbackRepo)
	if preferredRepo == "" {
		preferredRepo = fallbackRepo
	}
	if inspectRef == "" {
		return fallbackRepo, digestFromReference(fallbackRepo)
	}
	dockerCli, err := r.getDockerClient()
	if err != nil {
		logger.Debug("docker client not available for image inspect", zap.String("image", inspectRef), zap.Error(err))
		return fallbackRepo, digestFromReference(inspectRef)
	}
	inspected, err := dockerCli.ImageInspect(ctx, inspectRef)
	if err != nil {
		logger.Debug("failed to inspect compose image for digest", zap.String("image", inspectRef), zap.Error(err))
		return fallbackRepo, digestFromReference(inspectRef)
	}
	if repo, digest := bestRepoDigest(preferredRepo, inspected.RepoDigests); digest != "" {
		return repo, digest
	}
	if digest := digestFromReference(inspected.ID); digest != "" {
		return fallbackRepo, digest
	}
	return fallbackRepo, ""
}

func digestFromReference(ref string) string {
	if !strings.Contains(ref, "sha256:") {
		return ""
	}
	return extractDigest(ref)
}

func (r *ComposeRuntime) commandEnv(extraEnv []string) []string {
	env := os.Environ()
	if r.dockerHost != "" {
		env = upsertEnv(env, "DOCKER_HOST="+r.dockerHost)
	}
	for _, entry := range r.dockerTLSEnv {
		env = upsertEnv(env, entry)
	}
	for _, entry := range extraEnv {
		env = upsertEnv(env, entry)
	}
	return env
}

func composeDockerTLSEnv(endpoint config.RuntimeEndpointConfig) ([]string, error) {
	if !dockerEndpointUsesTLS(endpoint) {
		return nil, nil
	}
	env := []string{}
	if endpoint.InsecureSkipVerify {
		env = append(env, "DOCKER_TLS=1")
		env = append(env, "DOCKER_TLS_VERIFY=")
	} else {
		env = append(env, "DOCKER_TLS_VERIFY=1")
	}

	caFile := strings.TrimSpace(endpoint.CACertFile)
	certFile := strings.TrimSpace(endpoint.ClientCertFile)
	keyFile := strings.TrimSpace(endpoint.ClientKeyFile)
	if caFile == "" && certFile == "" && keyFile == "" {
		return env, nil
	}
	if (certFile == "") != (keyFile == "") {
		return nil, fmt.Errorf("docker endpoint client_cert_file and client_key_file must be configured together")
	}
	certDir, err := composeCertDir(caFile, certFile, keyFile)
	if err != nil {
		return nil, err
	}
	env = append(env, "DOCKER_CERT_PATH="+certDir)
	return env, nil
}

func composeCertDir(caFile, certFile, keyFile string) (string, error) {
	var certDir string
	files := map[string]string{
		caFile:   "ca.pem",
		certFile: "cert.pem",
		keyFile:  "key.pem",
	}
	for file, wantBase := range files {
		if file == "" {
			continue
		}
		if filepath.Base(file) != wantBase {
			return "", fmt.Errorf("compose docker TLS requires %s to be named %s for DOCKER_CERT_PATH", file, wantBase)
		}
		dir := filepath.Dir(file)
		if certDir == "" {
			certDir = dir
		} else if certDir != dir {
			return "", fmt.Errorf("compose docker TLS files must share one directory for DOCKER_CERT_PATH")
		}
		if _, err := os.Stat(file); err != nil {
			return "", fmt.Errorf("checking docker cert file %q: %w", file, err)
		}
	}
	return certDir, nil
}

func upsertEnv(env []string, entry string) []string {
	key, _, ok := strings.Cut(entry, "=")
	if !ok || key == "" {
		return env
	}
	filtered := env[:0]
	prefix := key + "="
	for _, existing := range env {
		if !strings.HasPrefix(existing, prefix) {
			filtered = append(filtered, existing)
		}
	}
	return append(filtered, entry)
}

type composePSEntry struct {
	ID      string `json:"ID"`
	Service string `json:"Service"`
	Image   string `json:"Image"`
	State   string `json:"State"`
	Status  string `json:"Status"`
	Health  string `json:"-"`
}

func parseComposePSOutput(output string) ([]composePSEntry, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, nil
	}

	var entries []composePSEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
		return entries, nil
	}

	entries = nil
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry composePSEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func composeImageEnvKey(serviceName string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(serviceName) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	b.WriteString("_IMAGE")
	return b.String()
}

// Compile-time interface checks.
var (
	_ Runtime                   = (*ComposeRuntime)(nil)
	_ HealthObserver            = (*ComposeRuntime)(nil)
	_ ManagedInstanceController = (*ComposeRuntime)(nil)
)
