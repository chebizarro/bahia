// Package domain defines the core domain types for Bahia.
package domain

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// BuildStatus represents the state of a CI build.
type BuildStatus string

const (
	BuildStatusQueued    BuildStatus = "queued"
	BuildStatusSucceeded BuildStatus = "succeeded"
	BuildStatusFailed    BuildStatus = "failed"
)

// ScanStatus represents the vulnerability scan state of an artifact.
type ScanStatus string

const (
	ScanStatusUnknown ScanStatus = "unknown"
	ScanStatusPending ScanStatus = "pending"
	ScanStatusClean   ScanStatus = "clean"
	ScanStatusWarning ScanStatus = "warning"
	ScanStatusFailed  ScanStatus = "failed"
)

// SourceKind indicates how a deployment intent was initiated.
type SourceKind string

const (
	SourceKindManual         SourceKind = "manual"
	SourceKindAutoPromote    SourceKind = "auto_promote"
	SourceKindRollback       SourceKind = "rollback"
	SourceKindScheduled      SourceKind = "scheduled"
	SourceKindEventTriggered SourceKind = "event_triggered"
)

// ApprovalStatus represents the approval state of a deployment intent.
type ApprovalStatus string

const (
	ApprovalStatusNotRequired ApprovalStatus = "not_required"
	ApprovalStatusPending     ApprovalStatus = "pending"
	ApprovalStatusApproved    ApprovalStatus = "approved"
	ApprovalStatusRejected    ApprovalStatus = "rejected"
)

// DeploymentIntentStatus represents the lifecycle state of a deployment intent.
type DeploymentIntentStatus string

const (
	IntentStatusPending    DeploymentIntentStatus = "pending"
	IntentStatusApproved   DeploymentIntentStatus = "approved"
	IntentStatusRejected   DeploymentIntentStatus = "rejected"
	IntentStatusSuperseded DeploymentIntentStatus = "superseded"
	IntentStatusDeploying  DeploymentIntentStatus = "deploying"
	IntentStatusDeployed   DeploymentIntentStatus = "deployed"
	IntentStatusFailed     DeploymentIntentStatus = "failed"
	IntentStatusRolledBack DeploymentIntentStatus = "rolled_back"
)

// DeploymentRunStatus represents the execution state of a deployment run.
type DeploymentRunStatus string

const (
	RunStatusQueued    DeploymentRunStatus = "queued"
	RunStatusRunning   DeploymentRunStatus = "running"
	RunStatusSucceeded DeploymentRunStatus = "succeeded"
	RunStatusFailed    DeploymentRunStatus = "failed"
	RunStatusCancelled DeploymentRunStatus = "cancelled"
	RunStatusTimeout   DeploymentRunStatus = "timeout"
)

// HealthStatus represents the observed health of a running service.
type HealthStatus string

const (
	HealthStatusUnknown   HealthStatus = "unknown"
	HealthStatusStarting  HealthStatus = "starting"
	HealthStatusHealthy   HealthStatus = "healthy"
	HealthStatusUnhealthy HealthStatus = "unhealthy"
	HealthStatusStopped   HealthStatus = "stopped"
)

// DriftStatus represents whether observed state matches desired state.
type DriftStatus string

const (
	DriftStatusUnknown           DriftStatus = "unknown"
	DriftStatusInSync            DriftStatus = "in_sync"
	DriftStatusDrifted           DriftStatus = "drifted"
	DriftStatusDeploying         DriftStatus = "deploying"
	DriftStatusRemediationNeeded DriftStatus = "remediation_needed"
)

// DeployStrategy is the method used to deploy to an environment.
type DeployStrategy string

const (
	DeployStrategyReplace   DeployStrategy = "replace"
	DeployStrategyBlueGreen DeployStrategy = "blue_green"
	DeployStrategyCanary    DeployStrategy = "canary"
)

// RuntimeType identifies the target runtime.
type RuntimeType string

const (
	RuntimeTypeDocker  RuntimeType = "docker"
	RuntimeTypeCompose RuntimeType = "compose"
	RuntimeTypeK8s     RuntimeType = "kubernetes"
	RuntimeTypePodman  RuntimeType = "podman"
	// RuntimeTypeVMFirecracker targets long-lived Firecracker microVMs
	// (loom canonical mechanism name: vm/firecracker).
	RuntimeTypeVMFirecracker RuntimeType = "vm-firecracker"
	// RuntimeTypeVMQEMU targets persistent QEMU/KVM domains via libvirt
	// (loom canonical mechanism name: vm/qemu-kvm).
	RuntimeTypeVMQEMU RuntimeType = "vm-qemu"
)

// Service represents a deployable application component.
type Service struct {
	ID            uuid.UUID             `json:"id"`
	OrgID         uuid.UUID             `json:"org_id"`
	Name          string                `json:"name"`
	RepoURL       string                `json:"repo_url,omitempty"`
	Repository    *RepositoryRef        `json:"repository,omitempty"`
	ArtifactRepo  string                `json:"artifact_repo"`
	DefaultBranch string                `json:"default_branch"`
	RuntimeType   RuntimeType           `json:"runtime_type"`
	RuntimeConfig *ServiceRuntimeConfig `json:"runtime_config,omitempty"`
	CreatedAt     time.Time             `json:"created_at"`
	UpdatedAt     time.Time             `json:"updated_at"`
}

// RuntimeTargetName returns the concrete runtime target for this service.
func (s *Service) RuntimeTargetName() string {
	if s != nil && s.RuntimeConfig != nil && s.RuntimeConfig.Managed != nil && s.RuntimeConfig.Managed.ServiceName != "" {
		return s.RuntimeConfig.Managed.ServiceName
	}
	if s != nil && s.RuntimeConfig != nil && s.RuntimeConfig.Adopted != nil && s.RuntimeConfig.Adopted.TargetName != "" {
		return s.RuntimeConfig.Adopted.TargetName
	}
	if s == nil {
		return ""
	}
	return s.Name
}

// ServiceRuntimeConfig contains service-scoped runtime settings.
type ServiceRuntimeConfig struct {
	Managed *ManagedRuntimeConfig `json:"managed,omitempty"`
	Adopted *AdoptedRuntimeConfig `json:"adopted,omitempty"`
}

// AdoptedRuntimeConfig captures runtime settings imported from an existing workload.
type AdoptedRuntimeConfig struct {
	TargetName    string            `json:"target_name"`
	ContainerID   string            `json:"container_id,omitempty"`
	ImageDigest   string            `json:"image_digest,omitempty"`
	SourceRuntime string            `json:"source_runtime"`
	HostAlias     string            `json:"host_alias"`
	EndpointRef   string            `json:"endpoint_ref,omitempty"`
	Environment   map[string]string `json:"environment,omitempty"`
	Ports         []string          `json:"ports,omitempty"`
	Volumes       []string          `json:"volumes,omitempty"`
	Restart       string            `json:"restart,omitempty"`
	Command       []string          `json:"command,omitempty"`
	Entrypoint    []string          `json:"entrypoint,omitempty"`
	WorkingDir    string            `json:"working_dir,omitempty"`
	NetworkMode   string            `json:"network_mode,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Compose       *ComposeMetadata  `json:"compose,omitempty"`
	// User and Healthcheck are the adopted container's own. Without them a
	// container Bahia recreates would run as the image's default user and
	// lose the health check its definition gave it.
	User        string             `json:"user,omitempty"`
	Healthcheck *HealthcheckConfig `json:"healthcheck,omitempty"`
	// StopGracePeriod is how long the adopted container is given to stop
	// before it is killed, as a duration such as "45s". Without it a
	// container Bahia recreates gets Docker's ten seconds, and a process that
	// needs longer to close its store is killed in the middle of it.
	StopGracePeriod string `json:"stop_grace_period,omitempty"`
}

// imageLabelPrefix is the namespace of labels that describe an image (OCI
// image spec annotations). A container inherits them from its image.
const imageLabelPrefix = "org.opencontainers.image."

// ContainerLabels returns the labels to set on a container recreated from
// this configuration: the adopted labels without those that describe the
// image the container had when it was adopted. Set on the container they
// would override the labels of every later image, and the container would
// claim, for instance, the revision of a build it no longer runs.
func (a *AdoptedRuntimeConfig) ContainerLabels() map[string]string {
	if a == nil || a.Labels == nil {
		return nil
	}
	labels := make(map[string]string, len(a.Labels))
	for key, value := range a.Labels {
		if !strings.HasPrefix(key, imageLabelPrefix) {
			labels[key] = value
		}
	}
	return labels
}

// ComposeMetadata preserves Docker Compose origin metadata for adopted workloads.
type ComposeMetadata struct {
	ProjectName string   `json:"project_name,omitempty"`
	ServiceName string   `json:"service_name,omitempty"`
	WorkingDir  string   `json:"working_dir,omitempty"`
	ConfigFiles []string `json:"config_files,omitempty"`
}

// AdoptedRuntimeIdentity stores one stable adoption fingerprint for a runtime workload.
type AdoptedRuntimeIdentity struct {
	ID              uuid.UUID        `json:"id"`
	OrgID           uuid.UUID        `json:"org_id"`
	ServiceID       uuid.UUID        `json:"service_id"`
	EnvironmentID   uuid.UUID        `json:"environment_id"`
	FingerprintKind string           `json:"fingerprint_kind"`
	Fingerprint     string           `json:"fingerprint"`
	ContainerID     string           `json:"container_id,omitempty"`
	ImageDigest     string           `json:"image_digest,omitempty"`
	EndpointRef     string           `json:"endpoint_ref,omitempty"`
	HostAlias       string           `json:"host_alias,omitempty"`
	TargetName      string           `json:"target_name,omitempty"`
	Compose         *ComposeMetadata `json:"compose,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

// RepositoryRef captures structured source repository metadata for a service.
type RepositoryRef struct {
	Source         string           `json:"source"`
	RepoCoordinate string           `json:"repo_coordinate,omitempty"`
	CloneURL       string           `json:"clone_url,omitempty"`
	WebURL         string           `json:"web_url,omitempty"`
	RelayURLs      []string         `json:"relay_urls,omitempty"`
	CI             *ServiceCIConfig `json:"ci,omitempty"`
}

// ServiceCIConfig contains CI provider settings for a service repository.
type ServiceCIConfig struct {
	Provider     string `json:"provider"`
	WorkflowPath string `json:"workflow_path,omitempty"`
}

// SecretScopeMode defines the default scope used when resolving environment secrets.
type SecretScopeMode string

const (
	SecretScopeModeService     SecretScopeMode = "service"
	SecretScopeModeEnvironment SecretScopeMode = "environment"
	SecretScopeModeUnit        SecretScopeMode = "unit"
)

// EnvironmentTargeting contains typed environment-level placement defaults.
type EnvironmentTargeting struct {
	DefaultUnitKey       string            `json:"default_unit_key,omitempty"`
	FailureDomainLabels  map[string]string `json:"failure_domain_labels,omitempty"`
	SecretScopeMode      SecretScopeMode   `json:"secret_scope_mode,omitempty"`
	DefaultReconcileMode ReconcileMode     `json:"default_reconcile_mode,omitempty"`
}

// Environment represents a named deployment target.
type Environment struct {
	ID                 uuid.UUID            `json:"id"`
	OrgID              uuid.UUID            `json:"org_id"`
	Name               string               `json:"name"`
	LoomWorkerSelector map[string]any       `json:"loom_worker_selector"`
	RuntimeConfig      map[string]any       `json:"runtime_config"`
	Targeting          EnvironmentTargeting `json:"targeting,omitempty"`
	DeployStrategy     DeployStrategy       `json:"deploy_strategy"`
	Protected          bool                 `json:"protected"`
	CreatedAt          time.Time            `json:"created_at"`
	UpdatedAt          time.Time            `json:"updated_at"`
}

const (
	// CISystemHiveCI is the canonical identifier for signed HiveCI runs.
	CISystemHiveCI = "hive-ci"
	// CISystemHiveCILegacy is accepted only when correlating rows written by the
	// early Arcana browser build flow.
	CISystemHiveCILegacy = "hiveci"
)

// Build represents a CI build execution.
type Build struct {
	ID            uuid.UUID      `json:"id"`
	ServiceID     uuid.UUID      `json:"service_id"`
	GitSHA        string         `json:"git_sha"`
	GitRef        string         `json:"git_ref"`
	CISystem      string         `json:"ci_system"`
	CIRunID       string         `json:"ci_run_id"`
	LoomJobID     string         `json:"loom_job_id,omitempty"`
	Status        BuildStatus    `json:"status"`
	SourceEventID string         `json:"source_event_id,omitempty"`
	StartedAt     *time.Time     `json:"started_at,omitempty"`
	FinishedAt    *time.Time     `json:"finished_at,omitempty"`
	Metadata      map[string]any `json:"metadata"`
	CreatedAt     time.Time      `json:"created_at"`
}

// Artifact represents an immutable OCI image artifact.
type Artifact struct {
	ID                uuid.UUID      `json:"id"`
	BuildID           uuid.UUID      `json:"build_id"`
	ServiceID         uuid.UUID      `json:"service_id"`
	ImageRepo         string         `json:"image_repo"`
	ImageTag          string         `json:"image_tag"`
	ImageDigest       string         `json:"image_digest"`
	ManifestMediaType string         `json:"manifest_media_type,omitempty"`
	SizeBytes         *int64         `json:"size_bytes,omitempty"`
	SBOMURL           string         `json:"sbom_url,omitempty"`
	SignatureRef      string         `json:"signature_ref,omitempty"`
	ScanStatus        ScanStatus     `json:"scan_status"`
	Metadata          map[string]any `json:"metadata"`
	CreatedAt         time.Time      `json:"created_at"`
}

// DeploymentIntent represents a request to deploy an artifact to an environment.
type DeploymentIntent struct {
	ID                  uuid.UUID              `json:"id"`
	ServiceID           uuid.UUID              `json:"service_id"`
	EnvironmentID       uuid.UUID              `json:"environment_id"`
	DeploymentUnitID    *uuid.UUID             `json:"deployment_unit_id,omitempty"`
	ArtifactID          uuid.UUID              `json:"artifact_id,omitempty"`
	RuntimeReleaseID    *uuid.UUID             `json:"runtime_release_id,omitempty"`
	RequestedBy         string                 `json:"requested_by"`
	SourceKind          SourceKind             `json:"source_kind"`
	PriorArtifactDigest string                 `json:"prior_artifact_digest,omitempty"`
	ApprovalStatus      ApprovalStatus         `json:"approval_status"`
	Status              DeploymentIntentStatus `json:"status"`
	SupersedesIntentID  *uuid.UUID             `json:"supersedes_intent_id,omitempty"`
	ApprovalMetadata    map[string]any         `json:"approval_metadata"`
	Metadata            map[string]any         `json:"metadata"`
	DesiredState        *DesiredServiceSpec    `json:"desired_state,omitempty"`
	DesiredHash         string                 `json:"desired_hash,omitempty"`
	CreatedAt           time.Time              `json:"created_at"`
	ApprovedAt          *time.Time             `json:"approved_at,omitempty"`
	UpdatedAt           time.Time              `json:"updated_at"`
}

const RouteOnlyDeploymentRunLoomJobID = "runtime:route-only"

// IsRouteOnlyDeploymentRun reports whether a deployment run uses the durable
// route-only execution sentinel persisted by the workflow coordinator.
func IsRouteOnlyDeploymentRun(run *DeploymentRun) bool {
	return run != nil && strings.TrimSpace(run.LoomJobID) == RouteOnlyDeploymentRunLoomJobID
}

// DeploymentRun represents a concrete deployment execution attempt.
type DeploymentRun struct {
	ID                 uuid.UUID           `json:"id"`
	DeploymentIntentID uuid.UUID           `json:"deployment_intent_id"`
	DeploymentUnitID   *uuid.UUID          `json:"deployment_unit_id,omitempty"`
	LoomJobID          string              `json:"loom_job_id,omitempty"`
	WorkerPubkey       string              `json:"worker_pubkey,omitempty"`
	WorkerName         string              `json:"worker_name,omitempty"`
	Status             DeploymentRunStatus `json:"status"`
	ExitCode           *int                `json:"exit_code,omitempty"`
	StdoutRef          string              `json:"stdout_ref,omitempty"`
	StderrRef          string              `json:"stderr_ref,omitempty"`
	StartedAt          *time.Time          `json:"started_at,omitempty"`
	FinishedAt         *time.Time          `json:"finished_at,omitempty"`
	Metadata           map[string]any      `json:"metadata"`
	ApplyMetadata      map[string]any      `json:"apply_metadata,omitempty"`
	CreatedAt          time.Time           `json:"created_at"`
	UpdatedAt          time.Time           `json:"updated_at"`
}

// RuntimeObservation represents a snapshot of actual runtime state.
type RuntimeObservation struct {
	ID                  uuid.UUID              `json:"id"`
	ServiceID           uuid.UUID              `json:"service_id"`
	EnvironmentID       uuid.UUID              `json:"environment_id"`
	DeploymentUnitID    *uuid.UUID             `json:"deployment_unit_id,omitempty"`
	ObservedImageDigest string                 `json:"observed_image_digest"`
	ObservedImageRepo   string                 `json:"observed_image_repo,omitempty"`
	ObservedContainerID string                 `json:"observed_container_id,omitempty"`
	ObservedHost        string                 `json:"observed_host,omitempty"`
	ObservedVersion     string                 `json:"observed_version,omitempty"`
	HealthStatus        HealthStatus           `json:"health_status"`
	Source              string                 `json:"source"`
	Metadata            map[string]any         `json:"metadata"`
	NormalizedState     *NormalizedObservation `json:"normalized_state,omitempty"`
	NormalizedHash      string                 `json:"normalized_hash,omitempty"`
	ObservedAt          time.Time              `json:"observed_at"`
}

// EnvironmentServiceState is a denormalized view of current desired and observed state.
type EnvironmentServiceState struct {
	ServiceID                    uuid.UUID           `json:"service_id"`
	EnvironmentID                uuid.UUID           `json:"environment_id"`
	DeploymentUnitID             *uuid.UUID          `json:"deployment_unit_id,omitempty"`
	DesiredArtifactID            *uuid.UUID          `json:"desired_artifact_id,omitempty"`
	DesiredIntentID              *uuid.UUID          `json:"desired_intent_id,omitempty"`
	LastSuccessfulRunID          *uuid.UUID          `json:"last_successful_run_id,omitempty"`
	CurrentObservationID         *uuid.UUID          `json:"current_observation_id,omitempty"`
	DriftStatus                  DriftStatus         `json:"drift_status"`
	DesiredRuntimeState          *DesiredServiceSpec `json:"desired_runtime_state,omitempty"`
	DesiredHash                  string              `json:"desired_hash,omitempty"`
	ReconcileFailureMetadata     map[string]any      `json:"reconcile_failure_metadata,omitempty"`
	ReconcileBackoffUntil        *time.Time          `json:"reconcile_backoff_until,omitempty"`
	ReconcileConsecutiveFailures int                 `json:"reconcile_consecutive_failures,omitempty"`
	LastReconciledAt             *time.Time          `json:"last_reconciled_at,omitempty"`
	UpdatedAt                    time.Time           `json:"updated_at"`
}
