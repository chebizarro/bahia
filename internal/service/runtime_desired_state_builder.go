package service

import (
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

// DesiredStateBuilder constructs a canonical DesiredServiceSpec from
// service, environment, artifact, runtime config, and resolved secrets.
// It is the single point of truth for building desired service state.
type DesiredStateBuilder struct{}

// NewDesiredStateBuilder creates a new DesiredStateBuilder.
func NewDesiredStateBuilder() *DesiredStateBuilder {
	return &DesiredStateBuilder{}
}

// BuildInput groups all inputs needed to construct a DesiredServiceSpec.
type BuildInput struct {
	Service        *domain.Service
	Environment    *domain.Environment
	Artifact       *domain.Artifact
	RuntimeConfig  *domain.ServiceRuntimeConfig
	DeploymentUnit *domain.DeploymentUnit
	PublicRoute    *domain.DesiredPublicRoutePlan
	// Secrets are decrypted secret name→value pairs resolved for this
	// service+environment. The builder will separate them into SecretRefs
	// and will NEVER include plaintext values in the returned spec.
	Secrets []domain.ServiceSecret
}

// Build constructs a canonical DesiredServiceSpec from the provided inputs.
// Secret plaintext is never included in the returned spec — only safe
// DesiredSecretRef entries with redacted placeholders.
func (b *DesiredStateBuilder) Build(input BuildInput) (*domain.DesiredServiceSpec, error) {
	if input.Service == nil {
		return nil, fmt.Errorf("service is required")
	}
	if input.Environment == nil {
		return nil, fmt.Errorf("environment is required")
	}
	if input.Artifact == nil {
		return nil, fmt.Errorf("artifact is required")
	}

	// Resolve stable service key from RuntimeTargetName, normalized for
	// Compose/Docker names.
	stableKey := domain.NormalizeServiceKeyWithSuffix(
		input.Service.RuntimeTargetName(),
		input.Service.ID,
	)

	// Build image reference from artifact.
	imageRef := imageRefForArtifact(input.Artifact)

	// Resolve process fields from the persisted managed definition, falling
	// back to adopted workload metadata only for legacy adopted services.
	var (
		command        []string
		entrypoint     []string
		workDir        string
		restart        string
		networkMode    string
		pullPolicy     string
		ports          []string
		volumes        []string
		extraHosts     []string
		labels         map[string]string
		envLiterals    map[string]string
		user           string
		stopGrace      string
		healthcheck    *domain.HealthcheckConfig
		resourceLimits *domain.RuntimeResourceLimits
		readOnlyRootFS bool
		tmpfs          []string
	)

	managed := managedConfig(input.RuntimeConfig)
	adopted := adoptedConfig(input.RuntimeConfig)
	if managed != nil {
		managed = domain.NormalizeManagedRuntimeConfig(managed)
		if err := domain.ValidateManagedRuntimeConfig(managed); err != nil {
			return nil, fmt.Errorf("invalid managed runtime configuration: %w", err)
		}
		if err := domain.ValidateImageDigest(input.Artifact.ImageDigest); err != nil {
			return nil, fmt.Errorf("managed artifact must use an immutable digest: %w", err)
		}
		command = copySlice(managed.Command)
		restart = managed.RestartPolicy
		pullPolicy = managed.PullPolicy
		ports = copySlice(managed.Ports)
		volumes = copySlice(managed.Volumes)
		extraHosts = copySlice(managed.ExtraHosts)
		readOnlyRootFS = managed.ReadOnlyRootFS
		tmpfs = copySlice(managed.Tmpfs)
		envLiterals = copyStringMap(managed.Environment)
		healthcheck = desiredHealthcheck(managed.Healthcheck)
		if managed.ResourceLimits != nil {
			limits := *managed.ResourceLimits
			resourceLimits = &limits
		}
	} else if adopted != nil {
		command = copySlice(adopted.Command)
		entrypoint = copySlice(adopted.Entrypoint)
		workDir = adopted.WorkingDir
		user = adopted.User
		stopGrace = adopted.StopGracePeriod
		healthcheck = adopted.Healthcheck
		restart = adopted.Restart
		networkMode = adopted.NetworkMode
		ports = copySlice(adopted.Ports)
		volumes = copySlice(adopted.Volumes)
		labels = adopted.ContainerLabels()
		envLiterals = copyStringMap(adopted.Environment)
	}
	if labels == nil {
		labels = make(map[string]string)
	}
	if envLiterals == nil {
		envLiterals = make(map[string]string)
	}

	// Split env into literals vs secret refs. Secret names that exist
	// in the environment map are removed from literals.
	secretNames := make(map[string]bool, len(input.Secrets))
	if managed != nil {
		for _, ref := range managed.SecretRefs {
			secretNames[ref.EnvVar] = true
		}
	} else {
		for _, s := range input.Secrets {
			if s.Name != "" {
				secretNames[s.Name] = true
			}
		}
	}

	// Remove secret-backed keys from literals.
	for k := range envLiterals {
		if secretNames[k] {
			delete(envLiterals, k)
		}
	}

	// Build secret refs — never include plaintext. Managed services select an
	// explicit subset by opaque ID; adopted services retain the legacy all-effective behavior.
	secretRefs := make([]domain.DesiredSecretRef, 0, len(input.Secrets))
	if managed != nil {
		secretsByID := make(map[uuid.UUID]domain.ServiceSecret, len(input.Secrets))
		for _, secret := range input.Secrets {
			secretsByID[secret.ID] = secret
		}
		for _, ref := range managed.SecretRefs {
			secret, ok := secretsByID[ref.SecretID]
			if !ok || secret.Name == "" {
				return nil, fmt.Errorf("managed secret reference for %q is not effective for this service and environment", ref.EnvVar)
			}
			secretRefs = append(secretRefs, domain.DesiredSecretRef{
				EnvVar:        ref.EnvVar,
				Name:          secret.Name,
				SecretID:      secret.ID,
				RedactedValue: domain.RedactedPlaceholder(ref.EnvVar),
			})
		}
	} else {
		for _, s := range input.Secrets {
			if s.Name == "" {
				continue
			}
			secretRefs = append(secretRefs, domain.DesiredSecretRef{
				EnvVar:        s.Name,
				Name:          s.Name,
				SecretID:      s.ID,
				RedactedValue: domain.RedactedPlaceholder(s.Name),
			})
		}
	}
	// Sort secret refs for deterministic output.
	sort.Slice(secretRefs, func(i, j int) bool {
		return secretRefs[i].EnvVar < secretRefs[j].EnvVar
	})

	unitID, unitKey, unitRuntimeType := desiredUnitIdentity(input)

	// Inject Bahia labels — these are always present for managed services.
	labels["bahia.managed"] = "true"
	labels["bahia.service_id"] = input.Service.ID.String()
	labels["bahia.environment_id"] = input.Environment.ID.String()
	labels["bahia.deployment_unit_key"] = unitKey
	if unitID != nil {
		labels["bahia.deployment_unit_id"] = unitID.String()
	}
	labels["bahia.artifact_id"] = input.Artifact.ID.String()
	// bahia.desired_hash is set after hash computation below.

	// Sort ports and volumes for deterministic hashing.
	sort.Strings(ports)
	sort.Strings(volumes)
	sort.Strings(extraHosts)

	spec := &domain.DesiredServiceSpec{
		SchemaVersion:     domain.DesiredStateSchemaVersion,
		ServiceID:         input.Service.ID,
		EnvironmentID:     input.Environment.ID,
		DeploymentUnitID:  unitID,
		DeploymentUnitKey: unitKey,
		UnitRuntimeType:   unitRuntimeType,
		ArtifactID:        input.Artifact.ID,
		StableServiceKey:  stableKey,
		ImageRef:          imageRef,
		Command:           command,
		Entrypoint:        entrypoint,
		WorkDir:           workDir,
		User:              user,
		StopGracePeriod:   stopGrace,
		Env:               envLiterals,
		SecretRefs:        secretRefs,
		Ports:             ports,
		Volumes:           volumes,
		ExtraHosts:        extraHosts,
		Labels:            labels,
		Healthcheck:       healthcheck,
		ResourceLimits:    resourceLimits,
		ReadOnlyRootFS:    readOnlyRootFS,
		Tmpfs:             tmpfs,
		RestartPolicy:     restart,
		PullPolicy:        pullPolicy,
		NetworkMode:       networkMode,
		PublicRoute:       input.PublicRoute,
	}
	if spec.PublicRoute != nil {
		if err := domain.ValidateDesiredPublicRoute(spec.PublicRoute); err != nil {
			return nil, fmt.Errorf("invalid public route: %w", err)
		}
		if spec.PublicRoute.ServiceID != spec.ServiceID || spec.PublicRoute.EnvironmentID != spec.EnvironmentID || spec.DeploymentUnitID == nil || spec.PublicRoute.DeploymentUnitID != *spec.DeploymentUnitID {
			return nil, fmt.Errorf("public route identity does not match desired service identity")
		}
	}

	// Build renderer extensions based on runtime type.
	buildRendererExtensions(spec, input.Service, adopted, input.DeploymentUnit)

	// Compute desired hash from canonical fields.
	spec.ComputeDesiredHash()

	// Set the hash label now that we have it.
	spec.Labels["bahia.desired_hash"] = spec.DesiredHash

	return spec, nil
}

func desiredUnitIdentity(input BuildInput) (*uuid.UUID, string, domain.RuntimeType) {
	unitKey := domain.DefaultDeploymentUnitKey
	runtimeType := input.Service.RuntimeType
	var unitID *uuid.UUID
	if input.DeploymentUnit != nil {
		if input.DeploymentUnit.ID != uuid.Nil {
			id := input.DeploymentUnit.ID
			unitID = &id
		}
		if input.DeploymentUnit.Key != "" {
			unitKey = input.DeploymentUnit.Key
		}
		if input.DeploymentUnit.RuntimeType != "" {
			runtimeType = input.DeploymentUnit.RuntimeType
		}
	}
	return unitID, unitKey, runtimeType
}

// buildRendererExtensions populates the renderer extension for the service's
// runtime type. A service adopted from a Compose project and placed in a
// Compose unit is rendered by Compose whatever its own runtime type says, so
// it also gets the Compose extension.
func buildRendererExtensions(spec *domain.DesiredServiceSpec, svc *domain.Service, adopted *domain.AdoptedRuntimeConfig, unit *domain.DeploymentUnit) {
	switch svc.RuntimeType {
	case domain.RuntimeTypeCompose:
		spec.ComposeExtension = adoptedComposeExtension(adopted)

	case domain.RuntimeTypeDocker:
		ext := &domain.DockerExtension{}
		if adopted != nil {
			ext.ContainerName = strings.TrimSpace(adopted.TargetName)
		}
		spec.DockerExtension = ext

	case domain.RuntimeTypePodman:
		spec.PodmanExtension = &domain.PodmanExtension{}

	case domain.RuntimeTypeK8s:
		spec.KubernetesExtension = domain.KubernetesExtensionFromDeploymentUnit(unit)
	}

	inComposeUnit := unit != nil && unit.RuntimeType == domain.RuntimeTypeCompose
	if spec.ComposeExtension == nil && inComposeUnit && adopted != nil && adopted.Compose != nil {
		spec.ComposeExtension = adoptedComposeExtension(adopted)
	}
}

// adoptedComposeExtension names the Compose project an adopted workload came
// from and the service it was there. Rendered under those two names, an apply
// recreates the adopted container in place; under any other service name
// Compose would try to create a second container. Without Compose metadata
// the extension is empty.
func adoptedComposeExtension(adopted *domain.AdoptedRuntimeConfig) *domain.ComposeExtension {
	ext := &domain.ComposeExtension{}
	if adopted != nil && adopted.Compose != nil {
		ext.ProjectName = adopted.Compose.ProjectName
		ext.ServiceName = adopted.Compose.ServiceName
	}
	return ext
}

func managedConfig(cfg *domain.ServiceRuntimeConfig) *domain.ManagedRuntimeConfig {
	if cfg == nil {
		return nil
	}
	return cfg.Managed
}

func desiredHealthcheck(input *domain.ManagedHTTPHealthcheck) *domain.HealthcheckConfig {
	if input == nil {
		return nil
	}
	return &domain.HealthcheckConfig{
		// Use the IPv4 loopback literal. Minimal container images commonly map
		// localhost to ::1 first, while applications may intentionally bind only
		// 0.0.0.0; that combination produces a false unhealthy result even though
		// the service is listening and reachable over IPv4.
		Test:        []string{"CMD", "wget", "-q", "--spider", fmt.Sprintf("http://127.0.0.1:%d%s", input.Port, input.Path)},
		Protocol:    input.Protocol,
		Method:      input.Method,
		Path:        input.Path,
		Port:        input.Port,
		Interval:    input.Interval,
		Timeout:     input.Timeout,
		Retries:     input.Retries,
		StartPeriod: input.StartPeriod,
	}
}

// adoptedConfig safely extracts the AdoptedRuntimeConfig, returning nil if absent.
func adoptedConfig(cfg *domain.ServiceRuntimeConfig) *domain.AdoptedRuntimeConfig {
	if cfg == nil {
		return nil
	}
	return cfg.Adopted
}

// copySlice returns a shallow copy of a string slice (nil-safe).
func copySlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// SecretValueMap builds a name→plaintext map from decrypted secrets.
// This is a convenience for runtime adapters that need resolved values
// in memory during apply. The map should NEVER be persisted.
func SecretValueMap(secrets []domain.ServiceSecret, decrypt func([]byte, domain.EncryptionMethod) (string, error)) (map[string]string, error) {
	if len(secrets) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(secrets))
	for _, s := range secrets {
		if s.Name == "" {
			continue
		}
		val, err := decrypt(s.EncryptedValue, s.EncryptionMethod)
		if err != nil {
			return nil, fmt.Errorf("decrypting secret %q: %w", s.Name, err)
		}
		m[s.Name] = val
	}
	return m, nil
}

// ValidateSpec performs safety checks on a built spec:
// - Ensures no plaintext secrets leaked into the spec
// - Ensures required Bahia labels are present
// - Ensures desired hash is computed
func ValidateSpec(spec *domain.DesiredServiceSpec) error {
	if spec == nil {
		return fmt.Errorf("spec is nil")
	}
	if spec.ContainsPlaintextSecret() {
		return fmt.Errorf("spec contains plaintext secret values — this is a safety violation")
	}
	if spec.DesiredHash == "" {
		return fmt.Errorf("spec has no desired hash")
	}

	requiredLabels := []string{
		"bahia.managed",
		"bahia.service_id",
		"bahia.environment_id",
		"bahia.deployment_unit_key",
		"bahia.artifact_id",
		"bahia.desired_hash",
	}
	for _, label := range requiredLabels {
		if v, ok := spec.Labels[label]; !ok || v == "" {
			return fmt.Errorf("required Bahia label %q is missing or empty", label)
		}
	}

	if spec.Labels["bahia.managed"] != "true" {
		return fmt.Errorf("bahia.managed label must be \"true\"")
	}

	// Verify IDs in labels match spec fields.
	if spec.Labels["bahia.service_id"] != spec.ServiceID.String() {
		return fmt.Errorf("bahia.service_id label does not match spec ServiceID")
	}
	if spec.Labels["bahia.environment_id"] != spec.EnvironmentID.String() {
		return fmt.Errorf("bahia.environment_id label does not match spec EnvironmentID")
	}
	if spec.Labels["bahia.deployment_unit_key"] != spec.DeploymentUnitKey {
		return fmt.Errorf("bahia.deployment_unit_key label does not match spec DeploymentUnitKey")
	}
	if spec.DeploymentUnitID != nil && spec.Labels["bahia.deployment_unit_id"] != spec.DeploymentUnitID.String() {
		return fmt.Errorf("bahia.deployment_unit_id label does not match spec DeploymentUnitID")
	}
	if spec.Labels["bahia.artifact_id"] != spec.ArtifactID.String() {
		return fmt.Errorf("bahia.artifact_id label does not match spec ArtifactID")
	}
	if spec.Labels["bahia.desired_hash"] != spec.DesiredHash {
		return fmt.Errorf("bahia.desired_hash label does not match spec DesiredHash")
	}

	return nil
}
