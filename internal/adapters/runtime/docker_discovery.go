package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// DockerDiscoveryTarget identifies a Docker host to scan for adoptable containers.
type DockerDiscoveryTarget struct {
	Name            string
	DockerHost      string
	EndpointRef     string
	Endpoint        config.RuntimeEndpointConfig
	EnvironmentName string
}

// DockerDiscoveryResult contains discovery output for one target host.
type DockerDiscoveryResult struct {
	Target     DockerDiscoveryTarget
	Containers []DiscoveredContainer
	Error      string
}

// DiscoveredContainer is a normalized view of a Docker container suitable for adoption preview/import.
type DiscoveredContainer struct {
	TargetName      string
	EnvironmentName string
	ContainerID     string
	ContainerName   string
	EndpointRef     string
	ImageRef        string
	ImageRepo       string
	ImageTag        string
	ImageDigest     string
	SourceRuntime   string
	Labels          map[string]string
	Environment     map[string]string
	Ports           []string
	Volumes         []string
	Restart         string
	Command         []string
	Entrypoint      []string
	WorkingDir      string
	User            string
	Healthcheck     *domain.HealthcheckConfig
	StopGracePeriod string
	NetworkMode     string
	Compose         *domain.ComposeMetadata
	HealthStatus    domain.HealthStatus
	Warnings        []string
	Adoptable       bool
}

// DockerDiscovery scans a Docker host for containers.
type DockerDiscovery struct {
	observer *DockerObserver
	logger   *zap.Logger
}

// NewDockerDiscovery creates a Docker discovery client using the same host handling as DockerObserver.
func NewDockerDiscovery(dockerHost string, logger *zap.Logger) *DockerDiscovery {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &DockerDiscovery{observer: NewDockerObserver(dockerHost, logger), logger: logger}
}

// NewDockerDiscoveryWithEndpoint creates a discovery client using managed endpoint transport settings.
func NewDockerDiscoveryWithEndpoint(endpoint config.RuntimeEndpointConfig, logger *zap.Logger) (*DockerDiscovery, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	observer, err := NewDockerObserverWithEndpoint(endpoint, logger)
	if err != nil {
		return nil, err
	}
	return &DockerDiscovery{observer: observer, logger: logger}, nil
}

// DiscoverDockerTargets scans targets concurrently with bounded host-level parallelism and preserves input order.
func DiscoverDockerTargets(ctx context.Context, targets []DockerDiscoveryTarget, logger *zap.Logger) ([]DockerDiscoveryResult, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	results := make([]DockerDiscoveryResult, len(targets))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup

	for i, target := range targets {
		i, target := i, target
		results[i].Target = target
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i].Error = ctx.Err().Error()
				return
			}

			discovery, err := dockerDiscoveryForTarget(target, logger)
			if err != nil {
				results[i].Error = err.Error()
				return
			}
			containers, err := discovery.Discover(ctx, target)
			if err != nil {
				results[i].Error = err.Error()
				return
			}
			results[i].Containers = containers
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}
	markDuplicateDiscoveredTargets(results)
	return results, nil
}

func dockerDiscoveryForTarget(target DockerDiscoveryTarget, logger *zap.Logger) (*DockerDiscovery, error) {
	if !target.Endpoint.Empty() {
		return NewDockerDiscoveryWithEndpoint(target.Endpoint, logger)
	}
	return NewDockerDiscovery(target.DockerHost, logger), nil
}

// Discover scans all containers on a Docker host and normalizes inspect data.
func (d *DockerDiscovery) Discover(ctx context.Context, target DockerDiscoveryTarget) ([]DiscoveredContainer, error) {
	containers, err := d.observer.listAllContainers(ctx)
	if err != nil {
		return nil, err
	}

	discovered := make([]DiscoveredContainer, 0, len(containers))
	for _, container := range containers {
		inspected, err := d.inspectContainer(ctx, container.ID)
		if err != nil {
			d.logger.Warn("failed to inspect docker container", zap.String("container_id", container.ID), zap.Error(err))
			continue
		}
		image, err := d.inspectImage(ctx, inspected.Image)
		if err != nil {
			d.logger.Debug("failed to inspect docker image", zap.String("image", inspected.Image), zap.Error(err))
		}
		discovered = append(discovered, normalizeDiscoveredContainer(target, inspected, image))
	}
	return discovered, nil
}

func (d *DockerDiscovery) inspectContainer(ctx context.Context, containerID string) (*dockerContainerInspect, error) {
	requestURL := fmt.Sprintf("%s/v1.44/containers/%s/json", d.observer.host, url.PathEscape(containerID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.observer.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			return
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker container inspect returned %d", resp.StatusCode)
	}
	var inspected dockerContainerInspect
	if err := json.NewDecoder(resp.Body).Decode(&inspected); err != nil {
		return nil, err
	}
	return &inspected, nil
}

func (d *DockerDiscovery) inspectImage(ctx context.Context, imageRef string) (*dockerImageInspect, error) {
	if imageRef == "" {
		return nil, nil
	}
	requestURL := fmt.Sprintf("%s/v1.44/images/%s/json", d.observer.host, url.PathEscape(imageRef))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.observer.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			return
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker image inspect returned %d", resp.StatusCode)
	}
	var inspected dockerImageInspect
	if err := json.NewDecoder(resp.Body).Decode(&inspected); err != nil {
		return nil, err
	}
	return &inspected, nil
}

type dockerContainerInspect struct {
	ID              string                       `json:"Id"`
	Name            string                       `json:"Name"`
	Image           string                       `json:"Image"`
	RestartCount    int                          `json:"RestartCount"`
	Config          dockerContainerConfig        `json:"Config"`
	State           dockerContainerState         `json:"State"`
	HostConfig      dockerContainerHostConfig    `json:"HostConfig"`
	Mounts          []dockerContainerMount       `json:"Mounts"`
	NetworkSettings dockerContainerNetworkConfig `json:"NetworkSettings"`
}

type dockerContainerConfig struct {
	Image      string            `json:"Image"`
	Env        []string          `json:"Env"`
	Labels     map[string]string `json:"Labels"`
	Cmd        []string          `json:"Cmd"`
	Entrypoint []string          `json:"Entrypoint"`
	WorkingDir string            `json:"WorkingDir"`
	User       string            `json:"User"`
	// StopTimeout is in seconds; nil when the container takes Docker's default.
	StopTimeout *int `json:"StopTimeout"`
	// Healthcheck durations are nanoseconds, as Docker reports them.
	Healthcheck *struct {
		Test        []string      `json:"Test"`
		Interval    time.Duration `json:"Interval"`
		Timeout     time.Duration `json:"Timeout"`
		StartPeriod time.Duration `json:"StartPeriod"`
		Retries     int           `json:"Retries"`
	} `json:"Healthcheck"`
}

// discoveredHealthcheck returns the container's health check in the form the
// desired state carries, or nil when it has none or has it disabled.
func discoveredHealthcheck(config dockerContainerConfig) *domain.HealthcheckConfig {
	check := config.Healthcheck
	if check == nil || len(check.Test) == 0 || check.Test[0] == "NONE" {
		return nil
	}
	duration := func(d time.Duration) string {
		if d <= 0 {
			return ""
		}
		return d.String()
	}
	return &domain.HealthcheckConfig{
		Test:        append([]string(nil), check.Test...),
		Interval:    duration(check.Interval),
		Timeout:     duration(check.Timeout),
		StartPeriod: duration(check.StartPeriod),
		Retries:     check.Retries,
	}
}

// discoveredStopGracePeriod returns the container's own stop timeout as a
// duration, or "" when it takes Docker's default.
func discoveredStopGracePeriod(config dockerContainerConfig) string {
	if config.StopTimeout == nil || *config.StopTimeout <= 0 {
		return ""
	}
	return (time.Duration(*config.StopTimeout) * time.Second).String()
}

type dockerContainerState struct {
	Status     string                     `json:"Status"`
	OOMKilled  bool                       `json:"OOMKilled"`
	Restarting bool                       `json:"Restarting"`
	Dead       bool                       `json:"Dead"`
	ExitCode   int                        `json:"ExitCode"`
	Error      string                     `json:"Error"`
	StartedAt  string                     `json:"StartedAt"`
	FinishedAt string                     `json:"FinishedAt"`
	Health     *dockerContainerHealthInfo `json:"Health"`
}

type dockerContainerHealthInfo struct {
	Status string `json:"Status"`
}

type dockerContainerHostConfig struct {
	Binds         []string                   `json:"Binds"`
	NetworkMode   string                     `json:"NetworkMode"`
	RestartPolicy dockerContainerRestartRule `json:"RestartPolicy"`
}

type dockerContainerRestartRule struct {
	Name string `json:"Name"`
}

type dockerContainerMount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Mode        string `json:"Mode"`
	RW          bool   `json:"RW"`
}

type dockerContainerNetworkConfig struct {
	Ports    map[string][]dockerPortPublish       `json:"Ports"`
	Networks map[string]dockerContainerAttachment `json:"Networks"`
}

type dockerPortPublish struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type dockerContainerAttachment struct {
	Aliases []string `json:"Aliases"`
}

func normalizeDiscoveredContainer(target DockerDiscoveryTarget, inspected *dockerContainerInspect, image *dockerImageInspect) DiscoveredContainer {
	labels := copyStringMap(inspected.Config.Labels)
	containerName := strings.TrimPrefix(inspected.Name, "/")
	imageRef := inspected.Config.Image
	imageRepo, imageTag, imageDigest := parseDockerImageReference(imageRef)
	if image != nil {
		if repo, digest := bestRepoDigest(imageRepo, image.RepoDigests); digest != "" {
			imageRepo = repo
			imageDigest = digest
		} else if imageDigest == "" {
			imageDigest = extractDigest(image.ID)
		}
	}
	if imageRepo == "" && imageRef != "" {
		imageRepo = imageRef
	}

	sourceRuntime := "docker"
	compose := composeMetadataFromLabels(labels)
	if compose != nil {
		sourceRuntime = "compose"
	}

	discovered := DiscoveredContainer{
		TargetName:      containerName,
		EnvironmentName: target.EnvironmentName,
		ContainerID:     inspected.ID,
		ContainerName:   containerName,
		EndpointRef:     target.EndpointRef,
		ImageRef:        imageRef,
		ImageRepo:       imageRepo,
		ImageTag:        imageTag,
		ImageDigest:     imageDigest,
		SourceRuntime:   sourceRuntime,
		Labels:          labels,
		Environment:     envListToMap(inspected.Config.Env),
		Ports:           normalizeDiscoveredPorts(inspected.NetworkSettings.Ports),
		Volumes:         normalizeDiscoveredVolumes(inspected.HostConfig.Binds, inspected.Mounts),
		Restart:         inspected.HostConfig.RestartPolicy.Name,
		Command:         append([]string(nil), inspected.Config.Cmd...),
		Entrypoint:      append([]string(nil), inspected.Config.Entrypoint...),
		WorkingDir:      inspected.Config.WorkingDir,
		User:            inspected.Config.User,
		Healthcheck:     discoveredHealthcheck(inspected.Config),
		StopGracePeriod: discoveredStopGracePeriod(inspected.Config),
		NetworkMode:     inspected.HostConfig.NetworkMode,
		Compose:         compose,
		HealthStatus:    mapDockerInspectHealth(inspected.State),
		Adoptable:       true,
	}
	discovered.Warnings = adoptionWarnings(discovered, inspected)
	if len(discovered.Warnings) > 0 {
		discovered.Adoptable = false
	}
	return discovered
}

func parseDockerImageReference(ref string) (repo, tag, digest string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", ""
	}
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		repo = ref[:at]
		digest = ref[at+1:]
		return repo, tag, digest
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:], ""
	}
	return ref, "", ""
}

func bestRepoDigest(preferredRepo string, repoDigests []string) (string, string) {
	for _, repoDigest := range repoDigests {
		repo, digest := splitRepoDigest(repoDigest)
		if digest == "" {
			continue
		}
		if preferredRepo == "" || repo == preferredRepo {
			return repo, digest
		}
	}
	if len(repoDigests) == 0 {
		return "", ""
	}
	return splitRepoDigest(repoDigests[0])
}

func envListToMap(env []string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			continue
		}
		out[key] = value
	}
	return out
}

func normalizeDiscoveredPorts(ports map[string][]dockerPortPublish) []string {
	if len(ports) == 0 {
		return nil
	}
	out := make([]string, 0, len(ports))
	keys := make([]string, 0, len(ports))
	for containerPort := range ports {
		keys = append(keys, containerPort)
	}
	sort.Strings(keys)
	for _, containerPort := range keys {
		published := ports[containerPort]
		if len(published) == 0 {
			continue
		}
		portNumber, proto, _ := strings.Cut(containerPort, "/")
		seen := map[string]struct{}{}
		for _, binding := range published {
			if binding.HostPort == "" {
				continue
			}
			mapped := binding.HostPort + ":" + portNumber
			hostIP := strings.TrimSpace(binding.HostIP)
			if hostIP != "" && hostIP != "0.0.0.0" && hostIP != "::" {
				mapped = net.JoinHostPort(strings.Trim(hostIP, "[]"), mapped)
			}
			if proto != "" && proto != "tcp" {
				mapped += "/" + proto
			}
			if _, ok := seen[mapped]; ok {
				continue
			}
			seen[mapped] = struct{}{}
			out = append(out, mapped)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeDiscoveredVolumes lists every mount of an inspected container as
// "source:destination[:mode]". HostConfig.Binds holds only the mounts declared
// in the short form; one declared in the long form (Compose `type: bind`,
// `docker run --mount`) appears in Mounts alone, so each mount whose
// destination no bind covers is added.
func normalizeDiscoveredVolumes(binds []string, mounts []dockerContainerMount) []string {
	out := cleanDockerBinds(binds)
	covered := make(map[string]bool, len(out))
	for _, bind := range out {
		if parts := strings.Split(bind, ":"); len(parts) >= 2 {
			covered[path.Clean(parts[1])] = true
		}
	}
	for _, mount := range mounts {
		if mount.Destination == "" || covered[path.Clean(mount.Destination)] {
			continue
		}
		source := mount.Source
		if mount.Type == "volume" || source == "" {
			source = mount.Name
		}
		if source == "" {
			continue
		}
		volume := source + ":" + mount.Destination
		if !mount.RW {
			volume += ":ro"
		} else if mount.Mode != "" {
			volume += ":" + mount.Mode
		}
		covered[path.Clean(mount.Destination)] = true
		out = append(out, volume)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func composeMetadataFromLabels(labels map[string]string) *domain.ComposeMetadata {
	if labels["com.docker.compose.project"] == "" {
		return nil
	}
	metadata := &domain.ComposeMetadata{
		ProjectName: labels["com.docker.compose.project"],
		ServiceName: labels["com.docker.compose.service"],
		WorkingDir:  labels["com.docker.compose.project.working_dir"],
	}
	if rawFiles := labels["com.docker.compose.project.config_files"]; rawFiles != "" {
		metadata.ConfigFiles = strings.Split(rawFiles, ",")
	}
	return metadata
}

func mapDockerInspectHealth(state dockerContainerState) domain.HealthStatus {
	if state.Health != nil && state.Health.Status != "" {
		switch strings.ToLower(state.Health.Status) {
		case "healthy":
			return domain.HealthStatusHealthy
		case "unhealthy":
			return domain.HealthStatusUnhealthy
		case "starting":
			return domain.HealthStatusStarting
		}
	}
	return mapDockerState(state.Status)
}

func adoptionWarnings(discovered DiscoveredContainer, inspected *dockerContainerInspect) []string {
	var warnings []string
	if discovered.TargetName == "" {
		warnings = append(warnings, "missing target container name")
	}
	if discovered.ImageRef == "" || discovered.ImageRepo == "" {
		warnings = append(warnings, "no usable image reference")
	}
	userNetworks := userDefinedNetworks(inspected.NetworkSettings.Networks)
	if len(userNetworks) > 1 {
		warnings = append(warnings, "multiple user-defined networks are not supported")
	}
	if hasUnsupportedNetworkAliases(inspected.NetworkSettings.Networks, discovered.ContainerName, discovered.Labels) {
		warnings = append(warnings, "network aliases cannot be represented in deploy options")
	}
	warnings = append(warnings, unsupportedPortWarnings(inspected.NetworkSettings.Ports)...)
	warnings = append(warnings, unsupportedMountWarnings(inspected.Mounts)...)
	return warnings
}

func userDefinedNetworks(networks map[string]dockerContainerAttachment) []string {
	out := make([]string, 0, len(networks))
	for name := range networks {
		switch name {
		case "", "bridge", "host", "none":
			continue
		default:
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func hasUnsupportedNetworkAliases(networks map[string]dockerContainerAttachment, containerName string, labels map[string]string) bool {
	allowed := map[string]struct{}{}
	if containerName != "" {
		allowed[containerName] = struct{}{}
	}
	if serviceName := labels["com.docker.compose.service"]; serviceName != "" {
		allowed[serviceName] = struct{}{}
	}
	for _, attachment := range networks {
		for _, alias := range attachment.Aliases {
			if alias == "" {
				continue
			}
			if _, ok := allowed[alias]; ok {
				continue
			}
			if len(alias) == 12 && isHexAlias(alias) {
				continue
			}
			return true
		}
	}
	return false
}

func isHexAlias(alias string) bool {
	for _, ch := range alias {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func uniquePublishedBindings(published []dockerPortPublish) []dockerPortPublish {
	if len(published) <= 1 {
		return published
	}
	out := make([]dockerPortPublish, 0, len(published))
	seen := map[string]struct{}{}
	for _, binding := range published {
		key := strings.TrimSpace(binding.HostIP) + "|" + strings.TrimSpace(binding.HostPort)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, binding)
	}
	return out
}

func hasUnsupportedMultipleBindings(published []dockerPortPublish) bool {
	if len(published) <= 1 {
		return false
	}
	if len(published) == 2 {
		ports := map[string]struct{}{}
		ipv4 := false
		ipv6 := false
		for _, binding := range published {
			ports[strings.TrimSpace(binding.HostPort)] = struct{}{}
			switch strings.TrimSpace(binding.HostIP) {
			case "0.0.0.0", "":
				ipv4 = true
			case "::":
				ipv6 = true
			}
		}
		if len(ports) == 1 && ipv4 && ipv6 {
			return false
		}
	}
	return true
}

func unsupportedPortWarnings(ports map[string][]dockerPortPublish) []string {
	var warnings []string
	keys := make([]string, 0, len(ports))
	for containerPort := range ports {
		keys = append(keys, containerPort)
	}
	sort.Strings(keys)
	for _, containerPort := range keys {
		published := ports[containerPort]
		uniqueBindings := uniquePublishedBindings(published)
		if hasUnsupportedMultipleBindings(uniqueBindings) {
			warnings = append(warnings, "multiple host bindings for port "+containerPort+" are not supported")
		}
	}
	return warnings
}

func unsupportedMountWarnings(mounts []dockerContainerMount) []string {
	var warnings []string
	for _, mount := range mounts {
		switch mount.Type {
		case "", "bind", "volume":
			continue
		default:
			warnings = append(warnings, "unsupported mount type "+mount.Type)
		}
	}
	return warnings
}

func markDuplicateDiscoveredTargets(results []DockerDiscoveryResult) {
	counts := map[string]int{}
	for _, result := range results {
		for _, container := range result.Containers {
			key := result.Target.Name + "/" + container.TargetName
			counts[key]++
		}
	}
	for ri := range results {
		for ci := range results[ri].Containers {
			key := results[ri].Target.Name + "/" + results[ri].Containers[ci].TargetName
			if counts[key] > 1 {
				results[ri].Containers[ci].Warnings = append(results[ri].Containers[ci].Warnings, "duplicate target selection within request")
				results[ri].Containers[ci].Adoptable = false
			}
		}
	}
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
