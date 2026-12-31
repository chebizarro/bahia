package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/adapters/runtime/vm"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"go.uber.org/zap"
)

const (
	runtimeActionDeployEvent  = events.EventRuntimeDeploy
	runtimeActionRestartEvent = events.EventRuntimeRestart
	runtimeActionStopEvent    = events.EventRuntimeStop

	directRuntimeGuardrailMessage = "direct runtime actions are only allowed for adopted direct_runtime workloads"

	defaultRuntimeHealthTimeout  = 2 * time.Minute
	defaultRuntimeHealthInterval = 2 * time.Second
)

// DeployStep represents a step in the desired-state deploy lifecycle.
type DeployStep string

const (
	DeployStepBuildingDesiredState DeployStep = "building_desired_state"
	DeployStepLockingEnvironment   DeployStep = "locking_environment"
	DeployStepRendering            DeployStep = "rendering"
	DeployStepApplying             DeployStep = "applying"
	DeployStepObserving            DeployStep = "observing"
	DeployStepProjecting           DeployStep = "projecting"
)

// DeployStatusCallback is called during deploy to report step progression.
// Implementations should be non-blocking and best-effort.
type DeployStatusCallback func(ctx context.Context, step DeployStep, message string)

// DeploymentHealthError is safe to project to operators. Cause details remain
// server-side and are never included in Nostr run metadata.
type DeploymentHealthError struct {
	Code    string
	Message string
}

func (e *DeploymentHealthError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// DeploymentTargetSummary contains only non-secret deployment-unit identity.
type DeploymentTargetSummary struct {
	UnitID      *uuid.UUID         `json:"unit_id,omitempty"`
	UnitKey     string             `json:"unit_key"`
	RuntimeType domain.RuntimeType `json:"runtime_type"`
	EndpointRef string             `json:"endpoint_ref"`
}

// EnvironmentApplyLocker serializes deploy operations per environment.
type EnvironmentApplyLocker interface {
	Lock(ctx context.Context, environmentID uuid.UUID) (unlock func(), err error)
}

// EnvironmentApplyTryLocker exposes non-blocking acquisition for scheduled
// auto-remediation so user-initiated deploys keep priority on contention.
type EnvironmentApplyTryLocker interface {
	EnvironmentApplyLocker
	TryLock(ctx context.Context, environmentID uuid.UUID) (unlock func(), acquired bool, err error)
}

// ErrEnvironmentApplyLockContended means an internal auto-remediation pass found
// an active user/runtime operation holding the environment apply lock.
var ErrEnvironmentApplyLockContended = fmt.Errorf("environment apply lock contended")

// RuntimeLifecycleService performs direct runtime actions for services resolved to a runtime.
type RuntimeLifecycleService struct {
	registry     *RegistryService
	services     repository.ServiceRepository
	environments repository.EnvironmentRepository
	artifacts    repository.ArtifactRepository
	state        repository.EnvironmentServiceStateRepository
	units        repository.DeploymentUnitRepository
	resolver     runtime.RuntimeResolver
	secrets      repository.SecretRepository
	publisher    events.Publisher
	logger       *zap.Logger
	applyLock    EnvironmentApplyLocker

	secretValues   SecretValues
	healthTimeout  time.Duration
	healthInterval time.Duration
	// keepImages is how many unused images of a service's repository stay on
	// the host after a deploy of it; negative keeps them all.
	keepImages int
}

// RuntimeLifecycleOption configures runtime lifecycle behavior.
type RuntimeLifecycleOption func(*RuntimeLifecycleService)

// WithRuntimeLifecycleImageRetention makes a successful deploy remove the
// images of the deployed service's repository that no container uses, except
// the keep newest of them. A negative keep removes nothing.
func WithRuntimeLifecycleImageRetention(keep int) RuntimeLifecycleOption {
	return func(s *RuntimeLifecycleService) { s.keepImages = keep }
}

// WithRuntimeLifecycleSecrets merges effective Bahia secrets into direct
// deploy environment options: repo lists which secrets apply, values
// resolves them through the secret store at apply time.
func WithRuntimeLifecycleSecrets(repo repository.SecretRepository, values SecretValues) RuntimeLifecycleOption {
	return func(s *RuntimeLifecycleService) {
		s.secrets = repo
		s.secretValues = values
	}
}

// WithRuntimeApplyLock injects the environment-scoped effect fence for runtime mutations.
func WithRuntimeApplyLock(lock EnvironmentApplyLocker) RuntimeLifecycleOption {
	return func(s *RuntimeLifecycleService) {
		s.applyLock = lock
	}
}

// WithRuntimeLifecycleDeploymentUnits enables desired environment plans to
// resolve explicit deployment-unit identity during deploy and reconciliation.
func WithRuntimeLifecycleDeploymentUnits(repo repository.DeploymentUnitRepository) RuntimeLifecycleOption {
	return func(s *RuntimeLifecycleService) {
		s.units = repo
	}
}

// WithRuntimeHealthConvergence configures the bounded post-apply health check.
func WithRuntimeHealthConvergence(timeout, interval time.Duration) RuntimeLifecycleOption {
	return func(s *RuntimeLifecycleService) {
		if timeout > 0 {
			s.healthTimeout = timeout
		}
		if interval > 0 {
			s.healthInterval = interval
		}
	}
}

// NewRuntimeLifecycleService creates a RuntimeLifecycleService.
func NewRuntimeLifecycleService(
	registry *RegistryService,
	services repository.ServiceRepository,
	environments repository.EnvironmentRepository,
	artifacts repository.ArtifactRepository,
	state repository.EnvironmentServiceStateRepository,
	resolver runtime.RuntimeResolver,
	publisher events.Publisher,
	logger *zap.Logger,
	opts ...RuntimeLifecycleOption,
) *RuntimeLifecycleService {
	if logger == nil {
		logger = zap.NewNop()
	}
	if publisher == nil {
		publisher = &events.NoopPublisher{}
	}
	svc := &RuntimeLifecycleService{
		registry:       registry,
		services:       services,
		environments:   environments,
		artifacts:      artifacts,
		state:          state,
		resolver:       resolver,
		publisher:      publisher,
		logger:         logger,
		healthTimeout:  defaultRuntimeHealthTimeout,
		healthInterval: defaultRuntimeHealthInterval,
		keepImages:     -1,
	}
	for _, opt := range opts {
		opt(svc)
	}
	return svc
}

// BuildDesiredStateSnapshot builds the canonical desired-state snapshot that a
// deploy will apply. It resolves the effective deployment unit before intent
// persistence so routing identity and the desired hash describe the same target.
func (s *RuntimeLifecycleService) BuildDesiredStateSnapshot(
	ctx context.Context,
	serviceID, envID, artifactID uuid.UUID,
	requestedUnitID *uuid.UUID,
) (*domain.DesiredServiceSpec, error) {
	return s.buildDesiredStateSnapshot(ctx, serviceID, envID, artifactID, requestedUnitID, nil)
}

// PreviewDesiredStateSnapshot builds the authoritative snapshot using a proposed
// managed definition without persisting it. Signed preview and deploy therefore
// share the same builder, artifact, unit, secret-reference, and hash semantics.
func (s *RuntimeLifecycleService) PreviewDesiredStateSnapshot(
	ctx context.Context,
	serviceID, envID, artifactID uuid.UUID,
	requestedUnitID *uuid.UUID,
	managed *domain.ManagedRuntimeConfig,
) (*domain.DesiredServiceSpec, error) {
	if managed == nil {
		return nil, fmt.Errorf("managed runtime configuration is required for preview")
	}
	managed = domain.NormalizeManagedRuntimeConfig(managed)
	if err := domain.ValidateManagedRuntimeConfig(managed); err != nil {
		return nil, fmt.Errorf("invalid managed runtime configuration: %w", err)
	}
	return s.buildDesiredStateSnapshot(ctx, serviceID, envID, artifactID, requestedUnitID, managed)
}

func (s *RuntimeLifecycleService) buildDesiredStateSnapshot(
	ctx context.Context,
	serviceID, envID, artifactID uuid.UUID,
	requestedUnitID *uuid.UUID,
	managed *domain.ManagedRuntimeConfig,
) (*domain.DesiredServiceSpec, error) {
	svc, env, unit, err := s.resolveDesiredStateDeploymentUnit(ctx, serviceID, envID, requestedUnitID)
	if err != nil {
		return nil, err
	}
	artifact, err := s.resolveDeployArtifact(ctx, serviceID, envID, &artifactID)
	if err != nil {
		return nil, err
	}
	secrets, err := s.effectiveSecrets(ctx, serviceID, envID)
	if err != nil {
		return nil, err
	}
	runtimeConfig := svc.RuntimeConfig
	if managed != nil {
		svcCopy := *svc
		configCopy := domain.ServiceRuntimeConfig{}
		if svc.RuntimeConfig != nil {
			configCopy = *svc.RuntimeConfig
		}
		configCopy.Managed = domain.NormalizeManagedRuntimeConfig(managed)
		svcCopy.RuntimeConfig = &configCopy
		svc = &svcCopy
		runtimeConfig = svc.RuntimeConfig
	}
	return NewDesiredStateBuilder().Build(BuildInput{
		Service:        svc,
		Environment:    env,
		Artifact:       artifact,
		RuntimeConfig:  runtimeConfig,
		DeploymentUnit: unit,
		Secrets:        secrets,
	})
}

// placedDeploymentUnit returns the unit the service already runs in within
// the environment, or nil when it has not been placed. A caller that names no
// unit means "where this service is", and only a service that is nowhere yet
// goes to the environment's default: an adopted service lives in its own unit,
// keyed by its name, in an environment whose default key names no unit.
func (s *RuntimeLifecycleService) placedDeploymentUnit(ctx context.Context, serviceID, envID uuid.UUID) (*domain.DeploymentUnit, error) {
	if s.state == nil {
		return nil, nil
	}
	st, err := s.state.Get(ctx, serviceID, envID)
	if err != nil {
		return nil, fmt.Errorf("looking up the service's deployment unit: %w", err)
	}
	if st == nil || st.DeploymentUnitID == nil || *st.DeploymentUnitID == uuid.Nil {
		return nil, nil
	}
	unit, err := s.units.GetByID(ctx, *st.DeploymentUnitID)
	if errors.Is(err, repository.ErrNotFound) {
		// The implicit default unit is synthesized, never stored.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading the service's deployment unit %s: %w", *st.DeploymentUnitID, err)
	}
	if unit == nil || unit.EnvironmentID != envID {
		return nil, nil
	}
	return unit, nil
}

func (s *RuntimeLifecycleService) resolveDesiredStateDeploymentUnit(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	requestedUnitID *uuid.UUID,
) (*domain.Service, *domain.Environment, *domain.DeploymentUnit, error) {
	if s.units == nil {
		return nil, nil, nil, fmt.Errorf("deployment unit repository is required to build desired state")
	}
	svc, err := s.services.GetByID(ctx, serviceID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up service: %w", err)
	}
	if svc == nil {
		return nil, nil, nil, fmt.Errorf("service %s not found", serviceID)
	}
	env, err := s.environments.GetByID(ctx, envID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up environment: %w", err)
	}
	if env == nil {
		return nil, nil, nil, fmt.Errorf("environment %s not found", envID)
	}
	if svc.OrgID != uuid.Nil || env.OrgID != uuid.Nil {
		if svc.OrgID == uuid.Nil || env.OrgID == uuid.Nil || svc.OrgID != env.OrgID {
			return nil, nil, nil, fmt.Errorf("service and environment must belong to the same organization")
		}
	}

	var unit *domain.DeploymentUnit
	if requestedUnitID != nil {
		if *requestedUnitID == uuid.Nil {
			return nil, nil, nil, fmt.Errorf("%w: deployment_unit_id", domain.ErrNilUUID)
		}
		unit, err = s.units.GetByID(ctx, *requestedUnitID)
	} else if placed, placedErr := s.placedDeploymentUnit(ctx, serviceID, envID); placedErr != nil {
		return nil, nil, nil, placedErr
	} else if placed != nil {
		unit = placed
	} else {
		unit, err = s.units.ResolveDefault(ctx, env)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolving deployment unit: %w", err)
	}
	if unit == nil {
		return nil, nil, nil, fmt.Errorf("deployment unit was not found")
	}

	unitCopy := *unit
	domain.NormalizeDeploymentUnitTargeting(&unitCopy)
	if unitCopy.EnvironmentID != env.ID {
		return nil, nil, nil, fmt.Errorf("deployment unit %q belongs to environment %s, not %s", unitCopy.Key, unitCopy.EnvironmentID, env.ID)
	}
	if unitCopy.OwnershipMode != domain.OwnershipModeBahiaManaged {
		return nil, nil, nil, fmt.Errorf("deployment unit %q is not Bahia-managed", unitCopy.Key)
	}
	if err := domain.ValidateDeploymentUnit(&unitCopy); err != nil {
		return nil, nil, nil, fmt.Errorf("invalid deployment unit %q: %w", unitCopy.Key, err)
	}

	svcCopy := *svc
	svcCopy.RuntimeType = unitCopy.RuntimeType
	return &svcCopy, env, &unitCopy, nil
}

// ResolveDeploymentTargetSummary resolves only safe unit identity for intent projections.
func (s *RuntimeLifecycleService) ResolveDeploymentTargetSummary(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	requestedUnitID *uuid.UUID,
) (*DeploymentTargetSummary, error) {
	_, _, unit, err := s.resolveDesiredStateDeploymentUnit(ctx, serviceID, envID, requestedUnitID)
	if err != nil {
		return nil, err
	}
	var unitID *uuid.UUID
	if unit.ID != uuid.Nil {
		id := unit.ID
		unitID = &id
	}
	return &DeploymentTargetSummary{
		UnitID:      unitID,
		UnitKey:     unit.Key,
		RuntimeType: unit.RuntimeType,
		EndpointRef: unit.EndpointRef,
	}, nil
}

// Deploy deploys an artifact directly through the resolved runtime and records a fresh observation.
func (s *RuntimeLifecycleService) Deploy(ctx context.Context, serviceID, envID uuid.UUID, artifactID *uuid.UUID) (*domain.RuntimeObservation, error) {
	return s.DeployWithStatus(ctx, serviceID, envID, artifactID, nil)
}

// DeployWithStatus deploys an artifact and reports step progression through the callback.
func (s *RuntimeLifecycleService) DeployWithStatus(ctx context.Context, serviceID, envID uuid.UUID, artifactID *uuid.UUID, statusFn DeployStatusCallback) (*domain.RuntimeObservation, error) {
	// A caller that names no unit means "where this service is". Deploying a
	// placed service as if it had no unit records a desired state without the
	// unit the service's state names, and that record is not valid.
	unit, err := s.placedManagedUnit(ctx, serviceID, envID)
	if err != nil {
		return nil, err
	}
	return s.deployDesiredState(ctx, serviceID, envID, artifactID, unit, nil, statusFn, true)
}

// placedManagedUnit returns the Bahia-managed unit the service runs in, or
// nil when it has none and deploys by its environment alone.
func (s *RuntimeLifecycleService) placedManagedUnit(ctx context.Context, serviceID, envID uuid.UUID) (*domain.DeploymentUnit, error) {
	if s.units == nil {
		return nil, nil
	}
	unit, err := s.placedDeploymentUnit(ctx, serviceID, envID)
	if err != nil || unit == nil || unit.OwnershipMode != domain.OwnershipModeBahiaManaged {
		return nil, err
	}
	return unit, nil
}

// DeployDeploymentUnit executes an intent against an explicitly resolved,
// Bahia-managed deployment unit. The supplied desired state is the canonical
// intent snapshot; when absent the lifecycle builds it from the service and
// artifact while preserving the resolved unit identity.
func (s *RuntimeLifecycleService) DeployDeploymentUnit(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	artifactID *uuid.UUID,
	unit *domain.DeploymentUnit,
	desiredState *domain.DesiredServiceSpec,
) (*domain.RuntimeObservation, error) {
	return s.DeployDeploymentUnitWithStatus(ctx, serviceID, envID, artifactID, unit, desiredState, nil)
}

// DeployDeploymentUnitWithStatus executes a unit deployment and reports durable phases.
func (s *RuntimeLifecycleService) DeployDeploymentUnitWithStatus(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	artifactID *uuid.UUID,
	unit *domain.DeploymentUnit,
	desiredState *domain.DesiredServiceSpec,
	statusFn DeployStatusCallback,
) (*domain.RuntimeObservation, error) {
	if unit == nil {
		return nil, fmt.Errorf("deployment unit is required")
	}
	return s.deployDesiredState(ctx, serviceID, envID, artifactID, unit, desiredState, statusFn, true)
}

// DeployDesiredStateSnapshot applies a pre-intent unit-aware snapshot without
// re-entering the legacy adopted-workload resolution path.
func (s *RuntimeLifecycleService) DeployDesiredStateSnapshot(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	artifactID *uuid.UUID,
	desiredState *domain.DesiredServiceSpec,
	statusFn DeployStatusCallback,
) (*domain.RuntimeObservation, error) {
	if desiredState == nil {
		return nil, fmt.Errorf("desired state is required")
	}
	_, _, unit, err := s.resolveDesiredStateDeploymentUnit(ctx, serviceID, envID, desiredState.DeploymentUnitID)
	if err != nil {
		return nil, err
	}
	if desiredState.DeploymentUnitID == nil && unit.ID != uuid.Nil {
		return nil, fmt.Errorf("desired-state implicit deployment unit became explicit unit %s", unit.ID)
	}
	if desiredState.DeploymentUnitKey != "" && desiredState.DeploymentUnitKey != unit.Key {
		return nil, fmt.Errorf("desired-state unit key %q does not match resolved unit %q", desiredState.DeploymentUnitKey, unit.Key)
	}
	if desiredState.UnitRuntimeType != "" && desiredState.UnitRuntimeType != unit.RuntimeType {
		return nil, fmt.Errorf("desired-state runtime type %q does not match resolved unit %q type %q", desiredState.UnitRuntimeType, unit.Key, unit.RuntimeType)
	}
	return s.deployDesiredState(ctx, serviceID, envID, artifactID, unit, desiredState, statusFn, true)
}

// deployDesiredState is the shared internal deploy helper used by deployment requests,
// direct runtime action=deploy, and rollback-to-artifact. It acquires the environment
// apply lock, builds deploy options, applies through the runtime adapter, observes,
// persists the outcome, and publishes correlated events.
func (s *RuntimeLifecycleService) deployDesiredState(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	artifactID *uuid.UUID,
	unit *domain.DeploymentUnit,
	canonicalDesiredState *domain.DesiredServiceSpec,
	statusFn DeployStatusCallback,
	waitForLock bool,
) (*domain.RuntimeObservation, error) {
	start := time.Now()
	// injected holds the secret values this apply resolved: a failure is
	// scrubbed with them instead of resolving the secrets again.
	injected := []string{}
	notify := func(step DeployStep, msg string) {
		if statusFn != nil {
			statusFn(ctx, step, msg)
		}
	}

	// Hold the shared effect fence while selecting inputs, applying, observing,
	// and admitting the result. A database is not part of this boundary.
	notify(DeployStepLockingEnvironment, "Acquiring environment apply fence")
	if s.applyLock != nil {
		unlock, lockErr := s.acquireApplyLock(ctx, envID, waitForLock)
		if lockErr != nil {
			return nil, fmt.Errorf("acquiring environment apply lock: %w", lockErr)
		}
		defer unlock()
	}

	// Step: building_desired_state — resolve service, env, runtime, artifact, and build deploy options.
	notify(DeployStepBuildingDesiredState, "Resolving service, environment, and artifact")

	svc, env, rt, err := s.resolveForDeploymentUnit(ctx, serviceID, envID, unit)
	if err != nil {
		s.logDeployAction(ctx, injected, nil, nil, serviceID, envID, artifactID, start, "failed", err)
		return nil, err
	}

	artifact, err := s.resolveDeployArtifact(ctx, serviceID, envID, artifactID)
	if err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, artifactID, start, "failed", err)
		return nil, err
	}

	targetName := svc.RuntimeTargetName()
	opts := deployOptionsFromServiceRuntimeConfig(svc)

	secrets, err := s.effectiveSecrets(ctx, serviceID, envID)
	if err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, err
	}

	builder := NewDesiredStateBuilder()
	targetSpec, err := desiredStateForDeployment(builder, svc, env, artifact, unit, secrets, canonicalDesiredState)
	if err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, fmt.Errorf("building desired state: %w", err)
	}
	secretAccesses, targetValues, err := s.mergeEffectiveSecretValues(ctx, secrets, &opts, targetSpec, svc.RuntimeConfig != nil && svc.RuntimeConfig.Managed != nil)
	injected = append(injected, targetValues...)
	if err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, err
	}
	planDeps := EnvironmentPlanAssemblerDeps{
		StateLoader: s.state,
		StateWriter: s.state,
		Services:    s.services,
		Artifacts:   s.artifacts,
		Secrets:     secretListerOrEmpty{s.secrets},
		Units:       s.units,
		Builder:     builder,
		Logger:      s.logger,
	}
	if s.registry != nil {
		planDeps.Intents = s.registry
	}
	plan, err := NewEnvironmentPlanAssembler(planDeps).Assemble(ctx, envID, serviceID, targetSpec)
	if err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, fmt.Errorf("assembling desired environment plan: %w", err)
	}
	serviceSecrets := map[string]map[string]string{targetSpec.StableServiceKey: opts.Environment}
	if rt.Type() == domain.RuntimeTypeCompose {
		var siblingSecretAccesses []domain.SecretAccessManifest
		serviceSecrets, siblingSecretAccesses, err = s.resolveUnitApplySecrets(ctx, plan, targetSpec, envID, opts.Environment)
		if err != nil {
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
			return nil, fmt.Errorf("resolving deployment-unit secrets: %w", err)
		}
		secretAccesses = append(secretAccesses, siblingSecretAccesses...)
		for key, values := range serviceSecrets {
			if key == targetSpec.StableServiceKey {
				continue
			}
			for _, value := range values {
				injected = append(injected, value)
			}
		}
	}
	// The run records what it is about to inject before anything is
	// applied, so its logs can be redacted against exactly these secrets.
	if record := SecretAccessRecorderFrom(ctx); record != nil {
		if err := record(ctx, secretAccesses); err != nil {
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
			return nil, fmt.Errorf("recording the secrets this apply injects: %w", err)
		}
	}

	if opts.Labels == nil {
		opts.Labels = map[string]string{}
	}
	opts.Labels["bahia.service"] = svc.Name
	opts.Labels["bahia.managed"] = "true"
	// VM runtimes only receive the runtime target name through Deploy, so
	// thread environment identity via a label; it feeds the
	// bahia-<envID-short>-<serviceName> instance naming scheme.
	if rt.Type() == domain.RuntimeTypeVMFirecracker || rt.Type() == domain.RuntimeTypeVMQEMU {
		opts.Labels[vm.LabelEnvironmentID] = envID.String()
	}

	// Compose ownership gate: if the resolved runtime is Compose, validate
	// ownership BEFORE any locking, staging, file writes, validation, pull,
	// or up operations. On failure, attempt best-effort observation (safe
	// and non-mutating), persist failed apply metadata, and publish a
	// correlated failure event with ownership error details.
	if composeRT, ok := rt.(*runtime.ComposeRuntime); ok {
		if ownershipErr := composeRT.ValidateOwnership(runtime.ComposeOwnershipConfig{}); ownershipErr != nil {
			notify(DeployStepRendering, "Compose ownership validation failed")

			// Best-effort observation — non-mutating, safe even for non-owned dirs.
			var bestEffortObs *domain.RuntimeObservation
			if obsResult, obsErr := rt.Observe(ctx, serviceID, envID, targetName); obsErr == nil {
				bestEffortObs = obsResult
				_ = s.registry.RecordObservation(ctx, bestEffortObs)
			}

			// Publish failure event with ownership error details.
			failureData := map[string]any{
				"artifact_id":      artifact.ID,
				"failure_reason":   "compose_ownership_validation_failed",
				"ownership_reason": ownershipErr.Error(),
			}
			if ownershipTyped, ok := runtime.AsComposeOwnershipError(ownershipErr); ok {
				failureData["ownership_reason_code"] = ownershipTyped.ReasonCode
			}
			s.publishFailure(ctx, svc, env, bestEffortObs, failureData)
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", ownershipErr)
			return nil, fmt.Errorf("compose ownership validation failed: %w", ownershipErr)
		}
	}

	// Step: rendering — prepare the runtime target configuration.
	notify(DeployStepRendering, "Preparing runtime deploy configuration")

	imageRef := imageRefForArtifact(artifact)

	// Step: applying — execute the deploy through the runtime adapter.
	notify(DeployStepApplying, fmt.Sprintf("Deploying %s to %s", imageRef, targetName))

	var applyResult *runtime.DesiredStateApplyResult
	if applier, ok := runtime.AsDesiredStateApplier(rt); ok {
		applyResult, err = applier.ApplyDesiredState(ctx, runtime.DesiredStateApplyRequest{
			EnvironmentPlan: plan,
			TargetService:   targetSpec,
			Secrets:         opts.Environment,
			ServiceSecrets:  serviceSecrets,
			PullPolicy:      targetSpec.PullPolicy,
		})
		if err != nil {
			s.recordRuntimeApplySecretAudit(ctx, secretAccesses, domain.SecretAccessOutcomeFailure, err)
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
			return nil, fmt.Errorf("applying desired state for runtime target %q: %w", targetName, err)
		}
	} else {
		if unit != nil && unit.RuntimeType == domain.RuntimeTypeCompose {
			err := fmt.Errorf("%w: resolved compose deployment unit %q", runtime.ErrDesiredStateNotSupported, unit.Key)
			s.recordRuntimeApplySecretAudit(ctx, secretAccesses, domain.SecretAccessOutcomeFailure, err)
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
			return nil, err
		}
		if err := rt.Deploy(ctx, targetName, imageRef, opts); err != nil {
			s.recordRuntimeApplySecretAudit(ctx, secretAccesses, domain.SecretAccessOutcomeFailure, err)
			s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
			return nil, fmt.Errorf("deploying runtime target %q: %w", targetName, err)
		}
	}
	s.recordRuntimeApplySecretAudit(ctx, secretAccesses, domain.SecretAccessOutcomeSuccess, nil)

	// Step: observing — observe the runtime state after deploy.
	notify(DeployStepObserving, "Observing runtime state after deploy")

	waitForHealthy := unit != nil && unit.RuntimeType == domain.RuntimeTypeCompose
	obs, observeErr := s.observeDeploymentHealth(ctx, rt, serviceID, envID, deployedRuntimeName(targetName, targetSpec), waitForHealthy, targetSpec.DesiredHash)
	if obs == nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", observeErr)
		return nil, observeErr
	}
	if obs.ObservedAt.IsZero() {
		obs.ObservedAt = time.Now().UTC()
	}
	if unit != nil && unit.ID != uuid.Nil {
		unitID := unit.ID
		obs.DeploymentUnitID = &unitID
	}

	// Step: projecting — persist state and publish events.
	notify(DeployStepProjecting, "Persisting deployment outcome")

	if err := s.updateDesiredArtifact(ctx, serviceID, envID, artifact.ID, targetSpec); err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, err
	}
	if err := s.registry.RecordObservation(ctx, obs); err != nil {
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", err)
		return nil, fmt.Errorf("recording deploy observation: %w", err)
	}
	if observeErr != nil {
		failureCode := "runtime_observation_failed"
		if healthErr, ok := observeErr.(*DeploymentHealthError); ok {
			failureCode = healthErr.Code
		}
		s.publishFailure(ctx, svc, env, obs, map[string]any{
			"artifact_id":    artifact.ID,
			"failure_reason": failureCode,
		})
		s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "failed", observeErr)
		return obs, observeErr
	}
	actionData := map[string]any{"artifact_id": artifact.ID, "desired_hash": targetSpec.DesiredHash, "environment_revision": plan.RevisionHash}
	if applyResult != nil {
		actionData["renderer"] = applyResult.Renderer
		actionData["execution_mode"] = string(applyResult.ExecutionMode)
		actionData["resource_names"] = applyResult.ResourceNames
		actionData["warnings"] = applyResult.Warnings
	}
	s.publishAction(ctx, runtimeActionDeployEvent, svc, env, obs, actionData)
	s.logDeployAction(ctx, injected, svc, env, serviceID, envID, &artifact.ID, start, "success", nil)
	s.retainImages(ctx, rt, svc, artifact.ImageRepo)
	return obs, nil
}

// retainImages removes the deployed service's old images from the host once
// its deploy has succeeded. It never fails the deploy: the service runs, and
// an image left behind is only space.
func (s *RuntimeLifecycleService) retainImages(ctx context.Context, rt runtime.Runtime, svc *domain.Service, repo string) {
	retainer, ok := rt.(runtime.ImageRetainer)
	if !ok || s.keepImages < 0 || strings.TrimSpace(repo) == "" {
		return
	}
	done, err := retainer.RetainImages(ctx, repo, s.keepImages)
	if err != nil {
		s.logger.Warn("image retention failed", zap.String("service", svc.Name), zap.String("image_repo", repo), zap.Error(err))
		return
	}
	if done.Removed == 0 && len(done.Refused) == 0 {
		return
	}
	s.logger.Info("image retention: removed the service's unused old images",
		zap.String("service", svc.Name), zap.String("image_repo", repo), zap.Int("kept_unused", s.keepImages),
		zap.Int("removed", done.Removed), zap.Strings("refused", done.Refused))
}

func (s *RuntimeLifecycleService) observeDeploymentHealth(
	ctx context.Context,
	rt runtime.Runtime,
	serviceID, envID uuid.UUID,
	targetName string,
	waitForHealthy bool,
	desiredHash string,
) (*domain.RuntimeObservation, error) {
	var latest *domain.RuntimeObservation
	for {
		obs, err := rt.Observe(ctx, serviceID, envID, targetName)
		if err == nil && obs != nil {
			latest = obs
			if !waitForHealthy || deploymentObservationConverged(obs, desiredHash) {
				return obs, nil
			}
		} else if !waitForHealthy {
			return nil, fmt.Errorf("observing runtime target %q after deploy: %w", targetName, err)
		}

		if !waitForHealthy {
			return latest, nil
		}
		timeout := s.healthTimeout
		if timeout <= 0 {
			timeout = defaultRuntimeHealthTimeout
		}
		interval := s.healthInterval
		if interval <= 0 {
			interval = defaultRuntimeHealthInterval
		}
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			retry := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				retry.Stop()
				return latest, ctx.Err()
			case <-deadline.C:
				retry.Stop()
				if latest != nil {
					if latest.HealthStatus == domain.HealthStatusHealthy && strings.TrimSpace(desiredHash) != "" && observedStateHash(latest) != desiredHash {
						return latest, &DeploymentHealthError{
							Code:    "desired_state_mismatch",
							Message: "The healthy runtime did not converge to the reviewed desired state.",
						}
					}
					return latest, &DeploymentHealthError{
						Code:    "health_check_timeout",
						Message: "The deployed service did not become healthy before the health deadline.",
					}
				}
				return nil, &DeploymentHealthError{
					Code:    "runtime_observation_failed",
					Message: "Bahia could not confirm the deployed service health.",
				}
			case <-retry.C:
				obs, err := rt.Observe(ctx, serviceID, envID, targetName)
				if err == nil && obs != nil {
					latest = obs
					if deploymentObservationConverged(obs, desiredHash) {
						return obs, nil
					}
				}
			}
		}
	}
}

// deployedRuntimeName is the name the runtime knows a just-deployed service
// by. A service adopted from a Compose project is applied under the name it
// has in that project, which is not the container name adoption recorded as
// its target.
func deployedRuntimeName(targetName string, spec *domain.DesiredServiceSpec) string {
	if spec != nil && spec.ComposeExtension != nil && spec.ComposeExtension.ServiceName != "" {
		return spec.ComposeExtension.ServiceName
	}
	return targetName
}

func deploymentObservationConverged(obs *domain.RuntimeObservation, desiredHash string) bool {
	if obs == nil || obs.HealthStatus != domain.HealthStatusHealthy {
		return false
	}
	desiredHash = strings.TrimSpace(desiredHash)
	return desiredHash == "" || observedStateHash(obs) == desiredHash
}

// Restart restarts a service directly through the resolved runtime and records a fresh observation.
func (s *RuntimeLifecycleService) Restart(ctx context.Context, serviceID, envID uuid.UUID) (*domain.RuntimeObservation, error) {
	start := time.Now()
	if s.applyLock != nil {
		unlock, err := s.applyLock.Lock(ctx, envID)
		if err != nil {
			return nil, fmt.Errorf("acquiring environment apply lock: %w", err)
		}
		defer unlock()
	}
	svc, env, rt, err := s.resolve(ctx, serviceID, envID)
	if err != nil {
		s.logRuntimeAction(ctx, "restart", nil, nil, serviceID, envID, nil, start, "failed", err)
		return nil, err
	}
	lifecycle, ok := rt.(runtime.LifecycleRuntime)
	if !ok {
		err := fmt.Errorf("runtime %s does not support restart", rt.Type())
		s.logRuntimeAction(ctx, "restart", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, err
	}
	targetName := svc.RuntimeTargetName()
	if err := lifecycle.Restart(ctx, targetName); err != nil {
		s.logRuntimeAction(ctx, "restart", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("restarting runtime target %q: %w", targetName, err)
	}
	obs, err := rt.Observe(ctx, serviceID, envID, targetName)
	if err != nil {
		s.logRuntimeAction(ctx, "restart", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("observing runtime target %q after restart: %w", targetName, err)
	}
	if err := s.registry.RecordObservation(ctx, obs); err != nil {
		s.logRuntimeAction(ctx, "restart", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("recording restart observation: %w", err)
	}
	s.publishAction(ctx, runtimeActionRestartEvent, svc, env, obs, nil)
	s.logRuntimeAction(ctx, "restart", svc, env, serviceID, envID, nil, start, "success", nil)
	return obs, nil
}

// Stop stops a service directly through the resolved runtime and records a fresh observation.
func (s *RuntimeLifecycleService) Stop(ctx context.Context, serviceID, envID uuid.UUID) (*domain.RuntimeObservation, error) {
	start := time.Now()
	if s.applyLock != nil {
		unlock, err := s.applyLock.Lock(ctx, envID)
		if err != nil {
			return nil, fmt.Errorf("acquiring environment apply lock: %w", err)
		}
		defer unlock()
	}
	svc, env, rt, err := s.resolve(ctx, serviceID, envID)
	if err != nil {
		s.logRuntimeAction(ctx, "stop", nil, nil, serviceID, envID, nil, start, "failed", err)
		return nil, err
	}
	lifecycle, ok := rt.(runtime.LifecycleRuntime)
	if !ok {
		err := fmt.Errorf("runtime %s does not support stop", rt.Type())
		s.logRuntimeAction(ctx, "stop", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, err
	}
	targetName := svc.RuntimeTargetName()
	if err := lifecycle.Stop(ctx, targetName); err != nil {
		s.logRuntimeAction(ctx, "stop", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("stopping runtime target %q: %w", targetName, err)
	}
	obs, err := rt.Observe(ctx, serviceID, envID, targetName)
	if err != nil {
		s.logRuntimeAction(ctx, "stop", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("observing runtime target %q after stop: %w", targetName, err)
	}
	if err := s.registry.RecordObservation(ctx, obs); err != nil {
		s.logRuntimeAction(ctx, "stop", svc, env, serviceID, envID, nil, start, "failed", err)
		return nil, fmt.Errorf("recording stop observation: %w", err)
	}
	s.publishAction(ctx, runtimeActionStopEvent, svc, env, obs, nil)
	s.logRuntimeAction(ctx, "stop", svc, env, serviceID, envID, nil, start, "success", nil)
	return obs, nil
}

func (s *RuntimeLifecycleService) acquireApplyLock(ctx context.Context, envID uuid.UUID, wait bool) (func(), error) {
	if s.applyLock == nil {
		return func() {}, nil
	}
	if wait {
		return s.applyLock.Lock(ctx, envID)
	}
	tryLock, ok := s.applyLock.(EnvironmentApplyTryLocker)
	if !ok {
		return nil, ErrEnvironmentApplyLockContended
	}
	unlock, acquired, err := tryLock.TryLock(ctx, envID)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, ErrEnvironmentApplyLockContended
	}
	return unlock, nil
}

func (s *RuntimeLifecycleService) resolveForDeploymentUnit(
	ctx context.Context,
	serviceID, envID uuid.UUID,
	unit *domain.DeploymentUnit,
) (*domain.Service, *domain.Environment, runtime.Runtime, error) {
	if unit == nil {
		return s.resolve(ctx, serviceID, envID)
	}
	if s.resolver == nil {
		return nil, nil, nil, fmt.Errorf("runtime resolver is required")
	}
	svc, err := s.services.GetByID(ctx, serviceID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up service: %w", err)
	}
	if svc == nil {
		return nil, nil, nil, fmt.Errorf("service %s not found", serviceID)
	}
	env, err := s.environments.GetByID(ctx, envID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up environment: %w", err)
	}
	if env == nil {
		return nil, nil, nil, fmt.Errorf("environment %s not found", envID)
	}

	unitCopy := *unit
	domain.NormalizeDeploymentUnitTargeting(&unitCopy)
	if unitCopy.EnvironmentID != env.ID {
		return nil, nil, nil, fmt.Errorf("deployment unit %q belongs to environment %s, not %s", unitCopy.Key, unitCopy.EnvironmentID, env.ID)
	}
	if unitCopy.OwnershipMode != domain.OwnershipModeBahiaManaged {
		return nil, nil, nil, fmt.Errorf("deployment unit %q is not Bahia-managed", unitCopy.Key)
	}
	if err := domain.ValidateDeploymentUnit(&unitCopy); err != nil {
		return nil, nil, nil, fmt.Errorf("invalid deployment unit %q: %w", unitCopy.Key, err)
	}
	// Explicit Bahia-managed deployment units are provisionable on first deploy;
	// adopted-workload state guardrails remain in the legacy environment-only path.
	unitResolver, ok := s.resolver.(runtime.DeploymentUnitRuntimeResolver)
	if !ok {
		return nil, nil, nil, fmt.Errorf("runtime resolver does not support deployment-unit targets")
	}
	rt, err := unitResolver.ResolveDeploymentUnit(svc, env, &unitCopy)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolving deployment-unit runtime: %w", err)
	}
	if rt.Type() != unitCopy.RuntimeType {
		return nil, nil, nil, fmt.Errorf("resolved runtime type %q does not match deployment unit %q type %q", rt.Type(), unitCopy.Key, unitCopy.RuntimeType)
	}

	svcCopy := *svc
	svcCopy.RuntimeType = unitCopy.RuntimeType
	return &svcCopy, env, rt, nil
}

func (s *RuntimeLifecycleService) resolve(ctx context.Context, serviceID, envID uuid.UUID) (*domain.Service, *domain.Environment, runtime.Runtime, error) {
	if s.resolver == nil {
		return nil, nil, nil, fmt.Errorf("runtime resolver is required")
	}
	svc, err := s.services.GetByID(ctx, serviceID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up service: %w", err)
	}
	if svc == nil {
		return nil, nil, nil, fmt.Errorf("service %s not found", serviceID)
	}
	env, err := s.environments.GetByID(ctx, envID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("looking up environment: %w", err)
	}
	if env == nil {
		return nil, nil, nil, fmt.Errorf("environment %s not found", envID)
	}
	if err := validateDirectRuntimeWorkload(svc, env); err != nil {
		return nil, nil, nil, err
	}
	if err := s.validateDirectRuntimeState(ctx, svc.ID, env.ID); err != nil {
		return nil, nil, nil, err
	}
	rt, err := s.resolver.Resolve(svc, env)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resolving runtime: %w", err)
	}
	return svc, env, rt, nil
}

func (s *RuntimeLifecycleService) validateDirectRuntimeState(ctx context.Context, serviceID, envID uuid.UUID) error {
	if s.state == nil {
		return errors.New(directRuntimeGuardrailMessage)
	}
	st, err := s.state.Get(ctx, serviceID, envID)
	if err != nil {
		return fmt.Errorf("looking up direct runtime state: %w", err)
	}
	if st == nil {
		return errors.New(directRuntimeGuardrailMessage)
	}
	return nil
}

func validateDirectRuntimeWorkload(svc *domain.Service, env *domain.Environment) error {
	if svc == nil || svc.RuntimeConfig == nil || svc.RuntimeConfig.Adopted == nil {
		return errors.New(directRuntimeGuardrailMessage)
	}
	if env == nil || env.RuntimeConfig == nil {
		return errors.New(directRuntimeGuardrailMessage)
	}
	mode, _ := stringFromAny(env.RuntimeConfig["management_mode"])
	if mode != "direct_runtime" {
		return errors.New(directRuntimeGuardrailMessage)
	}
	adopted := svc.RuntimeConfig.Adopted
	hostAlias, _ := stringFromAny(env.RuntimeConfig["host_alias"])
	if adopted.HostAlias == "" || hostAlias != adopted.HostAlias {
		return errors.New(directRuntimeGuardrailMessage)
	}
	envEndpointRef, _ := stringFromAny(env.RuntimeConfig["endpoint_ref"])
	if envEndpointRef != adopted.EndpointRef {
		return errors.New(directRuntimeGuardrailMessage)
	}
	return nil
}

func desiredStateForDeployment(
	builder *DesiredStateBuilder,
	svc *domain.Service,
	env *domain.Environment,
	artifact *domain.Artifact,
	unit *domain.DeploymentUnit,
	secrets []domain.ServiceSecret,
	canonical *domain.DesiredServiceSpec,
) (*domain.DesiredServiceSpec, error) {
	if canonical == nil {
		return builder.Build(BuildInput{
			Service:        svc,
			Environment:    env,
			Artifact:       artifact,
			RuntimeConfig:  svc.RuntimeConfig,
			DeploymentUnit: unit,
			Secrets:        secrets,
		})
	}

	reviewedHash := strings.TrimSpace(canonical.DesiredHash)
	if reviewedHash == "" {
		return nil, fmt.Errorf("canonical desired state has no signed intent hash")
	}
	spec := *canonical
	switch {
	case spec.ServiceID != svc.ID:
		return nil, fmt.Errorf("desired state service %s does not match service %s", spec.ServiceID, svc.ID)
	case spec.EnvironmentID != env.ID:
		return nil, fmt.Errorf("desired state environment %s does not match environment %s", spec.EnvironmentID, env.ID)
	case spec.ArtifactID != artifact.ID:
		return nil, fmt.Errorf("desired state artifact %s does not match artifact %s", spec.ArtifactID, artifact.ID)
	}

	spec.Labels = copyStringMap(spec.Labels)
	if unit != nil {
		if spec.DeploymentUnitID == nil && unit.ID != uuid.Nil {
			return nil, fmt.Errorf("desired state implicit deployment unit became explicit unit %s", unit.ID)
		}
		if spec.DeploymentUnitID != nil && *spec.DeploymentUnitID != uuid.Nil && unit.ID != uuid.Nil && *spec.DeploymentUnitID != unit.ID {
			return nil, fmt.Errorf("desired state deployment unit %s does not match resolved unit %s", *spec.DeploymentUnitID, unit.ID)
		}
		if spec.DeploymentUnitKey != "" && spec.DeploymentUnitKey != unit.Key {
			return nil, fmt.Errorf("desired state deployment unit key %q does not match resolved unit %q", spec.DeploymentUnitKey, unit.Key)
		}
		if spec.UnitRuntimeType != "" && spec.UnitRuntimeType != unit.RuntimeType {
			return nil, fmt.Errorf("desired state runtime type %q does not match resolved unit %q type %q", spec.UnitRuntimeType, unit.Key, unit.RuntimeType)
		}
		var unitID *uuid.UUID
		if unit.ID != uuid.Nil {
			id := unit.ID
			unitID = &id
		}
		domain.NormalizeDesiredServiceUnitIdentity(&spec, unitID, unit.Key, unit.RuntimeType)
	}
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}
	spec.Labels["bahia.managed"] = "true"
	spec.Labels["bahia.service_id"] = svc.ID.String()
	spec.Labels["bahia.environment_id"] = env.ID.String()
	spec.Labels["bahia.artifact_id"] = artifact.ID.String()
	spec.Labels["bahia.deployment_unit_key"] = spec.DeploymentUnitKey
	if spec.DeploymentUnitID != nil {
		spec.Labels["bahia.deployment_unit_id"] = spec.DeploymentUnitID.String()
	}
	if unit != nil && unit.RuntimeType == domain.RuntimeTypeCompose && spec.ComposeExtension == nil {
		spec.ComposeExtension = &domain.ComposeExtension{}
	}
	spec.ComputeDesiredHash()
	if spec.DesiredHash != reviewedHash {
		return nil, fmt.Errorf("recomputed desired state hash %s does not match signed intent hash %s", spec.DesiredHash, reviewedHash)
	}
	spec.Labels["bahia.desired_hash"] = spec.DesiredHash
	if err := ValidateSpec(&spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func (s *RuntimeLifecycleService) resolveDeployArtifact(ctx context.Context, serviceID, envID uuid.UUID, artifactID *uuid.UUID) (*domain.Artifact, error) {
	if artifactID == nil {
		st, err := s.state.Get(ctx, serviceID, envID)
		if err != nil {
			return nil, fmt.Errorf("looking up desired state: %w", err)
		}
		if st == nil || st.DesiredArtifactID == nil {
			return nil, fmt.Errorf("no desired artifact for service %s in environment %s", serviceID, envID)
		}
		artifactID = st.DesiredArtifactID
	}
	artifact, err := s.artifacts.GetByID(ctx, *artifactID)
	if err != nil {
		return nil, fmt.Errorf("looking up artifact: %w", err)
	}
	if artifact == nil {
		return nil, fmt.Errorf("artifact %s not found", *artifactID)
	}
	if artifact.ServiceID != serviceID {
		return nil, fmt.Errorf("artifact %s belongs to service %s, not %s", artifact.ID, artifact.ServiceID, serviceID)
	}
	return artifact, nil
}

func (s *RuntimeLifecycleService) effectiveSecrets(ctx context.Context, serviceID, envID uuid.UUID) ([]domain.ServiceSecret, error) {
	if s.secrets == nil {
		return nil, nil
	}
	return s.secrets.ListEffective(ctx, serviceID, envID)
}

// resolveUnitApplySecrets resolves the reviewed secret references for every
// service in the target deployment unit. Full-project runtimes apply sibling
// services atomically, so resolving only the requested target would either
// promote redaction placeholders or reuse stale sibling env files.
//
// The returned map is keyed by stable service key to avoid collisions when
// sibling services use the same environment variable name for different
// values. The target service values were already resolved and audited by the
// caller; this method resolves and returns audit manifests only for siblings.
func (s *RuntimeLifecycleService) resolveUnitApplySecrets(
	ctx context.Context,
	plan *domain.DesiredEnvironmentPlan,
	target *domain.DesiredServiceSpec,
	envID uuid.UUID,
	targetValues map[string]string,
) (map[string]map[string]string, []domain.SecretAccessManifest, error) {
	if plan == nil || target == nil {
		return nil, nil, fmt.Errorf("desired environment plan and target service are required")
	}
	plan.NormalizeUnitIdentity()
	plan.GroupByDeploymentUnit()

	var targetUnit *domain.DesiredDeploymentUnitPlan
	for i := range plan.UnitPlans {
		unit := &plan.UnitPlans[i]
		for j := range unit.Services {
			candidate := &unit.Services[j]
			if candidate.ServiceID == target.ServiceID && candidate.StableServiceKey == target.StableServiceKey {
				targetUnit = unit
				break
			}
		}
		if targetUnit != nil {
			break
		}
	}
	if targetUnit == nil {
		return nil, nil, fmt.Errorf("target service %q is absent from deployment-unit plan", target.StableServiceKey)
	}

	resolved := make(map[string]map[string]string, len(targetUnit.Services))
	resolved[target.StableServiceKey] = targetValues
	var accesses []domain.SecretAccessManifest
	for i := range targetUnit.Services {
		svc := &targetUnit.Services[i]
		if svc.ServiceID == target.ServiceID && svc.StableServiceKey == target.StableServiceKey {
			continue
		}
		if len(svc.SecretRefs) == 0 {
			resolved[svc.StableServiceKey] = nil
			continue
		}

		effective, err := s.effectiveSecrets(ctx, svc.ServiceID, envID)
		if err != nil {
			return nil, accesses, fmt.Errorf("loading effective secrets for service %q: %w", svc.StableServiceKey, err)
		}
		siblingOpts := runtime.DeployOptions{Environment: map[string]string{}}
		siblingAccesses, err := s.mergeEffectiveSecrets(ctx, effective, &siblingOpts, svc, true)
		accesses = append(accesses, siblingAccesses...)
		if err != nil {
			return nil, accesses, fmt.Errorf("resolving secrets for service %q: %w", svc.StableServiceKey, err)
		}
		resolved[svc.StableServiceKey] = siblingOpts.Environment
	}

	return resolved, accesses, nil
}

type secretListerOrEmpty struct{ repo repository.SecretRepository }

func (l secretListerOrEmpty) ListEffective(ctx context.Context, serviceID, envID uuid.UUID) ([]domain.ServiceSecret, error) {
	if l.repo == nil {
		return nil, nil
	}
	return l.repo.ListEffective(ctx, serviceID, envID)
}

func (s *RuntimeLifecycleService) mergeEffectiveSecrets(ctx context.Context, secrets []domain.ServiceSecret, opts *runtime.DeployOptions, desiredState *domain.DesiredServiceSpec, managed bool) ([]domain.SecretAccessManifest, error) {
	accesses, _, err := s.mergeEffectiveSecretValues(ctx, secrets, opts, desiredState, managed)
	return accesses, err
}

// mergeEffectiveSecretValues is mergeEffectiveSecrets that also returns the
// injected values, so a failed apply scrubs its error without resolving the
// secrets again.
func (s *RuntimeLifecycleService) mergeEffectiveSecretValues(ctx context.Context, secrets []domain.ServiceSecret, opts *runtime.DeployOptions, desiredState *domain.DesiredServiceSpec, managed bool) ([]domain.SecretAccessManifest, []string, error) {
	bindings, err := desiredSecretBindings(desiredState, managed)
	if err != nil {
		return nil, nil, err
	}
	envVars := make(map[uuid.UUID]string, len(secrets))
	selected := make([]domain.ServiceSecret, 0, len(secrets))
	for _, secret := range secrets {
		envVar := secret.Name
		if managed {
			var ok bool
			if envVar, ok = bindings[secret.ID]; !ok {
				continue
			}
		}
		if secret.Name == "" || envVar == "" {
			continue
		}
		envVars[secret.ID] = envVar
		selected = append(selected, secret)
	}
	if managed && len(selected) != len(bindings) {
		return nil, nil, fmt.Errorf("managed desired state references unavailable secrets")
	}
	if len(selected) == 0 {
		return nil, nil, nil
	}
	resolved, err := resolveSecretValues(ctx, s.secretValues, selected)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving effective secrets: %w", err)
	}
	defer secretstore.ZeroizeResolved(resolved)
	if opts.Environment == nil {
		opts.Environment = map[string]string{}
	}
	accesses := make([]domain.SecretAccessManifest, 0, len(resolved))
	values := make([]string, 0, len(resolved))
	for i, r := range resolved {
		manifest := resolvedSecretManifest(selected[i], r, domain.SecretAccessOperationResolve)
		audit := &domain.SecretAccessAudit{
			SecretID:      manifest.SecretID,
			Version:       manifest.Version,
			ServiceID:     manifest.ServiceID,
			EnvironmentID: manifest.EnvironmentID,
			Operation:     domain.SecretAccessOperationResolve,
			Outcome:       domain.SecretAccessOutcomeSuccess,
			Reason:        "runtime_desired_state_apply",
			AccessedAt:    manifest.AccessedAt,
		}
		if err := s.secrets.RecordSecretAccessAudit(ctx, audit); err != nil {
			return nil, nil, err
		}
		accesses = append(accesses, manifest)
		// The runtime API takes the environment as Go strings, which
		// cannot be zeroized; the store's buffer is.
		value := string(r.Value.Bytes())
		opts.Environment[envVars[selected[i].ID]] = value
		values = append(values, value)
	}
	return accesses, values, nil
}

func desiredSecretBindings(desiredState *domain.DesiredServiceSpec, managed bool) (map[uuid.UUID]string, error) {
	if !managed {
		return nil, nil
	}
	if desiredState == nil {
		return nil, fmt.Errorf("managed desired state is required to resolve secrets")
	}
	bindings := make(map[uuid.UUID]string, len(desiredState.SecretRefs))
	for _, ref := range desiredState.SecretRefs {
		if ref.SecretID == uuid.Nil || strings.TrimSpace(ref.EnvVar) == "" {
			return nil, fmt.Errorf("managed desired state contains an invalid secret reference")
		}
		if _, exists := bindings[ref.SecretID]; exists {
			return nil, fmt.Errorf("managed desired state contains a duplicate secret reference")
		}
		bindings[ref.SecretID] = ref.EnvVar
	}
	return bindings, nil
}

func (s *RuntimeLifecycleService) recordRuntimeApplySecretAudit(ctx context.Context, accesses []domain.SecretAccessManifest, outcome domain.SecretAccessOutcome, applyErr error) {
	if s == nil || s.secrets == nil || len(accesses) == 0 {
		return
	}
	errorText := ""
	if applyErr != nil {
		errorText = applyErr.Error()
	}
	for _, access := range accesses {
		if access.SecretID == uuid.Nil {
			continue
		}
		err := s.secrets.RecordSecretAccessAudit(ctx, &domain.SecretAccessAudit{
			SecretID:      access.SecretID,
			VersionID:     access.VersionID,
			Version:       access.Version,
			ServiceID:     access.ServiceID,
			EnvironmentID: access.EnvironmentID,
			Operation:     domain.SecretAccessOperationRuntimeApply,
			Outcome:       outcome,
			Reason:        "runtime_desired_state_apply",
			Error:         errorText,
			AccessedAt:    time.Now().UTC(),
		})
		if err != nil {
			s.logger.Warn("failed to record secret apply audit", zap.Error(err), zap.String("secret_id", access.SecretID.String()))
		}
	}
}

func (s *RuntimeLifecycleService) updateDesiredArtifact(ctx context.Context, serviceID, envID, artifactID uuid.UUID, desiredState *domain.DesiredServiceSpec) error {
	st, err := s.state.Get(ctx, serviceID, envID)
	if err != nil {
		return fmt.Errorf("looking up current state: %w", err)
	}
	if st == nil {
		st = &domain.EnvironmentServiceState{ServiceID: serviceID, EnvironmentID: envID}
	}
	st.DesiredArtifactID = &artifactID
	st.DesiredRuntimeState = desiredState
	if desiredState != nil {
		st.DesiredHash = desiredState.DesiredHash
		if desiredState.DeploymentUnitID != nil {
			unitID := *desiredState.DeploymentUnitID
			st.DeploymentUnitID = &unitID
		}
	}
	st.DriftStatus = domain.DriftStatusDeploying
	return s.state.Upsert(ctx, st)
}

func (s *RuntimeLifecycleService) publishFailure(ctx context.Context, svc *domain.Service, env *domain.Environment, obs *domain.RuntimeObservation, extra map[string]any) {
	data := map[string]any{
		"service_id":     svc.ID,
		"environment_id": env.ID,
		"service":        svc.Name,
		"environment":    env.Name,
		"runtime_target": svc.RuntimeTargetName(),
		"result":         "failed",
	}
	if obs != nil {
		data["observation_id"] = obs.ID
		data["health_status"] = obs.HealthStatus
	}
	for k, v := range extra {
		data[k] = v
	}
	s.publisher.Publish(ctx, events.Event{Type: runtimeActionDeployEvent, EntityID: svc.ID.String(), Data: data})
}

func (s *RuntimeLifecycleService) publishAction(ctx context.Context, eventType events.EventType, svc *domain.Service, env *domain.Environment, obs *domain.RuntimeObservation, extra map[string]any) {
	data := map[string]any{
		"service_id":     svc.ID,
		"environment_id": env.ID,
		"service":        svc.Name,
		"environment":    env.Name,
		"runtime_target": svc.RuntimeTargetName(),
		"observation_id": obs.ID,
		"health_status":  obs.HealthStatus,
	}
	for k, v := range extra {
		data[k] = v
	}
	s.publisher.Publish(ctx, events.Event{Type: eventType, EntityID: svc.ID.String(), Data: data})
}

func (s *RuntimeLifecycleService) logRuntimeAction(ctx context.Context, action string, svc *domain.Service, env *domain.Environment, serviceID, envID uuid.UUID, artifactID *uuid.UUID, start time.Time, result string, err error) {
	s.logRuntimeActionScrubbed(ctx, nil, action, svc, env, serviceID, envID, artifactID, start, result, err)
}

// logDeployAction logs a deploy outcome, scrubbing its error with the secret
// values the deploy itself resolved (injected; none before resolution).
func (s *RuntimeLifecycleService) logDeployAction(ctx context.Context, injected []string, svc *domain.Service, env *domain.Environment, serviceID, envID uuid.UUID, artifactID *uuid.UUID, start time.Time, result string, err error) {
	if injected == nil {
		injected = []string{}
	}
	s.logRuntimeActionScrubbed(ctx, injected, "deploy", svc, env, serviceID, envID, artifactID, start, deployLogResult(ctx, result), err)
}

// deployLogResult names a deploy that ended because its context did (the daemon
// is stopping, as it does when a deploy replaces the daemon itself)
// "interrupted": its outcome is not known here, and the next daemon records it
// when it finds the unfinished run. Calling it "failed" misreports every
// successful self-replacement.
func deployLogResult(ctx context.Context, result string) string {
	if result == "failed" && ctx.Err() != nil {
		return "interrupted"
	}
	return result
}

// logRuntimeActionScrubbed logs a runtime action. A nil known resolves the
// service's effective secrets to scrub the error; a non-nil known is the
// complete set of values that can appear in it.
func (s *RuntimeLifecycleService) logRuntimeActionScrubbed(ctx context.Context, known []string, action string, svc *domain.Service, env *domain.Environment, serviceID, envID uuid.UUID, artifactID *uuid.UUID, start time.Time, result string, err error) {
	fields := []zap.Field{
		zap.String("action", action),
		zap.String("service_id", serviceID.String()),
		zap.String("environment_id", envID.String()),
		zap.Int64("duration_ms", time.Since(start).Milliseconds()),
		zap.String("result", result),
	}
	if artifactID != nil {
		fields = append(fields, zap.String("artifact_id", artifactID.String()))
	}
	if svc != nil {
		fields = append(fields,
			zap.String("service_name", svc.Name),
			zap.String("target_name", svc.RuntimeTargetName()),
		)
		if svc.RuntimeConfig != nil && svc.RuntimeConfig.Adopted != nil {
			fields = append(fields, zap.String("endpoint_ref", svc.RuntimeConfig.Adopted.EndpointRef))
		}
	}
	if env != nil {
		fields = append(fields, zap.String("environment_name", env.Name))
		if env.RuntimeConfig != nil {
			if endpointRef, ok := stringFromAny(env.RuntimeConfig["endpoint_ref"]); ok {
				fields = append(fields, zap.String("endpoint_ref", endpointRef))
			}
		}
	}
	if err != nil {
		fields = append(fields, zap.String("error", s.scrubRuntimeActionError(ctx, serviceID, envID, err, known)))
	}
	s.logger.Info("direct runtime action completed", fields...)
}

const runtimeActionErrorDetailsWithheld = "runtime action error details withheld"

func (s *RuntimeLifecycleService) scrubRuntimeActionError(ctx context.Context, serviceID, envID uuid.UUID, actionErr error, known []string) string {
	if actionErr == nil {
		return ""
	}
	if known != nil {
		return scrubValues(actionErr.Error(), known)
	}
	if s.secrets == nil {
		return runtimeActionErrorDetailsWithheld
	}
	effective, err := s.secrets.ListEffective(ctx, serviceID, envID)
	if err != nil {
		return runtimeActionErrorDetailsWithheld
	}
	if len(effective) == 0 {
		return actionErr.Error()
	}
	resolved, err := resolveSecretValues(ctx, s.secretValues, effective)
	if err != nil {
		return runtimeActionErrorDetailsWithheld
	}
	defer secretstore.ZeroizeResolved(resolved)
	values := make([]string, 0, len(resolved))
	for _, r := range resolved {
		if value := string(r.Value.Bytes()); value != "" {
			values = append(values, value)
		}
	}
	return scrubValues(actionErr.Error(), values)
}

// scrubValues replaces every value, raw and JSON-escaped, longest first so a
// value that is a substring of another leaves nothing behind.
func scrubValues(text string, values []string) string {
	sorted := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			sorted = append(sorted, value)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, value := range sorted {
		text = strings.ReplaceAll(text, value, "[REDACTED]")
		if encoded, err := json.Marshal(value); err == nil && len(encoded) >= 2 {
			text = strings.ReplaceAll(text, string(encoded[1:len(encoded)-1]), "[REDACTED]")
		}
	}
	return text
}

func deployOptionsFromServiceRuntimeConfig(svc *domain.Service) runtime.DeployOptions {
	if svc == nil || svc.RuntimeConfig == nil || svc.RuntimeConfig.Adopted == nil {
		return runtime.DeployOptions{}
	}
	adopted := svc.RuntimeConfig.Adopted
	return runtime.DeployOptions{
		Environment: copyStringMap(adopted.Environment),
		Labels:      adopted.ContainerLabels(),
		Ports:       append([]string(nil), adopted.Ports...),
		Volumes:     append([]string(nil), adopted.Volumes...),
		Restart:     adopted.Restart,
		Command:     append([]string(nil), adopted.Command...),
		Entrypoint:  append([]string(nil), adopted.Entrypoint...),
		WorkingDir:  adopted.WorkingDir,
		NetworkMode: adopted.NetworkMode,
	}
}

func imageRefForArtifact(artifact *domain.Artifact) string {
	if artifact == nil {
		return ""
	}
	if artifact.ImageDigest != "" {
		return artifact.ImageRepo + "@" + artifact.ImageDigest
	}
	return artifact.ImageRepo + ":" + artifact.ImageTag
}
