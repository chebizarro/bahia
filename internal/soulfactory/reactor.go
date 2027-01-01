// Package soulfactory implements the Soul Factory agent provisioning system.
//
// Soul Factory is a Nostr-native agent provisioning service that:
// - Listens for provisioning requests (kind:5950)
// - Listens for lifecycle actions (kind:1950)
// - Orchestrates the provisioning workflow
// - Publishes progress (kind:6950) and results (kind:7950)
package soulfactory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"fiatjaf.com/nostr"

	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/service"
)

// Config holds reactor configuration.
type Config struct {
	Relays                        []string
	AdditionalRelays              []string // Supplemental relays for drafts and provisioning events
	SoulFactoryPubkey             string
	AuthorizedPubkeys             []string
	FleetConfigEnabled            bool
	FleetReconcileConcurrency     int
	SignetBunkerURI               string
	BlossomURL                    string
	QdrantURL                     string
	AgentMemoryURL                string
	LemmyURL                      string // FLUX avatar generation
	PublishLegacyLifecycleResults bool   // migration-only 1951 alias for lifecycle action results
}

const (
	reactorHandlerWorkers = 8
	reactorHandlerQueue   = 64
	reactorHandlerShards  = 32

	// reactorRuntimeResultLimit bounds the stored kind:38386 results each relay
	// returns for the reactor's REQ: at startup the newest results, after a
	// reconnect the results since the relay's resume cursor.
	reactorRuntimeResultLimit = 500
	// reactorResumeOverlap is how far before a relay's resume cursor a reissued
	// REQ starts, so events published while the relay was unreachable (and
	// modestly backdated ones) are still delivered. See subscribeResumable.
	//
	// The overlap is the limit of what a reconnect recovers: an event that
	// reaches the relay while the reactor is disconnected with a created_at
	// more than reactorResumeOverlap older than the relay's cursor (the newest
	// created_at it had delivered) is below the resumed REQ's since and is not
	// refetched. It is seen only by the full backfill of the next restart, and
	// only within that backfill's limits. Publishers stamp created_at when they
	// sign, so this takes a badly backdated request or a signer clock skewed
	// by more than the overlap. Events the reactor already received are
	// replayed inside the overlap; dedup and idempotent handlers absorb them.
	reactorResumeOverlap = 10 * time.Minute

	// fleetHandlerShardKey serializes fleet config revisions and the fleet
	// apply continuations they park.
	fleetHandlerShardKey = "\x00fleet-config"
)

// Reactor subscribes to Nostr events and dispatches handlers.
type Reactor struct {
	config                Config
	generator             SoulGenerator
	signer                Signer
	provisioner           ProvisioningEngine
	lifecycleHandler      *LifecycleHandler
	fleetConfigReconciler *FleetConfigReconciler
	logger                *zap.Logger
	// relayClient is the one relay client for the reactor's relay set: its
	// subscription, reads and publishes share its pool. ownsRelayClient is
	// false when WithRelayClient supplied it (its creator closes it).
	relayClient     *RelayClient
	ownsRelayClient bool
	// relayClientOpts are extra options for the reactor's own relay client
	// (see withReactorRelayAdmission).
	relayClientOpts          []RelayClientOption
	publishFn                func(context.Context, *nostr.Event, []string) error
	getSoulFn                func(context.Context, string) (*domain.AgentSoul, error)
	getDraftFn               func(context.Context, string, string) (*domain.SoulDraft, error)
	getTemplateFn            func(context.Context, string) (*domain.SoulTemplate, error)
	getFleetConfigFn         func(context.Context) (*FleetConfigSnapshot, error)
	getFleetConfigRevisionFn func(context.Context, string) (*FleetConfigSnapshot, error)
	listSoulsFn              func(context.Context) ([]*domain.AgentSoul, error)
	findLifecycleResultFn    func(context.Context, string) (*nostr.Event, error)
	findProvisioningResultFn func(context.Context, string) (*nostr.Event, error)
	// runtimeResults parks lifecycle and fleet operations whose runtime result
	// wait ended before the terminal kind:38386; see runtimeResultWaiters.
	runtimeResults *runtimeResultWaiters
	// soulGate serializes lifecycle actions and fleet reloads per soul; see
	// soulOperationGate.
	soulGate *soulOperationGate

	mu            sync.Mutex
	runs          map[string]*domain.ProvisioningRun // requestID -> run
	handlerShards [reactorHandlerShards]sync.Mutex
}

// SoulGenerator generates soul content from briefs.
type SoulGenerator interface {
	Generate(ctx context.Context, input domain.SoulGeneratorInput) (*domain.SoulGeneratorOutput, error)
}

// ProvisioningEngine executes provisioning without allowing placeholder success paths.
// Lifecycle actions are orchestrated exclusively by LifecycleHandler.
type ProvisioningEngine interface {
	Provision(ctx context.Context, req *domain.ProvisioningRequest, run *domain.ProvisioningRun) (*domain.AgentSoul, error)
}

// ReactorOption customizes a Reactor.
type ReactorOption func(*Reactor)

// WithProvisioningEngine installs an explicit provisioning engine. Without this
// option, provisioning and lifecycle requests fail closed instead of using
// the built-in partial provisioner.
func WithProvisioningEngine(engine ProvisioningEngine) ReactorOption {
	return func(r *Reactor) {
		if engine != nil {
			r.provisioner = engine
		}
	}
}

// WithLifecycleHandler installs the single lifecycle action orchestrator used
// for kind:1950 events. This is primarily for wiring integrations in tests and
// full provisioner construction; nil leaves the default local handler in place.
func WithLifecycleHandler(handler *LifecycleHandler) ReactorOption {
	return func(r *Reactor) {
		if handler != nil {
			r.lifecycleHandler = handler
		}
	}
}

// WithRelayClient makes the reactor use client, the shared relay client for
// its relay set (Config.Relays and AdditionalRelays), instead of creating its
// own. The caller keeps ownership: Reactor.Close leaves it open.
func WithRelayClient(client *RelayClient) ReactorOption {
	return func(r *Reactor) {
		if client != nil {
			r.relayClient = client
			r.ownsRelayClient = false
		}
	}
}

// withReactorRelayAdmission injects the outbound admission controller for the
// reactor's own relay client. Production reactors keep the process-wide
// controller; tests use this to isolate unrelated cases from its budget.
func withReactorRelayAdmission(admission *nostrout.Admission) ReactorOption {
	return func(r *Reactor) {
		if admission != nil {
			r.relayClientOpts = append(r.relayClientOpts, withRelayAdmission(admission))
		}
	}
}

// InstallProvisioningEngine installs the production provisioning engine after
// dependent adapters have been constructed around this reactor.
func (r *Reactor) InstallProvisioningEngine(engine ProvisioningEngine) error {
	if r == nil {
		return fmt.Errorf("soul factory reactor is not configured")
	}
	if engine == nil {
		return fmt.Errorf("soul factory provisioning engine is not configured")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.provisioner = engine
	return nil
}

// Signer handles Nostr event signing via NIP-46.
type Signer interface {
	Sign(ctx context.Context, event *nostr.Event) error
	ProvisionAgent(ctx context.Context, agentID string, allowedKinds []int) (pubkey, npub, bunkerURI string, err error)
	RevokeAgent(ctx context.Context, pubkey string) error
	SuspendAgent(ctx context.Context, pubkey string) error
	ResumeAgent(ctx context.Context, pubkey string) error
}

// NewReactor creates a new Soul Factory reactor.
func NewReactor(config Config, generator SoulGenerator, signer Signer, logger *zap.Logger, opts ...ReactorOption) *Reactor {
	if logger == nil {
		logger = zap.NewNop()
	}

	r := &Reactor{
		config:      config,
		generator:   generator,
		signer:      signer,
		provisioner: unavailableProvisioningEngine{},
		logger:      logger.With(zap.String("component", "soulfactory")),
		runs:        make(map[string]*domain.ProvisioningRun),
	}
	r.runtimeResults = newRuntimeResultWaiters(r.logger)
	r.soulGate = newSoulOperationGate()
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	// One pool for the reactor's relay set, shared by its subscription,
	// reads and publishes.
	if r.relayClient == nil {
		if allRelays := normalizeSoulRelays(append(append([]string{}, config.Relays...), config.AdditionalRelays...)); len(allRelays) > 0 {
			var clientOpts []RelayClientOption
			if signer != nil {
				clientOpts = append(clientOpts, WithRelaySigner(signer))
			}
			clientOpts = append(clientOpts, r.relayClientOpts...)
			if relayClient, err := NewRelayClient(allRelays, append(clientOpts, WithRelayLogger(r.logger))...); err == nil {
				r.relayClient = relayClient
				r.ownsRelayClient = true
			}
		}
	}

	return r
}

func (r *Reactor) lifecycle() *LifecycleHandler {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lifecycleHandler == nil {
		r.lifecycleHandler = NewLifecycleHandler(r, nil, nil, r.logger)
	}
	return r.lifecycleHandler
}

// resultWaiters returns the reactor's late runtime-result registry.
func (r *Reactor) resultWaiters() *runtimeResultWaiters {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runtimeResults == nil {
		r.runtimeResults = newRuntimeResultWaiters(r.logger)
	}
	return r.runtimeResults
}

// soulOperations returns the reactor's per-soul operation gate.
func (r *Reactor) soulOperations() *soulOperationGate {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.soulGate == nil {
		r.soulGate = newSoulOperationGate()
	}
	return r.soulGate
}

func (r *Reactor) fleetReconciler() *FleetConfigReconciler {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fleetConfigReconciler == nil {
		r.fleetConfigReconciler = NewFleetConfigReconciler(r, r.config.FleetReconcileConcurrency)
	}
	return r.fleetConfigReconciler
}

// Run starts the reactor and blocks until context is cancelled.
func (r *Reactor) Run(ctx context.Context) error {
	r.logger.Info("starting soul factory reactor", zap.Strings("relays", r.config.Relays), zap.Strings("additional_relays", r.config.AdditionalRelays))

	// Backfill the queued request/action backlog so accepted events resume after
	// a reactor or signer outage. Existing terminal-result checks make replay
	// idempotent; the subscription remains open for subsequent live events.
	// kind:38386 runtime results addressed to the controller feed late-result
	// reconciliation (runtimeResultWaiters, handleLateRuntimeResult).
	resultFilter := nostr.Filter{
		Kinds: []nostr.Kind{nostr.Kind(domain.KindRuntimeControlResult)},
		Limit: reactorRuntimeResultLimit,
	}
	if controller := strings.TrimSpace(r.config.SoulFactoryPubkey); controller != "" {
		resultFilter.Tags = nostr.TagMap{tagPubkey: []string{controller}}
	}
	filters := []nostr.Filter{
		{
			Kinds: []nostr.Kind{nostr.Kind(domain.KindProvisioningRequest)},
			Limit: 1000,
		},
		{
			Kinds: []nostr.Kind{nostr.Kind(domain.KindSoulAction)},
			Limit: 1000,
		},
		resultFilter,
	}
	if r.config.FleetConfigEnabled {
		authors := make([]nostr.PubKey, 0, len(r.config.AuthorizedPubkeys))
		for _, raw := range r.config.AuthorizedPubkeys {
			author, err := nostr.PubKeyFromHex(strings.TrimSpace(raw))
			if err != nil {
				return fmt.Errorf("invalid trusted fleet config operator pubkey: %w", err)
			}
			authors = append(authors, author)
		}
		if len(authors) > 0 {
			filters = append(filters, nostr.Filter{
				Kinds:   []nostr.Kind{nostr.Kind(domain.KindSoulFleetConfig)},
				Authors: authors,
				Tags:    nostr.TagMap{tagParameterizedD: []string{SoulFactoryFleetConfigIdentifier}},
				Limit:   len(authors),
			})
		}
	}

	relayClient := r.relayClient
	if relayClient == nil {
		return fmt.Errorf("at least one Soul Factory relay is required")
	}

	handlerCtx, cancelHandlers := context.WithCancel(ctx)
	jobs := make(chan *nostr.Event, reactorHandlerQueue)
	var handlerWG sync.WaitGroup
	for range reactorHandlerWorkers {
		handlerWG.Add(1)
		go func() {
			defer handlerWG.Done()
			for event := range jobs {
				if handlerCtx.Err() != nil {
					return
				}
				r.handleEvent(handlerCtx, event)
			}
		}()
	}
	defer func() {
		cancelHandlers()
		close(jobs)
		handlerWG.Wait()
	}()

	// Before any backlog event is handled, hold the souls of operations a
	// previous run left awaiting a runtime terminal result and re-drive them,
	// so the backlog's later work for those souls waits behind them.
	r.startRebuiltOperations(handlerCtx, &handlerWG, r.rebuildParkedOperations(ctx))

	// Resumable: after a relay reconnects, its REQ resumes from the newest event
	// it delivered (less reactorResumeOverlap) instead of replaying the whole
	// backfill, and a runtime result published while it was unreachable is not
	// lost.
	sub, err := relayClient.subscribeResumable(ctx, filters, reactorResumeOverlap)
	if err != nil {
		return err
	}
	defer sub.Close()

	eose := sub.EndOfStoredEvents

	for {
		select {
		case <-ctx.Done():
			r.logger.Info("reactor shutting down")
			return ctx.Err()

		case <-eose:
			eose = nil
			if err := sub.StoredEventsIncomplete(nil); err != nil {
				r.logger.Warn("soul factory request backfill incomplete; processing realtime events", zap.Error(err))

				continue
			}
			r.logger.Info("soul factory request backfill complete; processing realtime events")

		case ev, ok := <-sub.Events:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return ErrSoulFactoryUnavailable
			}

			select {
			case jobs <- ev:
			case <-ctx.Done():
				r.logger.Info("reactor shutting down")
				return ctx.Err()
			}
		}
	}
}

// handleEvent dispatches one event synchronously. Run owns the bounded worker
// pool and waits for every in-flight handler before a subscription can restart.
func (r *Reactor) handleEvent(ctx context.Context, event *nostr.Event) {
	shard := r.handlerShard(event)
	shard.Lock()
	defer shard.Unlock()

	switch event.Kind {
	case nostr.Kind(domain.KindProvisioningRequest):
		r.handleProvisioningRequest(ctx, event)
	case nostr.Kind(domain.KindSoulAction):
		r.handleSoulAction(ctx, event)
	case nostr.Kind(domain.KindRuntimeControlResult):
		if r.resultWaiters().deliver(ctx, event) {
			return
		}
		r.handleLateRuntimeResult(ctx, event)
	case nostr.Kind(domain.KindSoulFleetConfig):
		r.handleFleetConfigUpdate(ctx, event)
	default:
		r.logger.Warn("unexpected event kind", zap.Any("kind", event.Kind))

	}
}

func (r *Reactor) handlerShard(event *nostr.Event) *sync.Mutex {
	if event != nil && event.Kind == nostr.Kind(domain.KindRuntimeControlResult) {
		// A late result resumes its parked operation under that operation's
		// shard, serialized with the work it continues.
		if key, parked := r.resultWaiters().shardKey(tagValue(event.Tags, tagEvent)); parked {
			return r.shardFor(key)
		}
	}
	return r.shardFor(r.handlerShardKey(event))
}

// handlerShardKey names the handler shard for event: one shard for fleet
// config revisions, otherwise the agent, soul, or referenced event.
func (r *Reactor) handlerShardKey(event *nostr.Event) string {
	if event == nil {
		return ""
	}
	if event.Kind == nostr.Kind(domain.KindSoulFleetConfig) {
		return fleetHandlerShardKey
	}
	key := tagValue(event.Tags, tagAgentID)
	if key == "" {
		key = tagValue(event.Tags, tagSoul)
	}
	if key == "" {
		key = tagValue(event.Tags, tagEvent)
	}
	if key == "" {
		key = event.ID.Hex()
	}
	return key
}

func (r *Reactor) shardFor(key string) *sync.Mutex {
	if key == fleetHandlerShardKey {
		return &r.handlerShards[0]
	}
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return &r.handlerShards[hash%uint32(len(r.handlerShards))]
}

// handleLateRuntimeResult projects durable runtime truth after a request-scoped
// provisioner has already emitted a runtime-stage error. It never replays
// Signet, avatar, memory, workspace, or runtime side effects.
func (r *Reactor) handleLateRuntimeResult(ctx context.Context, event *nostr.Event) {
	result, ok := parseRuntimeControlResultEvent(event)
	if !ok || result.Status != "success" || result.OperatorRequestEvent == "" {
		return
	}
	requestEvent, control, ok := r.correlatedRuntimeRecoveryState(ctx, result)
	if !ok {
		return
	}
	existing, err := r.findExistingProvisioningResult(ctx, requestEvent)
	if err != nil || !provisioningResultNeedsRuntimeReconciliation(existing) {
		return
	}
	soul, err := soulFromRuntimeCheckpoint(control, result)
	if err != nil {
		r.logger.Warn("late runtime result has no usable Soul checkpoint", zap.Any("event_id", event.ID), zap.Error(err))

		return
	}
	// A late runtime-control success proves only configuration. It cannot stand
	// in for Bahia's independent external DM probe, so it must never resurrect
	// an unverified soul as running.
	if soul.Readiness == nil || soul.Readiness.RequestID != result.OperatorRequestEvent || soul.Readiness.RunID == "" {
		r.logger.Warn("ignoring late runtime success without independent readiness evidence", zap.Any("event_id", event.ID), zap.String("agent_id", soul.AgentID))

		return
	}
	if current, err := r.GetSoul(ctx, soul.AgentID); err == nil && current != nil &&
		current.SpecHash == soul.SpecHash && current.Runtime.RuntimeBinding == soul.Runtime.RuntimeBinding &&
		current.Status == domain.SoulStatusActive {
		return
	}
	if err := r.PublishSoul(ctx, soul); err != nil {
		r.logger.Error("failed to project late runtime success", zap.Any("event_id", event.ID), zap.Error(err))

		return
	}
	if err := r.publishResult(ctx, requestEvent, soul); err != nil {
		r.logger.Error("failed to publish late runtime provisioning success", zap.Any("event_id", event.ID), zap.Error(err))

		return
	}
	r.logger.Info("late runtime success reconciled", zap.Any("event_id", event.ID), zap.String("agent_id", soul.AgentID), zap.String("soul_event", soul.EventID))

}

func (r *Reactor) correlatedRuntimeRecoveryState(ctx context.Context, result *RuntimeControlResultEnvelope) (*nostr.Event, *RuntimeControlEnvelope, bool) {
	if r.relayClient == nil || result == nil || result.Event == nil {
		return nil, nil, false
	}
	controlID, err := nostr.IDFromHex(strings.TrimSpace(result.RequestEvent))
	if err != nil {
		return nil, nil, false
	}
	controlEvent, ok := r.lookupEventByID(ctx, "reactor.runtime_recovery_control", controlID, domain.KindRuntimeControlRequest)
	if !ok {
		return nil, nil, false
	}
	if controlEvent.PubKey.Hex() != strings.TrimSpace(r.config.SoulFactoryPubkey) ||
		result.Event.PubKey.Hex() != tagValue(controlEvent.Tags, tagPubkey) {
		return nil, nil, false
	}
	var control RuntimeControlEnvelope
	if err := json.Unmarshal([]byte(controlEvent.Content), &control); err != nil {
		return nil, nil, false
	}
	if control.Schema != domain.SoulFactoryRuntimeControlSchema ||
		control.Method != result.Method ||
		control.IdempotencyKey != result.IdempotencyKey ||
		control.Operator.RequestEvent != result.OperatorRequestEvent ||
		control.Target.RuntimePubkey != result.Event.PubKey.Hex() ||
		tagValue(result.Event.Tags, tagEvent) != controlEvent.ID.Hex() {
		return nil, nil, false
	}
	operatorID, err := nostr.IDFromHex(strings.TrimSpace(result.OperatorRequestEvent))
	if err != nil {
		return nil, nil, false
	}
	requestEvent, ok := r.lookupEventByID(ctx, "reactor.runtime_recovery_request", operatorID, domain.KindProvisioningRequest)
	if !ok {
		return nil, nil, false
	}
	if requestEvent.PubKey.Hex() != control.Operator.Pubkey || !r.isAuthorizedProvisioner(requestEvent.PubKey.Hex()) {
		return nil, nil, false
	}
	return requestEvent, &control, true
}

// lookupEventByID fetches one content-addressed event under RelayReadAllIDs:
// any relay's validly signed copy is the event, and absence fails closed.
func (r *Reactor) lookupEventByID(ctx context.Context, caller string, id nostr.ID, kind int) (*nostr.Event, bool) {
	read, err := r.relayClient.QueryWithPolicy(ctx, caller, RelayReadAllIDs(id), []nostr.Filter{{
		IDs:   []nostr.ID{id},
		Kinds: []nostr.Kind{nostr.Kind(kind)},
		Limit: 1,
	}})
	if err != nil {
		return nil, false
	}
	for _, event := range read.Events {
		if event != nil && event.ID == id && event.Kind == nostr.Kind(kind) && validSignedEvent(event) {
			return event, true
		}
	}
	return nil, false
}

func soulFromRuntimeCheckpoint(control *RuntimeControlEnvelope, result *RuntimeControlResultEnvelope) (*domain.AgentSoul, error) {
	if control == nil || result == nil {
		return nil, fmt.Errorf("runtime control and result are required")
	}
	bahia, ok := control.Params["bahia"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("bahia runtime parameters are missing")
	}
	raw, ok := bahia["soul_checkpoint"]
	if !ok {
		return nil, fmt.Errorf("soul checkpoint is missing")
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("marshal soul checkpoint: %w", err)
	}
	var soul domain.AgentSoul
	if err := json.Unmarshal(data, &soul); err != nil {
		return nil, fmt.Errorf("decode soul checkpoint: %w", err)
	}
	if soul.AgentID == "" || soul.AgentID != control.Target.AgentID || soul.SpecHash != control.Soul.SpecHash {
		return nil, fmt.Errorf("soul checkpoint does not match runtime control target")
	}
	soul.BunkerURI = ""
	soul.Status = domain.SoulStatusActive
	soul.Runtime.Target = control.Target.Runtime
	soul.Runtime.RuntimePubkey = result.Event.PubKey.Hex()
	soul.Runtime.RuntimeBinding = firstNonEmpty(stringResult(result.Result, "runtime_binding"), soul.Runtime.RuntimeBinding)
	soul.Runtime.State = firstNonEmpty(stringResult(result.Result, "state"), "running")
	soul.LastResultRef = result.Event.ID.Hex()
	now := time.Now()
	soul.ProvisionedAt = &now
	return &soul, nil
}

func provisioningResultNeedsRuntimeReconciliation(event *nostr.Event) bool {
	if event == nil || event.Kind != nostr.Kind(domain.KindProvisioningResult) {
		return false
	}
	return tagValue(event.Tags, tagStatus) == "error" &&
		tagValue(event.Tags, tagStep) == string(domain.StepDeploy) &&
		strings.HasPrefix(strings.TrimSpace(event.Content), "runtime provision ")
}

// handleProvisioningRequest processes a kind:5950 provisioning request.
func (r *Reactor) handleProvisioningRequest(ctx context.Context, event *nostr.Event) {
	logger := r.logger.With(zap.Any("event_id", event.ID), zap.Any("requester", event.PubKey))
	logger.Info("received provisioning request")

	// Validate authorization
	if !r.isAuthorizedProvisioner(event.PubKey.Hex()) {
		logger.Warn("unauthorized provisioning request")
		if err := r.publishError(ctx, event, "unauthorized", "requester not in authorized provisioners list"); err != nil {
			logger.Error("failed to publish provisioning error", zap.Error(err))

		}
		return
	}

	factoryPubkey := strings.TrimSpace(r.config.SoulFactoryPubkey)
	if factoryPubkey == "" {
		logger.Error("SoulFactory pubkey is not configured")
		if err := r.publishError(ctx, event, "config_error", "SoulFactory pubkey is required"); err != nil {
			logger.Error("failed to publish provisioning error", zap.Error(err))

		}
		return
	}

	// Parse request
	req, err := r.parseProvisioningRequest(event)
	if err != nil {
		logger.Error("failed to parse request", zap.Error(err))

		if publishErr := r.publishError(ctx, event, "parse_error", err.Error()); publishErr != nil {
			logger.Error("failed to publish provisioning error", zap.Error(publishErr))

		}
		return
	}

	logger = logger.With(zap.String("agent_id", req.AgentID))

	if existing, err := r.findExistingProvisioningResult(ctx, event); err != nil {
		logger.Warn("failed to check existing provisioning terminal result", zap.Error(err))

	} else if existing != nil {
		logger.Info("ignoring provisioning request with existing terminal result", zap.Any("result_event", existing.ID))

		return
	}

	logger.Info("starting provisioning workflow")

	// Create and reserve run tracker before external side effects so duplicate
	// live delivery of the same request cannot race into provisioning.
	run := &domain.ProvisioningRun{
		ID:              domain.NewUUID(),
		RequestID:       event.ID.Hex(),
		AgentID:         req.AgentID,
		Status:          domain.ProvisioningStatusRunning,
		CurrentStep:     domain.StepGenerate,
		Steps:           make([]domain.ProvisioningStepResult, 0, len(domain.ProvisioningSteps)),
		RequesterPubkey: event.PubKey.Hex(),
		DraftRef:        req.DraftRef,
		DraftEventID:    req.DraftEventID,
		SpecHash:        req.SpecHash,
		StartedAt:       time.Now(),
	}

	r.mu.Lock()
	if existingRun := r.runs[event.ID.Hex()]; existingRun != nil && existingRun.Status == domain.ProvisioningStatusRunning {
		r.mu.Unlock()
		logger.Info("ignoring duplicate in-flight provisioning request")
		return
	}
	r.runs[event.ID.Hex()] = run
	r.mu.Unlock()

	// Run provisioning workflow
	result, err := r.provisioner.Provision(context.WithValue(ctx, provisioningRequestMethodKey{}, tagValue(event.Tags, "method")), req, run)
	if err != nil {
		logger.Error("provisioning failed", zap.Error(err), zap.Any("step", run.CurrentStep))

		run.Status = domain.ProvisioningStatusFailed
		run.Error = err.Error()
		now := time.Now()
		run.CompletedAt = &now
		// A governed run reports its own failure once its saga exists. A
		// request refused before that is reported here, or the requester
		// would wait for a result that never comes.
		var missing *service.MissingRegistryRepositoryError
		var refused *requestRefusedError
		_, governed := r.provisioner.(interface{ ownsTerminalFailureProjection() })
		if !governed || errors.As(err, &missing) || errors.As(err, &refused) {
			if publishErr := r.publishError(ctx, event, string(run.CurrentStep), err.Error(), run.ID.String()); publishErr != nil {
				logger.Error("failed to publish provisioning error", zap.Error(publishErr))

			}
		}
		return
	}

	// Success
	run.Status = domain.ProvisioningStatusCompleted
	now := time.Now()
	run.CompletedAt = &now
	logger.Info("provisioning completed", zap.String("npub", result.NostrNpub), zap.Any("service_id", result.BahiaServiceID))

	if _, governed := r.provisioner.(interface{ ownsTerminalSuccessProjection() }); !governed {
		if err := r.publishResult(ctx, event, result); err != nil {
			logger.Error("failed to publish provisioning result", zap.Error(err))

			run.Status = domain.ProvisioningStatusFailed
			run.Error = fmt.Sprintf("publish provisioning result: %v", err)
		}
	}
}

// handleFleetConfigUpdate validates one trusted kind:31953 revision and
// reconciles only when it is still the authoritative latest fleet document.
func (r *Reactor) handleFleetConfigUpdate(ctx context.Context, event *nostr.Event) {
	if !r.config.FleetConfigEnabled {
		return
	}
	snapshot, err := ParseFleetConfigEvent(event, r.config.AuthorizedPubkeys)
	if err != nil {
		r.logger.Warn("rejected fleet config update", zap.Any("event_id", event.ID), zap.Error(err))

		return
	}
	latest, err := r.getProvisioningFleetConfig(ctx)
	if err != nil {
		r.logger.Error("resolve authoritative fleet config", zap.Any("event_id", event.ID), zap.Error(err))

		return
	}
	if latest != nil && latest.EventID != snapshot.EventID {
		r.logger.Info("ignoring superseded fleet config revision", zap.Any("event_id", event.ID), zap.String("latest_event_id", latest.EventID))

		return
	}
	if err := r.fleetReconciler().Reconcile(ctx, snapshot); err != nil {
		r.logger.Error("fleet config reconciliation completed with failures", zap.Any("event_id", event.ID), zap.Error(err))

	}
}

// handleSoulAction processes a kind:1950 lifecycle action through the single
// lifecycle_handler.go orchestration path.
func (r *Reactor) handleSoulAction(ctx context.Context, event *nostr.Event) {
	logger := r.logger.With(zap.Any("event_id", event.ID), zap.Any("initiator", event.PubKey))
	logger.Info("received soul action")
	if err := r.lifecycle().HandleAction(ctx, event); err != nil {
		logger.Error("soul action failed", zap.Error(err))

	}
}

// isAuthorizedProvisioner checks if a pubkey is authorized to provision.
func (r *Reactor) isAuthorizedProvisioner(pubkey string) bool {
	return slices.Contains(r.config.AuthorizedPubkeys, pubkey)
}

// parseProvisioningRequest extracts request data from a kind:5950 event.
func (r *Reactor) parseProvisioningRequest(event *nostr.Event) (*domain.ProvisioningRequest, error) {
	return ParseProvisioningRequestEvent(event)
}

// publishStatus publishes a kind:6950 progress event.
func (r *Reactor) PublishStatus(ctx context.Context, requestEvent *nostr.Event, step domain.ProvisioningStep, current, total int, message string, runID ...string) error {
	event := BuildProvisioningStatusEvent(requestEvent, step, current, total, message, runID...)

	if err := r.signer.Sign(ctx, event); err != nil {
		return fmt.Errorf("sign status event: %w", err)
	}

	if err := r.publish(ctx, event, r.provisioningPublicationRelays()); err != nil {
		return err
	}
	return r.publishCanonicalProvisioningObservable(ctx, requestEvent, event)
}

// publishResult publishes a kind:7950 success result event.
func (r *Reactor) publishResult(ctx context.Context, requestEvent *nostr.Event, soul *domain.AgentSoul) error {
	event, err := BuildProvisioningSuccessResultEvent(requestEvent, soul, r.config.SoulFactoryPubkey)
	if err != nil {
		return err
	}

	if err := r.signer.Sign(ctx, event); err != nil {
		return fmt.Errorf("sign result event: %w", err)
	}

	if err := r.publish(ctx, event, r.provisioningPublicationRelays()); err != nil {
		return err
	}
	return r.publishCanonicalProvisioningObservable(ctx, requestEvent, event)
}

// publishError publishes a kind:7950 error result event.
func (r *Reactor) publishError(ctx context.Context, requestEvent *nostr.Event, step, message string, runID ...string) error {
	event := BuildProvisioningErrorResultEvent(requestEvent, step, message, runID...)

	if err := r.signer.Sign(ctx, event); err != nil {
		return fmt.Errorf("sign error event: %w", err)
	}

	if err := r.publish(ctx, event, r.provisioningPublicationRelays()); err != nil {
		return err
	}
	return r.publishCanonicalProvisioningObservable(ctx, requestEvent, event)
}

// publishSoul publishes a kind:31951 agent soul event.
func (r *Reactor) PublishSoul(ctx context.Context, soul *domain.AgentSoul) error {
	event := BuildAgentSoulEvent(soul)

	if err := r.signer.Sign(ctx, event); err != nil {
		return fmt.Errorf("sign soul event: %w", err)
	}

	soul.EventID = event.ID.Hex()

	return r.publish(ctx, event, r.provisioningPublicationRelays())
}

func (r *Reactor) provisioningPublicationRelays() []string {
	return normalizeUsablePublishRelays(append(append([]string{}, r.config.Relays...), r.config.AdditionalRelays...))
}

func normalizeUsablePublishRelays(relays []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(relays))
	for _, relay := range relays {
		relay = strings.TrimRight(strings.TrimSpace(relay), "/")
		if relay == "" {
			continue
		}
		if _, ok := seen[relay]; ok {
			continue
		}
		seen[relay] = struct{}{}
		out = append(out, relay)
	}
	return out
}

// publish sends an event to the specified relays.
func (r *Reactor) publish(ctx context.Context, event *nostr.Event, relays []string) error {
	relays = normalizeUsablePublishRelays(relays)
	if r.publishFn != nil {
		return r.publishFn(ctx, event, relays)
	}
	if len(relays) == 0 {
		return fmt.Errorf("no Soul Factory relays configured for publishing kind %d", event.Kind)
	}
	if r.relayClient == nil {
		return fmt.Errorf("soul factory relay client is not configured")
	}
	// Publish over the reactor's shared pool (no pool per publish), with
	// its publish quorum applied to these relays.
	relayClient, ok := r.relayClient.View(relays)
	if !ok {
		return fmt.Errorf("soul factory publish relays %v are not all in the reactor's relay set", relays)
	}
	published, err := relayClient.Publish(ctx, *event)
	if err != nil {
		return err
	}
	if published == 0 {
		return fmt.Errorf("event was not accepted by any relay")
	}
	return nil
}

// Close closes the reactor's relay pool when the reactor created it. Stop Run
// first; a relay client supplied with WithRelayClient stays open.
func (r *Reactor) Close() {
	if r != nil && r.ownsRelayClient && r.relayClient != nil {
		r.relayClient.Close()
	}
}

// GetRun returns the current provisioning run for a request.
func (r *Reactor) GetRun(requestID string) *domain.ProvisioningRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs[requestID]
}

// GetSoul fetches a soul by its d-tag (agent ID) from the relay network.
func (r *Reactor) GetSoul(ctx context.Context, agentID string) (*domain.AgentSoul, error) {
	if r.getSoulFn != nil {
		return r.getSoulFn(ctx, agentID)
	}
	agentID = normalizeSoulLookupRef(agentID)
	if agentID == "" {
		return nil, nil
	}

	if r.relayClient == nil {
		return nil, fmt.Errorf("soul Factory relay client is not configured for soul lookup")
	}
	filter := nostr.Filter{
		Kinds: []nostr.Kind{nostr.Kind(domain.KindAgentSoul)},
		Tags:  nostr.TagMap{tagParameterizedD: {agentID}},
		Limit: 1,
	}
	if factoryPubkey := strings.TrimSpace(r.config.SoulFactoryPubkey); factoryPubkey != "" {
		parsed, err := nostr.PubKeyFromHex(factoryPubkey)
		if err != nil {
			return nil, fmt.Errorf("invalid Soul Factory pubkey for soul lookup: %w", err)
		}
		filter.Authors = []nostr.PubKey{parsed}
	}
	// Fail closed: GetSoul feeds read-modify-write callers (lifecycle actions,
	// fleet reloads, the full provisioner, late-runtime projection) and
	// absence checks, where a stale or missing soul is unsafe. See
	// RelayReadPolicy.
	//
	// Under RelayReadComplete every relay of the reactor's client must answer
	// with EOSE: Relays and AdditionalRelays together, including browser-facing
	// relays listed only in AdditionalRelays. One relay that stays silent or
	// CLOSEs the REQ fails the read, and with it the lifecycle action or fleet
	// reload that needed the soul; nothing falls back to a partial read. Each
	// rejected read is counted for caller "reactor.get_soul" and raises
	// BahiaSoulFactoryRelayReadRejected when it persists. Restore the relay or
	// remove it from the SoulFactory relay set; do not relax the policy.
	read, err := r.relayClient.QueryWithPolicy(ctx, "reactor.get_soul", RelayReadComplete(), []nostr.Filter{filter})
	if err != nil {
		return nil, err
	}
	// Each relay answers with its own newest copy; keep the newest overall.
	var latest *nostr.Event
	for _, event := range read.Events {
		if event == nil || event.Kind != nostr.Kind(domain.KindAgentSoul) || tagValue(event.Tags, tagParameterizedD) != agentID {
			continue
		}
		if len(filter.Authors) > 0 && event.PubKey != filter.Authors[0] {
			continue
		}
		latest = newerRelayEvent(latest, event)
	}
	if latest == nil {
		return nil, nil
	}
	return r.parseSoulEvent(latest), nil
}

func normalizeSoulLookupRef(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parts := strings.Split(value, ":")
	if len(parts) >= 3 {
		return strings.TrimSpace(parts[len(parts)-1])
	}
	return value
}

// parseSoulEvent converts a Nostr event to an AgentSoul.
func (r *Reactor) parseSoulEvent(event *nostr.Event) *domain.AgentSoul {
	return ParseAgentSoulEvent(event)
}
