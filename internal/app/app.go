// Package app wires together all components and manages the application lifecycle.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	backupAdapter "github.com/openagentsinc/bahia/internal/adapters/backup"
	"github.com/openagentsinc/bahia/internal/adapters/blossom"
	"github.com/openagentsinc/bahia/internal/adapters/build"
	dnsAdapter "github.com/openagentsinc/bahia/internal/adapters/dns"
	giteaAdapter "github.com/openagentsinc/bahia/internal/adapters/gitea"
	"github.com/openagentsinc/bahia/internal/adapters/harbor"
	hiveciAdapter "github.com/openagentsinc/bahia/internal/adapters/hiveci"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/loom"
	"github.com/openagentsinc/bahia/internal/adapters/mcpclient"
	nostrAdapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/relayadmin"
	registryAdapter "github.com/openagentsinc/bahia/internal/adapters/registry"
	routingAdapter "github.com/openagentsinc/bahia/internal/adapters/routing"
	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	sbomAdapter "github.com/openagentsinc/bahia/internal/adapters/sbom"
	securityAdapter "github.com/openagentsinc/bahia/internal/adapters/security"
	signetAdapter "github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/adapters/signing"
	"github.com/openagentsinc/bahia/internal/adapters/telemetry"
	"github.com/openagentsinc/bahia/internal/api/handlers"
	"github.com/openagentsinc/bahia/internal/api/router"
	"github.com/openagentsinc/bahia/internal/auth"
	packagefactory "github.com/openagentsinc/bahia/internal/backends/factory"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"github.com/openagentsinc/bahia/internal/db"
	"github.com/openagentsinc/bahia/internal/docs"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/mcp"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/notifications"
	"github.com/openagentsinc/bahia/internal/pipeline"
	"github.com/openagentsinc/bahia/internal/reconcile"
	"github.com/openagentsinc/bahia/internal/relayguard"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/openagentsinc/bahia/internal/soulfactory"
	"github.com/openagentsinc/bahia/internal/trustepoch"
	"github.com/openagentsinc/bahia/internal/workflow"
	"go.uber.org/zap"
)

// App holds all application components.
type App struct {
	Config                    *config.Config
	Logger                    *zap.Logger
	DB                        *pgxpool.Pool
	Registry                  *service.RegistryService
	MLRegistry                *service.MLRegistryService
	LLMRegistry               *service.LLMRegistryService
	HTTPServer                *http.Server
	Publisher                 events.Publisher
	Coordinator               *workflow.Coordinator
	Reconciler                *reconcile.Reconciler
	ManagedInstanceSupervisor *service.ManagedInstanceSupervisor
	NostrPub                  *nostrAdapter.Publisher
	Telemetry                 *telemetry.Provider
	Background                *BackgroundManager
	toolCoordinator           *service.ToolProvisioningCoordinator
	relayPools                []*nostrAdapter.RelayPool
	dnsBackendClosers         []io.Closer
	Health                    *HealthProvider
	RelayFirstRegistry        *service.RelayFirstRegistry
	SoulFactory               *soulfactory.Reactor
	soulFactoryCloser         func() error
	secretStore               *signetAdapter.CredentialStore
	systemKeys                *secretstore.Keyring
	serviceSigner             *serviceSigner
	configFabricSignerSession *serviceSigner
	closeConfigFabricSigner   func()
	closeServiceKeyer         func()
	hiveCIInitiator           *giteaAdapter.Initiator
	localEventStore           *localstore.Store
	localOutbox               *localstore.Outbox
	trustEpochState           *trustepoch.BoltPersistence
	IdentityIncidents         *controlplane.IdentityIncidents
	runtimeResolver           *runtime.ConfigRuntimeResolver
	reloadMu                  sync.Mutex

	// Intent framework.
	TrustSet            *controlplane.TrustSet
	IntentProcessor     *controlplane.IntentProcessor
	IntentReadiness     *controlplane.ReadinessTracker
	IntentSubscriber    *controlplane.IntentSubscriber
	IntentAuthorsSyncer *controlplane.IntentAuthorsSyncer
}

var (
	dbConnect = db.Connect
	dbMigrate = db.Migrate
)

func newSBOMGeneratorRegistry(cfg config.SBOMConfig) (*sbomAdapter.GeneratorRegistry, error) {
	var cdxgen sbomAdapter.Generator
	if cfg.Cdxgen.Enabled {
		cdxgen = sbomAdapter.NewCdxgenGenerator(sbomAdapter.CdxgenConfig{
			Enabled:    true,
			BinaryPath: cfg.Cdxgen.BinaryPath,
		})
	}
	return sbomAdapter.NewGeneratorRegistry(sbomAdapter.NewSyftGenerator(), cdxgen)
}

// Option configures New.
type Option func(*options)

type options struct {
	replacing *App
}

// Replacing builds a reload candidate for the running application. The
// candidate reuses running's service signer session when its signer config is
// unchanged (servicesigner.SameSigner); otherwise it opens its own. A nil
// running application is ignored.
func Replacing(running *App) Option {
	return func(o *options) { o.replacing = running }
}

// New creates and wires together all application components.
func New(cfg *config.Config, opts ...Option) (*App, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	var runningSigner *serviceSigner
	if o.replacing != nil {
		runningSigner = o.replacing.serviceSigner
	}

	// Logger.
	logger, err := newLogger(cfg.Log)
	if err != nil {
		return nil, fmt.Errorf("creating logger: %w", err)
	}
	zap.ReplaceGlobals(logger)

	ctx := context.Background()
	pressureThresholds := workerPressureThresholds(cfg.WorkerPressure)

	// Event publisher and tier0/tier1 continuity stores are available before the
	// disposable PostgreSQL projection cache is attempted.
	publisher := events.NewInProcessPublisher(logger)
	continuityDefinitionStore := service.NewInMemoryContinuityDefinitionStore()
	continuityHeartbeatMonitor := service.NewInMemoryHeartbeatMonitor()
	continuityStatusStore := service.NewInMemoryContinuityStatusStore()
	continuityRecipeExecutor := service.NewContinuityRecipeExecutor(publisher, service.WithContinuityRecipeLogger(logger))

	// One process-wide controller gates every outbound EVENT: the relay
	// pools, the Signet clients, the SoulFactory relay clients, and the NIP-46
	// service signer RPCs all resolve to the same instance. Its settings are
	// fixed for the life of the process, so a reload candidate that changes
	// nostr.outbound is rejected here rather than run with the old settings.
	outboundAdmission, err := nostrout.InitDefault(cfg.Nostr.Outbound.Admission())
	if err != nil {
		return nil, fmt.Errorf("configuring nostr outbound admission: %w", err)
	}
	trustVerifier, trustResolution, trustState, err := preflightTrustEpoch(ctx, cfg, outboundAdmission, logger)
	if err != nil {
		return nil, fmt.Errorf("bootstrap service trust epoch: %w", err)
	}
	trustStateOwned := false
	defer func() {
		if trustState != nil && !trustStateOwned {
			_ = trustState.Close()
		}
	}()
	if trustVerifier != nil && trustResolution.Record != nil && trustResolution.Record.Activated {
		cfg.Nostr.PublicKey = trustResolution.Pubkey
	}
	signerSession, closeServiceKeyer, err := newServiceKeyer(cfg, outboundAdmission, logger, runningSigner)
	if err != nil {
		return nil, fmt.Errorf("configuring service signer: %w", err)
	}
	serviceKeyer := signerSession.Keyer()
	serviceKeyerOwned := false
	defer func() {
		if !serviceKeyerOwned {
			closeServiceKeyer()
		}
	}()
	servicePubkey := ""
	var controlPlaneRelayGuard *relayguard.Guard
	if serviceKeyer != nil {
		pubkey, err := serviceKeyer.GetPublicKey(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolving service signer pubkey: %w", err)
		}
		servicePubkey = pubkey.Hex()
		if trustVerifier != nil && servicePubkey != trustResolution.Pubkey {
			return nil, fmt.Errorf("service signer does not match resolved trust epoch")
		}
		controlPlaneRelayGuard, err = relayguard.New(pubkey, cfg.Nostr.ControlledRelaySet())
		if err != nil {
			return nil, fmt.Errorf("configuring control-plane relay guard: %w", err)
		}
	}

	// A persisted containment marker fences service publications, including
	// NIP-46 requests. Open and pin the remote signer session first, then arm
	// containment before constructing any relay pool, background publisher, or
	// service consumer. This permits only the signer-control handshake needed
	// to restart an already-contained daemon; the guarded keyer and every later
	// outbound path observe the active fence.
	if err := outboundAdmission.ConfigureRuntimeKillSwitch(cfg.Nostr.LocalStore.ResolvedOutboxPath() + ".identity-containment"); err != nil {
		logger.Error("incident containment marker could not be read; outbound remains fenced", zap.Error(err))
	}

	// Relay pools are initialized before the optional database cache. Every
	// pool carries the control-plane relay guard: no pool, whatever its
	// topology, may put a service-signed control-plane event on a relay
	// outside nostr.controlled_relays.
	poolOptions := []nostrAdapter.RelayPoolOption{
		nostrAdapter.WithAuthSigner(serviceKeyer),
		nostrAdapter.WithOutboundAdmission(outboundAdmission),
		nostrAdapter.WithControlPlaneRelayGuard(controlPlaneRelayGuard),
		closedRetryBudgetOption(cfg.Nostr),
	}
	controlPlaneRelays := ControlPlaneRelayURLs(cfg.Nostr)
	contextVMRequestRelays := contextVMRelayURLs(cfg.Nostr)
	contextVMResponseRelays := append([]string(nil), contextVMRequestRelays...)
	// Pools that carry the control plane also keep gift wraps on controlled
	// relays (their ephemeral signer cannot show what they carry).
	controlPlanePoolOptions := append(append([]nostrAdapter.RelayPoolOption(nil), poolOptions...), nostrAdapter.WithControlPlanePurpose())
	controlPlanePool := nostrAdapter.NewRelayPool(controlPlaneRelays, logger, controlPlanePoolOptions...)
	controlPlanePool.Connect(ctx)
	contextVMRequestPool := nostrAdapter.NewRelayPool(contextVMRequestRelays, logger, controlPlanePoolOptions...)
	contextVMRequestPool.Connect(ctx)
	contextVMResponsePool := nostrAdapter.NewRelayPool(contextVMResponseRelays, logger, controlPlanePoolOptions...)
	contextVMResponsePool.Connect(ctx)
	relayPolicyHydrationRelays := relayPolicyHydrationRelayURLs(cfg.Nostr)
	relayPolicyHydrationPool := nostrAdapter.NewRelayPool(relayPolicyHydrationRelays, logger, controlPlanePoolOptions...)
	relayPolicyHydrationPool.Connect(ctx)

	relayURLs := serviceRelayPoolURLs(cfg.Nostr, cfg.Nostr.ServiceRelayPolicyRelays(), cfg.Loom.Relays)
	relayPool := nostrAdapter.NewRelayPool(relayURLs, logger, controlPlanePoolOptions...)
	relayPool.Connect(ctx)
	// The effective relay policy: the static lists above are bootstrap only;
	// the canonical relay settings govern the pools, the service write set
	// and the advertised relay events once the hydrator receives them.
	relayTopology := newRelayTopologyCoordinator(relayTopologyCoordinatorConfig{
		ControlPlanePool:      controlPlanePool,
		ContextVMRequestPool:  contextVMRequestPool,
		ContextVMResponsePool: contextVMResponsePool,
		ServicePool:           relayPool,
		NostrConfig:           cfg.Nostr,
		LoomRelays:            cfg.Loom.Relays,
		Logger:                logger,
	})
	logger.Info("nostr relay topology initialized",
		zap.Strings("control_plane_relays", controlPlaneRelays),
		zap.Strings("contextvm_request_subscription_relays", contextVMRequestRelays),
		zap.Strings("contextvm_response_publication_relays", contextVMResponseRelays),
		zap.Strings("interop_relays", relayURLs),
		zap.Bool("sidecar_enabled", cfg.Nostr.Sidecar.Enabled),
		zap.Bool("mirror_external", cfg.Nostr.Sidecar.MirrorExternal),
	)

	// Database cache is optional. When unavailable, keep tier0/tier1 relay-first
	// startup alive and use in-memory event audit/cursor storage.
	pool, dbAvailable := connectOptionalDatabase(ctx, cfg, logger)

	// Repositories. When DB is unavailable, PG-backed repositories are nil.
	// When Postgres is unavailable all DB-backed repositories are nil.
	// never exceed that cap, so route gating keeps tier2/tier3 routes (and
	// their nil repos) unreachable. RequireRepo gates return 503 for nil repos.
	var serviceRepo repository.ServiceRepository
	var envRepo repository.EnvironmentRepository
	var buildRepo repository.BuildRepository
	var artifactRepo repository.ArtifactRepository
	var intentRepo repository.DeploymentIntentRepository
	var runRepo repository.DeploymentRunRepository
	var obsRepo repository.RuntimeObservationRepository
	var stateRepo repository.EnvironmentServiceStateRepository
	var toolProvisionRepo repository.ToolProvisioningRepository
	var workerRepo repository.WorkerRepository
	var paymentRepo repository.PaymentRecordRepository
	var sbomRepo repository.SBOMRepository
	var sbomManifestRepo repository.SBOMManifestRepository
	var securityRepo repository.SecurityRepository
	var sigRepo repository.ArtifactSignatureRepository
	var policyRepo repository.DeploymentPolicyRepository
	var secretRepo repository.SecretRepository
	var secretIndex *repository.PgSecretRepository
	var hiveCIInitiator *giteaAdapter.Initiator
	var deploymentUnitRepo repository.DeploymentUnitRepository
	var orgRepo repository.OrganizationRepository
	var orgMemberRepo repository.OrgMemberRepository
	var orgInviteRepo repository.OrgInviteRepository
	var relayPolicyProjectionRepo repository.RelayPolicyProjectionRepository
	var dnsZoneRepo repository.DNSZoneRepository
	var dnsPolicyRepo repository.DNSPolicyRepository
	var dnsRecordOverrideRepo repository.DNSRecordOverrideRepository
	var dnsEndpointRepo repository.DNSEndpointRepository
	var dnsBackendRepo repository.DNSBackendRepository
	var contextVMResponseStore repository.ContextVMResponseStore
	var managedInstanceHealthRepo repository.ManagedInstanceHealthRepository
	var agentRuntimeReleaseRepo repository.AgentRuntimeReleaseRepository

	if dbAvailable {
		serviceRepo = repository.NewPgServiceRepository(pool)
		agentRuntimeReleaseRepo = repository.NewPgAgentRuntimeReleaseRepository(pool)
		envRepo = repository.NewPgEnvironmentRepository(pool)
		buildRepo = repository.NewPgBuildRepository(pool)
		artifactRepo = repository.NewPgArtifactRepository(pool)
		intentRepo = repository.NewPgDeploymentIntentRepository(pool)
		runRepo = repository.NewPgDeploymentRunRepository(pool)
		obsRepo = repository.NewPgRuntimeObservationRepository(pool)
		stateRepo = repository.NewPgEnvironmentServiceStateRepository(pool)
		toolProvisionRepo = repository.NewPgToolProvisioningRepository(pool)
		workerRepo = repository.NewPgWorkerRepository(pool)
		paymentRepo = repository.NewPgPaymentRecordRepository(pool)
		pgSBOMRepo := repository.NewPgSBOMRepository(pool)
		sbomRepo = pgSBOMRepo
		sbomManifestRepo = pgSBOMRepo
		securityRepo = repository.NewPgSecurityRepository(pool)
		sigRepo = repository.NewPgArtifactSignatureRepository(pool)
		policyRepo = repository.NewPgDeploymentPolicyRepository(pool)
		secretIndex = repository.NewPgSecretRepository(pool)
		secretRepo = secretIndex
		deploymentUnitRepo = repository.NewPgDeploymentUnitRepository(pool)
		managedInstanceHealthRepo = repository.NewPgManagedInstanceHealthRepository(pool)
		orgRepo = repository.NewPgOrganizationRepository(pool)
		orgMemberRepo = repository.NewPgOrgMemberRepository(pool)
		orgInviteRepo = repository.NewPgOrgInviteRepository(pool)
		dnsZoneRepo = repository.NewPgDNSZoneRepository(pool)
		contextVMResponseStore = repository.NewPgContextVMResponseStore(pool)
		if pool != nil {
			relayPolicyProjectionRepo = repository.NewPgRelayPolicyProjectionRepository(pool)
		}
	} else {
		logger.Warn("database unavailable: tier2/tier3 repositories are nil, route gating will return 503 for those tiers")
	}
	tenantRBAC := newTenantRBAC(orgMemberRepo)

	// Local event store and publish outbox. They are
	// present at every tier: the store is the inbound subscriptions' cache,
	// dedup set and per-(relay, filter) cursors, and the daemon's own outputs;
	// the outbox holds every event the daemon publishes until its relays
	// accept it. Neither needs PostgreSQL.
	localEventStore, err := localstore.Open(cfg.Nostr.LocalStore.Path)
	if err != nil {
		return nil, fmt.Errorf("opening local Nostr event store: %w", err)
	}
	if trustVerifier != nil {
		trustVerifier.Source = trustepoch.LocalSource{Events: localEventStore}
		admission := &trustEpochAdmission{verifier: trustVerifier, resolution: trustResolution,
			serviceSignerPubkey: servicePubkey, logger: logger}
		localEventStore.SetAdmission(admission.admit)
		localEventStore.SetHistoricalReplay(admission.allowsHistoricalReplay)
	}
	localOutbox, err := localstore.OpenOutbox(cfg.Nostr.LocalStore.ResolvedOutboxPath())
	if err != nil {
		_ = localEventStore.Close()
		return nil, fmt.Errorf("opening local Nostr publish outbox: %w", err)
	}
	if aside := localOutbox.MovedAside(); aside != "" {
		logger.Error("local Nostr publish outbox was unreadable and was moved aside; events still pending in it were not delivered",
			zap.String("moved_to", aside))
	}
	identityContainment := newIdentityContainment(outboundAdmission, localEventStore, localOutbox)
	var identityIncidents *controlplane.IdentityIncidents
	if servicePubkey != "" && len(cfg.Nostr.AuthorizedPubkeys) > 0 {
		identityIncidents, err = controlplane.NewIdentityIncidents(controlPlanePool, localEventStore, localOutbox, identityContainment, cfg.Nostr.AuthorizedPubkeys, servicePubkey, logger)
		if err != nil {
			return nil, fmt.Errorf("configure identity incident consumer: %w", err)
		}
		if err := identityIncidents.Load(); err != nil {
			logger.Error("durable identity incident state invalid; outbound remains fenced", zap.Error(err))
		}
	}
	if relayPolicyProjectionRepo == nil {
		// Without PostgreSQL the accepted relay policy head is a durable local
		// control record; the canonical relay settings govern either way.
		relayPolicyProjectionRepo = controlplane.NewLocalRelayPolicyProjectionStore(localOutbox)
	}
	// DNS and ML desired registry records live in the durable local store.
	// PostgreSQL is a derived index and must not seed canonical state at boot.
	dnsZoneRepo = repository.NewLocalDNSZoneRepository(localOutbox)
	localDNSPolicyRepo := repository.NewLocalDNSPolicyRepository(localOutbox)
	dnsPolicyRepo = localDNSPolicyRepo
	dnsRecordOverrideRepo = repository.NewLocalDNSRecordOverrideRepository(localOutbox)
	dnsEndpointRepo = repository.NewLocalDNSEndpointRepository(localOutbox)
	dnsBackendRepo = repository.NewLocalDNSBackendRepository(localOutbox)
	localNostrReleased := false
	defer func() {
		if !localNostrReleased {
			_ = localOutbox.Close()
			_ = localEventStore.Close()
		}
	}()

	// PostgreSQL nostr_events, when available: an archive and index for the
	// PostgreSQL-backed readers, and the outbox of producers that write their
	// audit event in the same transaction as the change it audits. Relay
	// delivery and inbound idempotency never depend on it.
	var pgNostrEventRepo repository.NostrEventRepository
	if dbAvailable {
		pgNostrEventRepo = repository.NewPgNostrEventRepository(pool)
	}

	loomClientOptions := []loom.ClientOption{loom.WithWorkerRepo(workerRepo)}
	if cfg.Nostr.ServiceID != "" {
		loomClientOptions = append(loomClientOptions, loom.WithTrustEpoch(trustVerifier, cfg.Nostr.ServiceID))
	}
	loomCanonicalSigner, loomSignetManager, err := newLoomCanonicalProjectionSigner(cfg, relayURLs, logger)
	if err != nil {
		return nil, fmt.Errorf("configuring Loom canonical projection signer: %w", err)
	}
	if loomCanonicalSigner != nil {
		loomClientOptions = append(loomClientOptions, loom.WithCanonicalSigner(loomCanonicalSigner))
	}
	loomClient := loom.NewClient(cfg.Loom, serviceKeyer, relayPool, logger, loomClientOptions...)

	// Image verifier: Harbor, the multi-registry adapter, or no-op.
	var verifier service.ImageVerifier
	var signVerifier controlplane.SignatureVerifier
	var pipelineRegistryInspector registryAdapter.ImageInspector
	switch {
	case cfg.Harbor.Enabled:
		harborClient := harbor.NewClient(cfg.Harbor, logger)
		verifier = harbor.NewVerifier(harborClient, logger)
		inspector, err := registryAdapter.NewInspector(registryAdapter.RegistryConfig{
			Type:     registryAdapter.RegistryHarbor,
			URL:      cfg.Harbor.URL,
			Username: cfg.Harbor.Username,
			Password: cfg.Harbor.Password,
		}, logger)
		if err != nil {
			return nil, fmt.Errorf("creating harbor pipeline inspector: %w", err)
		}
		pipelineRegistryInspector = inspector
		logger.Info("harbor image verification enabled", zap.String("url", cfg.Harbor.URL))
	case cfg.Registry.URL != "" || cfg.Registry.Type != "":
		inspector, err := registryAdapter.NewInspector(registryAdapter.RegistryConfig{
			Type:     registryAdapter.RegistryType(cfg.Registry.Type),
			URL:      cfg.Registry.URL,
			Username: cfg.Registry.Username,
			Password: cfg.Registry.Password,
		}, logger)
		if err != nil {
			return nil, fmt.Errorf("creating registry verifier: %w", err)
		}
		verifier = &registryAdapter.VerifierAdapter{Inspector: inspector}
		pipelineRegistryInspector = inspector
		signVerifier = signing.NewCosignVerifier(inspector, logger)
		logger.Info("OCI registry verification enabled",
			zap.String("type", string(cfg.Registry.Type)),
			zap.String("url", cfg.Registry.URL))
	default:
		logger.Info("image verification disabled, artifacts will not be verified against registry")
	}

	// Policy service gates both artifact and runtime-release deployment intents.
	// Its security store is set further down, once the canonical security
	// publisher exists: it never reads the SQL security tables.
	policySvc := service.NewPolicyService(policyRepo, sigRepo, sbomRepo, logger)

	// Registry service.
	registryOptions := []service.RegistryOption{
		service.WithDeploymentApprovalPolicy(policySvc),
		service.WithManualArtifactRegistration(cfg.HiveCI.AllowManualArtifactRegistration),
		service.WithLiveArtifactImport(cfg.HiveCI.AllowLiveArtifactImport),
	}
	if dbAvailable && pool != nil {
		registryOptions = append(registryOptions, service.WithRegistryTxExecutor(repository.NewPgTxExecutor(pool)))
	}
	if agentRuntimeReleaseRepo != nil {
		registryOptions = append(registryOptions, service.WithAgentRuntimeReleaseRepository(agentRuntimeReleaseRepo))
	}
	registry := service.NewRegistryService(
		serviceRepo, envRepo, buildRepo, artifactRepo,
		intentRepo, runRepo, obsRepo, stateRepo,
		verifier, publisher, logger,
		registryOptions...,
	)
	var agentRuntimeReleaseSvc *service.AgentRuntimeReleaseService
	if agentRuntimeReleaseRepo != nil && serviceRepo != nil {
		agentRuntimeReleaseSvc = service.NewAgentRuntimeReleaseService(agentRuntimeReleaseRepo, serviceRepo)
	}
	// The service publisher writes to, and counts nostr.publish_quorum
	// against, the service write relays in force — never the Loom relays
	// that share its pool.
	nostrPub := nostrAdapter.NewPublisher(cfg.Nostr, relayPool, pgNostrEventRepo, logger,
		nostrAdapter.WithLocalOutbox(localOutbox, localEventStore),
		nostrAdapter.WithPublisherSigner(serviceKeyer),
		nostrAdapter.WithPublisherWriteRelays(relayTopology.ServiceWriteRelays))
	// Control-plane outbox publisher shared by the read-model projector, docs,
	// SBOM and config-fabric. Its entries carry the control-plane publish
	// target and its own runner retries them, so they are never redelivered to
	// the interop relays.
	controlPlanePublisherConfig := controlPlanePublisherNostrConfig(cfg.Nostr)
	controlPlanePub := nostrAdapter.NewPublisher(controlPlanePublisherConfig, controlPlanePool, pgNostrEventRepo, logger,
		nostrAdapter.WithPublishTarget(repository.NostrPublishTargetControlPlane),
		nostrAdapter.WithPublisherSigner(serviceKeyer),
		nostrAdapter.WithLocalOutbox(localOutbox, localEventStore))
	if trustVerifier != nil {
		if err := enqueueDaemonEpochAck(ctx, trustResolution, cfg.Nostr.OperatorRootPubkey, serviceKeyer, localEventStore, controlPlanePub); err != nil {
			return nil, fmt.Errorf("record daemon trust epoch acknowledgment: %w", err)
		}
	}
	// nostr_events for its readers: PostgreSQL when available, else the
	// local event store. An event a producer records there as pending
	// delivery goes to the outbox of its publish target.
	localOutboxAdmit := func(ctx context.Context, ev nostr.Event, target, entityType string, entityID *uuid.UUID) error {
		switch target {
		case repository.NostrPublishTargetDefault:
			return nostrPub.Enqueue(ctx, ev, entityType, entityID)
		case repository.NostrPublishTargetControlPlane:
			return controlPlanePub.Enqueue(ctx, ev, entityType, entityID)
		default:
			return fmt.Errorf("unknown publish target %q", target)
		}
	}
	nostrEventRepo := pgNostrEventRepo
	if nostrEventRepo == nil {
		nostrEventRepo = nostrAdapter.NewLocalEventRepository(localEventStore, localOutboxAdmit)
	}
	// Audit writers always use the local event store backed by the local
	// outbox, even when PostgreSQL is available. This
	// decouples audit publishing from PostgreSQL and makes the drain loop
	// unnecessary; the publisher archives the outcome to PostgreSQL for
	// its readers, best effort.
	auditEventRepo := nostrAdapter.NewLocalEventRepository(localEventStore, localOutboxAdmit)

	hiveCIJobOptions := []loom.ClientOption{loom.WithWorkerRepo(workerRepo)}
	if cfg.Nostr.ServiceID != "" {
		hiveCIJobOptions = append(hiveCIJobOptions, loom.WithTrustEpoch(trustVerifier, cfg.Nostr.ServiceID))
	}
	hiveCIJobClient := loom.NewClient(cfg.Loom, serviceKeyer, controlPlanePool, logger, hiveCIJobOptions...)
	var continuityProjectionPublisher service.ContinuityNostrPublishFunc
	if controlPlanePool != nil && serviceKeyer != nil {
		continuityProjectionPublisher = func(ctx context.Context, kind int, tags nostr.Tags, content string) error {
			ev := &nostr.Event{Kind: nostr.Kind(kind), CreatedAt: nostr.Now(), Tags: tags, Content: content}
			if err := controlplane.SignGoNostrEvent(ctx, serviceKeyer, ev); err != nil {
				return fmt.Errorf("sign continuity projection event: %w", err)
			}
			published, err := controlPlanePool.Publish(ctx, *ev)
			if err != nil {
				return fmt.Errorf("publish continuity projection event: %w", err)
			}
			if published == 0 {
				return fmt.Errorf("publish continuity projection event: no relay accepted the request")
			}
			return nil
		}
	}
	service.NewContinuityStatusProjector(publisher, continuityStatusStore, continuityProjectionPublisher, logger)

	pressureMonitor := service.NewWorkerPressureMonitor()
	workerStatePublisher := controlplane.NewWorkerStatePublisher(controlPlanePool, serviceKeyer)
	workerStatePublisher.ConfigureAudit(nostrEventRepo, logger)
	workerCleanupStatePublisher := controlplane.NewWorkerCleanupStatePublisher(controlPlanePool, serviceKeyer)
	workerCleanupStatePublisher.ConfigureAudit(nostrEventRepo, logger)

	// Worker policy service for environment-specific worker selection.
	workerPolicySvc := service.NewWorkerPolicyService(workerRepo, logger, service.WithWorkerPolicyPressureThresholds(pressureThresholds))

	// Runtime resolver — selects Docker, Compose, or Kubernetes per service/environment.
	runtimeRegistryAuth := runtimeRegistryAuth(cfg)
	runtimeResolver := runtime.NewConfigRuntimeResolver(cfg.Runtime, logger, runtimeRegistryAuth)
	runtimeResolverOwned := false
	defer func() {
		if !runtimeResolverOwned {
			if err := runtimeResolver.Close(); err != nil {
				logger.Warn("runtime resolver close failed during startup", zap.Error(err))
			}
		}
	}()
	logger.Info("runtime resolver initialized", zap.String("default_type", cfg.Runtime.Type))

	// External secret store (docs/architecture/secret-store.md). Secret values
	// configured through it never touch PostgreSQL, relays or intents.
	secretStore, err := openSecretStore(ctx, cfg, servicePubkey, outboundAdmission, logger)
	if err != nil {
		return nil, fmt.Errorf("configuring secret store: %w", err)
	}
	secretStoreOwned := false
	defer func() {
		if secretStore != nil && !secretStoreOwned {
			secretStore.Close()
		}
	}()
	// secretValues is the seam consumers use; nil when no store is configured.
	var secretValues secretstore.SecretStore
	if secretStore != nil {
		secretValues = secretStore
	}
	// secretResolver resolves a secret, by id, through its canonical record
	// and the store. Every consumer resolves at use time; the canonical
	// records are attached once the projector exists (UseRecords below).
	secretResolver := secretstore.NewResolver(secretValues)
	// secretText serves consumers whose APIs take secret text; it records
	// each access in the PostgreSQL audit when PostgreSQL is configured, and
	// an audit row it cannot write is logged, not fatal.
	var secretAudit secretstore.Auditor
	if secretRepo != nil {
		secretAudit = secretRepo
	}
	secretText := secretstore.NewTextResolver(secretResolver, secretAudit, func(secretID uuid.UUID, err error) {
		logger.Warn("secret access audit not recorded", zap.String("secret_id", secretID.String()), zap.Error(err))
	})

	var publicRoutePlanner *service.PublicRoutePlanner
	var internalRouteBackend *routingAdapter.NginxBackend
	// Provider credentials are resolved from the secret store at first use.
	// A loopback Caddy admin endpoint may have no bearer credential.
	edgeNeedsSecret := false
	for _, zone := range cfg.EdgeRouting.Zones {
		if zone.Provider == "cloudflare_tunnel" || (zone.Provider == "caddy" && cfg.EdgeRouting.CaddyCredentialRef != "") {
			edgeNeedsSecret = true
		}
	}
	edgeRoutingConvergence := cfg.EdgeRouting.Enabled && len(cfg.EdgeRouting.Zones) > 0 && (!edgeNeedsSecret || secretValues != nil)
	if edgeRoutingConvergence {
		publicRoutePlanner, internalRouteBackend, err = buildPublicRoutePlanner(ctx, cfg.EdgeRouting, cfg.InternalRouting, secretText, logger)
		if err != nil {
			return nil, fmt.Errorf("configuring edge routing: %w", err)
		}
		logger.Info("managed edge routing enabled", zap.String("default_provider", cfg.EdgeRouting.Provider), zap.Bool("internal_https", internalRouteBackend != nil))
	} else if cfg.EdgeRouting.Enabled {
		logger.Warn("edge routing convergence is suspended: provider configuration or credential store is unavailable; desired routes are not converged, route canary observation of them continues",
			zap.String("reason", "edge_routing_secret_store_unavailable"))
	}

	// Adopted workload orchestration is wired further down, once the Nostr
	// projector it publishes through exists. Privileged routes
	// are opt-in; the service stays nil unless its route family is enabled.
	var adoptionSvc *service.AdoptionService
	// The runtime effect fence is local and remains available without PostgreSQL.
	runtimeApplyLock, err := service.NewRuntimeApplyLock(cfg.Nostr.LocalStore.ResolvedOutboxPath())
	if err != nil {
		return nil, fmt.Errorf("configuring runtime apply fence: %w", err)
	}
	var runtimeLifecycleSvc *service.RuntimeLifecycleService
	if cfg.DirectRuntime.Enabled {
		var runtimeApplyLockOpts []service.RuntimeLifecycleOption
		runtimeApplyLockOpts = append(runtimeApplyLockOpts, service.WithRuntimeLifecycleSecrets(secretRepo, secretResolver))
		runtimeApplyLockOpts = append(runtimeApplyLockOpts, service.WithRuntimeLifecycleDeploymentUnits(deploymentUnitRepo))
		runtimeApplyLockOpts = append(runtimeApplyLockOpts, service.WithRuntimeLifecycleImageRetention(cfg.Runtime.KeepImages))
		if runtimeApplyLock != nil {
			runtimeApplyLockOpts = append(runtimeApplyLockOpts, service.WithRuntimeApplyLock(runtimeApplyLock))
		}
		runtimeLifecycleSvc = service.NewRuntimeLifecycleService(
			registry, serviceRepo, envRepo, artifactRepo, stateRepo, runtimeResolver, publisher, logger,
			runtimeApplyLockOpts...,
		)
	}

	// Workflow coordinator. Deployment-unit routing is wired even when direct
	// runtime actions are disabled so Compose-targeted intents fail closed
	// instead of falling back to Loom's bare container deploy.
	coordinatorOptions := []workflow.CoordinatorOption{
		workflow.WithWorkerPolicy(workerPolicySvc),
		workflow.WithDeploymentUnitRouting(deploymentUnitRepo, runtimeLifecycleSvc),
	}

	// Route canaries. Converging a routing provider only proves configuration
	// was accepted, not that the route serves traffic, so managed routes are
	// verified end to end and watched continuously.
	// Runtime and DNS reconciliation may observe a PostgreSQL index, but must
	// never read desired state from it. A missing service signer leaves these
	// canonical views empty rather than promoting SQL rows at startup.
	var runtimeServiceRead repository.ServiceRepository
	var runtimeEnvironmentRead repository.EnvironmentRepository
	var runtimeStateRead repository.EnvironmentServiceStateRepository
	var runtimeObservationRead repository.RuntimeObservationRepository
	var runtimeUnitRead repository.DeploymentUnitRepository
	var canonicalRuntime *reconcile.CanonicalRuntimeSource
	if source, sourceErr := reconcile.NewCanonicalRuntimeSource(localEventStore, servicePubkey); sourceErr == nil {
		canonicalRuntime = source
		runtimeServiceRead, runtimeEnvironmentRead, runtimeStateRead, runtimeObservationRead, runtimeUnitRead =
			reconcile.CanonicalRuntimeRepositories(source, serviceRepo, envRepo, stateRepo, obsRepo, deploymentUnitRepo)
	} else {
		logger.Warn("runtime and service DNS projection have no canonical service signer", zap.Error(sourceErr))
	}
	var autoApplySource *reconcile.CanonicalAutoApplySource
	var autoApplyExecutor *reconcile.CanonicalAutoApplyExecutor
	if cfg.Reconcile.Enabled && cfg.DirectRuntime.Enabled && canonicalRuntime != nil && serviceKeyer != nil && nostrPub != nil {
		autoApplySource = &reconcile.CanonicalAutoApplySource{Runtime: canonicalRuntime, Secrets: secretResolver}
		autoApplyExecutor = &reconcile.CanonicalAutoApplyExecutor{
			Source: autoApplySource, Effect: reconcile.DockerAutoApplyEffect{Resolver: runtimeResolver},
			Lock: runtimeApplyLock, Outbox: localOutbox, Signer: serviceKeyer,
			Enqueue: func(ctx context.Context, ev nostr.Event) error {
				return nostrPub.Enqueue(ctx, ev, "auto-apply-status", nil)
			},
		}
	}
	coordinatorOptions = append(coordinatorOptions, workflow.WithCanonicalAutoApplyExecutor(autoApplyExecutor))
	// Route-canary and managed-instance supervision read their desired set and
	// their durable progress from the daemon's canonical records in the local
	// event store. They need the service key, never PostgreSQL.
	localSupervisionState, supervisionStateErr := service.NewLocalSupervisionState(localEventStore, servicePubkey)
	supervisionFromLocalState := supervisionStateErr == nil
	if !supervisionFromLocalState && (cfg.RouteCanaries.Enabled || cfg.Supervision.Enabled) {
		logger.Warn("route canary and managed instance supervision are disabled: the daemon has no service key to read its canonical state with",
			zap.Error(supervisionStateErr))
	}
	var routeCanarySupervisor *service.RouteCanarySupervisor
	if cfg.RouteCanaries.Enabled {
		// PostgreSQL is a write-behind query index of route state.
		var routeCanaryStore service.RouteCanaryRepository
		if dbAvailable && pool != nil {
			routeCanaryStore = repository.NewPgRouteCanaryRepository(pool)
		}
		// The projector publishes the canonical route-canary records a restarted
		// daemon resumes outage state from, and makes a route outage visible to
		// Nostr consumers and fleet-health telemetry.
		var routeCanaryProjector *service.RouteCanaryProjector
		if cfg.Nostr.PublishEnabled && serviceKeyer != nil {
			routeCanaryProjector, err = service.NewRouteCanaryProjector(publisher, nostrPub, logger)
			if err != nil {
				return nil, fmt.Errorf("configuring route canary projector: %w", err)
			}
		}
		var routeHealthSource service.RouteInstanceHealthSource
		if supervisionFromLocalState {
			var storeOpts []service.LocalRouteCanaryOption
			if routeCanaryProjector == nil {
				// Without relay publishing no canonical record exists, so the
				// index is the only durable copy of route state.
				storeOpts = append(storeOpts, service.WithRouteCanaryIndexResume())
			} else {
				// The projector mints each route record strictly after the one
				// the local store holds, and withdraws a deleted route with a
				// tombstone on its coordinate.
				routeCanaryProjector.SetLocalState(localSupervisionState)
				storeOpts = append(storeOpts, service.WithRouteCanaryCanonicalProjector(routeCanaryProjector))
			}
			routeCanaryStore = service.NewLocalRouteCanaryRepository(localSupervisionState, routeCanaryStore, logger, storeOpts...)
			routeHealthSource = service.LocalRouteInstanceHealthSource{State: localSupervisionState}
		}
		routeCanaryEvaluator, evalErr := service.NewRouteCanaryEvaluator(runtime.RouteProber{}, cfg.RouteCanaries.Policy())
		if evalErr != nil {
			return nil, fmt.Errorf("configuring route canary evaluator: %w", evalErr)
		}
		canaryCfg := cfg.RouteCanaries.Normalized()

		// The gate decorates the planner rather than being spliced into the
		// coordinator, so the route-only and combined deploy paths are both
		// verified through the single apply call each already makes.
		if publicRoutePlanner != nil && canaryCfg.GateEnabled {
			// The gate publishes its transitions on the same bus as the
			// supervisor, so a gate-opened or gate-recovered outage reaches the
			// Nostr projection and notifications instead of only the database.
			gate, gateErr := service.NewRouteCanaryGate(publicRoutePlanner, routeCanaryEvaluator, routeCanaryStore, routeHealthSource, publisher,
				service.RouteCanaryGateConfig{Timeout: canaryCfg.GateTimeout, RetryInterval: canaryCfg.GateRetryInterval}, logger)
			if gateErr != nil {
				return nil, fmt.Errorf("configuring route canary gate: %w", gateErr)
			}
			gate.SetCanonicalProjector(routeCanaryProjector)
			coordinatorOptions = append(coordinatorOptions, workflow.WithPublicRoutes(gate))
		} else if publicRoutePlanner != nil {
			coordinatorOptions = append(coordinatorOptions, workflow.WithPublicRoutes(publicRoutePlanner))
		}

		// Periodic probing follows desired state, not the planner: a route in
		// desired state is probed even when this daemon cannot converge it.
		if supervisionFromLocalState {
			routeCanarySupervisor, err = service.NewRouteCanarySupervisor(
				service.LocalRoutePlanSource{State: localSupervisionState},
				routeCanaryStore, routeCanaryEvaluator, routeHealthSource, publisher, canaryCfg.Interval, logger)
			if err != nil {
				return nil, fmt.Errorf("configuring route canary supervisor: %w", err)
			}
			routeCanarySupervisor.SetCanonicalProjector(routeCanaryProjector)
		}
	} else if publicRoutePlanner != nil {
		coordinatorOptions = append(coordinatorOptions, workflow.WithPublicRoutes(publicRoutePlanner))
	}
	coord := workflow.NewCoordinator(registry, loomClient, publisher, logger, coordinatorOptions...)
	coord.SetupEventHandlers(publisher)
	if dbAvailable && pool != nil {
		if err := coord.RecoverNonTerminalRuns(ctx); err != nil {
			logger.Warn("failed to recover non-terminal deployment runs", zap.Error(err))
		}
	}

	// Reconciler (created here but started in Run() with the lifecycle context).
	var rec *reconcile.Reconciler
	if cfg.Reconcile.Enabled {
		if runtimeStateRead != nil {
			canonicalArtifacts, canonicalIntents, canonicalRuns := reconcile.CanonicalRuntimeHistory(canonicalRuntime)
			rec = reconcile.NewReconciler(
				runtimeServiceRead, runtimeEnvironmentRead, canonicalArtifacts, runtimeUnitRead, runtimeObservationRead, runtimeStateRead,
				runtimeResolver, publisher, cfg.Reconcile.Interval, logger,
				reconcile.WithDeploymentHistory(canonicalIntents, canonicalRuns),
				reconcile.WithAutoRemediationDeployer(autoApplyExecutor),
			)
		}
	}

	var managedInstanceSupervisor *service.ManagedInstanceSupervisor
	var supervisionApplyLock *service.SupervisionApplyLock
	if cfg.Supervision.Enabled && supervisionFromLocalState {
		configuredSpecs, specErr := configuredSupervisionSpecs(cfg.Supervision, logger)
		if specErr != nil {
			return nil, specErr
		}
		policy := defaultSupervisionPolicy(cfg.Supervision.ObserveOnly)
		source := &service.LocalSupervisionSpecSource{Configured: configuredSpecs, State: localSupervisionState, Resolver: runtimeResolver, Policy: policy, MemoryThreshold: cfg.Supervision.MemoryThreshold}
		// PostgreSQL is a write-behind query index of health, recovery attempts
		// and maintenance overrides; the canonical records are published first.
		state := service.NewLocalManagedInstanceState(localSupervisionState, managedInstanceHealthRepo, nostrPub, logger)
		// A recovery shares the deploys' environment lock when PostgreSQL holds
		// it and is never blocked by an unreachable database.
		var deployLock service.ManagedInstanceTryLocker
		if runtimeApplyLock != nil {
			deployLock = runtimeApplyLock
		}
		supervisionApplyLock = service.NewSupervisionApplyLock(deployLock, logger)
		managedInstanceSupervisor, err = service.NewManagedInstanceSupervisor(source, state, supervisionApplyLock, publisher, cfg.Supervision.Interval, logger, cfg.Supervision.ObservationTimeout)
		if err != nil {
			return nil, fmt.Errorf("configuring managed instance supervisor: %w", err)
		}
		managedInstanceSupervisor.SetCanonicalProjector(service.NewManagedInstanceHealthProjector(publisher, nostrPub, logger))
	}

	// Telemetry.
	telemetryProvider := telemetry.Setup(telemetry.Config{
		Enabled:      cfg.Telemetry.Enabled,
		ServiceName:  cfg.Telemetry.ServiceName,
		OTLPEndpoint: cfg.Telemetry.OTLPEndpoint,
		OTLPProtocol: cfg.Telemetry.OTLPProtocol,
	}, logger)
	if dbAvailable {
		telemetryProvider.SetFleetHealthSources(workerRepo, stateRepo)
	}

	// Background runner manager and startup health provider.
	bgManager := NewBackgroundManager(logger)
	if identityIncidents != nil {
		bgManager.RegisterWithOptions(identityIncidents, RunnerRequired(false))
	}
	bgManager.RegisterWithOptions(nostrPub)
	bgManager.RegisterWithOptions(controlPlanePub)
	if pgObservations, ok := obsRepo.(*repository.PgRuntimeObservationRepository); ok {
		runner := NewRuntimeObservationRetentionRunner(pgObservations, logger)
		runner.SetEvidenceHold(identityContainment.Active, outboundAdmission.RuntimeKillSwitchSignal)
		bgManager.RegisterWithOptions(runner, RunnerRequired(false))
	}
	if managedInstanceSupervisor != nil {
		bgManager.RegisterWithOptions(managedInstanceSupervisor, RunnerRequired(false))
	}
	if routeCanarySupervisor != nil {
		bgManager.RegisterWithOptions(routeCanarySupervisor, RunnerRequired(false))
	}
	if loomSignetManager != nil {
		bgManager.RegisterWithOptions(loomSignetManager, RunnerRequired(false))
	}
	if securityRepo != nil {
		runner := NewOSVVulnerabilityCacheCleanupRunner(securityRepo, defaultOSVVulnerabilityCacheCleanupInterval, logger)
		runner.SetEvidenceHold(identityContainment.Active)
		bgManager.RegisterWithOptions(runner)
	}
	var staleRunDetector *workflow.StaleRunDetector
	if cfg.Nostr.PublishEnabled && serviceKeyer != nil {
		staleRunSource := workflow.NewCanonicalRunHealthSource(auditEventRepo, servicePubkey)
		staleRunDetector = workflow.NewStaleRunDetector(staleRunSource, auditEventRepo, nostrPub, cfg.Nostr.StaleRunAfter, logger)
		staleRunDetector.SetCanonicalAuthor(servicePubkey)
		bgManager.RegisterWithOptions(staleRunDetector, RunnerRequired(false))
		logger.Info("deployment-run stale health awaits durable Loom kind-30100 catch-up on every configured relay")
	}
	healthProvider := NewHealthProvider(nil, bgManager)
	healthProvider.RegisterCheck("identity_containment", func() HealthCheck { return identityContainmentHealth(identityContainment, identityIncidents) })
	if requested, effective, capped := cfg.Nostr.ResolveControlPlanePublishQuorum(len(controlPlanePool.URLs())); capped {
		logger.Warn("control-plane publish quorum capped by its relay pool",
			zap.Int("requested_quorum", requested), zap.Int("effective_quorum", effective),
			zap.Int("relay_count", len(controlPlanePool.URLs())))
	}
	healthProvider.RegisterCheck("control_plane_publish_quorum", func() HealthCheck {
		return controlPlanePublishQuorumHealth(cfg.Nostr, len(controlPlanePool.URLs()))
	})

	if secretStore != nil {
		healthProvider.RegisterCheck("secret_store", secretStoreHealthCheck(secretStore))
		bgManager.RegisterWithOptions(&secretStoreProbeRunner{store: secretStore, timeout: cfg.SecretStore.Signet.RequestTimeout, logger: logger}, RunnerRequired(false))
	}
	// The daemon's own data keys (assistant transcripts, confidential-state
	// dedupe) are Signet system credentials resolved once and held until
	// shutdown.
	systemKeys, err := systemKeyring(cfg)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !secretStoreOwned {
			systemKeys.Zeroize()
		}
	}()
	confidentialPublishing := cfg.Nostr.PublishEnabled && serviceKeyer != nil
	attempts := func() int { return 0 }
	if !systemKeys.Empty() {
		keysRunner := &systemKeysRunner{ring: systemKeys, store: secretValues, backoffMin: time.Second, backoffMax: 5 * time.Minute, logger: logger}
		bgManager.RegisterWithOptions(keysRunner, RunnerRequired(false))
		attempts = keysRunner.attemptCount
	}
	if !systemKeys.Empty() || confidentialPublishing {
		healthProvider.RegisterCheck("system_keys", systemKeysHealthCheck(systemKeys, attempts, confidentialPublishing))
	}
	if staleRunDetector != nil {
		healthProvider.RegisterCheck("deployment_run_health", func() HealthCheck {
			if staleRunDetector.LoomStatusComplete() {
				return HealthCheck{Name: "deployment_run_health", Status: HealthStatusPass,
					Message: "Loom kind-30100 status history and live subscriptions complete on configured relays"}
			}
			if len(cfg.Loom.Relays) == 0 {
				return HealthCheck{Name: "deployment_run_health", Status: HealthStatusWarn,
					Message: "stale-run publication suspended: loom.relays must define the worker status relay boundary"}
			}
			return HealthCheck{Name: "deployment_run_health", Status: HealthStatusWarn,
				Message: "stale-run publication suspended until every configured relay durably catches up Loom kind-30100 and its live REQ reaches EOSE"}
		})
	}
	healthProvider.SetRelayQuorumConfig(RelayQuorumConfig{
		FullMinHealthy:      cfg.Nostr.RelayQuorum.FullMinHealthy,
		DegradedMinHealthy:  cfg.Nostr.RelayQuorum.DegradedMinHealthy,
		EmergencyMinHealthy: cfg.Nostr.RelayQuorum.EmergencyMinHealthy,
	})
	healthProvider.SetRelayHealthFunc(func() (connected, healthy int) {
		return aggregateRelayHealth(controlPlanePool, relayPool)
	})
	healthProvider.RegisterCheck("nostr_outbound_admission", func() HealthCheck {
		return nostrOutboundAdmissionCheck(outboundAdmission)
	})
	if cfg.Reconcile.Enabled {
		healthProvider.RegisterCheck("runtime_reconciliation", func() HealthCheck {
			if rec == nil {
				return HealthCheck{Name: "runtime_reconciliation", Status: HealthStatusWarn,
					Message: "runtime observation is suspended: no canonical service signer is available; PostgreSQL will not be used as a fallback",
					Details: map[string]string{"desired_source": "relay/local cp-state", "observation": "suspended", "auto_apply": "suspended", "sql_authority": "disabled"}}
			}
			if autoApplyExecutor == nil {
				return HealthCheck{Name: "runtime_reconciliation", Status: HealthStatusWarn,
					Message: "canonical runtime observation is enabled; auto_apply is suspended (bahia-4f10q.2: direct runtime, signer, and outbox required)",
					Details: map[string]string{"desired_source": "relay/local cp-state", "auto_apply": "suspended", "sql_authority": "disabled"}}
			}
			return HealthCheck{Name: "runtime_reconciliation", Status: HealthStatusWarn,
				Message: "canonical route-free Docker auto_apply is enabled; Compose, release-binding, route and LLM effects remain fail closed (bahia-4f10q.2/.2.2)",
				Details: map[string]string{"desired_source": "relay/local cp-state", "auto_apply": "docker_subset", "sql_authority": "disabled"}}
		})
		if autoApplyExecutor == nil {
			logger.Warn("runtime auto_apply remediation suspended (bahia-4f10q.2): executor prerequisites are unavailable")
		}
	}
	registerSignetHealthCheck(healthProvider, loomSignetManager)
	registerUndeliveredHealthCheck(healthProvider, localEventStore)
	if supervisionApplyLock != nil {
		healthProvider.RegisterCheck("supervision_apply_lock", func() HealthCheck {
			status := supervisionApplyLock.Status()
			check := HealthCheck{Name: "supervision_apply_lock", Status: HealthStatusPass,
				Message: "supervised recoveries share the filesystem runtime effect fence with deploys",
				Details: map[string]string{"shared_lock": fmt.Sprintf("%t", status.Shared), "fence_unavailable": fmt.Sprintf("%t", status.Unavailable)}}
			if status.Unavailable || !status.Shared {
				check.Status = HealthStatusWarn
				check.Message = "runtime effect fence unavailable; supervised recovery is refused"
				if status.Unavailable {
					check.Details["unavailable_since"] = status.UnavailableSince.UTC().Format(time.RFC3339)
					check.Details["last_error"] = status.LastError
				}
			}
			return check
		})
	}
	if cfg.EdgeRouting.Enabled {
		healthProvider.RegisterCheck("edge_routing", func() HealthCheck {
			check := HealthCheck{Name: "edge_routing", Status: HealthStatusPass, Message: "edge-route convergence and route canary observation are enabled",
				Details: map[string]string{"provider": cfg.EdgeRouting.Provider, "convergence": fmt.Sprintf("%t", edgeRoutingConvergence)}}
			if !edgeRoutingConvergence {
				check.Status = HealthStatusWarn
				check.Message = "edge-route convergence suspended: the provider API token is a secret value and no secret store is configured (secret_store.backend); route canary observation continues"
			}
			return check
		})
	}
	if routeCanarySupervisor != nil && len(cfg.RouteCanaries.Overrides) > 0 {
		healthProvider.RegisterCheck("route_canary_overrides", func() HealthCheck {
			unmatched, scanned := routeCanarySupervisor.UnmatchedOverrideHostnames()
			return routeCanaryOverrideHealth(unmatched, scanned)
		})
	}
	if internalRouteBackend != nil {
		healthProvider.RegisterCheck("internal_routing", func() HealthCheck {
			check := HealthCheck{Name: "internal_routing", Status: HealthStatusPass, Message: "nginx include directory and certificate files are ready"}
			if err := internalRouteBackend.HealthCheck(context.Background()); err != nil {
				check.Status = HealthStatusFail
				check.Message = err.Error()
			}
			return check
		})
	}
	if !dbAvailable {
		bgManager.RegisterWithOptions(newDatabaseRecoveryRunner(cfg.DB, 30*time.Second, logger), RunnerRequired(false))
		healthProvider.RegisterCheck("postgres_index", func() HealthCheck {
			check := HealthCheck{Name: "postgres_index", Status: HealthStatusWarn,
				Message: "optional PostgreSQL index is not attached; SQL-backed routes remain unavailable"}
			if db.CanceledPoolCleanupPending() {
				check.Message = "optional PostgreSQL index is not attached; canceled connection cleanup is pending"
				return check
			}
			for _, status := range bgManager.RunnerStatuses() {
				if status.Name == "database-recovery" && !status.StartedAt.IsZero() && !status.Running && status.LastError == nil {
					check.Message = "PostgreSQL migration recovered; SQL-backed routes attach on a subsequent daemon start"
					break
				}
			}
			return check
		})
	}

	catalog := nostrAdapter.NewKindCatalog()

	// Relay projection cache: applies decoded relay events to local repositories.
	// When DB is unavailable, appliers are skipped (tier1-only mode has no
	// projection cache). Uses in-memory meta repo so bootstrap can track
	// ordering without requiring Postgres.
	var bootstrapCache nostrAdapter.BootstrapCacheApplier
	if dbAvailable {
		projectionMetaRepo := newInMemoryProjectionMetaRepo()
		projectionCache := service.NewRelayProjectionCache(projectionMetaRepo, logger)
		projectionCache.RegisterProjectionAppliers(service.ProjectionCacheRepositories{
			Workers:      workerRepo,
			Services:     serviceRepo,
			Environments: envRepo,
			Builds:       buildRepo,
			Artifacts:    artifactRepo,
			Policies:     policyRepo,
		})
		bootstrapCache = &bootstrapCacheAdapter{cache: projectionCache}
		// Tombstones cached projections when their NIP-40 expiration passes.
		bgManager.RegisterWithOptions(projectionCache, RunnerRequired(false))
	}

	// Bahia self-identity publisher: emits 31410/31411/30360 events to relays.
	// Wired but gated behind nostrPub availability (requires relay connectivity).
	// The instance id is the public d tag of every status event: it is the
	// service pubkey, never key material (bahia-h9n7f).
	var bahiaStatusProjector *service.BahiaStatusProjector
	if nostrPub != nil && servicePubkey != "" {
		bahiaStatusProjector = service.NewBahiaStatusProjector(nostrPub, logger, servicePubkey)
	}

	controlPlaneAuthors := compactBootstrapAuthors([]string{servicePubkey, cfg.Nostr.OperatorRootPubkey}, cfg.Nostr.AuthorizedPubkeys, cfg.Auth.BootstrapOwnerPubkeys)
	bootstrapper := nostrAdapter.NewBootstrapper(relayPool, catalog, localEventStore, bootstrapCache, logger, nostrAdapter.BootstrapConfig{
		ProjectionAuthors:   compactBootstrapAuthors([]string{servicePubkey}),
		ControlPlaneAuthors: controlPlaneAuthors,
		SelfAuthors:         compactBootstrapAuthors([]string{servicePubkey}),
		Resume:              inboundSyncConfigScoped(cfg.Nostr.LocalStore, cfg.Nostr.ServiceRelays),
	})
	if rec != nil {
		rec.SetCanonicalReadiness(bootstrapper.ReadySignal())
	}
	if autoApplyExecutor != nil {
		autoApplyExecutor.Ready = bootstrapper.ReadySignal()
	}
	// Supervisors and stale-run health act on the local event store only after
	// its first relay catch-up.
	if staleRunDetector != nil {
		staleRunDetector.SetReadiness(bootstrapper.ReadySignal())
	}
	if routeCanarySupervisor != nil {
		routeCanarySupervisor.SetReadiness(bootstrapper)
	}
	if managedInstanceSupervisor != nil {
		managedInstanceSupervisor.SetReadiness(bootstrapper)
	}
	healthProvider.SetBootstrapFunc(func() (phase string, ready bool) {
		progress := bootstrapper.Progress()
		return string(progress.Phase), bootstrapper.Ready()
	})
	healthProvider.SetBootstrapDetailsFunc(func() map[string]string {
		progress := bootstrapper.Progress()
		details := map[string]string{}
		if progress.CurrentGroup != "" {
			details["current_group"] = progress.CurrentGroup
		}
		if len(progress.BlockingRelays) > 0 {
			details["blocking_relays"] = strings.Join(progress.BlockingRelays, ",")
		}
		if progress.LastError != "" {
			details["last_error"] = progress.LastError
		}
		return details
	})
	// Intent framework: TrustSet, IntentProcessor, ReadinessTracker.
	// These are wired unconditionally; domain handlers register at startup when
	// their domain is not listed in nostr.intent_domains_disabled.
	trustSet := controlplane.NewTrustSet(cfg.Nostr.AuthorizedPubkeys, logger,
		controlplane.WithBootstrapOwners(cfg.Nostr.BootstrapOwners))
	intentReadiness := controlplane.NewReadinessTracker()
	healthProvider.SetReadinessTracker(intentReadiness)
	enabledDomains := controlplane.BuildEnabledDomains(cfg.Nostr.IntentDomainsDisabled)
	if len(enabledDomains) > 0 {
		intentReadiness.RegisterFilter("intent-30900")
	}
	var intentStatus *controlplane.IntentStatusPublisher
	if nostrPub != nil && serviceKeyer != nil {
		intentStatus = controlplane.NewIntentStatusPublisher(
			func(ctx context.Context, ev nostr.Event) error {
				return nostrPub.PublishBeforeCommit(ctx, ev, "intent-status", nil)
			},
			serviceKeyer,
			logger,
		)
		intentStatus.SetBackupRunStatusGate(localOutbox.PublishUnadmittedBackupRunStatus)
	}
	intentProcessor := controlplane.NewIntentProcessor(
		trustSet, localEventStore, intentStatus,
		controlplane.IntentProcessorConfig{EnabledDomains: enabledDomains, Containment: identityContainment.RuntimeKillSwitch},
		logger,
	)

	// Readiness tracked by HealthProvider via ReadinessTracker.

	// Intent subscriber: runs when intent domains are enabled.
	// Author-scoped subscription via TrustSet, feeding the processor, marking
	// readiness after first catch-up.
	var intentSubscriber *controlplane.IntentSubscriber
	if len(enabledDomains) > 0 {
		intentSubscriber = controlplane.NewIntentSubscriber(
			controlPlanePool,
			localEventStore,
			trustSet,
			intentProcessor,
			intentReadiness,
			servicePubkey,
			logger,
		)
		bgManager.RegisterWithOptions(intentSubscriber, RunnerRequired(false))
	}

	// Intent authors syncer: on startup and whenever the
	// TrustSet changes, push the current set of intent-permitted pubkeys to
	// each Bahia-owned sidecar via NIP-86 setintentauthors.
	var intentAuthorsSyncer *controlplane.IntentAuthorsSyncer
	if len(enabledDomains) > 0 {
		intentAuthorsSyncer = buildIntentAuthorsSyncer(cfg, trustSet, secretText, logger)
		if intentAuthorsSyncer != nil {
			bgManager.RegisterWithOptions(intentAuthorsSyncer, RunnerRequired(false))
			healthProvider.RegisterCheck("intent_authors_sync", func() HealthCheck {
				status := HealthStatusPass
				if intentAuthorsSyncer.SyncStatus().OutOfSync {
					status = HealthStatusWarn
				}
				return HealthCheck{Name: "intent_authors_sync", Status: status}
			})
			// Wrap the org member repo so Postgres membership mutations
			// propagate to the sidecar's intent authors set in real time.
			if orgMemberRepo != nil {
				orgMemberRepo = controlplane.NewNotifyingOrgMemberRepository(orgMemberRepo, intentAuthorsSyncer)
			}
		}
	}

	// The nostr_events migration (internal/nostrmigration) is not on
	// the startup path: operators run it once with
	// `bahia-migrate nostr` (see docs/user-guide/cli-reference.md).
	bgManager.RegisterWithOptions(&bootstrapperRunner{
		bootstrapper:    bootstrapper,
		statusProjector: bahiaStatusProjector,
		catalogVersion:  catalog.Version,
		logger:          logger,
	}, RunnerRequired(false))

	continuityFailoverTrigger, err := service.NewFailoverTriggerEngine(
		continuityHeartbeatMonitor,
		continuityDefinitionStore,
		publisher,
		time.Minute,
		logger,
	)
	if err != nil {
		return nil, fmt.Errorf("creating continuity failover trigger engine: %w", err)
	}
	setupContinuityRuntimeSubscriptions(
		publisher,
		continuityDefinitionStore,
		continuityHeartbeatMonitor,
		continuityRecipeExecutor,
		continuityFailoverTrigger,
		logger,
	)
	bgManager.RegisterWithOptions(&failoverTriggerRunner{engine: continuityFailoverTrigger})

	var fipsRelayPool *nostrAdapter.RelayPool
	if cfg.FIPS.Enabled {
		fipsRelayPool = nostrAdapter.NewRelayPool(cfg.FIPS.RelayURLs, logger, poolOptions...)
		fipsRelayPool.Connect(ctx)
		fipsSubscriber := nostrAdapter.NewFIPSSubscriber(fipsRelayPool, workerRepo, logger,
			nostrAdapter.WithFIPSAppNamespace(cfg.FIPS.AppNamespace),
			nostrAdapter.WithFIPSAutoRegisterWorkers(cfg.FIPS.AutoRegisterWorkers),
			nostrAdapter.WithFIPSAllowedNpubs(cfg.FIPS.AllowedNpubs),
			nostrAdapter.WithFIPSWorkerUpdateHandler(func(_ context.Context, worker *domain.Worker, advert nostrAdapter.OverlayAdvert) {
				if worker == nil {
					return
				}
				logger.Info("FIPS overlay advert received",
					zap.String("worker_pubkey", worker.PubKey),
					zap.String("worker_name", worker.Name),
					zap.String("overlay_addr", worker.FIPSOverlayAddr),
					zap.Int("advert_version", advert.Version),
					zap.Int("transport_endpoints", len(advert.Endpoints)),
					zap.Strings("signal_relays", advert.SignalRelays),
				)
			}),
		)
		bgManager.RegisterWithOptions(&fipsSubscriberRunner{subscriber: fipsSubscriber})
		logger.Info("FIPS overlay advert subscriber registered", zap.Strings("relay_urls", cfg.FIPS.RelayURLs), zap.String("app_namespace", cfg.FIPS.AppNamespace))
	}

	backupRegistryRepo := repository.NewPgBackupControlPlaneRepository(pool)
	backupRegistry := service.NewBackupRegistryService(backupRegistryRepo, publisher, logger)
	registerSQLWorkflowRecoveryDegraded(healthProvider, logger, "backup_recovery", "backup run execution, restore and retention request intake, approvals, and recovery are paused until canonical credentials and execution checkpoints are available")
	registerSQLWorkflowRecoveryDegraded(healthProvider, logger, "backup_scheduler", "scheduled backups require canonical schedule and dispatch provenance")
	logger.Info("backup control plane registered", zap.String("backend", string(domain.BackupBackendKopia)))

	// Generic AI/ML registry foundation. Bucket-B keeps this additive and keeps
	// long-running orchestration on the existing LLM path until dedicated buckets.
	var pgMLRegistryRepo repository.MLRegistryRepository
	if dbAvailable {
		pgMLRegistryRepo = repository.NewPgMLRegistryRepository(pool)
	}
	mlRegistryRepo := repository.NewLocalMLRegistryRepository(localOutbox, pgMLRegistryRepo)
	mlRegistry := service.NewMLRegistryService(mlRegistryRepo, publisher, logger, service.WithMLEnvironmentRepository(envRepo))
	workerReadModelSvc := service.NewWorkerReadModelService(workerRepo, registry, mlRegistry, workerPolicySvc, service.NewMLPlacementService(workerRepo, logger, service.WithMLPlacementPressureThresholds(pressureThresholds)), logger)
	workerCleanupOrchestrator := service.NewWorkerCleanupOrchestrator(workerRepo, workerReadModelSvc, loomCleanupClient{client: loomClient}, publisher, service.WorkerCleanupConfig{Mode: cfg.WorkerCleanup.Mode, Cooldown: cfg.WorkerCleanup.Cooldown, TargetFreeGB: cfg.WorkerCleanup.TargetFreeGB, PaymentToken: cfg.WorkerCleanup.PaymentToken, RequiredSoftware: cfg.WorkerCleanup.RequiredSoftware, PressureThresholds: pressureThresholds}, logger)
	setupWorkerPressureSubscriptions(publisher, pressureMonitor, workerStatePublisher, workerCleanupStatePublisher, workerCleanupOrchestrator, workerRepo, logger)

	// LLM provisioning control plane.
	var llmRegistry *service.LLMRegistryService
	if cfg.LLM.Enabled && dbAvailable {
		llmRouteRepo := repository.NewPgLLMRouteRepository(pool)
		llmReleaseRepo := repository.NewPgLLMReleaseRepository(pool)
		llmIntentRepo := repository.NewPgLLMDeploymentIntentRepository(pool)
		llmRunRepo := repository.NewPgLLMDeploymentRunRepository(pool)
		llmObsRepo := repository.NewPgLLMRouteObservationRepository(pool)
		llmStateRepo := repository.NewPgLLMRouteStateRepository(pool)
		llmRegistry = service.NewLLMRegistryService(llmRouteRepo, llmReleaseRepo, envRepo, llmIntentRepo, llmRunRepo, llmObsRepo, llmStateRepo, publisher, logger)
		logger.Info("LLM control plane enabled", zap.String("default_gateway_ref", cfg.LLM.DefaultGatewayRef))
	}

	var dnsProjector *reconcile.DNSProjector
	var dnsReconciler *reconcile.DNSReconciler
	var dnsZones []domain.DNSZone
	var dnsResolver *dnsAdapter.StaticResolver
	var dnsOperator controlplane.DNSControlPlaneOperator
	var dnsBackendClosers []io.Closer
	var dnsAgentHealthReader *dnsAdapter.AgentHealthReader
	var dnsZoneSyncPublisher *dnsAdapter.DeferredZoneSyncPublisher
	if cfg.DNS.Enabled {
		// create agent health reader and deferred publisher for
		// capability-negotiated backend switching.
		dnsAgentHealthReader = dnsAdapter.NewAgentHealthReader(logger)
		dnsZoneSyncPublisher = &dnsAdapter.DeferredZoneSyncPublisher{}
		dnsZones, dnsResolver, dnsBackendClosers, err = buildDNSRuntime(ctx, cfg.DNS, controlPlaneRelays, serviceKeyer, servicePubkey, dnsAgentHealthReader, dnsZoneSyncPublisher, logger)
		if err != nil {
			return nil, err
		}
		for i := range dnsZones {
			if err := dnsZoneRepo.(*repository.LocalDNSZoneRepository).SeedConfigured(ctx, &dnsZones[i]); err != nil {
				return nil, fmt.Errorf("persisting configured DNS zone %q: %w", dnsZones[i].Name, err)
			}
		}
		persistedZones, err := dnsZoneRepo.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading persisted DNS zones: %w", err)
		}
		dnsZones = persistedZones
		dnsProjector = reconcile.NewDNSProjector(runtimeServiceRead, runtimeEnvironmentRead, runtimeStateRead, runtimeObservationRead, canonicalRuntime, canonicalRuntime, canonicalRuntime, cfg.DNS, logger)
		dnsProjector.SetManualEndpointSource(dnsEndpointRepo)
		dnsProjector.SetZoneSource(dnsZoneRepo)
		dnsProjector.SetContinuityStatusReader(continuityDNSStatusReader{reader: continuityStatusStore})
		dnsProjector.SetPolicySource(localDNSPolicyRepo)
		dnsReconciler = reconcile.NewDNSReconciler(dnsProjector, dnsZones, dnsResolverBridge{resolver: dnsResolver}, cfg.DNS.ReconcileInterval, logger)
		dnsReconciler.SetCanonicalReadiness(bootstrapper.ReadySignal())
		dnsReconciler.SetPublisher(publisher)
		dnsReconciler.SetPersistenceSources(dnsZoneRepo, dnsRecordOverrideRepo)
		dnsReconciler.SetupSubscriptions(publisher)
		dnsPersistence := controlplane.DNSPersistenceOperator(dnsRepositoryPersistenceAdapter{zones: dnsZoneRepo, overrides: dnsRecordOverrideRepo})
		dnsOperator = newDNSControlPlaneOperator(dnsReconciler, dnsZones, dnsResolver.Refs(), dnsPersistence, dnsPolicyRepo)
		configuredBackends := (configDNSBackendProjectionSource{backends: cfg.DNS.Backends, zones: dnsZones, resolver: dnsResolver}).ListDNSBackendStates(ctx)
		for i := range configuredBackends {
			if err := dnsBackendRepo.(*repository.LocalDNSBackendRepository).SeedConfigured(ctx, &configuredBackends[i]); err != nil {
				return nil, fmt.Errorf("persisting configured DNS backend %q: %w", configuredBackends[i].Ref, err)
			}
		}
		bgManager.RegisterWithOptions(dnsReconciler)

		// subscribe to NIP-38 agent health events so the daemon
		// reads agent health and capabilities from events instead of RPC.
		if dnsAgentHealthReader != nil {
			var agentPubkeys []string
			for _, backendCfg := range cfg.DNS.Backends {
				if backendCfg.Type == string(domain.DNSBackendTypeDnsmasqAgent) && backendCfg.AgentPubkey != "" {
					agentPubkeys = append(agentPubkeys, backendCfg.AgentPubkey)
				}
			}
			if len(agentPubkeys) > 0 {
				bgManager.RegisterWithOptions(&agentHealthSubscriber{
					pool:    controlPlanePool,
					pubkeys: agentPubkeys,
					reader:  dnsAgentHealthReader,
					logger:  logger,
				})
				logger.Info("DNS agent health subscriber registered", zap.Int("agents", len(agentPubkeys)))
			}
		}
		logger.Info("DNS orchestration enabled", zap.Int("zones", len(dnsZones)), zap.Strings("backends", dnsResolver.Refs()))
	}

	// Package repository control plane.
	var packageProjection repository.PackageControlPlaneRepository
	var packageRegistrySvc *service.PackageRegistryService
	if cfg.Packages.Enabled {
		packageProjection = repository.NewPgPackageControlPlaneRepository(pool)
		packageBackends, err := packagefactory.BuildRegistryWithSecrets(ctx, cfg.Packages, secretText)
		if err != nil {
			return nil, fmt.Errorf("building package backends: %w", err)
		}
		packageRegistrySvc, err = service.NewPackageRegistryService(cfg.Packages, packageBackends, packageProjection, nil, logger)
		if err != nil {
			return nil, fmt.Errorf("creating package registry service: %w", err)
		}
		logger.Info("package control plane enabled", zap.Int("backends", len(cfg.Packages.Backends)))
	}

	// Nostr read-model projector. This owns canonical 3196x projections and
	// the 310xx audit/activity feed for relay consumers. It publishes through
	// the control-plane outbox publisher, so every projection gets an outbox
	// row and per-relay retry to the control-plane relays.
	projectorOpts := []nostrAdapter.ProjectorOption{
		// Backup canonical records are published by BackupCanonicalPublisher,
		// wired to the registry.
		nostrAdapter.WithMLProjectionSource(mlRegistry),
		nostrAdapter.WithWorkerProjectionSource(workerRepo),
		// Worker read models are published directly from the mutation site.
		nostrAdapter.WithSystemDiscoveryConfig(cfg, true),
		nostrAdapter.WithAdvertisedRelaySource(relayTopology),
	}
	if dnsProjector != nil {
		projectorOpts = append(projectorOpts,
			nostrAdapter.WithDNSProjectionSource(dnsProjector),
			nostrAdapter.WithDNSZoneProjectionSource(staticDNSZoneProjectionSource{zones: dnsZones}),
			nostrAdapter.WithDNSBackendProjectionSource(localDNSBackendProjectionSource{repo: dnsBackendRepo, logger: logger}),
		)
	}
	// SBOM events are published from the SBOM orchestrator's mutation site.
	// Warm-start covers ALL cp-state domains: every domain's canonical
	// records are published from mutation sites, and warm-start re-publishes
	// only stale or missing records on restart.
	// Virtualization recovery must replay its signed intent and exact staged
	// outbox event, never let the generic projector re-sign an unproven cache
	// record with a new timestamp. Its receipt runner owns that domain.
	warmStartDomains := canonicalProjectorWarmStartDomains()
	if len(enabledDomains) == 0 {
		// No intent subscriber → readiness has no filters. Register and
		// immediately satisfy a sentinel so warm-start proceeds.
		intentReadiness.RegisterFilter("authoritative-warmstart")
		intentReadiness.MarkFilterReady("authoritative-warmstart")
	}
	projectorOpts = append(projectorOpts,
		nostrAdapter.WithProjectorSigner(serviceKeyer, servicePubkey),
		nostrAdapter.WithConfidentialStateHashKeys(systemKeys),
		nostrAdapter.WithReadinessTracker(intentReadiness),
		nostrAdapter.WithIntentDomains(warmStartDomains),
	)
	// The projector's memory of what it published is its own latest events
	// in the local event store, never PostgreSQL.
	projectionHistory := nostrAdapter.NewLocalEventRepository(localEventStore, nil).Authored(servicePubkey)
	projectorOpts = append(projectorOpts, nostrAdapter.WithObservedDeploymentState(localEventStore))
	projectorSource, projectorSourceErr := registry.ProjectionSource()
	if projectorSourceErr != nil {
		logger.Info("SQL-backed projector source unavailable; canonical local history remains active", zap.Error(projectorSourceErr))
	}
	nostrProjector := nostrAdapter.NewProjector(cfg.Nostr, projectorSource, controlPlanePub, projectionHistory, logger, projectorOpts...)
	controlPlanePub.OnDeliveryAbandoned(nostrProjector.ForgetAbandonedProjection)
	relayTopology.SetAdvertiser(nostrProjector.PublishAdvertisedRelays)

	// F74b: mutation-bound publishers for package intent/approval and tool
	// provisioning. OCK is installed below before any ingress starts.
	f74bCanonical := nostrAdapter.NewF74bCanonicalPublisher(nostrProjector, nil)
	if packageProjection != nil {
		packageAuth, ok := packageProjection.(repository.PackageAuthorizationStore)
		if !ok {
			return nil, fmt.Errorf("package projection lacks authorization store")
		}
		packageProjection = nostrAdapter.NewCanonicalPackageRepository(packageProjection, packageAuth, f74bCanonical)
	}
	if toolProvisionRepo != nil {
		toolProvisionRepo = nostrAdapter.NewCanonicalToolRepository(toolProvisionRepo, f74bCanonical)
	}

	// Relay-first write path: when mode is not "full" OR when explicitly enabled,
	// wrap registry mutations so relay publish must succeed before local DB writes.
	// In full mode, this defaults off for backward compatibility with existing
	// DB-first semantics. Set mode to degraded/emergency or configure
	// relay_canonical_writes: true to activate.
	// The records go to the control-plane relays the projector publishes the
	// same coordinates to, built and signed through the projector's own
	// builders and coordinate state, so both writers emit one record shape
	// and a projection of an unchanged state is not re-signed. Once the
	// quorum accepted, the control-plane outbox retries the remaining relays.
	var relayFirstRegistry *service.RelayFirstRegistry
	var hostnameStatePublisher *nostrAdapter.RelayFirstStatePublisher
	if cfg.Nostr.PublishEnabled || cfg.Mode == "" || cfg.Mode == "full" {
		statePublisher := nostrAdapter.NewRelayFirstStatePublisher(nostrProjector, controlPlanePub)
		hostnameStatePublisher = statePublisher
		relayFirstRegistry = service.NewRelayFirstRegistry(registry, statePublisher, logger)
		// wire the cp-state publisher for build/artifact/intent/run
		// families so RegistryService publishes canonical state directly from
		// its mutation methods.
		registry.SetCPStatePublisher(statePublisher)
		logger.Info("relay-first write path enabled for core registry mutations",
			zap.String("mode", "full"))
	}
	// register environment intent handler when "environment" is
	// enabled by the computed domain set. Uses the relay-first registry (which publishes the
	// canonical 30900 via PublishBeforeCommit) or falls back to the plain
	// registry when relay-first is not configured.
	if enabledDomains["environment"] {
		var envRegistry service.EnvironmentIntentRegistry
		if relayFirstRegistry != nil {
			envRegistry = relayFirstRegistry
		} else {
			envRegistry = registry
		}
		envHandler := controlplane.NewEnvironmentIntentHandler(
			envRegistry,
			nil, // statePublisher: the relay-first registry handles publishing
			logger,
			workerRepo,
		)
		intentProcessor.RegisterHandler("environment", envHandler)
		logger.Info("environment intent handler registered")
	}

	// wire the reconciler's direct state publisher and tombstone
	// handler so runtime state is published to relays without the projector.
	if rec != nil && relayFirstRegistry != nil {
		statePublisher := nostrAdapter.NewRelayFirstStatePublisher(nostrProjector, controlPlanePub)
		rec.SetRuntimeStatePublisher(statePublisher)
		tombstoneHandler := reconcile.NewStateTombstoneHandler(statePublisher, logger)
		tombstoneHandler.SetupSubscriptions(publisher)
		if canonicalRuntime != nil && stateRepo != nil && obsRepo != nil {
			desired := reconcile.NewDesiredStatePublisher(stateRepo, obsRepo, canonicalRuntime, statePublisher, logger)
			desired.SetupSubscriptions(publisher)
			rec.SetDesiredStatePublisher(desired)
		}
		logger.Info("runtime state direct publisher and tombstone handler wired")
	}

	nostrProjector.SetupSubscriptions(publisher)

	// --- Adoption is relay-canonical ---
	// Every record an adoption produces is published as signed cp-state
	// through the projector's outbox before the optional SQL index is
	// written, and adoption plans from the daemon's canonical records in the
	// local event store, so it needs the service key but no database. The
	// confidential encryptor (imported secret references) is installed below,
	// where it is created.
	var adoptionCanonical *nostrAdapter.AdoptionCanonicalPublisher
	if cfg.Adoption.Enabled && !supervisionFromLocalState {
		logger.Warn("adoption is disabled: the daemon has no service key to read its canonical state with", zap.Error(supervisionStateErr))
	}
	if cfg.Adoption.Enabled && supervisionFromLocalState {
		adoptionCanonical = nostrAdapter.NewAdoptionCanonicalPublisher(nostrProjector, logger)
		adoptionOptions := []service.AdoptionServiceOption{
			service.WithAdoptionRuntimeConfig(cfg.Runtime, cfg.Adoption.AllowRawDockerHosts),
			service.WithAdoptionComposeTakeoverPolicy(cfg.Adoption.AllowComposeTakeover),
			service.WithAdoptionComposeRoot(cfg.Adoption.ComposeRoot),

			service.WithAdoptionOrganizations(orgRepo),
		}
		if dbAvailable && pool != nil {
			adoptionOptions = append(adoptionOptions, service.WithAdoptionIndex(service.AdoptionIndexRepositories{
				Services: serviceRepo, Environments: envRepo, Builds: buildRepo, Artifacts: artifactRepo,
				DeploymentUnits: deploymentUnitRepo, State: stateRepo, Observations: obsRepo,
				AdoptedIdentities: repository.NewPgAdoptedRuntimeIdentityRepository(pool),
				Tx:                repository.NewPgTxExecutor(pool),
			}))
		}
		adoptionSvc = service.NewAdoptionService(adoptionCanonical, service.NewLocalAdoptionView(localSupervisionState), publisher, logger, adoptionOptions...)
		if dbAvailable && pool != nil {
			adoptionIndex := adoptionSvc
			nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
				if err := adoptionIndex.RebuildIndex(ctx); err != nil {
					logger.Warn("adoption SQL index rebuild failed", zap.Error(err))
				}
			})
		}
	}
	healthProvider.RegisterCheck("adoption", func() HealthCheck {
		check := HealthCheck{Name: "adoption", Status: HealthStatusPass, Message: "adoption publishes canonical cp-state per resource before the optional SQL index",
			Details: map[string]string{"sql_index": fmt.Sprintf("%t", dbAvailable && pool != nil)}}
		if !cfg.Adoption.Enabled {
			check.Message = "adoption disabled by configuration"
			check.Details["availability"] = "disabled"
		} else if err := adoptionSvc.Ready(); err != nil {
			check.Message = "adoption unavailable: " + err.Error()
			check.Details["availability"] = "unavailable"
		}
		return check
	})

	// Virtualization resource and operation intents use canonical 30900 state,
	// durable local receipts and relay OK proof. The SQL-first runtime stays off.
	if enabledDomains["virtualization"] {
		virtualizationHandler := controlplane.NewVirtualizationIntentHandler(controlplane.VirtualizationIntentDependencies{
			Outbox: localOutbox, Events: localEventStore, Signer: serviceKeyer,
			Target: controlPlanePub.Target(),
			Publish: func(ctx context.Context, ev nostr.Event) error {
				return controlPlanePub.PublishProjection(ctx, ev, "virtualization", nil)
			},
			ProviderForHost: func(ctx context.Context, host domain.VirtualizationHost) (domain.PersistentVMProvider, error) {
				return buildCanonicalVirtualizationProvider(ctx, cfg.Virtualization, auditEventRepo, host, logger)
			},
		})
		intentProcessor.RegisterHandler("virtualization", virtualizationHandler)
		recovery := &virtualizationRecoveryRunner{handler: virtualizationHandler, processor: intentProcessor, wake: make(chan struct{}, 1), logger: logger}
		controlPlanePub.OnDelivered(func(ev nostr.Event) {
			if virtualizationStateEvent(ev) {
				recovery.Notify()
			}
		})
		nostrProjector.AddPostWarmStartHook(func(context.Context) { recovery.Notify() })
		bgManager.RegisterWithOptions(recovery, RunnerRequired(false))
	}

	// --- Backup canonical publisher and intent handler ---
	// BackupCanonicalPublisher follows the MLCanonicalPublisher pattern: holds
	// a *Projector reference and publishes through the shared signing/outbox
	// pipeline. The cpStateFamilies table is the single envelope source.
	backupCanonical := nostrAdapter.NewBackupCanonicalPublisher(nostrProjector, logger)
	backupCanonical.SetRunAdmissionPublisher(controlPlanePub)
	var backupHistory *nostrAdapter.BackupRunHistoryRunner
	if enabledDomains["backup"] && localEventStore != nil {
		var err error
		backupHistory, err = nostrAdapter.NewBackupRunHistoryRunner(localOutbox, controlPlanePool, localEventStore, logger)
		if err != nil {
			return nil, fmt.Errorf("configure backup run history: %w", err)
		}
		backupCanonical.SetRunPendingWake(backupHistory.Wake)
		bgManager.RegisterWithOptions(backupHistory, RunnerRequired(false))
		healthProvider.RegisterCheck("backup_run_history", func() HealthCheck {
			message := "backup run admission disabled by default"
			if cfg.BackupRun.AsyncIntakeEnabled {
				message = "backup run history and fenced admission available"
			}
			if last := backupHistory.LastError(); last != "" {
				message += "; " + last
			}
			return HealthCheck{Name: "backup_run_history", Status: HealthStatusWarn, Message: message}
		})
	}
	backupCanonical.SetRunVerifier(backupRegistry)
	backupCanonical.SetRuntimeObservationSource(backupRegistry)
	backupRegistry.SetCanonicalPublisher(backupCanonical)
	if enabledDomains["backup"] && intentStatus != nil && nostrPub != nil {
		backupStatus, err := controlplane.NewBackupRunStatusReconciler(localOutbox, intentStatus, nostrPub.Target(), nostrPub.Wake, localEventStore, logger)
		if err != nil {
			return nil, fmt.Errorf("configure backup run status reconciliation: %w", err)
		}
		if backupHistory != nil {
			backupHistory.SetStatusWake(backupStatus.Wake)
		}
		controlPlanePub.OnDelivered(backupStatus.Notify)
		controlPlanePub.OnDeliveryAbandoned(backupStatus.Notify)
		bgManager.RegisterWithOptions(backupStatus)
		healthProvider.RegisterCheck("backup_run_status", func() HealthCheck {
			if backupStatus.LastError() != "" {
				return HealthCheck{Name: "backup_run_status", Status: HealthStatusWarn,
					Message: "backup run accepted-status reconciliation delayed"}
			}
			return HealthCheck{Name: "backup_run_status", Status: HealthStatusPass,
				Message: "backup run accepted-status reconciler available"}
		})
	}
	backupRunReceipts, backupReceiptErr := controlplane.NewLocalBackupRunReceipts(localEventStore, localOutbox, servicePubkey)
	if backupReceiptErr != nil {
		logger.Warn("backup run canonical receipt reader unavailable", zap.Error(backupReceiptErr))
	}
	backupOwnerReader, backupOwnerErr := controlplane.NewLocalBackupOwnershipReader(localEventStore, servicePubkey)
	if backupOwnerErr != nil {
		logger.Warn("backup canonical ownership reader unavailable", zap.Error(backupOwnerErr))
	}
	var backupConfigReader controlplane.BackupConfigReader
	var backupConfigIndex controlplane.BackupConfigIndex
	if backupOwnerReader != nil {
		backupConfigReader, _ = backupOwnerReader.(controlplane.BackupConfigReader)
	}
	if dbAvailable {
		backupConfigIndex = backupRegistryRepo
		if rebuilder, ok := backupOwnerReader.(controlplane.BackupConfigRebuilder); ok {
			nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
				if err := rebuilder.RebuildConfigIndex(ctx, backupConfigIndex); err != nil {
					logger.Warn("backup SQL config index replay failed", zap.Error(err))
				}
			})
		}
	}
	if cfg.BackupRun.AsyncIntakeEnabled {
		if !enabledDomains["backup"] || !cfg.Nostr.PublishEnabled || backupHistory == nil || backupRunReceipts == nil ||
			secretValues == nil || secretText == nil || secretResolver == nil || runtimeApplyLock == nil ||
			serviceKeyer == nil || nostrPub == nil || controlPlanePub == nil || intentStatus == nil || backupRegistry == nil ||
			cfg.Nostr.ServiceSignerMethod() == config.NostrSignerLocal || servicePubkey == "" ||
			controlPlanePool == nil || relayPool == nil || len(controlPlanePool.URLs()) == 0 || len(relayPool.URLs()) == 0 {
			return nil, fmt.Errorf("bahia-cd0wr: backup async intake requires enabled domain, signer-enforced single writer, Signet, local outbox, relay history/quorum, and executor fence")
		}
		if err := localOutbox.VerifyBackupRunAdmissionReady(); err != nil {
			return nil, fmt.Errorf("bahia-cd0wr: backup async intake local ledger: %w", err)
		}
		if _, err := exec.LookPath("kopia"); err != nil {
			return nil, fmt.Errorf("bahia-cd0wr: backup async intake requires Kopia binary: %w", err)
		}
	}
	// Register the intent handler when the backup domain is enabled.
	if enabledDomains["backup"] && backupRegistry != nil {
		backupHandler := controlplane.NewBackupIntentHandler(
			controlplane.BackupIntentHandlerConfig{
				Registry:                 backupRegistry,
				SQLRepositoryUnavailable: !dbAvailable,
				Definitions:              backupRegistry,
				Publisher:                backupCanonical,
				RunReceipts:              backupRunReceipts,
				RunAdmission:             backupCanonical,
				RunPending:               backupCanonical,
				RunCredentialRecords:     secretText,
				OwnerReader:              backupOwnerReader,
				ConfigReader:             backupConfigReader,
				ConfigIndex:              backupConfigIndex,
				RunAsyncIntakeEnabled:    cfg.BackupRun.AsyncIntakeEnabled,
				Status:                   intentStatus,
				Logger:                   logger,
			},
		)
		intentProcessor.RegisterHandler("backup", backupHandler)
		if cfg.BackupRun.AsyncIntakeEnabled {
			backupHistory.SetAdmission(backupHandler.AdmitPendingRun)
			backupExecutor, err := controlplane.NewBackupRunExecutor(localOutbox, intentStatus, backupCanonical,
				backupAdapter.NewKopiaBackend(), secretText, secretResolver, runtimeApplyLock,
				controlPlanePub.Target(), nostrPub.Target(),
				func(ctx context.Context, ev nostr.Event, entityType string) error {
					if ev.Kind == 30315 {
						return nostrPub.Enqueue(ctx, ev, entityType, nil)
					}
					return controlPlanePub.Enqueue(ctx, ev, entityType, nil)
				}, logger)
			if err != nil {
				return nil, fmt.Errorf("configure canonical backup executor: %w", err)
			}
			controlPlanePub.OnDelivered(backupExecutor.Notify)
			nostrPub.OnDelivered(backupExecutor.Notify)
			bgManager.RegisterWithOptions(backupExecutor)
			healthProvider.RegisterCheck("backup_run_executor", func() HealthCheck {
				if last := backupExecutor.LastError(); last != "" {
					return HealthCheck{Name: "backup_run_executor", Status: HealthStatusWarn, Message: last}
				}
				return HealthCheck{Name: "backup_run_executor", Status: HealthStatusPass, Message: "canonical single-snapshot executor available"}
			})
		}
		logger.Info("backup intent handler registered")
	}
	// --- end B1 wiring ---

	var dnsCanonicalPub *nostrAdapter.DNSCanonicalPublisher
	// wire canonical DNS publisher. The reconciler calls this after
	// each material reconcile so DNS records publish once per mutation instead
	// of O(fleet) per projector tick.
	if dnsReconciler != nil {
		dnsCanonicalPub = nostrAdapter.NewDNSCanonicalPublisher(nostrProjector, logger)
		if err := dnsCanonicalPub.HydrateFromStore(ctx); err != nil {
			logger.Warn("DNS canonical publisher hydration failed", zap.Error(err))
		}
		dnsReconciler.SetCanonicalPublisher(dnsCanonicalPub)
		// Wire the deferred zone sync publisher to the real canonical publisher
		// so the capability-aware backend can publish zone sync events.
		if dnsZoneSyncPublisher != nil {
			dnsZoneSyncPublisher.SetDelegate(dnsCanonicalPub)
		}
		logger.Info("DNS canonical publisher wired to reconciler")
	}

	// --- DNS intent registration ---
	if enabledDomains["dns"] && nostrProjector.Enabled() && dnsOperator != nil && dnsCanonicalPub != nil {
		mutations := &service.DNSMutationService{Zones: dnsZoneRepo, Policies: dnsPolicyRepo, Endpoints: dnsEndpointRepo, Backends: dnsBackendRepo, Canonical: dnsCanonicalPub, Reconciler: dnsOperator.(service.DNSMutationReconciler)}
		intentProcessor.RegisterHandler("dns", controlplane.NewDNSIntentHandler(dnsOperator, dnsCanonicalPub, mutations))
	}
	// --- end DNS intent registration ---

	if enabledDomains["hostname"] && publicRoutePlanner != nil && hostnameStatePublisher != nil {
		hostnameHandler, err := controlplane.NewHostnameIntentHandler(localEventStore, servicePubkey, hostnameStatePublisher, publicRoutePlanner, trustSet, bootstrapper.Ready)
		if err != nil {
			return nil, fmt.Errorf("configure canonical hostname intent: %w", err)
		}
		publicRoutePlanner.SetClaimChecker(hostnameHandler.RequireClaim)
		publicRoutePlanner.SetReleaseChecker(hostnameHandler.RequireReleased)
		intentProcessor.RegisterHandler("hostname", hostnameHandler)
	}

	// register service domain intent handler.
	// Uses the relay-first registry when available (canonical 30900 published
	// before DB write), falling back to the plain registry.
	{
		var serviceMutationBackend controlplane.RegistryMutationBackend = registry
		if relayFirstRegistry != nil {
			serviceMutationBackend = relayFirstRegistry
		}
		serviceIntentHandler := controlplane.NewServiceIntentHandler(
			controlplane.ServiceIntentHandlerConfig{
				Registry: serviceMutationBackend,
				Reader:   serviceRepo,
				Logger:   logger,
			},
		)
		intentProcessor.RegisterHandler("service", serviceIntentHandler)
	}

	// --- D76 artifact intent registration (separate from D77 build handlers) ---
	// RegistryService owns build/artifact cp-state publication. Do not pass its
	// relay-first wrapper here: that would invoke the same publisher twice.
	var artifactIntentHandler *controlplane.ArtifactIntentHandler
	if enabledDomains["artifact"] {
		artifactIntentHandler = controlplane.NewArtifactIntentHandler(registry, serviceRepo)
		intentProcessor.RegisterHandler("artifact", artifactIntentHandler)
	}
	if enabledDomains["adoption"] && adoptionSvc != nil {
		intentProcessor.RegisterHandler("adoption", controlplane.NewAdoptionIntentHandler(adoptionSvc, cfg.Adoption.AllowedPubkeys))
	}
	// --- end D76 artifact intent registration ---

	// PolicyStatePublisher emits canonical 30900 records via PublishBeforeCommit.
	// Fingerprint dedupe prevents duplicate publishes for the same entity revision.
	var policyPublisher controlplane.PolicyStatePublisher
	if nostrPub != nil && serviceKeyer != nil {
		var policyPubMu sync.Mutex
		policyFingerprints := make(map[string]struct{})
		policyLastPublishedAt := make(map[uuid.UUID]nostr.Timestamp)
		policyPublisher = func(ctx context.Context, policy *domain.DeploymentPolicy, deleted bool) error {
			fp := fmt.Sprintf("%s:%t:%d", policy.ID, deleted, policy.UpdatedAt.UnixNano())
			policyPubMu.Lock()
			if _, dup := policyFingerprints[fp]; dup {
				policyPubMu.Unlock()
				return nil // already published for this mutation
			}
			policyFingerprints[fp] = struct{}{}
			// Monotonic timestamp: relays replace an addressable event only
			// with a newer event on the same (kind, pubkey, d) coordinate.
			createdAt := nostr.Now()
			if last := policyLastPublishedAt[policy.ID]; createdAt <= last {
				createdAt = last + 1
			}
			policyLastPublishedAt[policy.ID] = createdAt
			policyPubMu.Unlock()
			recordTags, recordContent := controlplane.PolicyRegistryRecord(policy, deleted)
			deletedStr := "false"
			if deleted {
				deletedStr = "true"
			}
			tags := nostr.Tags{
				{"d", policy.ID.String()},
				{"domain", "policy"},
				{"schema", "bahia.cp-state.v1"},
				{"legacy_kind", fmt.Sprintf("%d", nostrAdapter.KindPolicyRegistry)},
				{"deleted", deletedStr},
				{"t", kinds.CPStateTopicPolicyRegistry},
			}
			tags = append(tags, recordTags...)
			ev := nostr.Event{
				Kind:      nostr.Kind(nostrAdapter.KindCASControlState),
				CreatedAt: createdAt,
				Tags:      tags,
				Content:   recordContent,
			}
			if err := controlplane.SignGoNostrEvent(ctx, serviceKeyer, &ev); err != nil {
				return fmt.Errorf("sign policy state event: %w", err)
			}
			return nostrPub.PublishBeforeCommit(ctx, ev, "policy", &policy.ID)
		}
	}
	// Register the intent handler when the policy domain is enabled.
	if enabledDomains["policy"] && policySvc != nil {
		intentProcessor.RegisterHandler("policy", controlplane.NewPolicyIntentHandler(
			controlplane.PolicyIntentHandlerConfig{
				Policies:  policySvc,
				Evaluator: policySvc,
				Publish:   policyPublisher,
				Status:    intentStatus,
				Logger:    logger,
			},
		))
		logger.Info("policy intent handler registered")
	}

	// LLMRouteStatePublisher for canonical 30900 via PublishBeforeCommit.
	// Created unconditionally so both the (non-intent) ContextVM path and
	// the intent handler path use the same sign-and-publish closure.
	var llmRoutePublisher controlplane.LLMRouteStatePublisher
	if nostrPub != nil && serviceKeyer != nil && llmRegistry != nil {
		var llmPubMu sync.Mutex
		llmFingerprints := make(map[string]struct{})
		llmLastPublishedAt := make(map[uuid.UUID]nostr.Timestamp)
		llmRoutePublisher = func(ctx context.Context, route *domain.LLMRoute, deleted bool) error {
			fp := fmt.Sprintf("%s:%t:%d", route.ID, deleted, route.UpdatedAt.UnixNano())
			llmPubMu.Lock()
			if _, dup := llmFingerprints[fp]; dup {
				llmPubMu.Unlock()
				return nil
			}
			llmFingerprints[fp] = struct{}{}
			createdAt := nostr.Now()
			if last := llmLastPublishedAt[route.ID]; createdAt <= last {
				createdAt = last + 1
			}
			llmLastPublishedAt[route.ID] = createdAt
			llmPubMu.Unlock()
			recordTags, recordContent := controlplane.LLMRouteRegistryRecord(route, deleted)
			deletedStr := "false"
			if deleted {
				deletedStr = "true"
			}
			tags := nostr.Tags{
				{"d", route.ID.String()},
				{"domain", "llm-route"},
				{"schema", "bahia.cp-state.v1"},
				{"legacy_kind", fmt.Sprintf("%d", nostrAdapter.KindLLMRouteRegistry)},
				{"deleted", deletedStr},
				{"t", kinds.CPStateTopicLLMRoute},
			}
			tags = append(tags, recordTags...)
			ev := nostr.Event{
				Kind:      nostr.Kind(nostrAdapter.KindCASControlState),
				CreatedAt: createdAt,
				Tags:      tags,
				Content:   recordContent,
			}
			if err := controlplane.SignGoNostrEvent(ctx, serviceKeyer, &ev); err != nil {
				return fmt.Errorf("sign LLM route state event: %w", err)
			}
			return nostrPub.PublishBeforeCommit(ctx, ev, "llm_route", &route.ID)
		}
	}
	// Register the intent handler when the llm domain is enabled.
	var llmIntentHandler *controlplane.LLMRouteIntentHandler
	if enabledDomains["llm"] && cfg.LLM.Enabled {
		llmIntentHandler = controlplane.NewLLMRouteIntentHandler(
			controlplane.LLMRouteIntentHandlerConfig{
				DeploymentUnavailableReason: "bahia-4f10q.2.2: LLM deployment execution is paused until canonical signed-intent recovery is available",
				Routes:                      llmRegistry,
				Publish:                     llmRoutePublisher,
				Status:                      intentStatus,
				Logger:                      logger,
			},
		)
		intentProcessor.RegisterHandler("llm", llmIntentHandler)
		logger.Info("LLM route intent handler registered")
	}
	// register package intent handler, publishing through the
	// shared cp-state path (controlStateEnvelope + publishAuthoritative).
	if enabledDomains["package"] && packageRegistrySvc != nil {
		packageAuthStore, _ := packageProjection.(repository.PackageAuthorizationStore)
		var packageWriter controlplane.PackageCPStateWriter
		if nostrProjector != nil && controlPlanePub != nil {
			packageWriter = nostrAdapter.NewRelayFirstStatePublisher(nostrProjector, controlPlanePub)
		}
		intentProcessor.RegisterHandler("package", controlplane.NewPackageIntentHandler(
			controlplane.PackageIntentHandlerConfig{
				PackageService: packageRegistrySvc,
				Projection:     packageProjection,
				Store:          packageAuthStore,
				Writer:         packageWriter,
				StatePublisher: f74bCanonical,
				Status:         intentStatus,
				Gate:           controlplane.NewFleetOperatorGate(cfg.Nostr.AuthorizedPubkeys),
				Logger:         logger,
			},
		))
		logger.Info("package intent handler registered")
	}

	// unified confidential cp-state crypto.
	// Per-org content key (OCK) encrypted with XChaCha20-Poly1305 AEAD.
	// OCK distributed to org members + service via NIP-44 through signer interface.
	// Records in the older O1 (sha256-derived key) and N1 (NIP-44
	// self-encryption) formats are read through the dual-read encryptor below.
	legacyO1Encryptor, legacyO1Blocked := legacyO1OrgStateDecryptor(serviceKeyer)
	if legacyO1Blocked != nil {
		logger.Warn("legacy O1 org-state reads blocked: O1 records fail until the raw-key migration lands", zap.Error(legacyO1Blocked))
	}

	// create OCKManager and ConfidentialEncryptor.
	var confidentialEncryptor *controlplane.ConfidentialEncryptor
	var ockManager *controlplane.OCKManager
	if serviceKeyer != nil && servicePubkey != "" {
		ockHistory := nostrAdapter.NewProjectorOCKEnvelopeHistory(projectionHistory)
		ockMemberSource := controlplane.NewTrustSetMemberSource(trustSet, orgMemberRepo)
		ockManager = controlplane.NewOCKManager(controlplane.OCKManagerConfig{
			Signer:        serviceKeyer,
			ServicePubkey: servicePubkey,
			Publisher:     nostrProjector, // implements OCKEnvelopePublisher via structural typing
			History:       ockHistory,     // implements OCKEnvelopeHistory via structural typing
			Members:       ockMemberSource,
			Logger:        logger,
		})
		registerOCKRotationHealthCheck(healthProvider, ockManager.PendingRotations)
		confidentialEncryptor = controlplane.NewConfidentialEncryptor(ockManager, logger)
		f74bCanonical.SetEncryptor(confidentialEncryptor)
	} else if enabledDomains["org"] {
		logger.Error("org domain requires control-plane signer for confidential state; " +
			"disabling org domain to prevent plaintext state publication")
		delete(enabledDomains, "org")
	}

	// SoulFactory is built here, after the confidential encryptor, because
	// its canonical adapter-ledger records are fleet-OCK encrypted
	// Nothing earlier depends on the runtime, and its runners
	// are registered before the background manager starts.
	soulFactorySeams := soulFactorySagaSeams{Events: localEventStore, Publisher: nostrPub, ServicePubkey: servicePubkey}
	if confidentialEncryptor != nil {
		soulFactorySeams.LedgerEncryptor = confidentialEncryptor
	}
	var soulFactoryRuntime *soulFactoryRuntime
	soulFactoryRuntime, err = buildSoulFactoryRuntime(ctx, cfg, registry, agentRuntimeReleaseSvc, deploymentUnitRepo, soulFactorySeams, logger)
	if err != nil {
		return nil, fmt.Errorf("configuring SoulFactory OpenClaw runtime: %w", err)
	}
	soulFactoryRuntimeReleased := false
	defer func() {
		if !soulFactoryRuntimeReleased && soulFactoryRuntime != nil && soulFactoryRuntime.close != nil {
			_ = soulFactoryRuntime.close()
		}
	}()
	if soulFactoryRuntime != nil {
		telemetryProvider.SetOpenClawSagaExporter(soulFactoryRuntime.sagaMonitor.WritePrometheus)
		bgManager.RegisterWithOptions(soulFactoryRuntime.connection, RunnerRequired(false))
		registerSignetHealthCheck(healthProvider, soulFactoryRuntime.connection)
		bgManager.RegisterWithOptions(soulFactoryRuntime.runner)
		logger.Info("SoulFactory reactor registered", zap.Bool("enabled", cfg.SoulFactory.Enabled))
	}

	// Hourly retention: one housekeeping wakeup for every record whose expiry
	// no event signals. ContextVM responses need the SQL store; OpenClaw saga
	// runs and their adapter-ledger records need only the
	// SoulFactory runtime, so the runner is registered whenever either exists.
	var retentionTasks []RetentionTask
	if contextVMResponseStore != nil {
		retentionTasks = append(retentionTasks, ContextVMResponseRetention{Pruner: contextVMResponseStore, Retention: defaultContextVMResponseRetention})
	}
	if soulFactoryRuntime != nil && soulFactoryRuntime.retention != nil {
		retentionTasks = append(retentionTasks, soulFactoryRuntime.retention)
	}
	if len(retentionTasks) > 0 {
		runner := NewRetentionRunner(defaultRetentionInterval, logger, retentionTasks...)
		runner.SetEvidenceHold(identityContainment.Active)
		bgManager.RegisterWithOptions(runner, RunnerRequired(false))
	}

	// create encrypted canonical publisher for org state.
	var orgCanonicalPub *nostrAdapter.OrgCanonicalPublisher
	if nostrProjector != nil && confidentialEncryptor != nil {
		orgCanonicalPub = nostrAdapter.NewOrgCanonicalPublisher(nostrProjector, confidentialEncryptor, logger)
		if orgRepo != nil {
			orgCanonicalPub.SetStrictRevocationLookup(func(ctx context.Context, orgID uuid.UUID) (bool, error) {
				org, err := orgRepo.GetByID(ctx, orgID)
				if err != nil {
					return false, err
				}
				return org.StrictRevocation, nil
			})
		}
	}

	// register org intent handler when "org" is enabled.
	// The handler processes org/member/invite intents and publishes canonical
	// cp-state through the OrgCanonicalPublisher with encrypted content.
	if enabledDomains["org"] && orgRepo != nil && orgMemberRepo != nil && orgInviteRepo != nil {
		orgHandler := controlplane.NewOrgIntentHandler(controlplane.OrgIntentHandlerConfig{
			Orgs:      orgRepo,
			Members:   orgMemberRepo,
			Invites:   orgInviteRepo,
			Publisher: orgCanonicalPub,
			Status:    intentStatus,
			Logger:    logger,
			OnMemberChange: func(orgID uuid.UUID) {
				// Rebuild relay members for this org from Postgres (interim
				// until the local store hydration replaces this). The published
				// encrypted events are the source of truth; the callback fires
				// after both Postgres and relay publishes complete.
				members, err := orgMemberRepo.ListByOrg(ctx, orgID)
				if err != nil {
					logger.Warn("failed to list org members for TrustSet update",
						zap.String("org_id", orgID.String()), zap.Error(err))
					return
				}
				roleMap := make(map[string]domain.Role, len(members))
				for _, m := range members {
					roleMap[m.Pubkey] = m.Role
				}
				trustSet.SetRelayMembers(orgID.String(), roleMap)
				if intentAuthorsSyncer != nil {
					intentAuthorsSyncer.Notify()
				}
				logger.Debug("TrustSet relay members updated for org",
					zap.String("org_id", orgID.String()),
					zap.Int("member_count", len(members)))
			},
		})
		intentProcessor.RegisterHandler("org", orgHandler)
		logger.Info("org intent handler registered")
	}

	// gift-wrapped intent ingress for sensitive domains.
	// Shared by O1 (org) and N1 (secret, notification). Plaintext 30900 intents
	// for these domains are rejected with a bounded status.
	var giftWrapIngress *controlplane.IntentGiftWrapIngress
	if serviceKeyer != nil {
		giftWrapIngress = controlplane.NewIntentGiftWrapIngress(controlplane.IntentGiftWrapIngressConfig{
			Signer:           serviceKeyer,
			Processor:        intentProcessor,
			SensitiveDomains: []string{"org", "secret", "notification", "relay", "hiveci-policy"},
			Logger:           logger,
		})
		intentProcessor.SetGiftWrapIngress(giftWrapIngress)
		logger.Info("gift-wrap intent ingress registered for sensitive domains")
	}
	// relay member event handler for TrustSet hydration from
	// encrypted membership events. Wired for warm-start and
	// live member publishes. Even when Postgres is configured, the relay
	// source has highest precedence in TrustSet resolution.
	// Uses the confidential encryptor with an O1-format fallback for
	// dual-read.
	var relayMemberEventHandler *controlplane.RelayMemberEventHandler
	if confidentialEncryptor != nil || legacyO1Encryptor != nil {
		relayMemberEventHandler = controlplane.NewRelayMemberEventHandler(
			confidentialEncryptor, legacyO1Encryptor, trustSet, orgMemberRepo, logger,
		)

		// (ii) Live: after OrgCanonicalPublisher publishes a member record
		// (both ContextVM and intent paths), feed it through the handler
		// so TrustSet relay members stay in sync in real time.
		if orgCanonicalPub != nil {
			orgCanonicalPub.SetOnMemberPublished(func(ctx context.Context, encryptedContent string, legacyKind int, dTag, topic string) {
				if err := relayMemberEventHandler.HandleEncryptedMemberEvent(ctx, encryptedContent, legacyKind, dTag, topic); err != nil {
					logger.Debug("relay member event handler: post-publish hydration failed",
						zap.Error(err))
				}
				if intentAuthorsSyncer != nil {
					intentAuthorsSyncer.Notify()
				}
			})
		}

		// (i) Startup: hydrate TrustSet from the daemon's own published
		// encrypted membership events in history. This runs before the intent
		// subscriber's author filter is computed, ensuring relay-sourced members
		// are included in the authors set from the start.
		if nostrProjector != nil {
			relayMemberEventHandler.HydrateTrustSetFromHistory(ctx, projectionHistory)
		}

		logger.Info("relay member event handler created and wired for TrustSet hydration")
	}

	// wire LLM route state cp-state publisher into the registry service
	// so state mutations publish 30900 records directly instead of through the projector.
	if nostrPub != nil && serviceKeyer != nil && llmRegistry != nil {
		var llmStatePubMu sync.Mutex
		llmStateFingerprints := make(map[string]struct{})
		llmRegistry.SetLLMCPStatePublisher(func(ctx context.Context, state *domain.LLMRouteState) {
			fp := fmt.Sprintf("%s:%s:%d", state.RouteID, state.EnvironmentID, state.UpdatedAt.UnixNano())
			llmStatePubMu.Lock()
			if _, dup := llmStateFingerprints[fp]; dup {
				llmStatePubMu.Unlock()
				return
			}
			llmStateFingerprints[fp] = struct{}{}
			llmStatePubMu.Unlock()
			recordTags, recordContent := controlplane.LLMRouteStateRecord(state)
			dTag := controlplane.LLMRouteStateDTag(state.RouteID, state.EnvironmentID)
			tags := nostr.Tags{
				{"d", dTag},
				{"domain", "llm-state"},
				{"schema", "bahia.cp-state.v1"},
				{"legacy_kind", fmt.Sprintf("%d", nostrAdapter.KindLLMRouteState)},
				{"deleted", "false"},
				{"t", kinds.CPStateTopicLLMState},
			}
			tags = append(tags, recordTags...)
			ev := nostr.Event{
				Kind:      nostr.Kind(nostrAdapter.KindCASControlState),
				CreatedAt: nostr.Now(),
				Tags:      tags,
				Content:   recordContent,
			}
			if err := controlplane.SignGoNostrEvent(ctx, serviceKeyer, &ev); err != nil {
				logger.Warn("sign LLM route state event failed", zap.Error(err))
				return
			}
			if err := nostrPub.PublishBeforeCommit(ctx, ev, "llm_route_state", nil); err != nil {
				logger.Warn("publish LLM route state cp-state failed", zap.Error(err))
			}
		})
	}

	// wire ML cp-state publisher into registry service so state
	// mutations publish canonical records directly instead of through the projector.
	if nostrProjector.Enabled() && mlRegistry != nil {
		mlCanonicalPub := nostrAdapter.NewMLCanonicalPublisher(nostrProjector, logger)
		mlRegistry.SetMLCPStatePublisher(mlCanonicalPub)
		logger.Info("ML canonical cp-state publisher wired into registry service")
	}

	// --- ML intent registration ---
	if enabledDomains["ml"] && nostrProjector.Enabled() && mlRegistry != nil {
		intentProcessor.RegisterHandler("ml", controlplane.NewMLIntentHandler(mlRegistry, registry, workerRepo))
	}
	// --- end ML intent registration ---

	// LegacyOCKMigrator re-publishes confidential records still in an old
	// encryption format under the per-org content key scheme at startup.
	// The migrator runs as a post-warm-start hook on the projector so that
	// history is up to date from all relays before scanning.
	if nostrProjector != nil && confidentialEncryptor != nil {
		ockMigrator := nostrAdapter.NewLegacyOCKMigrator(
			nostrProjector, confidentialEncryptor, legacyO1Encryptor, ockManager, logger,
		)
		nostrProjector.AddPostWarmStartHook(ockMigrator.Run)
		logger.Info("legacy OCK migrator registered as post-warm-start hook")
	}
	if nostrProjector.Enabled() {
		bgManager.RegisterWithOptions(nostrProjector)
		logger.Info("nostr read-model projector registered")
	}

	// Legacy SQL-first virtualization APIs remain disabled. Only the signed
	// canonical intent contract above may authorize persistent provider work.
	if err := cfg.Virtualization.Validate(); err != nil {
		return nil, fmt.Errorf("configure virtualization: %w", err)
	}
	if virtualizationSuspensionRelevant(cfg, dbAvailable) {
		logger.Warn("bahia-4f10q.1: legacy virtualization SQL API and Loom plane remain unavailable; canonical intent resources and persistent provider operations are enabled")
		registerVirtualizationSuspendedHealth(healthProvider)
	}

	// Register the reconciler as a background runner (if enabled).
	if rec != nil {
		bgManager.RegisterWithOptions(&reconcilerRunner{rec: rec})
	}
	if autoApplyExecutor != nil {
		bgManager.RegisterWithOptions(autoApplyExecutor, RunnerRequired(false))
	}

	// Nostr event processor: maps inbound events to domain commands.
	nostrProcessor := nostrAdapter.NewProcessorWithPublisher(registry, workerRepo, publisher, logger, nostrAdapter.WithPressureThresholds(pressureThresholds))

	// Blossom client wiring (used for artifact storage and browsing).
	var blossomClient *blossom.Client
	blossomAuth, err := blossomSigner(cfg.Blossom)
	if err != nil {
		return nil, err
	}
	blossomCfg := blossom.Config{
		Servers:    cfg.Blossom.Servers,
		MaxRetries: cfg.Blossom.MaxRetries,
		RetryDelay: cfg.Blossom.RetryDelay,
		Timeout:    cfg.Blossom.Timeout,
		Signer:     blossomAuth,
	}
	if len(blossomCfg.Servers) == 0 && cfg.Blossom.URL != "" {
		blossomCfg.Servers = []string{cfg.Blossom.URL}
	}
	if len(blossomCfg.Servers) > 0 {
		blossomClient = blossom.NewClient(blossomCfg, logger)
		logger.Info("blossom client enabled", zap.Strings("servers", blossomCfg.Servers))
	}
	// F75 operational view publications: Soul runtime policy and one bounded
	// Blossom startup observation; daemon-owned uploads publish at their site.
	if nostrProjector != nil && nostrProjector.Enabled() {
		viewPublisher := nostrAdapter.NewOperationalViewPublisher(nostrProjector, confidentialEncryptor)
		owners := append([]string{blossomOwnerKey(blossomAuth)}, cfg.Nostr.AuthorizedPubkeys...)
		for _, owner := range cfg.Nostr.BootstrapOwners {
			owners = append(owners, owner)
		}
		if blossomClient != nil && confidentialEncryptor != nil {
			owner := blossomOwnerKey(blossomAuth)
			if owner != "" {
				blossomClient.SetUploadObserver(func(ctx context.Context, descriptor blossom.BlobDescriptor) error {
					return viewPublisher.PublishBlossomBlob(ctx, owner, descriptor)
				})
			}
		}
		// the operator allowlists are fleet-OCK encrypted, so they
		// are only published when the confidential encryptor exists.
		views := &operationalViewsRunner{
			publisher: viewPublisher, blossom: blossomClient,
			policy: soulRuntimePolicy(cfg.SoulFactory, soulFactoryRuntime),
			owners: owners, logger: logger,
		}
		if confidentialEncryptor != nil {
			views.allowlists = nostrAdapter.NewOperatorAllowlistPublisher(nostrProjector, confidentialEncryptor, logger)
			views.allowlistSets = operatorAllowlistSets(cfg)
		} else {
			logger.Warn("operator allowlist records not published: confidential encryptor unavailable")
		}
		bgManager.RegisterWithOptions(views, RunnerRequired(false))
	}
	var runLogService *runtime.LogService
	var sbomOrchestrator *service.SBOMOrchestrator
	var sbomStorageResolver *sbomAdapter.StorageResolver
	if blossomClient != nil {
		runLogService = runtime.NewLogService(blossomClient, nil, logger)
		generatorRegistry, err := newSBOMGeneratorRegistry(cfg.SBOM)
		if err != nil {
			return nil, fmt.Errorf("create SBOM generator registry: %w", err)
		}
		sbomStorageResolver = sbomAdapter.NewStorageResolver(blossomClient, nil, nil, logger)
		// SBOM attestations are standard Nostr events signed by the service key.
		if serviceKeyer == nil {
			return nil, fmt.Errorf("configure SBOM attestation signer: nostr.private_key is required")
		}
		sbomOrchestrator = service.NewSBOMOrchestrator(service.SBOMOrchestratorConfig{
			Generators:        generatorRegistry,
			Storage:           sbomStorageResolver,
			Repo:              sbomManifestRepo,
			Publisher:         sbomPublishAdapter{publisher: controlPlanePub},
			Subscriber:        sbomAvailabilityRelaySubscriber{pool: controlPlanePool},
			AttestationSigner: serviceKeyer,
			Resolver: service.SBOMSubjectResolver{
				Artifacts:   artifactRepo,
				Deployments: intentRepo,
				Packages:    packageProjection,
				Services:    serviceRepo,
			},
			Pubkey: servicePubkey,
			Logger: logger,
		})
		// Manifests recorded as pending on a queued reference become
		// published when the control-plane outbox delivers that reference,
		// and failed if it abandons it.
		controlPlanePub.OnDeliveryAbandoned(sbomOrchestrator.HandlePublishAbandoned)
		controlPlanePub.OnDelivered(sbomOrchestrator.HandlePublishDelivered)
	}
	var sbomAsyncRunner *service.SBOMAsyncRunner
	if sbomOrchestrator != nil {
		sbomAsyncRunner = service.NewSBOMAsyncRunner(sbomOrchestrator)
		bgManager.RegisterWithOptions(sbomAsyncRunner)
	}

	// OCI Registry wiring.
	var ociHandler http.Handler
	var ociRepo repository.OCIRegistryRepository
	var ociSvc *service.OCIRegistryService
	if cfg.OCI.Enabled {
		pgOCIRepo := repository.NewPgOCIRepository(pool)
		ociRepo = pgOCIRepo
		if blossomClient == nil {
			return nil, fmt.Errorf("OCI registry requires Blossom servers to be configured")
		}
		ociSvc, err = service.NewOCIRegistryService(cfg.OCI, pgOCIRepo, pgOCIRepo, blossomClient, logger)
		if err != nil {
			return nil, fmt.Errorf("create oci registry service: %w", err)
		}
		nip98Validator := auth.NewNIP98Validator(auth.DefaultNIP98Config(), auth.NewPGNIP98ReplayStore(pool))
		ociHandler = handlers.NewOCIRegistryHandler(ociSvc, nip98Validator, cfg.OCI)
		ociCleanup := NewOCIUploadCleanupRunner(ociSvc, cfg.OCI.UploadExpiry, logger)
		ociCleanup.SetEvidenceHold(identityContainment.Active)
		bgManager.RegisterWithOptions(ociCleanup)
		logger.Info("oci registry enabled", zap.String("host", cfg.OCI.PublicHost))
	}

	// Hive-CI wiring.
	var buildResultRegistrar controlplane.BuildResultArtifactRegistrar
	// The initiator consults ingested runs so a build/request adopts an existing
	// trusted 5401 for the same (a, commit, workflow) instead of competing.
	var hiveRunLookup giteaAdapter.WorkflowRunLookup
	// Signed Hive-CI evidence (5401 runs, 5402 results, 4903
	// release attestations and the workers' 10100 advertisements) is read from
	// the local event store, and the daemon's own result/policy state is
	// canonical cp-state published through the outbox. The store needs the
	// projector and the confidential encryptor but no database; the SQL
	// Hive-CI repository is an optional index rebuilt from canonical state.
	var hiveRepo *hiveciAdapter.CanonicalRepository
	var hiveCanonical *nostrAdapter.HiveCICanonicalPublisher
	var hivePolicyReady atomic.Bool
	var hivePolicyHydrator *hiveCIPolicyHydrator
	switch {
	case !shouldRegisterHiveCIRunners(cfg.HiveCI):
		logger.Warn("Hive-CI release ingestion is disabled; signed 5401/5402 events will not be consumed",
			zap.String("reason", "hiveci_disabled"), zap.Strings("available_interop_relays", relayURLs))
	case nostrProjector == nil || confidentialEncryptor == nil:
		logger.Error("Hive-CI ingestion disabled: canonical Hive-CI state needs the Nostr projector and the confidential encryptor",
			zap.String("reason", "hiveci_canonical_unavailable"))
	default:
		var hiveIndex repository.HiveCIRepository
		if dbAvailable && pool != nil {
			hiveIndex = repository.NewPgHiveCIRepository(pool)
		}
		hiveCanonical = nostrAdapter.NewHiveCICanonicalPublisher(nostrProjector, confidentialEncryptor, logger)
		hiveRepo = hiveciAdapter.NewCanonicalRepository(localEventStore, hiveCanonical, hiveIndex, cfg.HiveCI.TrustedCIPubkeys, logger)
		if cfg.Nostr.ServiceID != "" {
			hiveRepo.SetTrustEpoch(trustVerifier, cfg.Nostr.ServiceID)
		}
		hiveRunLookup = hiveRepo
		var hiveResultMu sync.Mutex
		bridge := pipeline.NewBridge(
			hiveRepo, serviceRepo, buildRepo, artifactRepo, intentRepo, envRepo,
			ociRepo, pipelineRegistryInspector, registry,
			cfg.HiveCI.TrustedCIPubkeys, cfg.HiveCI.AutoRegisterBuilds, logger,
		)
		if relayFirstRegistry != nil {
			bridge = pipeline.NewBridge(
				hiveRepo, serviceRepo, buildRepo, artifactRepo, intentRepo, envRepo,
				ociRepo, pipelineRegistryInspector, relayFirstRegistry,
				cfg.HiveCI.TrustedCIPubkeys, cfg.HiveCI.AutoRegisterBuilds, logger,
			)
		}
		bridge.SetTrustedResultPubkeys(cfg.HiveCI.TrustedLoomWorkerPubkeys)
		if runtimeLifecycleSvc != nil {
			bridge.SetDesiredStateBuilder(runtimeLifecycleSvc)
		}
		buildResultRegistrar = bridge
		// Wrap bridge.ProcessResult to match the ResultConsumer signature (no error return).
		onResult := func(ctx context.Context, resultEventID string) {
			hiveResultMu.Lock()
			defer hiveResultMu.Unlock()
			if !hivePolicyReady.Load() {
				logger.Debug("Hive-CI result retained until canonical policy hydration", zap.String("result_event_id", resultEventID))
				return
			}
			if err := bridge.ProcessResult(ctx, resultEventID); err != nil {
				logger.Error("bridge process result failed", zap.String("result_event_id", resultEventID), zap.Error(err))
			}
		}
		hiveSub := hiveciAdapter.NewSubscriber(relayPool, hiveRepo, cfg.HiveCI.TrustedCIPubkeys, logger, onResult)
		if cfg.Nostr.ServiceID != "" {
			hiveSub.SetTrustEpoch(trustVerifier, cfg.Nostr.ServiceID)
		}
		hiveSub.SetTrustedResultPubkeys(cfg.HiveCI.TrustedLoomWorkerPubkeys)
		hiveSub.SetEvidenceStore(localEventStore)
		if len(cfg.HiveCI.TrustedLoomWorkerPubkeys) == 0 {
			logger.Warn("Hive-CI Loom worker result allowlist is empty; worker-signed 5402 artifact results will be rejected",
				zap.String("reason", "trusted_loom_worker_pubkeys_missing"))
		}
		if len(cfg.HiveCI.TrustedReleaseAttestors) > 0 {
			if ociSvc == nil {
				return nil, fmt.Errorf("Hive-CI release registration requires Bahia OCI registry evidence resolution")
			}
			if serviceKeyer == nil {
				return nil, fmt.Errorf("Hive-CI release registration requires a control-plane audit signer")
			}
			// the accepted-release ledger is canonical cp-state in
			// the local event store (CanonicalRepository.CommitAcceptedRelease);
			// the SQL accepted-release table is an index mirrored afterwards, so
			// release ingestion needs no database.
			releaseAudit := hiveciAdapter.NewRegistrationAudit(serviceKeyer, auditEventRepo)
			releaseEvidence := hiveciAdapter.NewLocalReleaseEvidence(
				localEventStore, hiveRepo, nostrAdapter.NewWorkerSchedulingView(projectionHistory),
				hiveciAdapter.NewOCIReleaseObjectResolver(ociSvc, pipelineRegistryInspector), pressureThresholds,
			)
			releaseIngestor := hiveciAdapter.NewReleaseIngestor(
				releaseEvidence, hiveRepo, cfg.HiveCI.TrustedReleaseAttestors, cfg.HiveCI.TrustedCIPubkeys,
			)
			promotionSvc, err := service.NewProductionAgentRuntimePromotionService(
				agentRuntimeReleaseRepo, serviceRepo, envRepo, hiveRepo, registry,
			)
			if err != nil {
				return nil, fmt.Errorf("configure accepted Hive-CI runtime promotion: %w", err)
			}
			bridge.SetReleaseRegistrationAuditor(releaseAudit)
			hiveSub.SetReleaseAuditor(releaseAudit)
			hiveSub.SetReleaseAttestors(cfg.HiveCI.TrustedReleaseAttestors)
			hiveSub.SetReleaseIngestor(releaseIngestor, func(ctx context.Context, commit domain.HiveCIReleaseCommitResult) {
				if _, err := bridge.RegisterAcceptedRelease(ctx, commit.Release); err != nil {
					logger.Error("register accepted Hive-CI release artifact failed",
						zap.String("release_identity", commit.Release.Result.ReleaseIdentity),
						zap.Bool("replay", commit.Replay), zap.Error(err))
					return
				}
				if _, err := promotionSvc.PromoteAcceptedHiveCIRelease(ctx, commit); err != nil {
					logger.Error("promote accepted Hive-CI runtime release failed",
						zap.String("release_identity", commit.Release.Result.ReleaseIdentity),
						zap.Bool("replay", commit.Replay), zap.Error(err))
				}
			})
		}
		var dependencyPinner hiveCIDependencyPinner
		if hiveCIHasBuildDependencies(cfg.HiveCI.Policies) {
			baseURL, token := cfg.HiveCI.DependencyGiteaEndpoint()
			dependencyResolver, err := giteaAdapter.NewBuildDependencyResolver(
				giteaAdapter.NewAPIClient(baseURL, token, nil), baseURL,
			)
			if err != nil {
				return nil, fmt.Errorf("configure Hive-CI build dependency resolver: %w", err)
			}
			dependencyPinner = dependencyResolver
		}
		runDispatcher := newHiveCIRunDispatcher(cfg.HiveCI.Policies, dependencyPinner, loomClient, logger)
		hiveSub.SetRunConsumer(runDispatcher.Dispatch)
		bgManager.RegisterWithOptions(hiveSub)

		// Pending results are not scanned on a timer: a result is processed
		// when it arrives, when its run arrives, and once per start from the
		// canonical result states the store retains.
		resumer := hiveciAdapter.NewPendingResultResumer(hiveRepo, bridge, cfg.HiveCI.MaxRetries, logger)
		hivePolicyHydrator = newHiveCIPolicyHydrator(&hivePolicyReady,
			func(ctx context.Context) error {
				_, err := hiveRepo.ListPolicies(ctx)
				return err
			},
			func(ctx context.Context, resume bool) {
				hiveResultMu.Lock()
				defer hiveResultMu.Unlock()
				if ctx.Err() != nil {
					return
				}
				if resume {
					if err := resumer.Resume(ctx); err != nil && ctx.Err() == nil {
						logger.Warn("Hive-CI pending result resume finished with errors", zap.Error(err))
					}
				}
			}, logger)
		bgManager.RegisterWithOptions(hivePolicyHydrator, RunnerRequired(false))
		controlPlanePub.OnDelivered(func(ev nostr.Event) { hivePolicyHydrator.ObserveEntity(&ev, servicePubkey) })
		nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
			hivePolicyHydrator.Start()
			if hiveIndex != nil {
				if err := hiveRepo.RebuildIndex(ctx); err != nil {
					logger.Warn("Hive-CI SQL index rebuild failed", zap.Error(err))
				}
			}
		})

		logger.Info("hive-ci bridge enabled",
			zap.Strings("subscription_relays", relayURLs),
			zap.Int("trusted_ci_pubkeys", len(cfg.HiveCI.TrustedCIPubkeys)),
			zap.Int("trusted_loom_worker_pubkeys", len(cfg.HiveCI.TrustedLoomWorkerPubkeys)),
			zap.Int("trusted_release_attestors", len(cfg.HiveCI.TrustedReleaseAttestors)),
			zap.Bool("auto_register_builds", cfg.HiveCI.AutoRegisterBuilds),
			zap.Bool("sql_index", hiveIndex != nil),
			zap.Int("build_dispatch_policies", len(cfg.HiveCI.Policies)))
	}
	if enabledDomains["hiveci-policy"] {
		intentProcessor.RegisterHandler("hiveci-policy", controlplane.NewHiveCIPolicyIntentHandler(hiveRepo).WithEnvironments(envRepo))
	}
	healthProvider.RegisterCheck("hiveci", func() HealthCheck {
		check := HealthCheck{Name: "hiveci", Status: HealthStatusPass, Message: "Hive-CI evidence, result state and the accepted-release ledger are read from the local event store; pending results resume from canonical state",
			Details: map[string]string{
				"sql_index": fmt.Sprintf("%t", dbAvailable && pool != nil),
				// Build initiation resolves repository credentials (secret
				// values) through the secret store; without one new
				// initiations fail closed at that step.
				"initiator_credential_store": fmt.Sprintf("%t", secretValues != nil),
			}}
		if hiveRepo == nil {
			check.Message = "Hive-CI ingestion disabled: it needs hiveci.enabled, the Nostr projector and the confidential encryptor"
			check.Details["availability"] = "unavailable"
		} else if !hivePolicyReady.Load() {
			check.Status = HealthStatusWarn
			check.Message = "Hive-CI results held until canonical policy hydration succeeds"
			check.Details["availability"] = "policy_pending"
		}
		return check
	})

	// Security state (targets, run claims, schedules, findings)
	// is canonical cp-state. The store publishes first and reads from the
	// local event store, so it needs the projector and the confidential
	// encryptor but no database; securityRepo is an optional SQL index.
	var canonicalSecurity *service.CanonicalSecurityRepository
	var securityCPPub *nostrAdapter.SecurityCanonicalPublisher
	if nostrProjector != nil && confidentialEncryptor != nil {
		securityCPPub = nostrAdapter.NewSecurityCanonicalPublisher(nostrProjector, confidentialEncryptor, logger)
		if dbAvailable {
			securityCPPub.SetAttributionIndex(repository.NewPgSecurityAttributionIndex(pool))
			controlPlanePub.OnDelivered(func(ev nostr.Event) {
				if err := securityCPPub.IndexDeliveredAttribution(context.Background(), ev); err != nil {
					logger.Warn("security attribution SQL delivery mirror failed", zap.Error(err))
				}
			})
			nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
				if err := securityCPPub.RebuildAttributionIndex(ctx); err != nil {
					logger.Warn("security attribution SQL index replay failed", zap.Error(err))
				}
			})
		}
		canonicalSecurity = service.NewCanonicalSecurityRepository(securityRepo, securityCPPub, logger)
		policySvc.SetSecurityRepository(canonicalSecurity)
		policySvc.SetCanonicalPolicyView(nostrAdapter.NewSecurityPolicyView(projectionHistory))
		if securityRepo != nil {
			nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
				if err := canonicalSecurity.RebuildIndex(ctx); err != nil {
					logger.Warn("security SQL index rebuild failed", zap.Error(err))
				}
			})
		}
	}
	var securityScanner *service.SecurityScanner
	if canonicalSecurity != nil && sbomStorageResolver != nil && nostrPub != nil && relayPool != nil {
		securityScanner = service.NewSecurityScanner(service.SecurityScannerConfig{
			Repo:         canonicalSecurity,
			SBOMs:        sbomManifestRepo,
			Policies:     policySvc,
			Events:       publisher,
			Storage:      sbomStorageResolver,
			OSV:          securityAdapter.NewOSVClient(),
			Publisher:    sbomPublishAdapter{publisher: nostrPub},
			Subscriber:   securityRelaySubscriber{pool: relayPool},
			Pubkey:       servicePubkey,
			Logger:       logger,
			Attributions: securityCPPub,
		})
		// Publications recorded as queued become published when the outbox
		// delivers their event, and failed_terminal if it abandons it.
		nostrPub.OnDeliveryAbandoned(securityScanner.HandlePublishAbandoned)
		nostrPub.OnDelivered(securityScanner.HandlePublishDelivered)
		bgManager.RegisterWithOptions(securityScanner)
		// The scheduler derives schedules from retained policy and target
		// cp-state, so it waits for the local store's first catch-up.
		bgManager.RegisterWithOptions(service.NewSecurityScheduler(service.SecuritySchedulerConfig{
			Repo: canonicalSecurity, Scanner: securityScanner, Deriver: policySvc, Pruner: canonicalSecurity, Ready: intentReadiness.Ready, Logger: logger,
		}))
		logger.Info("security OSV scanner and canonical scheduler registered", zap.Bool("sql_index", securityRepo != nil))
	}
	healthProvider.RegisterCheck("security_scanner", func() HealthCheck {
		check := HealthCheck{Name: "security_scanner", Status: HealthStatusPass, Message: "security scans are scheduled and claimed from canonical cp-state in the local event store",
			Details: map[string]string{"sql_index": fmt.Sprintf("%t", securityRepo != nil)}}
		if securityScanner == nil {
			check.Message = "security scanner disabled: it needs the Nostr projector, the confidential encryptor, relay publishing and SBOM storage"
			check.Details["availability"] = "unavailable"
		}
		return check
	})

	// Payment service exposes payment records and history; estimates use relay-backed worker pricing.
	// It does not create or redeem Cashu tokens; cashu.enabled live wallet mode
	// remains fail-closed until mint-backed proof flows are implemented.
	//
	// Payment state is canonical cp-state. The service publishes
	// first and reads from the local event store, so it needs the projector and
	// the confidential encryptor but no database; paymentRepo is an optional
	// SQL index rebuilt from the retained records once the store has caught up.
	var paymentSvc *service.PaymentService
	if nostrProjector != nil && confidentialEncryptor != nil {
		paymentCanonical := nostrAdapter.NewPaymentCanonicalPublisher(nostrProjector, confidentialEncryptor, logger)
		paymentSvc = service.NewPaymentService(paymentRepo, logger)
		paymentSvc.SetCPStatePublisher(paymentCanonical)
		paymentSvc.SetCanonicalView(paymentCanonical)
		if paymentRepo != nil {
			nostrProjector.AddPostWarmStartHook(func(ctx context.Context) {
				if err := paymentSvc.RebuildIndex(ctx); err != nil {
					logger.Warn("payment SQL index rebuild failed", zap.Error(err))
				}
			})
		}
		logger.Info("payment service wired canonical-first", zap.Bool("sql_index", paymentRepo != nil))
	}
	healthProvider.RegisterCheck("payments", func() HealthCheck {
		check := HealthCheck{Name: "payments", Status: HealthStatusPass, Message: "payment records are canonical cp-state read from the local event store",
			Details: map[string]string{"sql_index": fmt.Sprintf("%t", paymentRepo != nil)}}
		if err := paymentSvc.Ready(); err != nil {
			check.Message = "payment service disabled: " + err.Error()
			check.Details["availability"] = "unavailable"
		}
		return check
	})
	if cfg.Cashu.Enabled {
		return nil, fmt.Errorf("cashu.enabled=true is unsupported because mint-backed token flows are not implemented; disable cashu.enabled")
	}

	// Notification system.
	notifRepo := nostrAdapter.NewCanonicalNotificationRepository(repository.NewPgNotificationRepository(pool), f74bCanonical)
	notifDispatcher := notifications.NewDispatcher(notifRepo, logger)
	notifDispatcher.RegisterSender(domain.ChannelTypeWebhook, notifications.NewWebhookSender())
	if serviceKeyer != nil {
		notifDispatcher.RegisterSender(domain.ChannelTypeNostrDM, notifications.NewNostrDMSender(relayPool, serviceKeyer, logger))
	}
	notifDispatcher.SetupSubscriptions(publisher)

	// --- Secret and notification intent handlers ---
	// Sensitive domains whose intents arrive as NIP-59 gift wraps (kind 1059)
	// through the shared gift-wrapped intent ingress (O1; SensitiveDomains
	// includes "secret" and "notification").
	// SecretCanonicalPublisher follows the BackupCanonicalPublisher pattern:
	// holds a *Projector reference and publishes through the shared signing/outbox
	// pipeline. Secret values are NEVER included in published events.
	// The org a secret record is encrypted for, and the current record the
	// handler reconciles against, come from the daemon's own canonical
	// records in the local event store, not PostgreSQL.
	secretView := nostrAdapter.NewCanonicalSecretView(nostrProjector, confidentialEncryptor)
	secretResolver.UseRecords(secretView)
	if autoApplySource != nil {
		autoApplySource.Records = secretView
	}
	secretCanonical := nostrAdapter.NewSecretCanonicalPublisher(nostrProjector, confidentialEncryptor, secretView, logger)
	if adoptionSvc != nil {
		refs := service.AdoptionSecretReferences{Store: secretValues, View: secretView, Publisher: secretCanonical}
		if secretIndex != nil {
			refs.Index = secretIndex
		}
		adoptionSvc.ConfigureSecretReferences(refs)
	}
	if secretIndex != nil {
		// Store-backed secrets recorded while PostgreSQL was absent get their
		// value-less marker once the projector has warm-started, so
		// PostgreSQL consumers fail on them instead of leaving them out.
		warm := make(chan struct{})
		var warmOnce sync.Once
		nostrProjector.AddPostWarmStartHook(func(context.Context) { warmOnce.Do(func() { close(warm) }) })
		indexRunner := &secretIndexRunner{view: secretView, index: secretIndex, warm: warm,
			backoffMin: time.Second, backoffMax: 5 * time.Minute, logger: logger}
		bgManager.RegisterWithOptions(indexRunner, RunnerRequired(false))
		healthProvider.RegisterCheck("secret_store_index", indexRunner.healthCheck)
	}

	// Register the secret intent handler when the secret domain is enabled.
	// Intents carry only credential references and need no database; without
	// a secret store creates and updates are refused with the reason.
	if enabledDomains["secret"] {
		handlerCfg := controlplane.SecretIntentHandlerConfig{
			Registry:   secretRepo,
			StoreIndex: secretIndexOrNil(secretIndex),
			Store:      secretValues,
			Records:    secretView,
			Publisher:  secretCanonical,
			Status:     intentStatus,
			Logger:     logger,
		}
		intentProcessor.RegisterHandler("secret", controlplane.NewSecretIntentHandler(handlerCfg))
		logger.Info("secret intent handler registered", zap.Bool("secret_store", secretValues != nil), zap.Bool("sql_secret_index", secretRepo != nil))
	}

	// NotificationCanonicalPublisher strips sensitive fields (webhook URLs,
	// secrets, credentials) from published content.
	notifOrgResolver := controlplane.NewRepoBackedNotificationOrgResolver(notifRepo)
	notifCanonical := nostrAdapter.NewNotificationCanonicalPublisher(nostrProjector, confidentialEncryptor, notifOrgResolver, logger)

	// Register the notification intent handler when the notification domain is
	// enabled. The dispatcher's OnChannelChanged method is the event-driven
	// channel-change notifier; no DB polling runs.
	if enabledDomains["notification"] && notifRepo != nil {
		notifOwners, err := controlplane.NewLocalNotificationOwnershipReader(localEventStore, confidentialEncryptor, servicePubkey)
		if err != nil {
			return nil, fmt.Errorf("configure canonical notification ownership: %w", err)
		}
		intentProcessor.RegisterHandler("notification", controlplane.NewNotificationIntentHandler(
			controlplane.NotificationIntentHandlerConfig{
				Registry:       notifRepo,
				Owners:         notifOwners,
				Publisher:      notifCanonical,
				Notifier:       notifDispatcher,
				TestDispatcher: notifDispatcher,
				Status:         intentStatus,
				Logger:         logger,
			},
		))
		logger.Info("notification intent handler registered")
	}
	// --- end N1 wiring ---

	// Tool provisioning orchestration.
	// Legacy SQL coordinator remains constructed for compatibility callers but
	// is neither registered for recovery nor allowed to authorize signed tool
	// approvals. The canonical controller below owns executable effects.
	var toolCoordinator *service.ToolProvisioningCoordinator
	toolBuilder := build.NewDockerBuilder(cfg.Runtime.DockerHost, logger)
	var canonicalTool *reconcile.ToolCanonicalController
	if enabledDomains["tool"] && autoApplySource != nil && autoApplyExecutor != nil &&
		confidentialEncryptor != nil && serviceKeyer != nil && nostrPub != nil {
		canonicalTool = &reconcile.ToolCanonicalController{
			Base: autoApplySource, Outbox: localOutbox, DeliveryTarget: nostrPub.Target(),
			AllowedAuthor: func(author string) bool {
				for _, operator := range trustSet.FleetOps() {
					if operator == author {
						return true
					}
				}
				return false
			}, ImageRepo: "bahia-tools", InstallerVersion: "v1",
			Decryptor: confidentialEncryptor, Builder: toolBuilder,
			DeployEffect: reconcile.DockerAutoApplyEffect{Resolver: runtimeResolver},
			Lock:         runtimeApplyLock, Signer: serviceKeyer, Logger: logger,
			Enqueue: func(ctx context.Context, ev nostr.Event) error {
				return nostrPub.Enqueue(ctx, ev, "tool-effect-status", nil)
			},
			Ready: bootstrapper.ReadySignal(),
		}
		bgManager.RegisterWithOptions(canonicalTool, RunnerRequired(false))
	}
	// Only the observable, idempotent external-API gateway effect is enabled.
	// Unversioned gateway admin tokens cannot be atomically bound to a decision.
	var canonicalLLM *reconcile.LLMCanonicalController
	if cfg.LLM.Enabled && enabledDomains["llm"] && canonicalRuntime != nil &&
		confidentialEncryptor != nil && serviceKeyer != nil && nostrPub != nil && llmIntentHandler != nil {
		gatewayRef := strings.TrimSpace(cfg.LLM.DefaultGatewayRef)
		gatewayAdminRevision := ""
		var gateway llmadapter.GatewayRouteManager
		if endpoint, ok := cfg.LLM.Gateways[gatewayRef]; ok && gatewayRef != "" &&
			strings.TrimSpace(endpoint.AuthToken) == "" && strings.TrimSpace(endpoint.AuthTokenFile) == "" {
			gateway = llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{
				Endpoints: map[string]llmadapter.GatewayHTTPEndpointConfig{gatewayRef: {
					Type: endpoint.Type, BaseURL: endpoint.BaseURL, Timeout: endpoint.Timeout,
				}},
			}, nil)
			gatewayAdminRevision = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", endpoint.Type, endpoint.BaseURL, endpoint.Timeout))))
		} else {
			gatewayRef = ""
		}
		canonicalLLM = &reconcile.LLMCanonicalController{
			Runtime: canonicalRuntime, Outbox: localOutbox, DeliveryTarget: nostrPub.Target(),
			Signer: serviceKeyer, Encryptor: confidentialEncryptor,
			PublishRelease: func(ctx context.Context, event nostr.Event) error {
				return nostrPub.PublishBeforeCommit(ctx, event, "llm-release", nil)
			},
			Enqueue: func(ctx context.Context, event nostr.Event) error {
				return nostrPub.Enqueue(ctx, event, "llm-effect-status", nil)
			},
			AllowedAuthor: func(author string) bool {
				for _, operator := range trustSet.FleetOps() {
					if operator == author {
						return true
					}
				}
				return false
			},
			Records: secretView, Secrets: secretResolver, Gateway: gateway, GatewayRef: gatewayRef,
			GatewayAdminRevision: gatewayAdminRevision,
			Lock:                 runtimeApplyLock, Ready: bootstrapper.ReadySignal(), Logger: logger,
		}
		llmIntentHandler.SetCanonicalLifecycle(canonicalLLM)
		bgManager.RegisterWithOptions(canonicalLLM, RunnerRequired(false))
	}
	toolSecurity := service.NewToolSecurityService(toolProvisionRepo, nil, logger, service.ToolSecurityConfig{})
	defaultRuntime, rtErr := runtime.NewRuntime(runtime.RuntimeConfig{Type: cfg.Runtime.Type, DockerHost: cfg.Runtime.DockerHost, ComposeDir: cfg.Runtime.ComposeDir, RegistryAuth: runtimeRegistryAuth, KubeContext: cfg.Runtime.KubeContext, KubeNamespace: cfg.Runtime.KubeNamespace, KubeConfig: cfg.Runtime.KubeConfig}, logger)
	if rtErr != nil {
		logger.Warn("default runtime init for legacy tool provisioning failed", zap.Error(rtErr))
	}
	toolCoordinator = service.NewToolProvisioningCoordinator(
		toolProvisionRepo, serviceRepo, envRepo, toolSecurity, toolBuilder, defaultRuntime,
		controlplane.NewToolResponder(controlPlanePool, serviceKeyer, logger, nostrEventRepo),
		notifDispatcher, logger,
		service.ToolProvisioningConfig{BaseImageRef: "", TargetRegistry: cfg.Registry.URL, TargetRepo: "tools/swarmstr", InstallerVersion: "v1"},
	)
	if canonicalTool == nil {
		registerSQLWorkflowRecoveryDegraded(healthProvider, logger, "tool_provisioning_recovery", "bahia-4f10q.2.1: canonical Docker tool executor prerequisites are unavailable; tool effects are paused")
	} else {
		healthProvider.RegisterCheck("tool_provisioning_recovery", func() HealthCheck {
			return HealthCheck{Name: "tool_provisioning_recovery", Status: HealthStatusWarn,
				Message: "signed tool request/approval and local Docker build/deploy recovery enabled; unsigned MCP and non-Docker tool effects remain paused (bahia-4f10q.2.1)"}
		})
	}
	if cfg.LLM.Enabled {
		if canonicalLLM == nil {
			registerSQLWorkflowRecoveryDegraded(healthProvider, logger, "llm_provisioning_recovery", "bahia-4f10q.2.2: canonical LLM release/deployment recovery prerequisites are unavailable")
		} else {
			message := "encrypted canonical LLM release receipts enabled; external route effect paused until an observable credential-pinned gateway is configured (bahia-4f10q.2.2)"
			if canonicalLLM.Gateway != nil {
				message = "encrypted canonical LLM release receipts and external-API route effects enabled; runtime-managed provisioning and unversioned gateway-admin credentials remain paused (bahia-4f10q.2.2)"
			}
			healthProvider.RegisterCheck("llm_provisioning_recovery", func() HealthCheck {
				return HealthCheck{Name: "llm_provisioning_recovery", Status: HealthStatusWarn,
					Message: message}
			})
		}
	}

	// MCP (Model Context Protocol) server for AI agent integration.

	// Fleet hygiene sends encrypted scan and pressure requests. Keep the
	// response receiver separate from the reconciler so observations cannot
	// drive worker mutations.
	var hygieneResponseReceiver *reconcile.ContextVMHygieneObservationSource
	if cfg.Hygiene.Enabled {
		if serviceKeyer == nil || len(contextVMRequestRelays) == 0 {
			logger.Warn("hygiene reconciler enabled but ContextVM relays or signer are not configured; skipping")
		} else if hygienePolicy, err := loadHygienePolicy(cfg.Hygiene.PolicyPath); err != nil {
			return nil, fmt.Errorf("load hygiene policy: %w", err)
		} else {
			hygieneResponseReceiver, err = reconcile.NewContextVMHygieneObservationSource(servicePubkey, logger)
			if err != nil {
				return nil, fmt.Errorf("hygiene observation source: %w", err)
			}
			maintenancePublisher := controlplane.NewMaintenanceCommandPublisher(contextVMRequestPool, serviceKeyer, hygieneResponseReceiver)
			hygieneReconciler, err := reconcile.NewHygieneReconciler(hygienePolicy, cfg.Hygiene.Workers, maintenancePublisher, nil, telemetryProvider.GetMetrics(), cfg.Hygiene.Interval, publisher, logger)
			if err != nil {
				return nil, fmt.Errorf("hygiene reconciler: %w", err)
			}
			bgManager.RegisterWithOptions(hygieneReconciler, RunnerRequired(false))
		}
	}
	mcpDeps := mcp.ServerDeps{
		IntentProcessor:      intentProcessor,
		TrustSet:             trustSet,
		StateStore:           localEventStore,
		ServicePubkey:        servicePubkey,
		ConfidentialReader:   confidentialEncryptor,
		LogService:           runLogService,
		LLMRegistry:          llmRegistry,
		Outbox:               localOutbox,
		SecurityAttributions: securityCPPub,
	}
	configureAuthorizationMCPDeps(&mcpDeps, cfg, tenantRBAC)
	mcpServer, err := mcp.NewServerWithOptionsChecked(registry, logger, mcpDeps)
	if err != nil {
		return nil, fmt.Errorf("initialize MCP server: %w", err)
	}
	mcpHandler := handlers.NewMCPHandler(mcpServer, logger)
	logger.Info("mcp server initialized")

	var assistantOrchestrator *service.AssistantOrchestrator
	var assistantIdentity service.AssistantIdentity
	var runningConfigFabricSigner *serviceSigner
	if o.replacing != nil {
		runningConfigFabricSigner = o.replacing.configFabricSignerSession
	}
	configFabricSession, closeConfigFabricSigner, err := newConfigFabricKeyer(cfg.ConfigFabric, outboundAdmission, logger, runningConfigFabricSigner)
	if err != nil {
		return nil, fmt.Errorf("configuring config-fabric signer: %w", err)
	}
	configFabricSignerOwned := false
	defer func() {
		if !configFabricSignerOwned {
			closeConfigFabricSigner()
		}
	}()
	registerConfigFabricSignerHealth(healthProvider, configFabricSession)
	var configFabricSigner service.ConfigFabricSigner
	if configFabricSession != nil {
		configFabricSigner = configFabricKeyer{configFabricSession.Keyer()}
	}
	if cfg.Assistant.Enabled {
		identity, assistantSignetManager, assistantBootstrapRunner, _ := bootstrapOperatorAssistant(cfg, servicePubkey, controlPlaneRelays, logger)
		if assistantSignetManager != nil {
			bgManager.RegisterWithOptions(assistantSignetManager, RunnerRequired(false))
			registerSignetHealthCheck(healthProvider, assistantSignetManager)
		}
		if assistantBootstrapRunner != nil {
			bgManager.RegisterWithOptions(assistantBootstrapRunner, RunnerRequired(false))
		}
		assistantIdentity = identity
		var assistantDNS service.AssistantDNSRegistry
		if dnsProjector != nil {
			assistantDNS = assistantDNSRegistryAdapter{endpoints: dnsProjector, zones: dnsZoneRepo, staticZones: dnsZones, policies: dnsPolicyRepo}
		}
		assistantPublisher := &auditedNostrPublisher{delegate: controlPlanePool, repo: nostrEventRepo, logger: logger}
		assistantSubscriber := assistantRelaySubscriber{pool: controlPlanePool}
		transcriptKeys := service.KeyringTranscriptKeys{Ring: systemKeys}
		transcriptStore := service.NewAssistantTranscriptStore(service.AssistantTranscriptStoreConfig{
			Publisher:     assistantPublisher,
			Subscriber:    assistantSubscriber,
			Signer:        serviceKeyer,
			Identity:      identity,
			KeyProvider:   transcriptKeys,
			ServicePubkey: servicePubkey,
		})
		userDocs := docs.New(docs.DefaultBasePath)
		contextBuilder := service.NewAssistantContextBuilder(registry, llmRegistry, mlRegistry, assistantDNS, nil, &userDocs, service.AssistantContextBuilderConfig{TranscriptHistory: transcriptStore})
		// The batch proposer's chat client exists only when assistant.llm_model
		// is set; without it the batch workflow is unavailable (see wiring).
		var chatClient service.AssistantChatClient
		if cfg.Assistant.BatchWorkflowAvailable() {
			chatClient = llmadapter.NewChatClient(llmadapter.ChatClientConfig{
				BaseURL: cfg.Assistant.LLMBaseURL,
				Model:   cfg.Assistant.LLMModel,
				APIKey:  cfg.Assistant.LLMAPIKey,
			}, logger)
		}
		modelClient, modelClientErr := newAssistantAgentModelClient(cfg.Assistant.Agentic, logger)
		if modelClientErr != nil {
			return nil, modelClientErr
		}
		externalMCP, externalErr := loadAssistantExternalMCP(ctx, cfg.Assistant.MCP.ExternalServers, logger)
		if externalErr != nil {
			return nil, externalErr
		}
		// Historical sessions are resolved from validated relay events on demand.
		// PostgreSQL is a derived index and must not seed assistant authority.
		assistantExecution, err := buildAssistantExecution(assistantExecutionDeps{
			Containment:      identityContainment.Active,
			Config:           cfg,
			MCPServer:        mcpServer,
			ContextBuilder:   contextBuilder,
			ChatClient:       chatClient,
			ModelClient:      modelClient,
			Publisher:        assistantPublisher,
			Subscriber:       assistantSubscriber,
			Signer:           serviceKeyer,
			Identity:         identity,
			ServicePubkey:    servicePubkey,
			Transcript:       transcriptStore,
			KeyProvider:      transcriptKeys,
			ExternalMCP:      externalMCP,
			RelayConnections: controlPlanePool,
			Logger:           logger,
			LocalStore:       localEventStore,
			Readiness:        bootstrapper,
		})
		if err != nil {
			return nil, err
		}
		assistantOrchestrator = assistantExecution.Orchestrator
		bgManager.RegisterWithOptions(assistantExecution.Lifecycle, RunnerRequired(false))
		bgManager.RegisterWithOptions(assistantExecution.Recovery, RunnerRequired(false))
		if assistantExecution.Healer != nil {
			bgManager.RegisterWithOptions(assistantExecution.Healer, RunnerRequired(false))
		}
		availableWorkflows := make([]string, 0, len(assistantExecution.AvailableWorkflows))
		for _, workflow := range assistantExecution.AvailableWorkflows {
			availableWorkflows = append(availableWorkflows, string(workflow))
		}
		logFields := []zap.Field{zap.String("agent_id", identity.AgentID), zap.String("assistant_pubkey", identity.Pubkey), zap.String("default_workflow", string(assistantExecution.DefaultWorkflow)), zap.Strings("available_workflows", availableWorkflows)}
		if assistantExecution.Batch == nil {
			logFields = append(logFields, zap.String("batch_unavailable_reason", assistantBatchUnavailableReason))
		}
		logger.Info("operator assistant executor initialized", logFields...)
	}

	configFabricSvc := service.NewConfigFabricService(nostrEventRepo, configFabricPublishAdapter{publisher: controlPlanePub}, configFabricSigner,
		service.WithDeliveryQuery(controlPlanePub))

	// Nostr inbound subscriber: listens for Hive-CI, Loom, and Bahia events.
	nostrSub := nostrAdapter.NewSubscriber(relayPool, pgNostrEventRepo, logger,
		nostrAdapter.WithLocalStore(localEventStore),
		nostrAdapter.WithLoomStatusRelays(cfg.Loom.Relays),
		nostrAdapter.WithSelfAuthors(servicePubkey),
		nostrAdapter.WithInboundSync(inboundSyncConfigScoped(cfg.Nostr.LocalStore, cfg.Nostr.ServiceRelays)),
		// NIP-09 deletions from the control-plane authors reach the
		// projection cache live, as the bootstrapper's deletion group does.
		nostrAdapter.WithDeletionAuthors(controlPlaneAuthors),
		nostrAdapter.WithObserver(bootstrapper.ApplyDeletion),
		nostrAdapter.WithObserver(func(_ context.Context, ev *nostr.Event) {
			hivePolicyHydrator.ObserveEntity(ev, servicePubkey)
		}),
		nostrAdapter.WithHandler(nostrProcessor.Handle),
		// Operator intents are the intent subscriber's: this subscriber's
		// kind-30900 filter matches them too, and both write to one store.
		nostrAdapter.WithEventsLeftTo(nostrAdapter.IsOperatorIntent),
		nostrAdapter.WithObserver(telemetryProvider.ObserveNostrEvent),
		nostrAdapter.WithIngestionObserver(telemetryProvider),
		nostrAdapter.WithAuthorizedAuthorScopes(controlPlaneSubscriberAuthorScopes(cfg, servicePubkey, assistantIdentity)),
	)
	if staleRunDetector != nil {
		staleRunDetector.SetLoomStatusReadiness(nostrSub.LoomStatusReadySignal())
		staleRunDetector.SetLoomStatusCompleteness(nostrSub.LoomStatusComplete)
		staleRunDetector.SetLoomStatusProof(nostrSub.WithLoomStatusProof)
	}
	bgManager.RegisterWithOptions(nostrSub)

	// NIP-23 docs publisher: syncs user-guide documentation to the sidecar relay
	// (or control-plane relays) as long-form content. Uses controlPlanePool so
	// docs land on the same relay set the browser reads from.
	if controlPlanePool != nil && cfg.Nostr.PublishEnabled && serviceKeyer != nil {
		userDocsForNostr := docs.New(docs.DefaultBasePath)
		var docsQuerier docs.NostrDocsQuerier
		if servicePubkey != "" {
			docsQuerier = newDocsRelayQuerier(controlPlanePool, servicePubkey, logger)
		}
		docsNostrPublisher := docs.NewNostrDocsPublisher(userDocsForNostr, controlPlanePub, docsQuerier, outboundAdmission, logger)
		bgManager.RegisterWithOptions(docsNostrPublisher, RunnerRequired(false))
		logger.Info("NIP-23 docs publisher registered", zap.Strings("relays", controlPlaneRelays))
	}

	healthProvider.RegisterCheck("relay_topology", relayTopology.Health)
	if servicePubkey != "" {
		relaySettingsHydrator := controlplane.NewRelaySettingsHydrator(controlplane.RelaySettingsHydratorConfig{
			Pool:            relayPolicyHydrationPool,
			ServicePubkey:   servicePubkey,
			ProjectionStore: relayPolicyProjectionRepo,
			Logger:          logger,
			OnCaughtUp:      relayTopology.MarkCaughtUp,
			Validate:        relayTopology.ValidateSnapshot,
			OnSnapshotApplied: func(applyCtx context.Context, state controlplane.RelayPolicyState) error {
				if err := relayTopology.ApplySnapshot(applyCtx, state); err != nil {
					if errors.Is(err, errRelayPolicyRefused) {
						// Logged and reported by relay_topology health; the
						// topology in force, and the hydration relays, stay.
						return nil
					}
					return err
				}
				relayPolicyHydrationPool.ReconfigureRelayURLsContext(
					applyCtx,
					relayPolicyHydrationRelayURLsForState(relayPolicyHydrationRelays, state),
				)
				return nil
			},
		})
		if err := relaySettingsHydrator.LoadProjection(ctx); err != nil {
			return nil, fmt.Errorf("loading durable relay settings projection before control-plane activation: %w", err)
		}
		healthProvider.RegisterCheck("relay_policy_projection", func() HealthCheck {
			projection, projected := relaySettingsHydrator.Projection()
			_, hydrated := relaySettingsHydrator.Snapshot()
			check := HealthCheck{
				Name:    "relay_policy_projection",
				Status:  HealthStatusPass,
				Message: "no validated relay policy has been observed; Nostr convergence remains asynchronous",
				Details: map[string]string{"availability": "unavailable"},
			}
			if !projected || !hydrated {
				return check
			}
			confirmation := "cached"
			if relaySettingsHydrator.IsLive() {
				confirmation = "relay_confirmed"
			}
			check.Message = "validated relay policy projection is hydrated"
			check.Details = map[string]string{
				"availability":     "available",
				"event_id":         projection.EventID,
				"hash":             projection.PayloadHash,
				"author":           projection.AuthorPubkey,
				"event_created_at": projection.EventCreatedAt.UTC().Format(time.RFC3339Nano),
				"confirmation":     confirmation,
			}
			return check
		})
		bgManager.RegisterWithOptions(relaySettingsHydrator)
		logger.Info("durable relay settings projection hydrator registered",
			zap.Int("eligible_relay_count", len(relayPolicyHydrationPool.URLs())),
			zap.String("service_pubkey", servicePubkey),
		)
	}

	releasePromotionAudit := controlplane.NewSignedReleasePromotionAudit(serviceKeyer, auditEventRepo)
	releasePromotionAuthorizer := controlplane.NewReleasePromotionAuthorizer(registry, releasePromotionAudit)
	serviceDeploymentConfig := controlplane.EncryptedServiceHandlersConfig{
		Registry:          registry,
		RuntimeLifecycle:  runtimeLifecycleSvc,
		Policy:            policySvc,
		PublicRoutes:      publicRoutePlanner,
		Services:          serviceRepo,
		DeploymentUnits:   deploymentUnitRepo,
		RBAC:              tenantRBAC,
		ReleasePromotions: releasePromotionAuthorizer,
		SecretRecords:     secretView,
		SecretStore:       secretValues,
		Logger:            logger,
	}
	if enabledDomains["deployment"] || enabledDomains["runtime"] {
		deploymentHandler := controlplane.NewDeploymentIntentHandler(serviceDeploymentConfig, runtimeLifecycleSvc)
		if enabledDomains["deployment"] {
			intentProcessor.RegisterHandler("deployment", deploymentHandler)
		}
		if enabledDomains["runtime"] {
			intentProcessor.RegisterHandler("runtime", deploymentHandler)
		}
	}

	// --- D80 request operations and relay-policy desired state ---
	if artifactIntentHandler != nil {
		artifactIntentHandler.ConfigureBuildResultRegistration(buildRepo, buildResultRegistrar)
		artifactIntentHandler.ConfigureSignatureVerification(controlplane.NewEncryptedRouteHandlers(controlplane.EncryptedRouteHandlersConfig{
			Artifacts: artifactRepo, Signatures: sigRepo, SignVerifier: signVerifier,
			Services: serviceRepo, Logger: logger,
		}))
	}
	if enabledDomains["security"] && securityScanner != nil {
		intentProcessor.RegisterHandler("security", controlplane.NewSecurityScanIntentHandler(securityScanner, securityCPPub))
	}
	if enabledDomains["sbom"] && sbomAsyncRunner != nil {
		intentProcessor.RegisterHandler("sbom", controlplane.NewSBOMIntentHandler(sbomAsyncRunner))
	}
	relayAdminClient := buildRelayAdminClient(cfg, secretText)
	relaySettingsHandlers := controlplane.NewRelaySettingsHandlers(controlplane.RelaySettingsHandlerConfig{
		Config: cfg, AdminClient: relayAdminClient, ProjectionStore: relayPolicyProjectionRepo,
		ServicePubkey: servicePubkey, Logger: logger, ConfigFabric: configFabricSvc,
		FleetOperatorGate: controlplane.NewFleetOperatorGate(cfg.Nostr.AuthorizedPubkeys),
	})
	relaySettingsHandlers.SetPublisher(nostrPub, serviceKeyer)
	if enabledDomains["relay"] && serviceKeyer != nil && relayPolicyProjectionRepo != nil {
		intentProcessor.RegisterHandler("relay", controlplane.NewRelayPolicyIntentHandler(relaySettingsHandlers))
	}
	// --- end D80 registrations ---

	var encryptedRequestTransport *controlplane.EncryptedRequestTransport
	// Encrypted request/result event runtime for sensitive browser route migrations.
	if len(contextVMRequestRelays) > 0 && serviceKeyer != nil {
		responder := controlplane.NewEncryptedResponder(contextVMResponsePool, serviceKeyer, logger)
		transportOptions := []controlplane.EncryptedRequestTransportOption{
			controlplane.WithContextVMLocalStore(localEventStore),
			controlplane.WithContextVMLocalStoreConfig(controlplane.ContextVMLocalConfig{
				RequestMaxAge:       cfg.Nostr.LocalStore.RequestMaxAge,
				WrapBackdateOverlap: cfg.Nostr.LocalStore.WrapBackdateOverlap,
			}),
		}
		if contextVMResponseStore != nil {
			transportOptions = append(transportOptions, controlplane.WithContextVMResponseStore(contextVMResponseStore, defaultContextVMResponseRetention))
		}
		encryptedRequestTransport = controlplane.NewEncryptedRequestTransport(contextVMRequestPool, responder, cfg.Nostr.AuthorizedPubkeys, logger, transportOptions...)
		fleetOperatorGate := controlplane.NewFleetOperatorGate(cfg.Nostr.AuthorizedPubkeys)
		if hygieneResponseReceiver != nil {
			encryptedRequestTransport.RegisterContextVMResponseHandler(hygieneResponseReceiver.AcknowledgeMaintenanceResponse)
		}
		// wire gift-wrap intent ingress to the existing 1059
		// subscription. When an unwrapped inner event is kind 30900 with
		// t=bahia-intent, it is routed to the ingress instead of ContextVM.
		if giftWrapIngress != nil {
			encryptedRequestTransport.SetGiftWrapIntentIngress(giftWrapIngress)
			logger.Info("gift-wrap intent ingress wired to ContextVM transport")
		}
		encryptedRouteHandlers := controlplane.NewEncryptedRouteHandlers(controlplane.EncryptedRouteHandlersConfig{
			SecretRecords: secretView,
			SecretStore:   secretValues,
			SecretValues:  secretResolver,
			SecretAudit:   secretAudit,
			Runs:          runRepo,
			RunLogs:       runLogService,
			Artifacts:     artifactRepo,
			Signatures:    sigRepo,
			SignVerifier:  signVerifier,
			Services:      serviceRepo,
			Intents:       intentRepo,
			RBAC:          tenantRBAC,
			Logger:        logger,
		})
		// D80: the artifact request op uses the same F74a-wrapped signature
		// repository as the retained encrypted route, so it publishes once.
		if artifactIntentHandler != nil {
			artifactIntentHandler.ConfigureSignatureVerification(encryptedRouteHandlers)
		}
		encryptedRouteHandlers.Register(encryptedRequestTransport)
		// The build request contract is registered even while the fleet Gitea
		// mirror initiator is unavailable, so browsers receive a signed,
		// fail-closed error instead of falling back to credential-bearing flows.
		var hiveCIBuildStarter controlplane.HiveCIBuildStarter
		// The initiation journal (prepared signed events, pinned
		// job, per-run publisher key in the service-only layer) is a
		// confidential record in the local event store; the build id is
		// derived from the signed request.
		var initiationStore giteaAdapter.InitiationStore
		if nostrProjector != nil && confidentialEncryptor != nil {
			journal := hiveCanonical
			if journal == nil {
				journal = nostrAdapter.NewHiveCICanonicalPublisher(nostrProjector, confidentialEncryptor, logger)
			}
			initiationStore = giteaAdapter.NewCanonicalInitiationStore(journal, logger)
		}
		if cfg.HiveCI.Initiator.Enabled && initiationStore == nil {
			logger.Error("Hive-CI build initiator disabled: the initiation journal needs the Nostr projector and the confidential encryptor",
				zap.String("reason", "hiveci_initiation_journal_unavailable"))
		}
		// The upstream repository credential and the mirror-read password are
		// secret values: they resolve through the secret store at initiation
		// (secretText) and fail closed without one. The journal, build
		// identity and resume of a prepared initiation need neither the store
		// nor PostgreSQL, so the initiator is wired whenever the journal exists.
		if cfg.HiveCI.Initiator.Enabled && initiationStore != nil {
			dependencyAuthorizations, err := hiveCIBuildDependencyAuthorizations(ctx, cfg.HiveCI.Policies, serviceRepo)
			if err != nil {
				return nil, fmt.Errorf("configure Hive-CI service build dependencies: %w", err)
			}
			if secretValues == nil {
				logger.Warn("Hive-CI build initiator has no secret store: new initiations fail closed at repository credential resolution until secret_store is configured; journaled initiations still resume",
					zap.String("reason", "hiveci_credential_store_unavailable"))
			}
			hiveCIInitiator = giteaAdapter.NewInitiator(
				giteaAdapter.NewAPIClient(cfg.HiveCI.Initiator.GiteaBaseURL, cfg.HiveCI.Initiator.GiteaToken, nil),
				secretText,
				controlPlanePool,
				serviceKeyer,
				initiationStore,
				giteaAdapter.InitiatorConfig{
					GiteaBaseURL:                  cfg.HiveCI.Initiator.GiteaBaseURL,
					MirrorOwner:                   cfg.HiveCI.Initiator.MirrorOwner,
					WorkflowPath:                  cfg.HiveCI.Initiator.WorkflowPath,
					SourceProvider:                cfg.HiveCI.Initiator.SourceProvider,
					SourceCloneURL:                cfg.HiveCI.Initiator.SourceCloneURL,
					SourceAuthUsername:            cfg.HiveCI.Initiator.SourceAuthUsername,
					MirrorReadUsername:            cfg.HiveCI.Initiator.MirrorReadUsername,
					MirrorReadCredentialRef:       cfg.HiveCI.Initiator.MirrorReadCredentialRef,
					RepoAnnouncementAddr:          cfg.HiveCI.Initiator.RepoAnnouncementAddr,
					TrustedCIPubkeys:              cfg.HiveCI.TrustedCIPubkeys,
					TrustedLoomWorkerPubkeys:      cfg.HiveCI.TrustedLoomWorkerPubkeys,
					BuildDependencyAuthorizations: dependencyAuthorizations,
					RelayHint:                     cfg.HiveCI.Initiator.RelayHint,
				},
				logger,
				giteaAdapter.WithLoomJobSubmitter(hiveCIJobClient),
				giteaAdapter.WithWorkflowRunLookup(hiveRunLookup),
				giteaAdapter.WithPublicationInspector(giteaAdapter.NewRelayPublicationInspector(controlPlanePool)),
			)
			hiveCIBuildStarter = hiveCIInitiator
			logger.Info("fleet gitea private-mirror HiveCI build initiator enabled",
				zap.Bool("initiation_sql_index", dbAvailable && pool != nil),
				zap.Bool("credential_store", secretValues != nil),
				zap.String("gitea_base_url", cfg.HiveCI.Initiator.GiteaBaseURL),
				zap.String("mirror_owner", cfg.HiveCI.Initiator.MirrorOwner),
				zap.String("workflow_path", cfg.HiveCI.Initiator.WorkflowPath),
				zap.String("source_provider", cfg.HiveCI.Initiator.SourceProvider),
			)
		}
		buildHandlers := controlplane.NewEncryptedBuildHandlers(controlplane.EncryptedBuildHandlersConfig{
			Starter:  hiveCIBuildStarter,
			Registry: registry,
			Builds:   buildRepo,
			Services: serviceRepo,
			Secrets:  secretRepo,
			RBAC:     tenantRBAC,
		})
		if enabledDomains["build"] {
			intentProcessor.RegisterHandler("build", controlplane.NewBuildIntentHandler(buildHandlers))
		}
		bgManager.RegisterWithOptions(controlplane.NewContinuityRuntime(fleetOperatorGate, controlPlanePool, continuityDefinitionStore, continuityRecipeExecutor, logger))
		controlplane.RegisterAssistantContextVMHandlers(encryptedRequestTransport, assistantOrchestrator, fleetOperatorGate)
		// ContextVM remains available for assistant, secret reveal, and run-log fetch.
		bgManager.RegisterWithOptions(&encryptedRequestTransportRunner{transport: encryptedRequestTransport})
		logger.Info("encrypted request/result event runtime registered",
			zap.Strings("request_subscription_relays", contextVMRequestRelays),
			zap.Strings("response_publication_relays", contextVMResponseRelays),
		)
	}

	// Nostr control plane reactor for event-driven deployment operations.
	if len(controlPlaneRelays) > 0 && serviceKeyer != nil {
		reactorConfig := controlplane.Config{
			Relays:                         controlPlaneRelays,
			AuthorizedPubkeys:              controlPlaneAuthorizedPubkeys(cfg, servicePubkey, assistantIdentity),
			AdoptionAuthorizedPubkeys:      cfg.Adoption.AllowedPubkeys,
			DirectRuntimeAuthorizedPubkeys: cfg.DirectRuntime.AllowedPubkeys,
		}
		// Reuse the single canonical control-plane signer for all control-plane
		// event signing paths.
		if cfg.Adoption.Enabled {
			if len(cfg.Nostr.AuthorizedPubkeys) == 0 && len(cfg.Adoption.AllowedPubkeys) == 0 {
				logger.Warn("signer-first adoption control plane has no pubkey allowlist", zap.Strings("relays", controlPlaneRelays))
			}
			if len(cfg.Adoption.AllowedSubjects) > 0 || len(cfg.Adoption.AllowedEmails) > 0 {
				logger.Warn("signer-first adoption control plane ignores non-pubkey operator allowlist entries", zap.Strings("allowed_subjects", cfg.Adoption.AllowedSubjects), zap.Strings("allowed_emails", cfg.Adoption.AllowedEmails))
			}
		}
		if cfg.DirectRuntime.Enabled {
			if len(cfg.Nostr.AuthorizedPubkeys) == 0 && len(cfg.DirectRuntime.AllowedPubkeys) == 0 {
				logger.Warn("signer-first direct-runtime control plane has no pubkey allowlist", zap.Strings("relays", controlPlaneRelays))
			}
			if len(cfg.DirectRuntime.AllowedSubjects) > 0 || len(cfg.DirectRuntime.AllowedEmails) > 0 {
				logger.Warn("signer-first direct-runtime control plane ignores non-pubkey operator allowlist entries", zap.Strings("allowed_subjects", cfg.DirectRuntime.AllowedSubjects), zap.Strings("allowed_emails", cfg.DirectRuntime.AllowedEmails))
			}
		}
		delegationAgents := controlPlaneAuthorizedPubkeys(cfg, servicePubkey, assistantIdentity)
		delegationLists := controlplane.NewDelegationLists(controlPlanePool, localEventStore, cfg.Nostr.AuthorizedPubkeys, delegationAgents, logger)
		if err := delegationLists.Load(); err != nil {
			return nil, fmt.Errorf("load signed delegation lists: %w", err)
		}
		bgManager.RegisterWithOptions(delegationLists, RunnerRequired(false))
		healthProvider.RegisterCheck("delegation_lists", func() HealthCheck {
			if !delegationLists.CaughtUp() {
				return HealthCheck{Name: "delegation_lists", Status: HealthStatusWarn, Message: "signed delegation lists have not caught up; delegation claims are unavailable"}
			}
			return HealthCheck{Name: "delegation_lists", Status: HealthStatusPass, Message: "signed delegation lists caught up"}
		})
		reactorOpts := appendControlPlaneAuditOption([]controlplane.ReactorOption{
			controlplane.WithDelegationLists(delegationLists),
			controlplane.WithIdentityContainment(identityContainment.RuntimeKillSwitch),
			controlplane.WithBackupRegistry(backupRegistry),
			controlplane.WithToolProvisioningRepository(toolProvisionRepo),
			controlplane.WithToolResponder(controlplane.NewToolResponder(controlPlanePool, serviceKeyer, logger, nostrEventRepo)),
			controlplane.WithToolProvisioningCoordinator(toolCoordinator),
			controlplane.WithMLRegistry(mlRegistry),
		}, nostrEventRepo)
		if assistantOrchestrator != nil {
			reactorOpts = append(reactorOpts, controlplane.WithAssistantOrchestrator(assistantOrchestrator))
		}
		if dnsOperator != nil {
			reactorOpts = append(reactorOpts, controlplane.WithDNSOperator(dnsOperator))
		}
		reactorOpts = append(reactorOpts, controlplane.WithWorkerRepository(workerRepo), controlplane.WithWorkerCleanupOrchestrator(workerCleanupOrchestrator))
		// wire worker read model publisher for direct publication
		// from mutation sites.
		workerReadModelPublisher := controlplane.NewWorkerReadModelPublisher(
			controlPlanePool, serviceKeyer, workerReadModelSvc, logger)
		reactorOpts = append(reactorOpts,
			controlplane.WithWorkerReadModelPublisher(workerReadModelPublisher))
		var workerMLSource *service.MLRegistryService
		if dbAvailable {
			workerMLSource = mlRegistry
		}
		setupWorkerReadModelEventSubscriptions(publisher, workerReadModelPublisher, projectorSource, workerMLSource, logger)
		if llmRegistry != nil {
			reactorOpts = append(reactorOpts, controlplane.WithLLMRegistry(llmRegistry))
		}
		reactor := controlplane.NewReactor(reactorConfig, registry, controlPlanePool, serviceKeyer, logger, reactorOpts...)
		if enabledDomains["tool"] {
			intentProcessor.RegisterHandler("tool", controlplane.NewToolIntentHandler(reactor, canonicalTool))
		}
		if enabledDomains["worker"] && workerRepo != nil {
			intentProcessor.RegisterHandler("worker", controlplane.NewWorkerIntentHandler(reactor))
		}
		// --- end D70 worker intent registration ---
		bgManager.RegisterWithOptions(&controlplaneRunner{reactor: reactor})
		logger.Info("nostr control plane reactor registered", zap.Strings("relays", controlPlaneRelays))
	}

	var legacyAgentReconciler *soulfactory.LegacyAgentReconciler
	if soulFactoryRuntime != nil && deploymentUnitRepo != nil {
		legacyAgentReconciler, err = soulfactory.NewLegacyAgentReconciler(
			soulFactoryRuntime.integration,
			registry,
			deploymentUnitRepo,
			soulFactoryRuntime.reactor,
			soulFactoryRuntime.reactor,
			logger,
		)
		if err != nil {
			return nil, fmt.Errorf("configure legacy Soul reconciliation: %w", err)
		}
	}

	var nip98Validator *auth.NIP98Validator
	var nip05Resolver *auth.NIP05Resolver
	if cfg.Auth.Enabled {
		if dbAvailable {
			nip98Validator = auth.NewNIP98Validator(auth.DefaultNIP98Config(), auth.NewPGNIP98ReplayStore(pool))
		} else {
			logger.Error("NIP-98 authentication unavailable without durable replay storage")
		}
		if len(cfg.Adoption.AllowedEmails) > 0 || len(cfg.DirectRuntime.AllowedEmails) > 0 || len(cfg.LLM.AllowedEmails) > 0 {
			nip05Resolver = auth.NewNIP05Resolver()
		}
	}
	authMiddleware := auth.MiddlewareConfig{
		Enabled:        cfg.Auth.Enabled,
		NIP98Validator: nip98Validator,
		NIP05Resolver:  nip05Resolver,
	}

	// HTTP router.
	handler := router.NewWithDeps(registry, logger, cfg.CORS, telemetryProvider,
		router.RouterDeps{
			Virtualization:            nil,
			Config:                    cfg,
			AuthMiddleware:            authMiddleware,
			Builds:                    buildRepo,
			Runs:                      runRepo,
			Services:                  serviceRepo,
			Environments:              envRepo,
			EnvStates:                 stateRepo,
			InstanceOperator:          managedInstanceSupervisor,
			RuntimeResolver:           runtimeResolver,
			Payments:                  paymentSvc,
			SBOMs:                     sbomRepo,
			SBOMImporter:              sbomOrchestrator,
			Artifacts:                 artifactRepo,
			Adoption:                  adoptionSvc,
			RuntimeLifecycle:          runtimeLifecycleSvc,
			LegacyAgentReconciliation: legacyAgentReconciler,
			Notifications:             notifRepo,
			Dispatcher:                notifDispatcher,
			MCP:                       mcpHandler,
			Blossom:                   blossomClient,
			OCI:                       ociHandler,
			RBAC:                      tenantRBAC,
			ConfigFabric:              configFabricSvc,

			HealthProvider: healthProvider,
		}, cfg.Auth)

	httpServer := &http.Server{
		Addr:         cfg.ServerAddress(),
		Handler:      handler,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
	}

	pgOutboxRepo, _ := pgNostrEventRepo.(repository.NostrEventOutboxRepository)
	nostrTransportMetrics := newNostrTransportMetricsRunner(
		telemetryProvider.GetMetrics(), localOutbox, pgOutboxRepo, 15*time.Second, logger,
		controlPlanePool, contextVMRequestPool, contextVMResponsePool, relayPool, fipsRelayPool,
	)
	if pool != nil {
		nostrTransportMetrics.setStorageSource(repository.NewPgNostrEventArchiveRepository(pool))
	}
	if controlPlaneRelayGuard != nil {
		nostrTransportMetrics.guard = controlPlaneRelayGuard
	}
	bgManager.RegisterWithOptions(nostrTransportMetrics, RunnerRequired(false))

	application := &App{
		Config:                    cfg,
		Logger:                    logger,
		DB:                        pool,
		Registry:                  registry,
		MLRegistry:                mlRegistry,
		LLMRegistry:               llmRegistry,
		HTTPServer:                httpServer,
		Publisher:                 publisher,
		Coordinator:               coord,
		Reconciler:                rec,
		ManagedInstanceSupervisor: managedInstanceSupervisor,
		NostrPub:                  nostrPub,
		Telemetry:                 telemetryProvider,
		Background:                bgManager,
		toolCoordinator:           toolCoordinator,
		relayPools:                []*nostrAdapter.RelayPool{controlPlanePool, contextVMRequestPool, contextVMResponsePool, relayPolicyHydrationPool, relayPool, fipsRelayPool},
		dnsBackendClosers:         dnsBackendClosers,
		TrustSet:                  trustSet,
		IntentProcessor:           intentProcessor,
		IntentReadiness:           intentReadiness,
		IntentSubscriber:          intentSubscriber,
		IntentAuthorsSyncer:       intentAuthorsSyncer,
		Health:                    healthProvider,
		RelayFirstRegistry:        relayFirstRegistry,
		SoulFactory:               soulFactoryReactorFromRuntime(soulFactoryRuntime),
		soulFactoryCloser:         soulFactoryCloserFromRuntime(soulFactoryRuntime),
		serviceSigner:             signerSession,
		configFabricSignerSession: configFabricSession,
		closeConfigFabricSigner:   closeConfigFabricSigner,
		closeServiceKeyer:         closeServiceKeyer,
		hiveCIInitiator:           hiveCIInitiator,
		localEventStore:           localEventStore,
		localOutbox:               localOutbox,
		trustEpochState:           trustState,
		IdentityIncidents:         identityIncidents,
		runtimeResolver:           runtimeResolver,
		secretStore:               secretStore,
		systemKeys:                systemKeys,
	}
	soulFactoryRuntimeReleased = true
	localNostrReleased = true
	trustStateOwned = true
	serviceKeyerOwned = true
	configFabricSignerOwned = true
	secretStoreOwned = true
	runtimeResolverOwned = true
	return application, nil
}

// ReloadConfig applies the one security-sensitive scalar that can be safely
// swapped in place. Any other delta is deliberately left to the full
// candidate-application replacement path in cmd/server.
func (a *App) ReloadConfig(candidate *config.Config) (bool, error) {
	if a == nil || candidate == nil || a.Config == nil {
		return false, fmt.Errorf("application and candidate config are required")
	}
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	currentComparable := *a.Config
	candidateComparable := *candidate
	currentRef := currentComparable.HiveCI.Initiator.MirrorReadCredentialRef
	candidateRef := candidateComparable.HiveCI.Initiator.MirrorReadCredentialRef
	candidateComparable.HiveCI.Initiator.MirrorReadCredentialRef = currentRef
	if !reflect.DeepEqual(currentComparable, candidateComparable) {
		return false, nil
	}
	if strings.TrimSpace(currentRef) == strings.TrimSpace(candidateRef) {
		return true, nil
	}
	if a.hiveCIInitiator == nil {
		return false, fmt.Errorf("HiveCI mirror credential cannot be reloaded while the initiator is disabled")
	}
	if err := a.hiveCIInitiator.ReloadMirrorReadCredentialRef(candidateRef); err != nil {
		return false, err
	}
	a.Config = candidate
	a.Logger.Info("HiveCI mirror-read credential reference reloaded")
	return true, nil
}

func soulFactoryReactorFromRuntime(runtime *soulFactoryRuntime) *soulfactory.Reactor {
	if runtime == nil {
		return nil
	}
	return runtime.reactor
}

func soulFactoryCloserFromRuntime(runtime *soulFactoryRuntime) func() error {
	if runtime == nil {
		return nil
	}
	return runtime.close
}

func defaultSupervisionPolicy(observeOnly bool) domain.RecoveryPolicy {
	return domain.RecoveryPolicy{Enabled: true, ObserveOnly: observeOnly, RestartBudget: domain.RestartBudget{MaxAttempts: 3, Window: time.Hour}, BackoffBase: time.Minute, BackoffCap: 10 * time.Minute, AlertPolicy: domain.RecoveryAlertPolicy{ImmediateSeverities: []domain.AlertSeverity{domain.AlertSeverityError, domain.AlertSeverityCritical}, WarningMinInterval: 15 * time.Minute}}
}

func configuredSupervisionSpecs(cfg config.SupervisionConfig, logger *zap.Logger) ([]service.SupervisionSpec, error) {
	result := make([]service.SupervisionSpec, 0, len(cfg.Instances))
	for i, item := range cfg.Instances {
		serviceID, err := uuid.Parse(item.ServiceID)
		if err != nil {
			return nil, fmt.Errorf("parse supervision instance %d service: %w", i, err)
		}
		environmentID, err := uuid.Parse(item.EnvironmentID)
		if err != nil {
			return nil, fmt.Errorf("parse supervision instance %d environment: %w", i, err)
		}
		unitID := uuid.Nil
		if strings.TrimSpace(item.DeploymentUnitID) != "" {
			unitID, err = uuid.Parse(item.DeploymentUnitID)
			if err != nil {
				return nil, fmt.Errorf("parse supervision instance %d deployment unit: %w", i, err)
			}
		}
		supervisor := domain.InstanceSupervisorType(item.SupervisorType)
		var observer runtime.HealthObserver
		var controller runtime.ManagedInstanceController
		switch supervisor {
		case domain.InstanceSupervisorDocker:
			adapter := runtime.NewDockerObserver(item.DockerHost, logger)
			observer, controller = adapter, adapter
		case domain.InstanceSupervisorCompose:
			adapter := runtime.NewComposeRuntimeWithDockerHost(item.ComposeDir, item.DockerHost, logger)
			observer, controller = adapter, adapter
		case domain.InstanceSupervisorSystemd, domain.InstanceSupervisorUserSystemd:
			adapter, adapterErr := runtime.NewSystemdObserver(supervisor)
			if adapterErr != nil {
				return nil, adapterErr
			}
			observer, controller = adapter, adapter
		default:
			return nil, fmt.Errorf("unsupported supervision instance %d supervisor %q", i, supervisor)
		}
		policy := defaultSupervisionPolicy(cfg.ObserveOnly)
		policy.RestartBudget = domain.RestartBudget{MaxAttempts: item.RestartMaxAttempts, Window: item.RestartWindow}
		policy.BackoffBase, policy.BackoffCap = item.BackoffBase, item.BackoffCap
		policy.AlertPolicy.WarningMinInterval = item.WarningMinInterval
		spec := service.SupervisionSpec{Key: domain.ManagedInstanceKey{ServiceID: serviceID, EnvironmentID: environmentID, DeploymentUnitID: unitID, RuntimeTargetName: item.RuntimeTargetName}, Host: item.Host, SupervisorType: supervisor, RecoveryPolicy: policy, DesiredRunning: item.DesiredRunning, Observer: observer, Controller: controller, MemoryThresholdRatio: cfg.MemoryThreshold}
		if strings.TrimSpace(item.ProbeURL) != "" {
			probe := runtime.HTTPProbeConfig{URL: item.ProbeURL, Timeout: item.ProbeTimeout, ExpectedStatusMin: http.StatusOK, ExpectedStatusMax: 299}
			spec.ProbeConfig, spec.Prober = &probe, runtime.HTTPProber{}
		}
		result = append(result, spec)
	}
	return result, nil
}

// Two seconds admits an ordinary local PostgreSQL handshake and an already
// migrated index while bounding the optional index's effect on HTTP startup.
const defaultOptionalDatabaseStartupBudget = 2 * time.Second

var optionalDatabaseProbeInFlight atomic.Bool

func connectOptionalDatabase(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*pgxpool.Pool, bool) {
	// All production DB operations honor the caller's context. A bounded
	// migration-lock cleanup also uses this budget when cancellation occurs.
	if !optionalDatabaseProbeInFlight.CompareAndSwap(false, true) {
		logger.Warn("postgres startup probe already in progress; continuing with relay-first reduced tier")
		return nil, false
	}
	defer optionalDatabaseProbeInFlight.Store(false)
	if db.CanceledPoolCleanupPending() {
		logger.Warn("previous postgres pool cleanup is still pending; continuing with relay-first reduced tier")
		return nil, false
	}
	budget := cfg.DB.StartupProbeTimeout
	if budget <= 0 {
		budget = defaultOptionalDatabaseStartupBudget
	}
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	pool, err := dbConnect(probeCtx, cfg.DB, logger)
	if probeCtx.Err() != nil {
		db.CloseCanceledPool(pool, logger)
		logger.Warn("postgres cache startup budget expired; continuing with relay-first reduced tier", zap.Error(probeCtx.Err()))
		return nil, false
	}
	if err != nil {
		if pool != nil {
			pool.Close()
		}
		logger.Warn("postgres cache unavailable; continuing with relay-first reduced tier", zap.Error(cfg.DB.RedactError(err)))
		return nil, false
	}
	err = dbMigrate(probeCtx, pool, logger)
	if probeCtx.Err() != nil {
		db.CloseCanceledPool(pool, logger)
		logger.Warn("postgres cache startup budget expired during migration; continuing with relay-first reduced tier", zap.Error(probeCtx.Err()))
		return nil, false
	}
	if err != nil {
		if pool != nil {
			pool.Close()
		}
		logger.Warn("postgres cache migration failed; continuing with relay-first reduced tier", zap.Error(err))
		return nil, false
	}
	if err := probeCtx.Err(); err != nil {
		db.CloseCanceledPool(pool, logger)
		logger.Warn("postgres cache startup budget expired; continuing with relay-first reduced tier", zap.Error(err))
		return nil, false
	}
	return pool, true
}

func aggregateRelayHealth(pools ...*nostrAdapter.RelayPool) (connected, healthy int) {
	seen := make(map[*nostrAdapter.RelayPool]struct{}, len(pools))
	for _, pool := range pools {
		if pool == nil {
			continue
		}
		if _, ok := seen[pool]; ok {
			continue
		}
		seen[pool] = struct{}{}
		connected += pool.ConnectedCount()
		healthy += pool.HealthyCount()
	}
	return connected, healthy
}

// Run starts the HTTP server and blocks until shutdown.
// bootstrapCacheAdapter bridges RelayProjectionCache (which takes any) to
// BootstrapCacheApplier (which takes *DecodedProjectionEvent).
type bootstrapCacheAdapter struct {
	cache *service.RelayProjectionCache
}

func (a *bootstrapCacheAdapter) Apply(ctx context.Context, event *nostrAdapter.DecodedProjectionEvent) error {
	return a.cache.Apply(ctx, event)
}

// newInMemoryProjectionMetaRepo creates a simple in-memory RelayProjectionMetaRepository
// for bootstrap ordering without requiring Postgres.
func newInMemoryProjectionMetaRepo() repository.RelayProjectionMetaRepository {
	return &inMemoryProjectionMetaRepo{store: make(map[string]*repository.RelayProjectionMeta)}
}

type inMemoryProjectionMetaRepo struct {
	mu    sync.RWMutex
	store map[string]*repository.RelayProjectionMeta
}

func (r *inMemoryProjectionMetaRepo) Get(_ context.Context, stream, entityKey string) (*repository.RelayProjectionMeta, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.store[stream+"/"+entityKey], nil
}

func (r *inMemoryProjectionMetaRepo) Upsert(_ context.Context, meta repository.RelayProjectionMeta) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := meta.Stream + "/" + meta.EntityKey
	if existing, ok := r.store[key]; ok && !projectionMetaVersion(meta).Supersedes(projectionMetaVersion(*existing)) {
		return nil
	}
	r.store[key] = &meta
	return nil
}

// projectionMetaVersion orders metadata like the cache orders projections:
// later timestamp, then lowest source event id. Keeping the higher id on
// a same-second tie would let a third version between the two win.
func projectionMetaVersion(meta repository.RelayProjectionMeta) nostrutil.Version {
	return nostrutil.Version{CreatedAt: nostr.Timestamp(meta.UpdatedAt.Unix()), ID: meta.SourceEventID}
}

func (r *inMemoryProjectionMetaRepo) ListByStream(_ context.Context, stream string) ([]repository.RelayProjectionMeta, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []repository.RelayProjectionMeta
	for k, v := range r.store {
		if len(k) > len(stream)+1 && k[:len(stream)+1] == stream+"/" {
			result = append(result, *v)
		}
	}
	return result, nil
}

type bootstrapperRunner struct {
	bootstrapper    *nostrAdapter.Bootstrapper
	statusProjector *service.BahiaStatusProjector
	catalogVersion  string
	logger          *zap.Logger
}

const bootstrapStatusPublishTimeout = 5 * time.Second

func (r *bootstrapperRunner) Name() string { return "relay-bootstrapper" }
func (r *bootstrapperRunner) Run(ctx context.Context) error {
	if r.bootstrapper == nil {
		return fmt.Errorf("relay bootstrapper is not configured")
	}

	// Publish identity at startup.
	if r.statusProjector != nil {
		err := runBootstrapStatusPublication(ctx, bootstrapStatusPublishTimeout, func(publishCtx context.Context) error {
			return r.statusProjector.PublishIdentity(publishCtx, service.BahiaIdentityPayload{
				Version:        "1.0.0",
				CatalogVersion: r.catalogVersion,
				Mode:           "relay-first",
				StartedAt:      time.Now().Unix(),
			})
		})
		if err != nil && r.logger != nil {
			r.logger.Warn("Bahia identity publication did not complete before bootstrap; continuing", zap.Error(err))
		}
	}

	err := r.bootstrapper.Run(ctx)

	// Publish checkpoint and readiness after bootstrap completes.
	if r.statusProjector != nil {
		progress := r.bootstrapper.Progress()
		if pubErr := runBootstrapStatusPublication(ctx, bootstrapStatusPublishTimeout, func(publishCtx context.Context) error {
			return r.statusProjector.PublishCheckpoint(publishCtx, service.ReplayCheckpointPayload{
				CatalogVersion: r.catalogVersion,
				Phase:          string(progress.Phase),
			})
		}); pubErr != nil {
			err = errors.Join(err, pubErr)
		}
		if pubErr := runBootstrapStatusPublication(ctx, bootstrapStatusPublishTimeout, func(publishCtx context.Context) error {
			return r.statusProjector.PublishReadiness(publishCtx, service.ReadinessStatusPayload{
				Phase: string(progress.Phase),
				Ready: r.bootstrapper.Ready(),
			})
		}); pubErr != nil {
			err = errors.Join(err, pubErr)
		}
	}

	return err
}

func runBootstrapStatusPublication(ctx context.Context, timeout time.Duration, publish func(context.Context) error) error {
	if publish == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = bootstrapStatusPublishTimeout
	}
	publishCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result := make(chan error, 1)
	go func() {
		result <- publish(publishCtx)
	}()

	select {
	case err := <-result:
		return err
	case <-publishCtx.Done():
		return publishCtx.Err()
	}
}

type failoverTriggerRunner struct {
	engine *service.FailoverTriggerEngine
}

func (r *failoverTriggerRunner) Name() string { return "continuity-failover-trigger" }
func (r *failoverTriggerRunner) Run(ctx context.Context) error {
	if r.engine == nil {
		return fmt.Errorf("continuity failover trigger engine is not configured")
	}
	r.engine.Run(ctx)
	return nil
}

func setupContinuityRuntimeSubscriptions(
	publisher events.Publisher,
	definitions service.ContinuityDefinitionStore,
	heartbeats service.HeartbeatMonitor,
	executor service.ContinuityRecipeExecutor,
	trigger *service.FailoverTriggerEngine,
	logger *zap.Logger,
) {
	if publisher == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	publisher.Subscribe(events.EventContinuityProfileObserved, func(_ context.Context, e events.Event) {
		observed, ok := e.Data.(events.ContinuityProfileObserved)
		if !ok {
			logger.Warn("continuity profile event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		if _, err := definitions.StoreProfile(observed.Profile); err != nil {
			logger.Warn("store continuity profile failed", zap.String("service_key", observed.Profile.ServiceKey), zap.Error(err))
		}
	})
	publisher.Subscribe(events.EventFailoverPolicyObserved, func(_ context.Context, e events.Event) {
		observed, ok := e.Data.(events.ContinuityRecipeObserved)
		if !ok {
			logger.Warn("continuity failover policy event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		if _, err := definitions.StoreRecipe(observed.Recipe); err != nil {
			logger.Warn("store continuity failover recipe failed", zap.String("service_key", observed.Recipe.ServiceKey), zap.String("recipe", observed.Recipe.Name), zap.Error(err))
		}
	})
	publisher.Subscribe(events.EventReplicationPolicyObserved, func(_ context.Context, e events.Event) {
		observed, ok := e.Data.(events.ReplicationPolicyObserved)
		if !ok {
			logger.Warn("continuity replication policy event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		if _, err := definitions.StoreReplicationPolicy(observed.Policy); err != nil {
			logger.Warn("store continuity replication policy failed", zap.String("service_key", observed.Policy.ServiceKey), zap.Error(err))
		}
	})
	publisher.Subscribe(events.EventRecoveryWorkflowObserved, func(_ context.Context, e events.Event) {
		observed, ok := e.Data.(events.ContinuityRecipeObserved)
		if !ok {
			logger.Warn("continuity recovery workflow event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		if _, err := definitions.StoreRecipe(observed.Recipe); err != nil {
			logger.Warn("store continuity recovery recipe failed", zap.String("service_key", observed.Recipe.ServiceKey), zap.String("recipe", observed.Recipe.Name), zap.Error(err))
		}
	})
	publisher.Subscribe(events.EventHeartbeatObserved, func(_ context.Context, e events.Event) {
		observed, ok := e.Data.(events.HeartbeatObserved)
		if !ok {
			logger.Warn("heartbeat event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		heartbeats.Observe(observed.Observation)
	})
	publisher.Subscribe(events.EventFailoverRequested, func(ctx context.Context, e events.Event) {
		command, ok := e.Data.(events.ContinuityCommandRequested)
		if !ok {
			logger.Warn("failover command event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		executeContinuityFailoverCommand(ctx, definitions, executor, command, logger)
	})
	publisher.Subscribe(events.EventRecoveryRequested, func(ctx context.Context, e events.Event) {
		command, ok := e.Data.(events.ContinuityCommandRequested)
		if !ok {
			logger.Warn("recovery command event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		executeContinuityRecoveryCommand(ctx, definitions, executor, command, logger)
	})
	publisher.Subscribe(service.EventFailoverRequested, func(ctx context.Context, e events.Event) {
		request, ok := e.Data.(service.FailoverRequested)
		if !ok {
			logger.Warn("automatic failover request event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		executeAutomaticContinuityFailover(ctx, definitions, executor, request, logger)
	})
	publisher.Subscribe(service.EventContinuityRecipeRunStarted, func(_ context.Context, e events.Event) {
		progress, ok := e.Data.(service.ContinuityRecipeProgressEvent)
		if !ok || progress.RecipeKind != domain.ContinuityRecipeKindFailover || trigger == nil {
			return
		}
		trigger.MarkActive(progress.ServiceKey, progress.RunID, progress.StartedAt)
	})
}

func setupWorkerPressureSubscriptions(
	publisher events.Publisher,
	monitor *service.WorkerPressureMonitor,
	statePublisher *controlplane.WorkerStatePublisher,
	cleanupStatePublisher *controlplane.WorkerCleanupStatePublisher,
	cleanupOrchestrator *service.WorkerCleanupOrchestrator,
	workerRepo repository.WorkerRepository,
	logger *zap.Logger,
) {
	if publisher == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	publisher.Subscribe(events.EventWorkerTelemetryObserved, func(ctx context.Context, e events.Event) {
		observed, ok := e.Data.(events.WorkerTelemetryObserved)
		if !ok {
			logger.Warn("worker telemetry event carried unsupported payload", zap.String("event_type", string(e.Type)))
			return
		}
		previous, current, changed := monitor.Observe(observed.Worker)
		if changed {
			publisher.Publish(ctx, events.Event{
				Type:     events.EventWorkerPressureChanged,
				EntityID: observed.Worker.PubKey,
				Data: events.WorkerPressureChanged{
					WorkerPubKey: observed.Worker.PubKey,
					Previous:     previous,
					Current:      current,
					ChangedAt:    time.Now().UTC(),
				},
			})
		}
		if workerRepo != nil {
			if err := workerRepo.Upsert(ctx, &observed.Worker); err != nil {
				logger.Warn("persist worker telemetry observation failed", zap.String("worker_pubkey", observed.Worker.PubKey), zap.Error(err))
			}
		}
		if statePublisher != nil {
			if err := statePublisher.Publish(ctx, &observed.Worker); err != nil {
				logger.Warn("publish worker state after telemetry observation failed", zap.String("worker_pubkey", observed.Worker.PubKey), zap.Error(err))
			}
		}
	})
	publishCleanupState := func(ctx context.Context, e events.Event) {
		cleanup, ok := e.Data.(events.WorkerCleanupEvent)
		if !ok || cleanupStatePublisher == nil {
			if !ok {
				logger.Warn("worker cleanup event carried unsupported payload", zap.String("event_type", string(e.Type)))
			}
			return
		}
		if err := cleanupStatePublisher.Publish(ctx, cleanup); err != nil {
			logger.Warn("publish worker cleanup state failed", zap.String("worker_pubkey", cleanup.WorkerPubKey), zap.String("status", cleanup.Status), zap.Error(err))
		}
	}
	publisher.Subscribe(events.EventWorkerCleanupRequested, publishCleanupState)
	publisher.Subscribe(events.EventWorkerCleanupCompleted, publishCleanupState)
	publisher.Subscribe(events.EventWorkerCleanupFailed, publishCleanupState)

	publisher.Subscribe(events.EventWorkerPressureChanged, func(ctx context.Context, e events.Event) {
		changed, ok := e.Data.(events.WorkerPressureChanged)
		if !ok || cleanupOrchestrator == nil || !cleanupOrchestrator.AutoModeEnabled() || changed.Current == nil {
			return
		}
		if changed.Current.CapacityClass != domain.WorkerCapacityCleanupOnly || changed.Current.RecommendedAction != domain.WorkerPressureActionCleanupRecommended {
			return
		}
		worker, err := workerRepo.GetByPubKey(ctx, changed.WorkerPubKey)
		if err != nil || worker == nil {
			if err != nil {
				logger.Warn("lookup worker for automatic cleanup failed", zap.String("worker_pubkey", changed.WorkerPubKey), zap.Error(err))
			}
			return
		}
		if !strings.EqualFold(worker.Labels["bahia.cleanup.auto"], "true") {
			return
		}
		go func() {
			if _, err := cleanupOrchestrator.RequestCleanup(context.Background(), changed.WorkerPubKey, service.CleanupModeReclaimableOnly, "pressure monitor cleanup recommendation"); err != nil {
				logger.Warn("automatic worker cleanup request failed", zap.String("worker_pubkey", changed.WorkerPubKey), zap.Error(err))
			}
		}()
	})
}

// setupWorkerReadModelEventSubscriptions wires event-bus subscriptions so that
// deployment-run and ML-run lifecycle events trigger an immediate worker
// read-model republish (assignment, drain, eligibility).
func setupWorkerReadModelEventSubscriptions(
	pub events.Publisher,
	workerReadModelPublisher *controlplane.WorkerReadModelPublisher,
	registry *service.RegistryService,
	mlRegistry *service.MLRegistryService,
	logger *zap.Logger,
) {
	if pub == nil || workerReadModelPublisher == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	// Deployment run events: look up the run to extract the worker pubkey,
	// then republish assignment/drain/eligibility for that worker.
	publishForDeploymentRun := func(ctx context.Context, e events.Event) {
		runID := e.EntityID
		if res, ok := e.Data.(events.ResourceData); ok && res.RunID != "" {
			runID = res.RunID
		}
		id, err := uuid.Parse(runID)
		if err != nil {
			return
		}
		run, err := registry.GetDeploymentRun(ctx, id)
		if err != nil || run == nil || run.WorkerPubkey == "" {
			if err != nil {
				logger.Warn("lookup deployment run for worker read model refresh failed",
					zap.String("run_id", runID), zap.Error(err))
			}
			return
		}
		workerReadModelPublisher.PublishForWorker(ctx, run.WorkerPubkey)
	}
	if registry != nil {
		pub.Subscribe(events.EventDeploymentRunCreated, publishForDeploymentRun)
		pub.Subscribe(events.EventDeploymentRunStatusChanged, publishForDeploymentRun)
		pub.Subscribe(events.EventDeploymentRunCompleted, publishForDeploymentRun)
	}

	// ML deployment run events: same pattern, using the ML registry.
	if mlRegistry != nil {
		pub.Subscribe(service.EventMLRunChanged, func(ctx context.Context, e events.Event) {
			runID := e.EntityID
			if m, ok := e.Data.(map[string]any); ok {
				if rid, ok := m["run_id"].(string); ok && rid != "" {
					runID = rid
				}
			}
			id, err := uuid.Parse(runID)
			if err != nil {
				return
			}
			run, err := mlRegistry.GetMLDeploymentRun(ctx, id)
			if err != nil || run == nil || run.WorkerPubkey == "" {
				if err != nil {
					logger.Warn("lookup ML deployment run for worker read model refresh failed",
						zap.String("run_id", runID), zap.Error(err))
				}
				return
			}
			workerReadModelPublisher.PublishForWorker(ctx, run.WorkerPubkey)
		})
	}
}

func executeContinuityFailoverCommand(ctx context.Context, definitions service.ContinuityDefinitionStore, executor service.ContinuityRecipeExecutor, command events.ContinuityCommandRequested, logger *zap.Logger) {
	if executor == nil || definitions == nil {
		logger.Warn("continuity failover command ignored because runtime is not configured", zap.String("service_key", command.ServiceKey))
		return
	}
	recipe, ok := continuityRecipeForCommand(definitions, command.ServiceKey, command.RecipeName, domain.ContinuityRecipeKindFailover)
	if !ok {
		logger.Warn("continuity failover recipe not found", zap.String("service_key", command.ServiceKey), zap.String("recipe", command.RecipeName))
		return
	}
	profile, _ := definitions.GetProfile(command.ServiceKey)
	if err := executor.ExecuteFailover(ctx, service.FailoverExecutionRequest{
		ServiceKey:            command.ServiceKey,
		RecipeName:            recipe.Name,
		TargetProfile:         command.TargetProfile,
		PrimaryWorkerPubKey:   profile.PrimaryWorkerPubKey,
		SelectedStandbyPubKey: command.TargetWorkerPubKey,
		RequestedBy:           command.Source.PubKey,
		RunID:                 continuityCommandRunID(command),
		Recipe:                recipe,
	}); err != nil {
		logger.Warn("execute continuity failover command failed", zap.String("service_key", command.ServiceKey), zap.String("run_id", continuityCommandRunID(command)), zap.Error(err))
	}
}

func executeContinuityRecoveryCommand(ctx context.Context, definitions service.ContinuityDefinitionStore, executor service.ContinuityRecipeExecutor, command events.ContinuityCommandRequested, logger *zap.Logger) {
	if executor == nil || definitions == nil {
		logger.Warn("continuity recovery command ignored because runtime is not configured", zap.String("service_key", command.ServiceKey))
		return
	}
	recipe, ok := continuityRecipeForCommand(definitions, command.ServiceKey, command.RecipeName, domain.ContinuityRecipeKindRecovery)
	if !ok {
		logger.Warn("continuity recovery recipe not found", zap.String("service_key", command.ServiceKey), zap.String("recipe", command.RecipeName))
		return
	}
	profile, _ := definitions.GetProfile(command.ServiceKey)
	if err := executor.ExecuteRecovery(ctx, service.RecoveryExecutionRequest{
		ServiceKey:            command.ServiceKey,
		RecipeName:            recipe.Name,
		TargetProfile:         command.TargetProfile,
		PrimaryWorkerPubKey:   profile.PrimaryWorkerPubKey,
		SelectedStandbyPubKey: command.TargetWorkerPubKey,
		RequestedBy:           command.Source.PubKey,
		RunID:                 continuityCommandRunID(command),
		Recipe:                recipe,
	}); err != nil {
		logger.Warn("execute continuity recovery command failed", zap.String("service_key", command.ServiceKey), zap.String("run_id", continuityCommandRunID(command)), zap.Error(err))
	}
}

func executeAutomaticContinuityFailover(ctx context.Context, definitions service.ContinuityDefinitionStore, executor service.ContinuityRecipeExecutor, request service.FailoverRequested, logger *zap.Logger) {
	if executor == nil || definitions == nil {
		logger.Warn("automatic continuity failover ignored because runtime is not configured", zap.String("service_key", request.ServiceKey), zap.String("run_id", request.RunID))
		return
	}
	recipe, ok := continuityRecipeForCommand(definitions, request.ServiceKey, request.RecipeName, domain.ContinuityRecipeKindFailover)
	if !ok {
		logger.Warn("automatic continuity failover recipe not found", zap.String("service_key", request.ServiceKey), zap.String("recipe", request.RecipeName), zap.String("run_id", request.RunID))
		return
	}
	if err := executor.ExecuteFailover(ctx, service.FailoverExecutionRequest{
		ServiceKey:            request.ServiceKey,
		RecipeName:            recipe.Name,
		TargetProfile:         domain.ContinuityModeDegraded,
		PrimaryWorkerPubKey:   request.PrimaryWorkerPubKey,
		SelectedStandbyPubKey: request.StandbyWorkerPubKey,
		RequestedBy:           "continuity-failover-trigger",
		RunID:                 request.RunID,
		Recipe:                recipe,
	}); err != nil {
		logger.Warn("execute automatic continuity failover failed", zap.String("service_key", request.ServiceKey), zap.String("run_id", request.RunID), zap.Error(err))
	}
}

func continuityRecipeForCommand(definitions service.ContinuityDefinitionStore, serviceKey string, recipeName string, kind domain.ContinuityRecipeKind) (domain.ContinuityRecipe, bool) {
	if strings.TrimSpace(recipeName) != "" {
		recipe, ok := definitions.GetRecipe(serviceKey, kind)
		if !ok || recipe.Name != strings.TrimSpace(recipeName) {
			return domain.ContinuityRecipe{}, false
		}
		return recipe, true
	}
	return definitions.GetRecipe(serviceKey, kind)
}

func continuityCommandRunID(command events.ContinuityCommandRequested) string {
	if strings.TrimSpace(command.IdempotencyKey) != "" {
		return strings.TrimSpace(command.IdempotencyKey)
	}
	if strings.TrimSpace(command.Source.EventID) != "" {
		return strings.TrimSpace(command.Source.EventID)
	}
	return fmt.Sprintf("continuity:%s:%d", strings.TrimSpace(command.ServiceKey), command.Source.CreatedAt.UnixNano())
}

type loomCleanupClient struct {
	client *loom.Client
}

func (c loomCleanupClient) SubmitCleanupJob(ctx context.Context, job service.CleanupJobRequest) (string, error) {
	if c.client == nil {
		return "", fmt.Errorf("loom client is not configured")
	}
	return c.client.SubmitJob(ctx, loom.JobRequest{ID: job.ID, Type: job.Type, WorkerPubkey: job.WorkerPubkey, Cmd: job.Cmd, Args: job.Args, Env: job.Env, PaymentToken: job.PaymentToken})
}

func (c loomCleanupClient) PollCleanupJobStatusFromWorker(ctx context.Context, jobEventID string, expectedWorkerPubkey string, callbacks ...service.CleanupStatusCallback) (*service.CleanupJobStatus, error) {
	if c.client == nil {
		return nil, fmt.Errorf("loom client is not configured")
	}
	loomCallbacks := make([]loom.StatusCallback, 0, len(callbacks))
	for _, cb := range callbacks {
		callback := cb
		loomCallbacks = append(loomCallbacks, func(status *loom.JobStatus) {
			if callback != nil {
				callback(cleanupJobStatusFromLoom(status))
			}
		})
	}
	status, err := c.client.AwaitJobStatusFromWorker(ctx, jobEventID, expectedWorkerPubkey, loomCallbacks...)
	return cleanupJobStatusFromLoom(status), err
}

func cleanupJobStatusFromLoom(status *loom.JobStatus) *service.CleanupJobStatus {
	if status == nil {
		return nil
	}
	return &service.CleanupJobStatus{JobID: status.JobID, Status: status.Status, Success: status.Success, ExitCode: status.ExitCode, Duration: status.Duration, WorkerPubkey: status.WorkerPubkey, StdoutURL: status.StdoutURL, StderrURL: status.StderrURL, ChangeToken: status.ChangeToken, Error: status.Error, LogOutput: status.LogOutput}
}

func startBackgroundRunners(ctx context.Context, manager *BackgroundManager, fatalErrCh chan<- error) {
	if manager == nil {
		return
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()

	for _, reg := range manager.runners {
		manager.wg.Add(1)
		go func(reg backgroundRunnerRegistration) {
			runner := reg.runner
			defer manager.wg.Done()
			manager.logger.Info("background runner starting", zap.String("name", runner.Name()))
			manager.markRunnerStarted(runner.Name())

			err := runner.Run(ctx)
			manager.markRunnerStopped(runner.Name(), err, ctx.Err() != nil)
			if err != nil && ctx.Err() == nil {
				if fatalErrCh != nil && errors.Is(err, errBackgroundRestartRequired) {
					select {
					case fatalErrCh <- err:
					default:
					}
				}
				manager.logger.Error("background runner exited with error", zap.String("name", runner.Name()), zap.Error(err))
			} else {
				manager.logger.Info("background runner stopped", zap.String("name", runner.Name()))
			}
		}(reg)
	}
}

func (a *App) Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.RunContext(ctx)
}

// RunContext runs the application until ctx is cancelled. Command supervisors
// use it to apply a validated mounted-config reload without recreating the
// container; Run retains the standalone signal-driven behavior.
func (a *App) RunContext(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		a.Logger.Info("HTTP server starting", zap.String("addr", a.HTTPServer.Addr))
		if err := a.HTTPServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	runnerErrCh := make(chan error, 1)

	// Start allowed background runners after HTTP is accepting connections.
	startBackgroundRunners(ctx, a.Background, runnerErrCh)

	select {
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	case err := <-runnerErrCh:
		return err
	case <-ctx.Done():
		a.Logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.Config.Server.ShutdownTimeout)
	defer cancel()

	// Shut down the HTTP server first (stop accepting new requests).
	if err := a.HTTPServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server shutdown: %w", err)
	}

	// Shut down the workflow coordinator (cancel in-flight polls, wait for completion).
	a.Coordinator.Shutdown(a.Config.Server.ShutdownTimeout)

	// Wait for background runners to finish (they should stop when ctx is
	// cancelled), but not for ever: the HTTP server is already closed, so a
	// runner that never returns would leave a process that serves nothing and,
	// during a config reload, keep the new application from ever starting.
	// Returning the error ends the process and its supervisor starts a fresh one.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), a.Config.Server.ShutdownTimeout)
	stuck := a.Background.WaitUntil(waitCtx)
	cancelWait()
	if len(stuck) > 0 {
		a.Logger.Error("background runners did not stop; exiting so the process is restarted",
			zap.Strings("runners", stuck), zap.Duration("waited", a.Config.Server.ShutdownTimeout),
			zap.String("goroutines", goroutineStacks()))
		return fmt.Errorf("shutdown: background runners still running after %s: %s",
			a.Config.Server.ShutdownTimeout, strings.Join(stuck, ", "))
	}
	if a.runtimeResolver != nil {
		if err := a.runtimeResolver.Close(); err != nil {
			a.Logger.Warn("runtime resolver close failed", zap.Error(err))
		}
	}

	if a.soulFactoryCloser != nil {
		if err := a.soulFactoryCloser(); err != nil {
			a.Logger.Warn("SoulFactory Signet client close failed", zap.Error(err))
		}
	}
	if a.secretStore != nil {
		a.secretStore.Close()
	}
	if a.systemKeys != nil {
		a.systemKeys.Zeroize()
	}

	// Shutdown telemetry.
	if a.Telemetry != nil {
		_ = a.Telemetry.Shutdown(shutdownCtx)
	}

	// Close DNS backends that own remote transports (e.g. the dnsmasq agent's
	// ContextVM relay pool) so reload-built Apps do not leak goroutines/websockets.
	for _, closer := range a.dnsBackendClosers {
		if err := closer.Close(); err != nil {
			a.Logger.Warn("DNS backend close failed", zap.Error(err))
		}
	}

	// Close Nostr relay connections.
	closeRelayPools(a.relayPools...)
	if a.localEventStore != nil {
		if err := a.localEventStore.Close(); err != nil {
			a.Logger.Warn("local Nostr event store close failed", zap.Error(err))
		}
	}
	if a.localOutbox != nil {
		if err := a.localOutbox.Close(); err != nil {
			a.Logger.Warn("local Nostr publish outbox close failed", zap.Error(err))
		}
	}
	if a.trustEpochState != nil {
		if err := a.trustEpochState.Close(); err != nil {
			a.Logger.Warn("trust epoch state close failed", zap.Error(err))
		}
	}
	// The service signer is released after every component that signs with
	// it; the session closes unless a replacement application still holds it.
	if a.closeConfigFabricSigner != nil {
		a.closeConfigFabricSigner()
	}
	if a.closeServiceKeyer != nil {
		a.closeServiceKeyer()
	}

	if a.DB != nil {
		a.DB.Close()
	}
	_ = a.Logger.Sync()
	a.Logger.Info("server stopped gracefully")
	return nil
}

type continuityDNSStatusReader struct {
	reader service.ContinuityStatusReader
}

func (r continuityDNSStatusReader) GetServiceContinuityStatus(serviceKey string) (*reconcile.ContinuityStatus, bool) {
	if r.reader == nil {
		return nil, false
	}
	status, ok := r.reader.GetServiceContinuityStatus(serviceKey)
	if !ok || status == nil {
		return nil, false
	}
	return &reconcile.ContinuityStatus{
		ServiceKey:         status.ServiceKey,
		ActiveProfile:      status.ActiveProfile,
		OperationState:     status.OperationState,
		ActiveWorkerPubKey: status.ActiveWorkerPubKey,
	}, true
}

type dnsResolverBridge struct {
	resolver dnsAdapter.Resolver
}

func (r dnsResolverBridge) Resolve(ref string) (reconcile.DNSBackend, bool) {
	if r.resolver == nil {
		return nil, false
	}
	backend, ok := r.resolver.Resolve(ref)
	if !ok {
		return nil, false
	}
	return backend, true
}

type staticDNSZoneProjectionSource struct {
	zones []domain.DNSZone
}

func (s staticDNSZoneProjectionSource) ListDNSZones() []domain.DNSZone {
	return append([]domain.DNSZone(nil), s.zones...)
}

type assistantDNSRegistryAdapter struct {
	endpoints interface {
		ListDNSEndpoints(ctx context.Context) ([]domain.DNSEndpoint, error)
	}
	zones       repository.DNSZoneRepository
	staticZones []domain.DNSZone
	policies    repository.DNSPolicyRepository
}

func (a assistantDNSRegistryAdapter) ListDNSEndpoints(ctx context.Context) ([]domain.DNSEndpoint, error) {
	if a.endpoints == nil {
		return nil, nil
	}
	return a.endpoints.ListDNSEndpoints(ctx)
}

func (a assistantDNSRegistryAdapter) ListDNSZones(ctx context.Context) ([]domain.DNSZone, error) {
	if a.zones != nil {
		return a.zones.List(ctx)
	}
	return append([]domain.DNSZone(nil), a.staticZones...), nil
}

func (a assistantDNSRegistryAdapter) ListDNSPolicies(ctx context.Context) ([]domain.DNSPolicy, error) {
	if a.policies == nil {
		return nil, nil
	}
	return a.policies.List(ctx)
}

type configDNSBackendProjectionSource struct {
	backends map[string]config.DNSBackendConfig
	zones    []domain.DNSZone
	resolver dnsAdapter.Resolver
}

type localDNSBackendProjectionSource struct {
	repo   repository.DNSBackendRepository
	logger *zap.Logger
}

func (s localDNSBackendProjectionSource) ListDNSBackendStates(ctx context.Context) []domain.DNSBackendState {
	states, err := s.repo.List(ctx)
	if err != nil {
		s.logger.Warn("loading durable DNS backend states failed", zap.Error(err))
		return nil
	}
	return states
}

func (s configDNSBackendProjectionSource) ListDNSBackendStates(ctx context.Context) []domain.DNSBackendState {
	refs := make([]string, 0, len(s.backends))
	for ref := range s.backends {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	zoneRefsByBackend := make(map[string][]string, len(refs))
	for _, zone := range s.zones {
		zoneRefsByBackend[zone.BackendRef] = append(zoneRefsByBackend[zone.BackendRef], zone.Name)
	}
	states := make([]domain.DNSBackendState, 0, len(refs))
	now := time.Now().UTC()
	for _, ref := range refs {
		backendConfig := s.backends[ref]
		backendType := domain.DNSBackendType(strings.TrimSpace(backendConfig.Type))
		health := domain.HealthStatusUnknown
		if s.resolver != nil {
			if backend, ok := s.resolver.Resolve(ref); ok {
				backendType = backend.BackendType()
				if err := backend.Health(ctx); err != nil {
					health = domain.HealthStatusUnhealthy
				} else {
					health = domain.HealthStatusHealthy
				}
			}
		}
		zoneRefs := append([]string(nil), zoneRefsByBackend[ref]...)
		sort.Strings(zoneRefs)
		states = append(states, domain.DNSBackendState{Ref: ref, Type: backendType, Health: health, ZoneRefs: zoneRefs, UpdatedAt: now})
	}
	return states
}

type dnsControlPlaneOperator struct {
	reconciler *reconcile.DNSReconciler
	zonesMu    sync.RWMutex
	zones      map[string]struct{}
	backends   map[string]struct{}
}

func newDNSControlPlaneOperator(reconciler *reconcile.DNSReconciler, zones []domain.DNSZone, backendRefs []string, persistence controlplane.DNSPersistenceOperator, policies repository.DNSPolicyRepository) controlplane.DNSControlPlaneOperator {
	zoneSet := make(map[string]struct{}, len(zones))
	for _, zone := range zones {
		zoneSet[strings.TrimSpace(zone.Name)] = struct{}{}
	}
	backendSet := make(map[string]struct{}, len(backendRefs))
	for _, ref := range backendRefs {
		backendSet[strings.TrimSpace(ref)] = struct{}{}
	}
	operator := &dnsControlPlaneOperator{reconciler: reconciler, zones: zoneSet, backends: backendSet}
	if persistence != nil {
		persistent := &dnsPersistentControlPlaneOperator{dnsControlPlaneOperator: operator, persistence: persistence, policies: policies}
		// Advertise override retirement only when the underlying persistence can
		// actually perform it. Returning a type that always implements the
		// capability would make the handler's check meaningless and turn an
		// unsupported backend into a runtime error instead of a clean
		// "unsupported" result.
		if retirer, ok := persistence.(controlplane.DNSOverrideRetirementOperator); ok {
			return &dnsRetiringControlPlaneOperator{dnsPersistentControlPlaneOperator: persistent, retirer: retirer}
		}
		return persistent
	}
	return operator
}

// dnsRetiringControlPlaneOperator adds the optional override-retirement
// capability to a persistent DNS operator whose backend supports it.
type dnsRetiringControlPlaneOperator struct {
	*dnsPersistentControlPlaneOperator
	retirer controlplane.DNSOverrideRetirementOperator
}

func (o *dnsRetiringControlPlaneOperator) GetOverride(ctx context.Context, id uuid.UUID) (*domain.DNSRecordOverride, error) {
	return o.retirer.GetOverride(ctx, id)
}

func (o *dnsRetiringControlPlaneOperator) ExpireOverride(ctx context.Context, id uuid.UUID, at time.Time, reason string) error {
	return o.retirer.ExpireOverride(ctx, id, at, reason)
}

func (o *dnsControlPlaneOperator) ReconcileAll(ctx context.Context) error {
	if o.reconciler == nil {
		return fmt.Errorf("DNS reconciler is not configured")
	}
	return o.reconciler.ReconcileOnce(ctx)
}

func (o *dnsControlPlaneOperator) RetireZone(ctx context.Context, zone domain.DNSZone) error {
	if o.reconciler == nil {
		return fmt.Errorf("DNS reconciler is not configured")
	}
	return o.reconciler.RetireZone(ctx, zone)
}

func (o *dnsControlPlaneOperator) ReconcileZone(ctx context.Context, zoneName string) error {
	zoneName = strings.TrimSpace(zoneName)
	if zoneName == "" {
		return fmt.Errorf("DNS zone is required")
	}
	if !o.HasZone(zoneName) {
		return fmt.Errorf("DNS zone %q is not configured", zoneName)
	}
	return o.ReconcileAll(ctx)
}

func (o *dnsControlPlaneOperator) HasZone(zoneName string) bool {
	o.zonesMu.RLock()
	defer o.zonesMu.RUnlock()
	_, ok := o.zones[strings.TrimSpace(zoneName)]
	return ok
}

func (o *dnsControlPlaneOperator) SetZoneActive(zoneName string, active bool) {
	o.zonesMu.Lock()
	defer o.zonesMu.Unlock()
	if active {
		o.zones[zoneName] = struct{}{}
	} else {
		delete(o.zones, zoneName)
	}
}

func (o *dnsControlPlaneOperator) HasBackend(ref string) bool {
	_, ok := o.backends[strings.TrimSpace(ref)]
	return ok
}

type dnsPersistentControlPlaneOperator struct {
	*dnsControlPlaneOperator
	persistence controlplane.DNSPersistenceOperator
	policies    repository.DNSPolicyRepository
}

func (o *dnsPersistentControlPlaneOperator) DNSPolicyRepository() repository.DNSPolicyRepository {
	return o.policies
}

func (o *dnsPersistentControlPlaneOperator) CreateZone(ctx context.Context, zone domain.DNSZone) error {
	if err := o.persistence.CreateZone(ctx, zone); err != nil {
		return err
	}
	o.zonesMu.Lock()
	defer o.zonesMu.Unlock()
	if o.zones == nil {
		o.zones = map[string]struct{}{}
	}
	o.zones[strings.TrimSpace(zone.Name)] = struct{}{}
	return nil
}

func (o *dnsPersistentControlPlaneOperator) CreateOverride(ctx context.Context, override domain.DNSRecordOverride) error {
	return o.persistence.CreateOverride(ctx, override)
}

func (o *dnsPersistentControlPlaneOperator) ListOverridesByZone(ctx context.Context, zoneName string) ([]domain.DNSRecordOverride, error) {
	return o.persistence.ListOverridesByZone(ctx, zoneName)
}

type dnsRepositoryPersistenceAdapter struct {
	zones     repository.DNSZoneRepository
	overrides repository.DNSRecordOverrideRepository
}

func (a dnsRepositoryPersistenceAdapter) CreateZone(ctx context.Context, zone domain.DNSZone) error {
	if a.zones == nil {
		return fmt.Errorf("DNS zone repository is not configured")
	}
	return a.zones.Create(ctx, &zone)
}

func (a dnsRepositoryPersistenceAdapter) CreateOverride(ctx context.Context, override domain.DNSRecordOverride) error {
	if a.overrides == nil {
		return fmt.Errorf("DNS record override repository is not configured")
	}
	return a.overrides.Create(ctx, &override)
}

func (a dnsRepositoryPersistenceAdapter) ListOverridesByZone(ctx context.Context, zoneName string) ([]domain.DNSRecordOverride, error) {
	if a.overrides == nil {
		return nil, fmt.Errorf("DNS record override repository is not configured")
	}
	return a.overrides.ListByZone(ctx, zoneName)
}

func (a dnsRepositoryPersistenceAdapter) GetOverride(ctx context.Context, id uuid.UUID) (*domain.DNSRecordOverride, error) {
	if a.overrides == nil {
		return nil, fmt.Errorf("DNS record override repository is not configured")
	}
	return a.overrides.Get(ctx, id)
}

func (a dnsRepositoryPersistenceAdapter) ExpireOverride(ctx context.Context, id uuid.UUID, at time.Time, _ string) error {
	if a.overrides == nil {
		return fmt.Errorf("DNS record override repository is not configured")
	}
	return a.overrides.Expire(ctx, id, at)
}

func buildPublicRoutePlanner(ctx context.Context, cfg config.EdgeRoutingConfig, internalCfg config.InternalRoutingConfig, secrets *secretstore.TextResolver, logger *zap.Logger) (*service.PublicRoutePlanner, *routingAdapter.NginxBackend, error) {
	zoneIDs := make(map[string]string, len(cfg.Zones))
	zones := make([]service.PublicRouteZone, 0, len(cfg.Zones))
	needCloudflare, needCaddy := false, false
	for _, zone := range cfg.Zones {
		if zone.Provider == "cloudflare_tunnel" {
			needCloudflare = true
		}
		if zone.Provider == "caddy" {
			needCaddy = true
		}
	}
	sanitized, _ := json.Marshal(struct {
		Provider, APIBaseURL, AccountID, TunnelID, BackendRef string
		Zones                                                 []config.EdgeRoutingZoneConfig
		Origins                                               []config.EdgeRoutingOriginConfig
	}{cfg.Provider, cfg.APIBaseURL, cfg.AccountID, cfg.TunnelID, cfg.BackendRef, cfg.Zones, cfg.Origins})
	if needCloudflare && !needCaddy {
		// Keep the historical Cloudflare hash stable when no Caddy zone is
		// configured, so already-signed plans remain executable.
		type legacyZone struct {
			Name          string
			ZoneID        string
			AllowedOrgIDs []string
			Protected     bool
			TTL           int
		}
		legacyZones := make([]legacyZone, 0, len(cfg.Zones))
		for _, zone := range cfg.Zones {
			legacyZones = append(legacyZones, legacyZone{zone.Name, zone.ZoneID, zone.AllowedOrgIDs, zone.Protected, zone.TTL})
		}
		sanitized, _ = json.Marshal(struct {
			Provider, APIBaseURL, AccountID, TunnelID, BackendRef string
			Zones                                                 []legacyZone
			Origins                                               []config.EdgeRoutingOriginConfig
		}{cfg.Provider, cfg.APIBaseURL, cfg.AccountID, cfg.TunnelID, cfg.BackendRef, legacyZones, cfg.Origins})
	}
	cloudflareHash := domain.PublicRouteProviderConfigHash(string(sanitized))
	caddyInput, _ := json.Marshal(struct {
		AdminURL, ServerID, BackendRef, CredentialRef string
		Zones                                         []config.EdgeRoutingZoneConfig
		Origins                                       []config.EdgeRoutingOriginConfig
	}{cfg.CaddyAdminURL, cfg.CaddyServerID, cfg.CaddyBackendRef, cfg.CaddyCredentialRef, cfg.Zones, cfg.Origins})
	caddyHash := domain.PublicRouteProviderConfigHash(string(caddyInput))
	for _, z := range cfg.Zones {
		allowed := make([]uuid.UUID, 0, len(z.AllowedOrgIDs))
		for _, raw := range z.AllowedOrgIDs {
			id, err := uuid.Parse(raw)
			if err != nil {
				return nil, nil, fmt.Errorf("parse allowed organization ID: %w", err)
			}
			allowed = append(allowed, id)
		}
		zone := service.PublicRouteZone{Name: z.Name, BackendRef: z.BackendRef, Provider: z.Provider, AllowedOrgIDs: allowed, Protected: z.Protected, TTL: z.TTL}
		switch z.Provider {
		case "cloudflare_tunnel":
			zoneIDs[z.Name] = z.ZoneID
			zone.ConfigHash, zone.TunnelRef, zone.DNSTarget = cloudflareHash, cfg.TunnelID, cfg.TunnelID+".cfargotunnel.com"
		case "caddy":
			zone.ConfigHash, zone.CaddyServerID = caddyHash, cfg.CaddyServerID
		default:
			return nil, nil, fmt.Errorf("unknown public route provider")
		}
		zones = append(zones, zone)
	}
	origins := make([]service.PublicRouteOrigin, 0, len(cfg.Origins))
	for _, o := range cfg.Origins {
		id, err := uuid.Parse(o.DeploymentUnitID)
		if err != nil {
			return nil, nil, err
		}
		origins = append(origins, service.PublicRouteOrigin{DeploymentUnitID: id, Host: o.Host, AllowedPorts: append([]int(nil), o.AllowedPorts...)})
	}
	backends := routingAdapter.StaticResolver{}
	var cloudflare *routingAdapter.CloudflareBackend
	var caddy *routingAdapter.CaddyBackend
	var err error
	if needCloudflare {
		apiToken := newHeldSecret(secrets, cfg.APITokenRef, "edge routing API token (edge_routing.api_token_ref)")
		token := func(ctx context.Context) (string, error) {
			payload, err := apiToken.get(ctx)
			if err != nil {
				return "", err
			}
			return cloudflareAPIToken(payload)
		}
		cloudflare, err = routingAdapter.NewCloudflareBackend(routingAdapter.CloudflareConfig{APIBaseURL: cfg.APIBaseURL, APIToken: token, AccountID: cfg.AccountID, TunnelID: cfg.TunnelID, ZoneIDs: zoneIDs, VerifyTimeout: cfg.VerifyTimeout, VerifyResolverAddr: cfg.VerifyResolver}, nil)
		if err != nil {
			return nil, nil, err
		}
		backends[cfg.BackendRef] = cloudflare
	}
	if needCaddy {
		var credential func(context.Context) (string, error)
		if cfg.CaddyCredentialRef != "" {
			held := newHeldSecret(secrets, cfg.CaddyCredentialRef, "Caddy admin credential (edge_routing.caddy_credential_ref)")
			credential = held.get
		}
		caddy, err = routingAdapter.NewCaddyBackend(routingAdapter.CaddyConfig{AdminURL: cfg.CaddyAdminURL, ServerID: cfg.CaddyServerID, Credential: credential}, nil)
		if err != nil {
			return nil, nil, err
		}
		backends[cfg.CaddyBackendRef] = caddy
	}
	defaultHash := cloudflareHash
	if cfg.Provider == "caddy" {
		defaultHash = caddyHash
	}
	plannerConfig := service.PublicRoutePlannerConfig{
		Provider: cfg.Provider, TunnelRef: cfg.TunnelID, DNSTarget: cfg.TunnelID + ".cfargotunnel.com", CaddyServerID: cfg.CaddyServerID,
		Zones: zones, Origins: origins, ConfigHash: defaultHash,
	}
	var nginx *routingAdapter.NginxBackend
	if internalCfg.Enabled {
		internalHash := internalRoutingConfigHash(internalCfg)
		nginx, err = routingAdapter.NewNginxBackend(routingAdapter.NginxConfig{
			IncludeDir: internalCfg.IncludeDir, FilePrefix: internalCfg.FilePrefix,
			TestCommand: internalCfg.TestCommand, ReloadCommand: internalCfg.ReloadCommand, CommandEnv: internalCfg.CommandEnv,
			CertFile: internalCfg.CertFile, KeyFile: internalCfg.KeyFile, ConfigHash: internalHash, Logger: logger,
		})
		if err != nil {
			return nil, nil, err
		}
		for ref, public := range backends {
			compensating, ok := public.(routingAdapter.CompensatingBackend)
			if !ok {
				return nil, nil, fmt.Errorf("public route backend %q cannot compensate", ref)
			}
			composite, err := routingAdapter.NewCompositeBackend(compensating, nginx)
			if err != nil {
				return nil, nil, err
			}
			backends[ref] = composite
		}
		plannerConfig.InternalHTTPS = &service.InternalHTTPSPlannerConfig{
			Provider: internalCfg.Provider, Listen: "443 ssl", CertFile: internalCfg.CertFile,
			KeyFile: internalCfg.KeyFile, ConfigHash: internalHash, Zones: append([]string(nil), internalCfg.Zones...),
		}
	}
	planner, err := service.NewPublicRoutePlanner(plannerConfig, backends)
	if err != nil {
		return nil, nil, err
	}
	return planner, nginx, nil
}

// cloudflareAPIToken extracts the API token from the edge routing secret:
// the token itself, or a JSON bundle carrying it.
func cloudflareAPIToken(payload string) (string, error) {
	token := strings.TrimSpace(payload)
	if strings.HasPrefix(token, "{") {
		var credentials map[string]any
		if err := json.Unmarshal([]byte(token), &credentials); err != nil {
			return "", fmt.Errorf("decode Cloudflare credential bundle")
		}
		for _, key := range []string{"api_token", "token", "APIToken"} {
			if value, ok := credentials[key].(string); ok && strings.TrimSpace(value) != "" {
				token = strings.TrimSpace(value)
				break
			}
		}
	}
	if token == "" || strings.HasPrefix(token, "{") {
		return "", fmt.Errorf("cloudflare credential secret does not contain an API token")
	}
	return token, nil
}

func internalRoutingConfigHash(cfg config.InternalRoutingConfig) string {
	// The hash must cover command environment values without exposing the
	// serialized bytes. Use a local alias to bypass the diagnostic redaction
	// boundary only for this immediate one-way hash input.
	type internalRoutingHashInput config.InternalRoutingConfig
	encoded, _ := json.Marshal(internalRoutingHashInput(cfg))
	return domain.PublicRouteProviderConfigHash(string(encoded))
}

// buildDNSRuntime returns the configured zones and backend resolver plus the
// closers for backends that own remote transports; the caller must close them
// on shutdown. On error, any already-created backends are closed before return.
func buildDNSRuntime(ctx context.Context, cfg config.DNSConfig, controlPlaneRelays []string, signer nostr.Signer, senderPubkey string, agentHealthReader *dnsAdapter.AgentHealthReader, deferredPublisher *dnsAdapter.DeferredZoneSyncPublisher, logger *zap.Logger) ([]domain.DNSZone, *dnsAdapter.StaticResolver, []io.Closer, error) {
	var closers []io.Closer
	succeeded := false
	defer func() {
		if succeeded {
			return
		}
		for _, closer := range closers {
			if err := closer.Close(); err != nil && logger != nil {
				logger.Warn("DNS backend close failed during failed startup", zap.Error(err))
			}
		}
	}()
	zones := make([]domain.DNSZone, 0, len(cfg.Zones))
	for _, zoneConfig := range cfg.Zones {
		ttl := zoneConfig.TTL
		if ttl <= 0 {
			ttl = cfg.DefaultTTL
		}
		zone := domain.DNSZone{
			Name:                    strings.TrimSpace(zoneConfig.Name),
			Visibility:              domain.ZoneVisibility(strings.TrimSpace(zoneConfig.Visibility)),
			BackendRef:              strings.TrimSpace(zoneConfig.Backend),
			TTL:                     ttl,
			Authoritative:           zoneConfig.Authoritative,
			AllowEmptyAuthoritative: zoneConfig.AllowEmptyAuthoritative,
		}
		if err := domain.ValidateDNSZone(&zone); err != nil {
			return nil, nil, nil, fmt.Errorf("configuring DNS zone %q: %w", zoneConfig.Name, err)
		}
		zones = append(zones, zone)
	}

	backendRefs := make([]string, 0, len(cfg.Backends))
	for ref := range cfg.Backends {
		backendRefs = append(backendRefs, ref)
	}
	sort.Strings(backendRefs)
	registrations := make([]dnsAdapter.BackendRegistration, 0, len(backendRefs))
	for _, ref := range backendRefs {
		backendConfig := cfg.Backends[ref]
		switch strings.TrimSpace(backendConfig.Type) {
		case string(domain.DNSBackendTypeFilesystem):
			return nil, nil, nil, fmt.Errorf("configuring DNS filesystem backend %q: filesystem backends are rejected during config validation because no operational activator is wired", ref)
		case string(domain.DNSBackendTypeCoreDNS):
			backend, err := dnsAdapter.NewCoreDNSBackend(dnsAdapter.CoreDNSConfig{EtcdEndpoints: backendConfig.EtcdEndpoints, EtcdPrefix: backendConfig.EtcdPrefix, DialTimeout: backendConfig.EtcdDialTimeout})
			if err != nil {
				return nil, nil, nil, fmt.Errorf("configuring DNS CoreDNS backend %q: %w", ref, err)
			}
			if err := backend.Health(ctx); err != nil {
				return nil, nil, nil, fmt.Errorf("checking DNS CoreDNS backend %q: %w", ref, err)
			}
			registrations = append(registrations, dnsAdapter.BackendRegistration{Ref: ref, Backend: backend})
		case string(domain.DNSBackendTypePowerDNS):
			backend, err := dnsAdapter.NewPowerDNSBackend(dnsAdapter.PowerDNSConfig{APIURL: backendConfig.PowerDNSAPIURL, APIKey: backendConfig.PowerDNSAPIKey, ServerID: backendConfig.PowerDNSServerID, AllowInsecureHTTP: backendConfig.PowerDNSAllowInsecureHTTP})
			if err != nil {
				return nil, nil, nil, fmt.Errorf("configuring DNS PowerDNS backend %q: %w", ref, err)
			}
			if err := backend.Health(ctx); err != nil {
				return nil, nil, nil, fmt.Errorf("checking DNS PowerDNS backend %q: %w", ref, err)
			}
			registrations = append(registrations, dnsAdapter.BackendRegistration{Ref: ref, Backend: backend})
		case string(domain.DNSBackendTypeDNSMasq):
			backend := dnsAdapter.NewDnsmasqBackend(dnsAdapter.DnsmasqConfig{ConfigDir: backendConfig.DnsmasqConfigDir, ReloadCommand: backendConfig.DnsmasqReloadCommand, FilePrefix: backendConfig.DnsmasqFilePrefix})
			if err := backend.Health(ctx); err != nil {
				return nil, nil, nil, fmt.Errorf("checking DNS dnsmasq backend %q: %w", ref, err)
			}
			registrations = append(registrations, dnsAdapter.BackendRegistration{Ref: ref, Backend: backend})
		case string(domain.DNSBackendTypeDnsmasqAgent):
			relays := backendConfig.AgentRelays
			if len(relays) == 0 {
				relays = controlPlaneRelays
			}
			rpcBackend, err := dnsAdapter.NewRelayDnsmasqAgentBackend(dnsAdapter.DnsmasqAgentConfig{
				Relays:        relays,
				Signer:        signer,
				SenderPubkey:  senderPubkey,
				AgentPubkey:   backendConfig.AgentPubkey,
				Encrypted:     backendConfig.AgentEncrypted,
				ResultTimeout: backendConfig.AgentTimeout,
				ResultRetries: backendConfig.AgentRetries,
			}, logger)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("configuring DNS dnsmasq agent backend %q: %w", ref, err)
			}
			// wrap with capability-aware backend. When the
			// agent advertises "zone-subscribe" via NIP-38, use event publish;
			// otherwise fall back to ContextVM RPC for old agents.
			var backend dnsAdapter.Backend
			if agentHealthReader != nil && deferredPublisher != nil {
				eventBackend := dnsAdapter.NewEventPublishDNSBackend(deferredPublisher, logger)
				capBackend := dnsAdapter.NewCapabilityAwareDNSBackend(rpcBackend, eventBackend, agentHealthReader, backendConfig.AgentPubkey, logger)
				closers = append(closers, capBackend)
				backend = capBackend
			} else {
				closers = append(closers, rpcBackend)
				backend = rpcBackend
			}
			// The agent is a remote, relay-backed dependency. Do not make Bahia's
			// process startup depend on a synchronous ContextVM round trip: the DNS
			// reconciler performs the same health check continuously and surfaces
			// failures without taking down the control plane that must repair them.
			if logger != nil {
				logger.Info("DNS dnsmasq agent startup health deferred to reconciler", zap.String("backend", ref))
			}
			registrations = append(registrations, dnsAdapter.BackendRegistration{Ref: ref, Backend: backend})
		case string(domain.DNSBackendTypeFIPS):
			backend := dnsAdapter.NewFIPSBackend(backendConfig.HostsPath, logger)
			if err := backend.Health(ctx); err != nil {
				return nil, nil, nil, fmt.Errorf("checking DNS FIPS backend %q: %w", ref, err)
			}
			registrations = append(registrations, dnsAdapter.BackendRegistration{Ref: ref, Backend: backend})
		default:
			return nil, nil, nil, fmt.Errorf("configuring DNS backend %q: unsupported type %q", ref, backendConfig.Type)
		}
	}
	resolver, err := dnsAdapter.NewStaticResolver(registrations...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("configuring DNS backend resolver: %w", err)
	}
	for _, zone := range zones {
		if _, ok := resolver.Resolve(zone.BackendRef); !ok {
			return nil, nil, nil, fmt.Errorf("configuring DNS zone %q: backend %q is not registered", zone.Name, zone.BackendRef)
		}
	}
	if logger != nil {
		logger.Info("DNS runtime configured", zap.Int("zones", len(zones)), zap.Strings("backends", resolver.Refs()))
	}
	succeeded = true
	return zones, resolver, closers, nil
}

// agentHealthSubscriber is a BackgroundRunner that subscribes to NIP-38 kind
// 30315 health status events from DNS agents, feeding them to the
// AgentHealthReader so the daemon reads agent health and capabilities from
// events instead of ContextVM Health() RPCs.
type agentHealthSubscriber struct {
	pool    *nostrAdapter.RelayPool
	pubkeys []string
	reader  *dnsAdapter.AgentHealthReader
	logger  *zap.Logger
}

func (s *agentHealthSubscriber) Name() string { return "dns-agent-health-subscriber" }

func (s *agentHealthSubscriber) Run(ctx context.Context) error {
	return subscribeAgentHealth(ctx, s.pool, s.pubkeys, s.reader, s.logger)
}

// subscribeAgentHealth subscribes to NIP-38 kind 30315 events from the given
// agent pubkeys and forwards them to the health reader.
func subscribeAgentHealth(ctx context.Context, pool *nostrAdapter.RelayPool, agentPubkeys []string, reader *dnsAdapter.AgentHealthReader, logger *zap.Logger) error {
	pubkeys := make([]nostr.PubKey, 0, len(agentPubkeys))
	for _, hex := range agentPubkeys {
		pk, err := nostr.PubKeyFromHex(hex)
		if err != nil {
			logger.Warn("invalid agent pubkey for health subscription", zap.String("pubkey", hex), zap.Error(err))
			continue
		}
		pubkeys = append(pubkeys, pk)
	}
	if len(pubkeys) == 0 {
		return nil
	}

	filter := nostr.Filter{
		Kinds:   []nostr.Kind{30315},
		Authors: pubkeys,
		Tags:    nostr.TagMap{"d": []string{"dns-agent"}},
	}
	events, err := pool.SubscribeAll(ctx, []nostr.Filter{filter})
	if err != nil {
		return fmt.Errorf("subscribe to agent health events: %w", err)
	}
	logger.Info("agent health subscription started", zap.Int("agents", len(pubkeys)))
	for ev := range events {
		if ev != nil {
			reader.HandleEvent(ctx, *ev)
		}
	}
	return nil
}

func shouldRegisterHiveCIRunners(cfg config.HiveCIConfig) bool {
	return cfg.Enabled
}

func controlPlanePublisherNostrConfig(cfg config.NostrConfig) config.NostrConfig {
	if cfg.ControlPlanePublishQuorum != nil {
		cfg.PublishQuorum = *cfg.ControlPlanePublishQuorum
	}
	return cfg
}

func controlPlanePublishQuorumHealth(cfg config.NostrConfig, poolSize int) HealthCheck {
	requested, effective, capped := cfg.ResolveControlPlanePublishQuorum(poolSize)
	check := HealthCheck{
		Name: "control_plane_publish_quorum", Status: HealthStatusPass,
		Message: "control-plane publish quorum fits its relay pool",
		Details: map[string]string{
			"requested_quorum": strconv.Itoa(requested),
			"effective_quorum": strconv.Itoa(effective),
			"relay_count":      strconv.Itoa(poolSize),
		},
	}
	if capped {
		check.Status = HealthStatusWarn
		check.Message = "inherited publish quorum is capped by the control-plane relay pool"
	}
	return check
}

// ControlPlaneRelayURLs is the control-plane pool's relay set: the sidecar
// backend (or public URL) when the sidecar runs, else the ContextVM relay
// policy. Assistant events are published there.
func ControlPlaneRelayURLs(cfg config.NostrConfig) []string {
	if cfg.Sidecar.Enabled {
		if cfg.Sidecar.BackendURL != "" {
			return []string{cfg.Sidecar.BackendURL}
		}
		if cfg.Sidecar.PublicURL != "" {
			return []string{cfg.Sidecar.PublicURL}
		}
	}
	return cfg.ContextVMRelayPolicyRelays()
}

func contextVMRelayURLs(cfg config.NostrConfig) []string {
	var relays []string
	if cfg.Sidecar.Enabled {
		if cfg.Sidecar.BackendURL != "" {
			relays = appendUniqueRelay(relays, cfg.Sidecar.BackendURL)
		} else {
			relays = appendUniqueRelay(relays, cfg.Sidecar.PublicURL)
		}
	}
	for _, relay := range cfg.ContextVMRelayPolicyRelays() {
		relays = appendUniqueRelay(relays, relay)
	}
	return relays
}

func relayPolicyHydrationRelayURLs(cfg config.NostrConfig) []string {
	var relays []string
	if cfg.Sidecar.Enabled {
		relays = appendUniqueRelay(relays, cfg.Sidecar.BackendURL)
		relays = appendUniqueRelay(relays, cfg.Sidecar.PublicURL)
	}
	for _, candidates := range [][]string{
		cfg.ContextVMRelays,
		cfg.BrowserRelays,
		cfg.ServiceRelays,
		cfg.Relays,
		cfg.NIP34Relays,
	} {
		for _, relay := range candidates {
			relays = appendUniqueRelay(relays, relay)
		}
	}
	return relays
}

func relayPolicyHydrationRelayURLsForState(configured []string, state controlplane.RelayPolicyState) []string {
	relays := append([]string(nil), configured...)
	for _, candidates := range [][]string{
		state.ContextVMRelays,
		state.BrowserRelays,
		state.ServiceRelays,
		state.NIP34Relays,
	} {
		for _, relay := range candidates {
			relays = appendUniqueRelay(relays, relay)
		}
	}
	return relays
}

func compactBootstrapAuthors(groups ...[]string) []string {
	seen := make(map[string]struct{})
	authors := make([]string, 0)
	for _, group := range groups {
		for _, raw := range group {
			value := strings.TrimSpace(raw)
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			authors = append(authors, value)
		}
	}
	if len(authors) == 0 {
		return nil
	}
	return authors
}

func llmGatewayHTTPConfig(cfg config.LLMControlplaneConfig) (llmadapter.GatewayHTTPConfig, error) {
	endpoints := make(map[string]llmadapter.GatewayHTTPEndpointConfig, len(cfg.Gateways))
	for ref, ep := range cfg.Gateways {
		authToken := strings.TrimSpace(ep.AuthToken)
		if file := strings.TrimSpace(ep.AuthTokenFile); file != "" {
			raw, err := os.ReadFile(file)
			if err != nil {
				return llmadapter.GatewayHTTPConfig{}, fmt.Errorf("read llm.gateways.%s.auth_token_file %q: %w", ref, file, err)
			}
			authToken = strings.TrimSpace(string(raw))
			if authToken == "" {
				return llmadapter.GatewayHTTPConfig{}, fmt.Errorf("llm.gateways.%s.auth_token_file %q is empty", ref, file)
			}
		}
		endpoints[ref] = llmadapter.GatewayHTTPEndpointConfig{Type: ep.Type, BaseURL: ep.BaseURL, AuthToken: authToken, Timeout: ep.Timeout}
	}
	return llmadapter.GatewayHTTPConfig{Endpoints: endpoints}, nil
}

type fipsSubscriberLifecycle interface {
	Start(context.Context) error
	Stop()
	Name() string
}

type fipsSubscriberRunner struct {
	subscriber fipsSubscriberLifecycle
}

func (r *fipsSubscriberRunner) Name() string {
	if r.subscriber == nil {
		return "fips-subscriber"
	}
	return r.subscriber.Name()
}

func (r *fipsSubscriberRunner) Run(ctx context.Context) error {
	if r.subscriber == nil {
		return fmt.Errorf("fips subscriber is not configured")
	}
	if err := r.subscriber.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	r.subscriber.Stop()
	return nil
}

func closeRelayPools(pools ...*nostrAdapter.RelayPool) {
	seen := make(map[*nostrAdapter.RelayPool]struct{}, len(pools))
	for _, pool := range pools {
		if pool == nil {
			continue
		}
		if _, ok := seen[pool]; ok {
			continue
		}
		seen[pool] = struct{}{}
		pool.Close()
	}
}

func appendUniqueRelay(relays []string, relay string) []string {
	if relay == "" {
		return relays
	}
	for _, existing := range relays {
		if existing == relay {
			return relays
		}
	}
	return append(relays, relay)
}

func workerPressureThresholds(cfg config.WorkerPressureConfig) service.WorkerPressureThresholds {
	toBytes := func(gb int) int64 {
		if gb <= 0 {
			return 0
		}
		return int64(gb) * 1024 * 1024 * 1024
	}
	return service.EffectiveWorkerPressureThresholds(service.WorkerPressureThresholds{
		MemoryWarningMinBytes:  toBytes(cfg.MemoryWarningMinGB),
		MemoryWarningMinRatio:  cfg.MemoryWarningRatio,
		MemoryCriticalMinBytes: toBytes(cfg.MemoryCriticalMinGB),
		MemoryCriticalMinRatio: cfg.MemoryCriticalRatio,
		DiskWarningMinBytes:    toBytes(cfg.DiskWarningMinGB),
		DiskWarningMinRatio:    cfg.DiskWarningRatio,
		DiskCriticalMinBytes:   toBytes(cfg.DiskCriticalMinGB),
		DiskCriticalMinRatio:   cfg.DiskCriticalRatio,
		VRAMWarningMinBytes:    toBytes(cfg.VRAMWarningMinGB),
		VRAMWarningMinRatio:    cfg.VRAMWarningRatio,
		VRAMCriticalMinBytes:   toBytes(cfg.VRAMCriticalMinGB),
		VRAMCriticalMinRatio:   cfg.VRAMCriticalRatio,
		ThermalWarningC:        cfg.ThermalWarningC,
		ThermalCriticalC:       cfg.ThermalCriticalC,
		QueueWarningRatio:      cfg.QueueWarningRatio,
		QueueCriticalRatio:     cfg.QueueCriticalRatio,
	})
}

func runtimeRegistryAuth(cfg *config.Config) *runtime.RegistryAuthConfig {
	if cfg == nil {
		return nil
	}
	if cfg.Registry.URL != "" && cfg.Registry.Username != "" && cfg.Registry.Password != "" {
		return &runtime.RegistryAuthConfig{
			Server:   cfg.Registry.URL,
			Username: cfg.Registry.Username,
			Password: cfg.Registry.Password,
		}
	}
	if cfg.Harbor.Enabled && cfg.Harbor.URL != "" && cfg.Harbor.Username != "" && cfg.Harbor.Password != "" {
		return &runtime.RegistryAuthConfig{
			Server:   cfg.Harbor.URL,
			Username: cfg.Harbor.Username,
			Password: cfg.Harbor.Password,
		}
	}
	return nil
}

// reconcilerRunner adapts the reconcile.Reconciler to the BackgroundRunner interface.
type reconcilerRunner struct {
	rec *reconcile.Reconciler
}

func (r *reconcilerRunner) Name() string { return "reconciler" }
func (r *reconcilerRunner) Run(ctx context.Context) error {
	r.rec.Run(ctx)
	return nil
}

type assistantRelaySubscriber struct {
	pool *nostrAdapter.RelayPool
}

func (s assistantRelaySubscriber) SubscribeAllWithEOSE(ctx context.Context, filters []nostr.Filter) (service.AssistantMergedSubscription, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("assistant relay pool is not configured")
	}
	merged, err := s.pool.SubscribeAllWithEOSE(ctx, filters)
	if err != nil {
		return nil, err
	}
	return assistantMergedSubscription{merged: merged}, nil
}

type assistantMergedSubscription struct {
	merged *nostrAdapter.MergedSubscription
}

func (s assistantMergedSubscription) EventChan() <-chan *nostr.Event {
	if s.merged == nil {
		ch := make(chan *nostr.Event)
		close(ch)
		return ch
	}
	return s.merged.Events
}

func (s assistantMergedSubscription) ClosedChan() <-chan service.AssistantRelayClosed {
	out := make(chan service.AssistantRelayClosed, 16)
	if s.merged == nil {
		close(out)
		return out
	}
	go func() {
		defer close(out)
		for closed := range s.merged.Closed {
			out <- service.AssistantRelayClosed{RelayURL: closed.RelayURL, Reason: closed.Reason}
		}
	}()
	return out
}

func (s assistantMergedSubscription) EOSEChan() <-chan struct{} {
	if s.merged == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.merged.EndOfStoredEvents
}

func (s assistantMergedSubscription) Close() {
	if s.merged != nil {
		s.merged.Close()
	}
}

type auditedNostrPublisher struct {
	delegate controlplane.NostrEventPublisher
	repo     repository.NostrEventRepository
	logger   *zap.Logger
}

func (p *auditedNostrPublisher) Publish(ctx context.Context, ev nostr.Event) (int, error) {
	if p == nil || p.delegate == nil {
		return 0, fmt.Errorf("audited nostr publisher delegate is not configured")
	}
	published, err := p.delegate.Publish(ctx, ev)
	if err == nil && published > 0 && p.repo != nil {
		tagsJSON, marshalErr := json.Marshal(ev.Tags)
		if marshalErr != nil {
			if p.logger != nil {
				p.logger.Warn("failed to marshal audited assistant event tags", zap.String("event_id", ev.ID.Hex()), zap.Error(marshalErr))
			}
		} else if _, recordErr := p.repo.Record(ctx, &repository.NostrEventRecord{ID: ev.ID.Hex(), Kind: int(ev.Kind), PubKey: ev.PubKey.Hex(), Content: ev.Content, Tags: tagsJSON, Sig: hex.EncodeToString(ev.Sig[:]), CreatedAt: ev.CreatedAt.Time(), ReceivedAt: time.Now().UTC()}); recordErr != nil && p.logger != nil {
			p.logger.Warn("failed to audit assistant event", zap.String("event_id", ev.ID.Hex()), zap.Error(recordErr))
		}
	}
	return published, err
}

func appendControlPlaneAuditOption(opts []controlplane.ReactorOption, repo repository.NostrEventRepository) []controlplane.ReactorOption {
	if repo == nil {
		return opts
	}
	return append(opts, controlplane.WithNostrEventRepository(repo))
}

// newTenantRBAC leaves tenant authorization unconfigured when no durable
// membership lookup is available. Consumers must treat a nil RBAC as a denial.
func newTenantRBAC(members auth.OrgMemberLookup) *auth.RBAC {
	if members == nil {
		return nil
	}
	return auth.NewRBAC(members)
}

func configureAuthorizationMCPDeps(deps *mcp.ServerDeps, cfg *config.Config, rbac *auth.RBAC) {
	if deps == nil {
		return
	}
	deps.RBAC = rbac
	if cfg == nil {
		return
	}
	deps.AuthorizedPubkeys = cfg.Nostr.AuthorizedPubkeys
}

func controlPlaneSubscriberAuthorScopes(cfg *config.Config, servicePubkey string, assistant service.AssistantIdentity) nostrAdapter.AuthorizedAuthorScopes {
	var adoption []string
	var directRuntime []string
	if cfg != nil {
		adoption = cfg.Adoption.AllowedPubkeys
		directRuntime = cfg.DirectRuntime.AllowedPubkeys
	}
	return nostrAdapter.AuthorizedAuthorScopes{
		Default:       controlPlaneAuthorizedPubkeys(cfg, servicePubkey, assistant),
		Adoption:      adoption,
		DirectRuntime: directRuntime,
	}
}

func controlPlaneAuthorizedPubkeys(cfg *config.Config, servicePubkey string, assistant service.AssistantIdentity) []string {
	seen := map[string]struct{}{}
	out := []string{}
	add := func(pubkey string) {
		pubkey = strings.ToLower(strings.TrimSpace(pubkey))
		if pubkey == "" {
			return
		}
		if _, ok := seen[pubkey]; ok {
			return
		}
		seen[pubkey] = struct{}{}
		out = append(out, pubkey)
	}
	if cfg != nil {
		for _, pubkey := range cfg.Nostr.AuthorizedPubkeys {
			add(pubkey)
		}
		if cfg.Assistant.Enabled {
			add(servicePubkey)
		}
	}
	add(assistant.Pubkey)
	return out
}

func newAssistantAgentModelClient(cfg config.AssistantAgenticConfig, logger *zap.Logger) (llmadapter.AgentModelClient, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "openai_compatible":
		if strings.ToLower(strings.TrimSpace(cfg.ToolMode)) == config.AssistantAgenticToolModePrompted {
			return llmadapter.NewPromptedAgentClient(llmadapter.PromptedAgentClientConfig{
				BaseURL: cfg.BaseURL,
				Model:   cfg.Model,
				APIKey:  cfg.APIKey,
				Timeout: cfg.RequestTimeout,
			}, logger), nil
		}
		return llmadapter.NewOpenAIAgentClient(llmadapter.OpenAIAgentClientConfig{
			BaseURL: cfg.BaseURL,
			Model:   cfg.Model,
			APIKey:  cfg.APIKey,
			Timeout: cfg.RequestTimeout,
		}, logger), nil
	case "anthropic":
		return llmadapter.NewAnthropicAgentClient(llmadapter.AnthropicAgentClientConfig{
			BaseURL: cfg.BaseURL,
			Model:   cfg.Model,
			APIKey:  cfg.APIKey,
			Timeout: cfg.RequestTimeout,
		}, logger), nil
	default:
		return nil, fmt.Errorf("unsupported assistant.agentic.provider %q", cfg.Provider)
	}
}

type assistantExternalMCPRuntime struct {
	clients         map[string]*mcpclient.Client
	descriptors     []mcp.ExternalToolDescriptor
	permissionRules []service.AssistantPermissionRule
}

func loadAssistantExternalMCP(ctx context.Context, servers []config.AssistantExternalMCPServerConfig, logger *zap.Logger) (assistantExternalMCPRuntime, error) {
	bundle := assistantExternalMCPRuntime{clients: map[string]*mcpclient.Client{}}
	for _, server := range servers {
		if !server.Enabled {
			continue
		}
		client := mcpclient.NewClient(mcpclient.Config{
			Name:        server.Name,
			URL:         server.URL,
			ToolPrefix:  server.ToolPrefix,
			Timeout:     server.Timeout,
			AuthHeaders: server.AuthHeaders,
		}, logger)
		if _, err := client.Initialize(ctx); err != nil {
			return assistantExternalMCPRuntime{}, fmt.Errorf("initialize external MCP server %s: %w", server.Name, err)
		}
		tools, err := client.ListTools(ctx)
		if err != nil {
			return assistantExternalMCPRuntime{}, fmt.Errorf("list tools for external MCP server %s: %w", server.Name, err)
		}
		for _, tool := range tools {
			if _, exists := bundle.clients[tool.Name]; exists {
				return assistantExternalMCPRuntime{}, fmt.Errorf("external MCP tool %q is registered more than once", tool.Name)
			}
			bundle.clients[tool.Name] = client
			bundle.descriptors = append(bundle.descriptors, mcp.ExternalToolDescriptor{
				ServerName:    server.Name,
				Tool:          mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema},
				Effect:        server.DefaultEffect,
				DefaultRisk:   server.DefaultRisk,
				ResourceTypes: append([]string(nil), server.ResourceTypes...),
				AgentSafe:     true,
			})
		}
		bundle.permissionRules = append(bundle.permissionRules, assistantExternalPermissionRules(server)...)
	}
	return bundle, nil
}

func assistantExternalPermissionRules(server config.AssistantExternalMCPServerConfig) []service.AssistantPermissionRule {
	rules := make([]service.AssistantPermissionRule, 0, len(server.Permissions))
	for i, permission := range server.Permissions {
		id := strings.TrimSpace(permission.ID)
		if id == "" {
			id = fmt.Sprintf("external-mcp-%s-%d", server.Name, i+1)
		}
		rule := service.AssistantPermissionRule{
			ID:             id,
			Decision:       permission.Decision,
			ToolNames:      prefixExternalPermissionToolNames(server.ToolPrefix, permission.ToolNames),
			ToolPrefixes:   prefixExternalPermissionToolPrefixes(server.ToolPrefix, permission.ToolPrefixes),
			Effects:        append([]domain.AssistantToolEffect(nil), permission.Effects...),
			Risks:          append([]domain.AssistantToolRisk(nil), permission.Risks...),
			ExecutionModes: append([]domain.AssistantToolExecutionMode(nil), permission.ExecutionModes...),
			ResourceTypes:  append([]string(nil), permission.ResourceTypes...),
			Reason:         permission.Reason,
		}
		if len(rule.ToolNames) == 0 && len(rule.ToolPrefixes) == 0 {
			rule.ToolPrefixes = []string{server.ToolPrefix}
		}
		rules = append(rules, rule)
	}
	return rules
}

func prefixExternalPermissionToolNames(prefix string, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			name = prefix + name
		}
		out = append(out, name)
	}
	return out
}

func prefixExternalPermissionToolPrefixes(prefix string, prefixes []string) []string {
	out := make([]string, 0, len(prefixes))
	for _, value := range prefixes {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if !strings.HasPrefix(value, prefix) {
			value = prefix + value
		}
		out = append(out, value)
	}
	return out
}

type assistantMCPRuntimeAdapter struct {
	server        *mcp.Server
	externalTools map[string]*mcpclient.Client
}

func (a assistantMCPRuntimeAdapter) CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*service.AssistantToolRuntimeToolResult, error) {
	if client, ok := a.externalTools[name]; ok {
		args := make(map[string]any, len(arguments))
		for key, value := range arguments {
			args[key] = value
		}
		result, err := client.CallTool(ctx, name, args)
		if err != nil {
			return nil, err
		}
		if result == nil {
			return nil, nil
		}
		content := make([]service.AssistantToolRuntimeToolContent, 0, len(result.Content))
		for _, item := range result.Content {
			content = append(content, service.AssistantToolRuntimeToolContent{Type: item.Type, Text: item.Text})
		}
		return &service.AssistantToolRuntimeToolResult{Content: content, IsError: result.IsError}, nil
	}
	if a.server == nil {
		return nil, fmt.Errorf("assistant MCP server is not configured")
	}
	result, err := a.server.CallTool(ctx, name, arguments)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	content := make([]service.AssistantToolRuntimeToolContent, 0, len(result.Content))
	for _, item := range result.Content {
		content = append(content, service.AssistantToolRuntimeToolContent{Type: item.Type, Text: item.Text})
	}
	return &service.AssistantToolRuntimeToolResult{Content: content, IsError: result.IsError}, nil
}

func (a assistantMCPRuntimeAdapter) InvokeAssistantAsyncTool(ctx context.Context, name string, args map[string]interface{}) (*domain.AsyncToolReceipt, error) {
	if a.server == nil {
		return nil, fmt.Errorf("assistant MCP server is not configured")
	}
	receipt, err := a.server.InvokeAssistantAsyncTool(ctx, name, args)
	if errors.Is(err, mcp.ErrToolCallUnauthorized) {
		return nil, fmt.Errorf("%w: %v", service.ErrAssistantToolCallRefused, err)
	}
	return receipt, err
}

type assistantToolRegistryAdapter struct {
	registry mcp.AssistantToolRegistry
}

func (a assistantToolRegistryAdapter) GetAgentTool(name string) (service.AssistantToolRuntimeToolDescriptor, bool) {
	descriptor, ok := a.registry.GetAgentTool(name)
	if !ok {
		return service.AssistantToolRuntimeToolDescriptor{}, false
	}
	return service.AssistantToolRuntimeToolDescriptor{
		Name:          descriptor.Tool.Name,
		ExecutionMode: descriptor.ExecutionMode,
		Effect:        descriptor.Effect,
		DefaultRisk:   descriptor.DefaultRisk,
		ResourceTypes: append([]string(nil), descriptor.ResourceTypes...),
		InputSchema:   descriptor.Tool.InputSchema,
	}, true
}

type assistantToolSchemaProvider struct {
	registry mcp.AssistantToolRegistry
}

func (p assistantToolSchemaProvider) AgentToolSchemas(context.Context) ([]llmadapter.AgentToolSchema, error) {
	descriptors := p.registry.AgentTools()
	if len(descriptors) == 0 {
		return nil, nil
	}
	schemas := make([]llmadapter.AgentToolSchema, 0, len(descriptors))
	for _, descriptor := range descriptors {
		schemas = append(schemas, llmadapter.AgentToolSchema{
			Name:        descriptor.Tool.Name,
			Description: descriptor.Tool.Description,
			InputSchema: assistantInputSchemaMap(descriptor.Tool.InputSchema),
			Metadata: map[string]any{
				"effect":         string(descriptor.Effect),
				"execution_mode": string(descriptor.ExecutionMode),
				"default_risk":   string(descriptor.DefaultRisk),
				"resource_types": append([]string(nil), descriptor.ResourceTypes...),
			},
		})
	}
	return schemas, nil
}

func assistantInputSchemaMap(schema map[string]interface{}) map[string]any {
	if len(schema) == 0 {
		return nil
	}
	out := make(map[string]any, len(schema))
	for key, value := range schema {
		out[key] = value
	}
	return out
}

func assistantToolNames(server *mcp.Server) []string {
	if server == nil {
		return nil
	}
	names := []string{}
	for _, tool := range server.GetTools() {
		if strings.HasPrefix(tool.Name, "bahia_assistant_") {
			names = append(names, tool.Name)
		}
	}
	return names
}

func newLoomCanonicalProjectionSigner(cfg *config.Config, relays []string, logger *zap.Logger) (loom.CanonicalSigner, *signetAdapter.ConnectionManager, error) {
	if cfg == nil || !cfg.Loom.CanonicalProjection.Enabled {
		return nil, nil, nil
	}
	projection := cfg.Loom.CanonicalProjection
	if strings.TrimSpace(projection.SignetBunkerURI) == "" && !cfg.DevMode {
		return nil, nil, fmt.Errorf("loom.canonical_projection.signet_bunker_uri is required")
	}
	signetClient, err := signetAdapter.NewClient(signetAdapter.Config{
		BunkerURI:         projection.SignetBunkerURI,
		Relays:            relays,
		ClientSecretKey:   projection.SignetClientSecretKey,
		RequireReal:       !cfg.DevMode,
		AllowMock:         cfg.DevMode,
		ClosedRetryBudget: cfg.Nostr.ClosedRetryBudget,
	}, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize Signet client: %w", err)
	}
	manager := signetAdapter.NewConnectionManager(signetClient, signetAdapter.ConnectionManagerConfig{
		Name: "loom", AttemptTimeout: projection.SignetConnectTimeout, Logger: logger,
	})
	logger.Info("Loom canonical projection Signet client configured for asynchronous connection")
	return signetClient, manager, nil
}

func registerSignetHealthCheck(provider *HealthProvider, manager *signetAdapter.ConnectionManager) {
	if provider == nil || manager == nil {
		return
	}
	provider.RegisterCheck(manager.Name(), func() HealthCheck {
		state := manager.State()
		status := HealthStatusWarn
		message := "Signet signer is disconnected; signing-required operations fail with ErrNotConnected"
		if state.Connected {
			status = HealthStatusPass
			message = "Signet signer is connected"
		}
		details := map[string]string{
			"state":        "disconnected",
			"last_error":   state.LastError,
			"last_attempt": "",
			"last_success": "",
		}
		if state.Connected {
			details["state"] = "connected"
		}
		if !state.LastAttempt.IsZero() {
			details["last_attempt"] = state.LastAttempt.Format(time.RFC3339Nano)
		}
		if !state.LastSuccess.IsZero() {
			details["last_success"] = state.LastSuccess.Format(time.RFC3339Nano)
		}
		return HealthCheck{Name: manager.Name(), Status: status, Message: message, Details: details}
	})
}

type operatorAssistantBootstrapRunner struct {
	signer  *signetAdapter.Client
	reactor *soulfactory.Reactor
	logger  *zap.Logger
}

func (r *operatorAssistantBootstrapRunner) Name() string { return "operator-assistant-soul-bootstrap" }

func (r *operatorAssistantBootstrapRunner) Run(ctx context.Context) error {
	for {
		if err := r.signer.WaitUntilConnected(ctx); err != nil {
			return nil
		}
		if _, err := soulfactory.EnsureOperatorAssistantSoul(ctx, r.reactor); err != nil && ctx.Err() == nil {
			r.logger.Warn("operator assistant soul bootstrap failed", zap.Error(err))
		}
		if err := r.signer.WaitUntilDisconnected(ctx); err != nil {
			return nil
		}
	}
}

func bootstrapOperatorAssistant(cfg *config.Config, servicePubkey string, relays []string, logger *zap.Logger) (service.AssistantIdentity, *signetAdapter.ConnectionManager, BackgroundRunner, service.ConfigFabricSigner) {
	identity := service.AssistantIdentity{AgentID: soulfactory.OperatorAssistantAgentID, Pubkey: servicePubkey}
	if cfg == nil || (!cfg.DevMode && !cfg.Assistant.SignetAllowMock && strings.TrimSpace(cfg.Assistant.SignetBunkerURI) == "") {
		return identity, nil, nil, nil
	}
	componentLogger := logger.With(zap.String("component", "operator-assistant"))
	signetClient, err := signetAdapter.NewClient(signetAdapter.Config{BunkerURI: cfg.Assistant.SignetBunkerURI, Relays: relays, RequireReal: !cfg.DevMode && !cfg.Assistant.SignetAllowMock, AllowMock: cfg.DevMode || cfg.Assistant.SignetAllowMock, ClosedRetryBudget: cfg.Nostr.ClosedRetryBudget}, componentLogger)
	if err != nil {
		logger.Warn("operator assistant signet client initialization failed; using service-key attribution fallback", zap.Error(err))
		return identity, nil, nil, nil
	}
	soulReactor := soulfactory.NewReactor(soulfactory.Config{Relays: relays, AuthorizedPubkeys: cfg.Nostr.AuthorizedPubkeys}, nil, signetClient, componentLogger)
	manager := signetAdapter.NewConnectionManager(signetClient, signetAdapter.ConnectionManagerConfig{
		Name: "operator-assistant", AttemptTimeout: cfg.Assistant.SignetConnectTimeout, Logger: componentLogger,
	})
	return identity, manager, &operatorAssistantBootstrapRunner{signer: signetClient, reactor: soulReactor, logger: logger}, signetClient
}

// controlplaneRunner adapts the controlplane.Reactor to the BackgroundRunner interface.
type controlplaneRunner struct {
	reactor *controlplane.Reactor
}

func (r *controlplaneRunner) Name() string { return "controlplane" }
func (r *controlplaneRunner) Run(ctx context.Context) error {
	return r.reactor.Run(ctx)
}

func buildRelayAdminClient(cfg *config.Config, secrets *secretstore.TextResolver) controlplane.RelayAdminCaller {
	if cfg == nil || !cfg.Nostr.RelayAdministration.Enabled {
		return nil
	}
	targets := make([]relayadmin.Target, 0, len(cfg.Nostr.RelayAdministration.Targets))
	for _, target := range cfg.Nostr.RelayAdministration.Targets {
		targets = append(targets, relayadmin.Target{
			Ref:                  target.Ref,
			RelayURL:             target.RelayURL,
			HTTPURL:              target.HTTPURL,
			AdministratorPubkeys: target.AdministratorPubkeys,
		})
	}
	return newHeldRelayAdmin(secrets, cfg.Nostr.RelayAdministration.AdministratorPrivateKeyRef, targets)
}

type encryptedRequestTransportRunner struct {
	transport *controlplane.EncryptedRequestTransport
}

func (r *encryptedRequestTransportRunner) Name() string { return "encrypted-request-result-events" }
func (r *encryptedRequestTransportRunner) Run(ctx context.Context) error {
	return r.transport.Run(ctx)
}

type securityRelaySubscriber struct {
	pool *nostrAdapter.RelayPool
}

func (s securityRelaySubscriber) SubscribeAllWithEOSE(ctx context.Context, filters []nostr.Filter) (service.SecuritySubscription, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("security relay pool is not configured")
	}
	merged, err := s.pool.SubscribeAllWithEOSE(ctx, filters)
	if err != nil {
		return nil, err
	}
	return securityMergedSubscription{merged: merged}, nil
}

func (s securityRelaySubscriber) AuthenticateRelay(ctx context.Context, relayURL string) error {
	if s.pool == nil {
		return fmt.Errorf("security relay pool is not configured")
	}
	return s.pool.AuthenticateRelay(ctx, relayURL)
}

type securityMergedSubscription struct {
	merged *nostrAdapter.MergedSubscription
}

func (s securityMergedSubscription) Close() {
	if s.merged != nil {
		s.merged.Close()
	}
}

func (s securityMergedSubscription) Next(ctx context.Context) (service.SecuritySubscriptionMessage, bool, error) {
	if s.merged == nil {
		return service.SecuritySubscriptionMessage{}, false, nil
	}
	for s.merged.Events != nil || s.merged.EndOfStoredEvents != nil || s.merged.RelayEOSE != nil || s.merged.Closed != nil {
		select {
		case <-ctx.Done():
			return service.SecuritySubscriptionMessage{}, false, ctx.Err()
		case ev, ok := <-s.merged.Events:
			if ok {
				return service.SecuritySubscriptionMessage{Event: ev}, true, nil
			}
			s.merged.Events = nil
		case _, ok := <-s.merged.EndOfStoredEvents:
			if ok {
				return service.SecuritySubscriptionMessage{EOSE: true}, true, nil
			}
			s.merged.EndOfStoredEvents = nil
		case eose, ok := <-s.merged.RelayEOSE:
			if ok {
				return service.SecuritySubscriptionMessage{RelayEOSE: service.SecurityRelayEOSE{RelayURL: eose.RelayURL, SubscriptionID: eose.SubscriptionID}}, true, nil
			}
			s.merged.RelayEOSE = nil
		case closed, ok := <-s.merged.Closed:
			if ok {
				return service.SecuritySubscriptionMessage{Closed: service.SecurityRelayClosed{RelayURL: closed.RelayURL, SubscriptionID: closed.SubscriptionID, Reason: closed.Reason}}, true, nil
			}
			s.merged.Closed = nil
		}
	}
	return service.SecuritySubscriptionMessage{}, false, nil
}

type sbomAvailabilityRelaySubscriber struct {
	pool *nostrAdapter.RelayPool
}

func (s sbomAvailabilityRelaySubscriber) SubscribeAllWithEOSE(ctx context.Context, filters []nostr.Filter) (service.SBOMAvailabilitySubscription, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("SBOM availability relay pool is not configured")
	}
	merged, err := s.pool.SubscribeAllWithEOSE(ctx, filters)
	if err != nil {
		return nil, err
	}
	return sbomAvailabilityMergedSubscription{merged: merged}, nil
}

func (s sbomAvailabilityRelaySubscriber) AuthenticateRelay(ctx context.Context, relayURL string) error {
	if s.pool == nil {
		return fmt.Errorf("SBOM availability relay pool is not configured")
	}
	return s.pool.AuthenticateRelay(ctx, relayURL)
}

type sbomAvailabilityMergedSubscription struct {
	merged *nostrAdapter.MergedSubscription
}

func (s sbomAvailabilityMergedSubscription) Close() {
	if s.merged != nil {
		s.merged.Close()
	}
}

func (s sbomAvailabilityMergedSubscription) Next(ctx context.Context) (service.SBOMAvailabilitySubscriptionMessage, bool, error) {
	if s.merged == nil {
		return service.SBOMAvailabilitySubscriptionMessage{}, false, nil
	}
	for s.merged.Events != nil || s.merged.EndOfStoredEvents != nil || s.merged.RelayEOSE != nil || s.merged.Closed != nil {
		select {
		case <-ctx.Done():
			return service.SBOMAvailabilitySubscriptionMessage{}, false, ctx.Err()
		case ev, ok := <-s.merged.Events:
			if ok {
				return service.SBOMAvailabilitySubscriptionMessage{Event: ev}, true, nil
			}
			s.merged.Events = nil
		case _, ok := <-s.merged.EndOfStoredEvents:
			if ok {
				return service.SBOMAvailabilitySubscriptionMessage{EOSE: true}, true, nil
			}
			s.merged.EndOfStoredEvents = nil
		case eose, ok := <-s.merged.RelayEOSE:
			if ok {
				return service.SBOMAvailabilitySubscriptionMessage{RelayEOSE: service.SBOMAvailabilityRelayEOSE{RelayURL: eose.RelayURL, SubscriptionID: eose.SubscriptionID}}, true, nil
			}
			s.merged.RelayEOSE = nil
		case closed, ok := <-s.merged.Closed:
			if ok {
				return service.SBOMAvailabilitySubscriptionMessage{Closed: service.SBOMAvailabilityRelayClosed{RelayURL: closed.RelayURL, SubscriptionID: closed.SubscriptionID, Reason: closed.Reason}}, true, nil
			}
			s.merged.Closed = nil
		}
	}
	return service.SBOMAvailabilitySubscriptionMessage{}, false, nil
}

type sbomPublishAdapter struct {
	publisher *nostrAdapter.Publisher
}

// PublishSignedEventWithResults keeps the per-relay results alongside the
// error: an ErrPublishIncomplete publish is queued, not lost, an
// ErrPublishAbandoned one is terminal, and callers inspect both.
// DeliveryOutcome reports what the publisher's outbox knows about eventID.
func (a sbomPublishAdapter) DeliveryOutcome(ctx context.Context, eventID string) (nostrutil.DeliveryOutcome, error) {
	if a.publisher == nil {
		return nostrutil.DeliveryUnknown, nil
	}
	return a.publisher.DeliveryOutcome(ctx, eventID)
}

func (a sbomPublishAdapter) PublishSignedEventWithResults(ctx context.Context, ev *nostr.Event) ([]sbomAdapter.PublishOKResult, error) {
	if a.publisher == nil {
		return nil, fmt.Errorf("nostr publisher is not configured")
	}
	results, err := a.publisher.PublishSignedEventWithResults(ctx, ev)
	out := make([]sbomAdapter.PublishOKResult, 0, len(results))
	for _, result := range results {
		out = append(out, sbomAdapter.PublishOKResult{RelayURL: result.RelayURL, Accepted: result.Accepted, Reason: result.Reason, Error: result.Error})
	}
	return out, err
}

// configFabricPublishAdapter delivers operator-signed config-fabric events
// through the control-plane outbox publisher.
type configFabricPublishAdapter struct {
	publisher *nostrAdapter.Publisher
}

func (a configFabricPublishAdapter) PublishPresignedEvent(ctx context.Context, ev nostr.Event, entityType string) error {
	if a.publisher == nil {
		return fmt.Errorf("config-fabric relay publisher is not configured")
	}
	if a.publisher.Target() != repository.NostrPublishTargetControlPlane {
		// The service records its rows for the control-plane runner.
		return fmt.Errorf("config-fabric publisher must target %q, got %q", repository.NostrPublishTargetControlPlane, a.publisher.Target())
	}
	_, err := a.publisher.PublishPresignedEvent(ctx, ev, entityType)
	return err
}

// newDocsRelayQuerier creates a NostrDocsQuerier that queries existing NIP-23
// documentation events from the relay pool.
func newDocsRelayQuerier(pool *nostrAdapter.RelayPool, pubkey string, logger *zap.Logger) docs.NostrDocsQuerier {
	return docs.DocsQuerierFunc(func(ctx context.Context, _ string) ([]*nostr.Event, error) {
		if pool == nil {
			return nil, fmt.Errorf("relay pool not configured")
		}

		queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		parsedPubkey, err := nostr.PubKeyFromHex(pubkey)
		if err != nil {
			return nil, fmt.Errorf("parse docs author pubkey: %w", err)
		}
		filter := nostr.Filter{
			Kinds:   []nostr.Kind{nostr.Kind(kinds.LongFormContent)},
			Authors: []nostr.PubKey{parsedPubkey},
			Tags: nostr.TagMap{
				"t": []string{kinds.DocsTopic},
			},
		}

		merged, err := pool.SubscribeAllWithEOSE(queryCtx, []nostr.Filter{filter})
		if err != nil {
			return nil, fmt.Errorf("subscribing for existing doc events: %w", err)
		}
		defer merged.Close()

		var events []*nostr.Event
		for {
			select {
			case <-queryCtx.Done():
				return events, nil
			case <-merged.EndOfStoredEvents:
				return events, nil
			case ev, ok := <-merged.Events:
				if !ok {
					return events, nil
				}
				events = append(events, ev)
			}
		}
	})
}

// buildIntentAuthorsSyncer creates an IntentAuthorsSyncer that pushes the
// TrustSet's principal set to Bahia-owned sidecar relays via NIP-86. Returns
// nil if relay administration is disabled or has no Bahia-owned targets; then
// the sidecar's intent authors set starts empty, and only admin-allowlisted
// pubkeys can publish. The administrator key resolves through the secret
// store on the first sync; until it does, syncs fail closed.
func buildIntentAuthorsSyncer(cfg *config.Config, trustSet *controlplane.TrustSet, secrets *secretstore.TextResolver, logger *zap.Logger) *controlplane.IntentAuthorsSyncer {
	if cfg == nil || !cfg.Nostr.RelayAdministration.Enabled {
		return nil
	}

	// Filter to Bahia-owned targets only.
	var bahiaOwnedTargets []relayadmin.Target
	for _, target := range cfg.Nostr.RelayAdministration.Targets {
		if target.Authorization != config.RelayAdministrationBahiaOwned {
			continue
		}
		bahiaOwnedTargets = append(bahiaOwnedTargets, relayadmin.Target{
			Ref:                  target.Ref,
			RelayURL:             target.RelayURL,
			HTTPURL:              target.HTTPURL,
			AdministratorPubkeys: target.AdministratorPubkeys,
		})
	}
	if len(bahiaOwnedTargets) == 0 {
		logger.Info("intent authors syncer disabled: no bahia_owned relay admin targets configured")
		return nil
	}

	client := newHeldRelayAdmin(secrets, cfg.Nostr.RelayAdministration.AdministratorPrivateKeyRef, bahiaOwnedTargets)

	targetRefs := make([]string, 0, len(bahiaOwnedTargets))
	for _, t := range bahiaOwnedTargets {
		targetRefs = append(targetRefs, t.Ref)
	}

	return controlplane.NewIntentAuthorsSyncer(controlplane.IntentAuthorsSyncerConfig{
		TrustSet:   trustSet,
		Admin:      client,
		TargetRefs: targetRefs,
		Logger:     logger,
	})
}
