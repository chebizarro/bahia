package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"go.uber.org/zap"
)

// DomainHandler processes intents for a single domain family (e.g. "service",
// "environment"). F2/F3 register concrete handlers; F1 provides the registry.
//
// # How to add a domain slice
//
// 1. Implement DomainHandler for your domain (e.g. ServiceIntentHandler).
// 2. Call IntentProcessor.RegisterHandler("service", handler) at startup.
// 3. Add your domain string to RegisteredIntentDomains below.
// 4. The processor routes matching intents to your handler automatically.
//
// The handler receives a validated, authorized, deduplicated intent with the
// winning content for its coordinate. It must reconcile the entity toward the
// desired state (level-triggered: the full desired state, not a diff).
type DomainHandler interface {
	// HandleIntent processes one intent. The processor has already:
	//   - verified the intent_id is not a duplicate
	//   - validated the event structure
	//   - authorized the pubkey via TrustSet
	//   - selected the winning intent across authors
	//
	// Returns nil on success. A non-nil error causes a rejection status.
	HandleIntent(ctx context.Context, intent *Intent) error

	// PermissionFor returns the domain.Permission required for the given op.
	PermissionFor(op string) domain.Permission
}

// FleetScopedHandler is an optional interface that DomainHandler
// implementations may satisfy to signal that authorization for their domain
// uses fleet-operator identity (config authorized_pubkeys) rather than the
// default per-org RBAC check.
//
// When the intent processor detects that a handler implements this interface
// and IsFleetScoped() returns true, it authorizes the actor by checking
// whether the pubkey appears in TrustSet.FleetOps() instead of calling
// TrustSet.HasPermission. This is required for domains like deployment
// policies where the authorized principals are fleet operators who are
// explicitly NOT org members.
type FleetScopedHandler interface {
	IsFleetScoped() bool
}

// FleetScopedOperationHandler allows a single operation on an otherwise
// organization-scoped domain to retain its fleet-operator permission gate.
type FleetScopedOperationHandler interface {
	IsFleetScopedOperation(op string) bool
}

// SelfAuthorizingHandler is an optional interface that DomainHandler
// implementations may satisfy when the default per-org RBAC or fleet-scoped
// authorization is insufficient. The org domain needs this because org-create
// uses fleet-ops/bootstrap-owner auth while member/invite operations use
// per-org RBAC (docs/architecture/intents-and-authority.md).
//
// When the intent processor detects that a handler implements this interface,
// it delegates authorization to AuthorizeIntent instead of the default
// TrustSet.HasPermission or FleetOps check.
type SelfAuthorizingHandler interface {
	AuthorizeIntent(ctx context.Context, trustSet *TrustSet, intent *Intent) error
}

// Intent is the parsed, validated representation of a kind-30900 intent event.
type Intent struct {
	// Event is the original Nostr event.
	Event *nostr.Event
	// Domain is the domain family tag value (e.g. "service", "environment").
	Domain string
	// Op is the advisory operation tag (create, update, delete).
	Op string
	// Schema is the intent schema tag.
	Schema string
	// OrgID is the org UUID from the org tag.
	OrgID uuid.UUID
	// IntentID is the idempotency key from the intent_id tag.
	IntentID string
	// Coordinate is the d-tag value (entity coordinate).
	Coordinate string
	// Content is the parsed JSON content.
	Content map[string]interface{}
	// Evaluation is the daemon-computed policy decision for an evaluate intent.
	Evaluation *domain.PolicyEvaluation
	// Result is daemon-authored output for request operations. It is carried
	// only in the bounded acceptance status, never in an operator intent.
	Result map[string]any
	// StatusData may be a compact projection of Result when the in-process
	// response is too large for a bounded relay status (deployment previews).
	StatusData map[string]any
	// ExpectedUpdatedAt is the canonical record's updated_at revision.
	ExpectedUpdatedAt *time.Time
	// Actor is the pubkey that originated the intent. For relay-path intents
	// this is Event.PubKey; for in-process MCP dispatch it is the caller's pubkey.
	Actor string
	// authenticatedByIngress is set only after NIP-59 seal verification or
	// signed-inner verification by IntentGiftWrapIngress.
	authenticatedByIngress bool
}

// IntentProcessorConfig configures the processor.
type IntentProcessorConfig struct {
	// EnabledDomains is the set of domain families for which intents are
	// processed. An intent for a domain not in this set is silently ignored.
	EnabledDomains map[string]bool
	// Containment reports the runtime old-identity fence and public incident id.
	Containment func() (bool, string)
}

// IntentProcessor is the pipeline for signed relay and in-process MCP intents.
// See docs/architecture/intents-and-authority.md for the seven processing steps.
type IntentProcessor struct {
	mu       sync.RWMutex
	handlers map[string]DomainHandler
	config   IntentProcessorConfig

	trustSet        *TrustSet
	store           *localstore.Store
	status          *IntentStatusPublisher
	giftWrapIngress *IntentGiftWrapIngress
	logger          *zap.Logger
}

// NewIntentProcessor creates a processor with the given trust set and local
// store for idempotency. The status publisher may be nil (status events are
// then not emitted).
func NewIntentProcessor(
	trustSet *TrustSet,
	store *localstore.Store,
	status *IntentStatusPublisher,
	config IntentProcessorConfig,
	logger *zap.Logger,
) *IntentProcessor {
	return &IntentProcessor{
		handlers: make(map[string]DomainHandler),
		config:   config,
		trustSet: trustSet,
		store:    store,
		status:   status,
		logger:   logger.Named("intent-processor"),
	}
}

// IncidentRefusal is a redacted, typed refusal for an in-process mutation.
// Relay mutations are logged and dropped without a service-signed status.
type IncidentRefusal struct{ IncidentID string }

func (*IncidentRefusal) Error() string {
	return "identity incident containment active; mutation refused"
}

func (p *IntentProcessor) refuseContained(inProcess bool) (bool, error) {
	if p.config.Containment == nil {
		return false, nil
	}
	active, id := p.config.Containment()
	if !active {
		return false, nil
	}
	p.logger.Warn("dropping mutation during identity containment", zap.String("incident_id", id))
	if inProcess {
		return true, &IncidentRefusal{IncidentID: id}
	}
	return true, nil
}

// RegisterHandler registers a domain handler. F2/F3/F4 call this at startup.
func (p *IntentProcessor) RegisterHandler(domain string, handler DomainHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[domain] = handler
	p.logger.Info("registered intent domain handler", zap.String("domain", domain))
}

// SetGiftWrapIngress sets the gift-wrap ingress for sensitive-domain plaintext
// rejection on the relay path. Call after constructing the ingress in app.go.
func (p *IntentProcessor) SetGiftWrapIngress(ig *IntentGiftWrapIngress) {
	p.giftWrapIngress = ig
}

// Handler returns the registered handler for a domain, or nil.
func (p *IntentProcessor) Handler(domain string) DomainHandler {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handlers[domain]
}

// ProcessRelayIntent handles an intent arriving from the relay subscription.
// Untrusted authors are dropped silently. Known principals lacking
// permission get a bounded rejection status.
func (p *IntentProcessor) ProcessRelayIntent(ctx context.Context, ev *nostr.Event) error {
	if contained, _ := p.refuseContained(false); contained {
		return nil
	}
	intent, err := ParseIntent(ev)
	if err != nil {
		if isLLMLifecycleIntent(intent) {
			return err
		}
		if intent != nil && p.trustSet.IsKnownPrincipal(ev.PubKey.Hex()) && p.status != nil {
			intent.Actor = ev.PubKey.Hex()
			p.status.PublishRejection(ctx, intent, err.Error())
			return err
		}
		p.logger.Warn("dropping malformed intent event",
			zap.String("event_id", ev.ID.Hex()),
			zap.Error(err),
		)
		return nil // silent drop for malformed events
	}
	intent.Actor = ev.PubKey.Hex()
	if intent.Domain == "hiveci-policy" {
		if err := validateHiveCIPolicySignedEnvelope(intent); err != nil {
			return err
		}
	}
	if isLLMLifecycleIntent(intent) {
		if err := p.validateLLMLifecycleAdmission(intent); err != nil {
			return err
		}
	}

	// Unknown plaintext authors must not induce a daemon-signed rejection.
	if p.giftWrapIngress != nil {
		if p.giftWrapIngress.isSensitiveDomain(intent.Domain) && !p.trustSet.IsKnownPrincipal(intent.Actor) {
			p.logger.Warn("dropping plaintext intent for sensitive domain from unknown author",
				zap.String("domain", intent.Domain),
				zap.String("intent_id", intent.IntentID),
			)
			return nil
		}
		if p.giftWrapIngress.RejectPlaintextSensitiveIntent(ctx, intent) {
			return fmt.Errorf("plaintext intent rejected for sensitive domain %q", intent.Domain)
		}
	}

	return p.process(ctx, intent, false)
}

// ProcessInProcess handles MCP-originated intents through the same pipeline
// and idempotency store as signed relay intents. The caller must already be
// authenticated and authorized; Actor identifies that caller, not the daemon.
func (p *IntentProcessor) ProcessInProcess(ctx context.Context, intent *Intent) error {
	if contained, err := p.refuseContained(true); contained {
		return err
	}
	if intent == nil {
		return fmt.Errorf("intent is required")
	}
	if intent.Domain == "hiveci-policy" {
		if err := validateHiveCIPolicySignedEnvelope(intent); err != nil {
			return err
		}
	}
	if isLLMLifecycleIntent(intent) {
		if err := p.validateLLMLifecycleAdmission(intent); err != nil {
			return err
		}
	}
	if intent.Domain == "tool" {
		switch intent.Op {
		case "approval-response":
			if err := validateToolApprovalSignedEnvelope(intent); err != nil {
				return err
			}
		case "request":
			if err := validateToolRequestSignedEnvelope(intent); err != nil {
				return err
			}
			if !llmRequestObserved(intent, p.store) {
				return fmt.Errorf("tool request is not observed in the local relay event store")
			}
		}
	}
	if raw, ok := intent.Content["expected_updated_at"]; ok {
		revision, err := parseIntentRevision(raw)
		if err != nil {
			if p.status != nil {
				p.status.PublishRejection(ctx, intent, err.Error())
			}
			return err
		}
		intent.ExpectedUpdatedAt = revision
	}
	return p.process(ctx, intent, true)
}

func (p *IntentProcessor) validateLLMLifecycleAdmission(intent *Intent) error {
	if err := validateLLMLifecycleSignedRequest(intent); err != nil {
		return err
	}
	if !llmRequestObserved(intent, p.store) {
		return fmt.Errorf("LLM lifecycle request is not observed in the local relay event store")
	}
	return nil
}

func (p *IntentProcessor) process(ctx context.Context, intent *Intent, inProcess bool) error {
	if contained, err := p.refuseContained(inProcess); contained {
		return err
	}
	// Step 0: Check domain is enabled.
	if !p.config.EnabledDomains[intent.Domain] {
		if inProcess {
			return fmt.Errorf("intent domain %q is disabled", intent.Domain)
		}
		p.logger.Warn("intent for disabled domain, ignoring",
			zap.String("domain", intent.Domain),
			zap.String("intent_id", intent.IntentID),
		)
		return nil
	}
	if intent.Domain == "tool" {
		switch intent.Op {
		case "approval-response":
			if err := validateToolApprovalSignedEnvelope(intent); err != nil {
				return err
			}
		case "request":
			if err := validateToolRequestSignedEnvelope(intent); err != nil {
				return err
			}
		}
	}
	if requiresStrictIntentReplay(intent) && (p.status == nil || p.status.publish == nil || p.status.signer == nil) {
		return fmt.Errorf("intent outcome status publisher is not configured")
	}
	if intent.Domain == kinds.VirtualizationDomain && p.isProcessed(intent.IntentID) {
		// Strict replay must not turn a new unsigned/mismatched event carrying
		// the same intent_id into an accepted 30315 before the handler sees it.
		var err error
		if intent.Op == "request" {
			err = validateVirtualizationOperationIntent(intent)
		} else {
			err = validateVirtualizationResourceIntent(intent)
		}
		if err != nil {
			return err
		}
	}

	// Step 1: Deduplicate by intent_id.
	// Canonical LLM lifecycle and tool replay are decided by their immutable
	// outbox admissions, not this separate processed cache; backup run replay
	// has the same rule. Virtualization stays in the cache so a virtualization
	// intent cannot inherit another domain's processed intent_id.
	if !isLLMLifecycleIntent(intent) && (intent.Domain != "backup" || intent.Op != "run") &&
		(intent.Domain != "tool" || (intent.Op != "approval-response" && intent.Op != "request")) && p.isProcessed(intent.IntentID) {
		record := p.ProcessedIntent(intent.IntentID)
		if intent.Domain == kinds.VirtualizationDomain && record == nil {
			return fmt.Errorf("bahia-4f10q.1: processed virtualization marker is corrupt")
		}
		if requiresStrictIntentReplay(intent) && record != nil && (record.Actor != intent.Actor || record.Domain != intent.Domain || record.Op != intent.Op || record.Coordinate != intent.Coordinate || (record.ContentHash != "" && record.ContentHash != intentContentHash(intent.Content)) ||
			(intent.Domain == kinds.VirtualizationDomain && (record.ContentHash == "" || record.OrgID != intent.OrgID.String() || intent.Event == nil || record.EventID != intent.Event.ID.Hex()))) {
			err := &intentReplayConflictError{intentID: intent.IntentID}
			if p.status != nil {
				p.status.PublishConflictReason(ctx, intent, err.Error())
			}
			return err
		}
		if inProcess {
			if record != nil {
				intent.Result = record.Result
			}
		}
		if requiresStrictIntentReplay(intent) && record != nil {
			intent.StatusData = record.Result
			return p.status.PublishAcceptedChecked(ctx, intent)
		}
		p.logger.Info("skipping already-processed intent",
			zap.String("intent_id", intent.IntentID),
		)
		return nil
	}

	// Step 2: Validate (ParseIntent already validated structure).
	// Additional validation: check that we have a handler.
	p.mu.RLock()
	handler := p.handlers[intent.Domain]
	p.mu.RUnlock()
	if handler == nil {
		if inProcess {
			return fmt.Errorf("intent domain %q has no handler", intent.Domain)
		}
		p.logger.Warn("no handler registered for domain, ignoring",
			zap.String("domain", intent.Domain),
			zap.String("intent_id", intent.IntentID),
		)
		return nil
	}

	// Step 3: Authorize.
	// SelfAuthorizingHandler: the handler does its own authorization (e.g. the
	// org domain has per-operation auth: fleet-ops for org create, per-org RBAC
	// for member/invite ops). See docs/architecture/intents-and-authority.md.
	if sa, ok := handler.(SelfAuthorizingHandler); ok {
		if err := sa.AuthorizeIntent(ctx, p.trustSet, intent); err != nil {
			p.logger.Info("self-authorizing handler rejected intent",
				zap.String("actor", intent.Actor),
				zap.String("domain", intent.Domain),
				zap.String("intent_id", intent.IntentID),
				zap.Error(err),
			)
			if p.status != nil {
				p.status.PublishRejection(ctx, intent, err.Error())
			}
			return err
		}
	} else {
		perm := handler.PermissionFor(intent.Op)
		authorized := false
		if fs, ok := handler.(FleetScopedOperationHandler); ok && fs.IsFleetScopedOperation(intent.Op) {
			authorized = p.isFleetOperator(intent.Actor)
		} else if fs, ok := handler.(FleetScopedHandler); ok && fs.IsFleetScoped() {
			// Fleet-scoped domain: check fleet operator identity instead of
			// per-org RBAC. Fleet operators are NOT org members.
			authorized = p.isFleetOperator(intent.Actor)
		} else {
			authorized = p.trustSet.HasPermission(ctx, intent.OrgID, intent.Actor, perm)
		}
		if !authorized {
			if p.trustSet.IsKnownPrincipal(intent.Actor) {
				// Known principal, insufficient permission → publish rejection.
				p.logger.Info("rejecting intent from known principal lacking permission",
					zap.String("actor", intent.Actor),
					zap.String("permission", string(perm)),
					zap.String("intent_id", intent.IntentID),
				)
				if p.status != nil {
					p.status.PublishRejection(ctx, intent, fmt.Sprintf("insufficient permission: %s", perm))
				}
				return fmt.Errorf("insufficient permission: %s", perm)
			}
			// Unknown relay author → silent drop. An in-process
			// caller already has a transport identity and must get a refusal.
			if inProcess {
				return fmt.Errorf("untrusted intent actor %q", intent.Actor)
			}
			p.logger.Debug("dropping intent from untrusted author",
				zap.String("actor", intent.Actor),
				zap.String("intent_id", intent.IntentID),
			)
			return nil
		}
	}

	// Steps 4-5: Reconcile toward desired state (domain handler).
	// The handler implements level-triggered reconciliation: it receives the
	// full desired state and reconciles the entity, regardless of whether it
	// has seen prior events for this coordinate.
	if err := handler.HandleIntent(ctx, intent); err != nil {
		if intent.Domain == kinds.VirtualizationDomain && errors.Is(err, ErrVirtualizationPending) {
			if inProcess {
				return err
			}
			return nil
		}
		if errors.Is(err, ErrBackupRunPending) && intent.Domain == "backup" && intent.Op == "run" {
			// The delivery reconciler owns the sole final 30315 result. A
			// provisional replaceable status could arrive after acceptance and
			// overwrite it when both events share a one-second Nostr timestamp.
			return nil
		}
		if errors.Is(err, ErrBackupRunAdmissionConflict) && intent.Domain == "backup" && intent.Op == "run" {
			// The existing admission's requester/coordinate status must not be
			// replaced by a conflicting request's rejection.
			return err
		}
		p.logger.Warn("intent handler failed",
			zap.String("domain", intent.Domain),
			zap.String("intent_id", intent.IntentID),
			zap.Error(err),
		)
		// An unsigned or mismatched MCP envelope is not a tool request. Do
		// not let it induce a daemon-signed status that cites a fabricated ID.
		if intent.Domain == "tool" && errors.Is(err, errToolApprovalAuthority) {
			return err
		}
		if intent.Domain == "hostname" {
			var superseded *intentSupersededError
			if errors.As(err, &superseded) {
				if p.status == nil {
					return fmt.Errorf("%w: status publisher unavailable", err)
				}
				if statusErr := p.status.PublishSupersededChecked(ctx, intent, err.Error()); statusErr != nil {
					return fmt.Errorf("%w: superseded status publication failed: %w", err, statusErr)
				}
				return err
			}
		}
		if intent.Domain == kinds.VirtualizationDomain || intent.Domain == "hostname" || (intent.Domain == "tool" && (intent.Op == "approval-response" || intent.Op == "request")) {
			if p.status == nil {
				return fmt.Errorf("%w: rejection status publisher is unavailable", err)
			}
			if IsRevisionConflict(err) {
				if statusErr := p.status.PublishConflictChecked(ctx, intent, err.Error()); statusErr != nil {
					return fmt.Errorf("%w: conflict status publication failed: %w", err, statusErr)
				}
				return err
			}
			if statusErr := p.status.PublishRejectionChecked(ctx, intent, err.Error()); statusErr != nil {
				return fmt.Errorf("%w: rejection status publication failed: %w", err, statusErr)
			}
			return err
		}
		if p.status != nil {
			if IsRevisionConflict(err) {
				if _, stateConflict := err.(*intentStateConflictError); stateConflict {
					p.status.PublishConflictReason(ctx, intent, err.Error())
				} else {
					p.status.PublishConflict(ctx, intent)
				}
			} else {
				reason := err.Error()
				if intent.Domain == "secret" {
					reason = secretIntentPublicReason(err)
				}
				p.status.PublishRejection(ctx, intent, reason)
			}
		}
		return err
	}

	// A compute intent has no registry record: its result must be published
	// before deduplication marks it complete, so a failed publication can retry.
	if intent.Evaluation != nil {
		if p.status == nil {
			return fmt.Errorf("intent outcome status publisher is not configured")
		}
		if err := p.status.PublishAcceptedEvaluation(ctx, intent); err != nil {
			return err
		}
	}

	// Step 6: Mark processed (idempotency).
	p.markProcessed(intent)
	if intent.Domain == "backup" && intent.Op == "run" {
		// The ACK-settlement reconciler has already staged the one final
		// status. A replay must not sign another replaceable 30315.
		return nil
	}
	if requiresStrictIntentReplay(intent) {
		if err := p.status.PublishAcceptedChecked(ctx, intent); err != nil {
			return err
		}
		// A checked admission may unlock a separately fenced external effect.
		// Notify only after the signed status has reached the publish quorum;
		// the handler's durable admission row also supports crash recovery.
		if after, ok := handler.(interface {
			AfterAccepted(context.Context, *Intent)
		}); ok {
			after.AfterAccepted(ctx, intent)
		}
		return nil
	}

	// Step 7: Publish canonical state is done by the domain handler.
	if p.status != nil && intent.Evaluation == nil {
		p.status.PublishAccepted(ctx, intent)
	}

	p.logger.Info("intent processed",
		zap.String("domain", intent.Domain),
		zap.String("op", intent.Op),
		zap.String("intent_id", intent.IntentID),
		zap.String("coordinate", intent.Coordinate),
	)
	return nil
}

func secretIntentPublicReason(err error) string {
	switch {
	case IsRevisionConflict(err):
		return "revision_conflict"
	case errors.Is(err, secretstore.ErrUnavailable), errors.Is(err, secretstore.ErrNotConfigured):
		return "store_unavailable"
	case errors.Is(err, secretstore.ErrNotFound), errors.Is(err, secretstore.ErrDenied), errors.Is(err, secretstore.ErrRevoked), errors.Is(err, secretstore.ErrExpired), errors.Is(err, secretstore.ErrVersionMismatch):
		return "invalid_request"
	default:
		return "processing_failed"
	}
}

// IsProcessed reports whether an intent_id has completed the shared pipeline.
// MCP uses this only to distinguish an idempotent replay from a fresh write
// whose previously visible canonical record has not yet advanced.
func (p *IntentProcessor) IsProcessed(intentID string) bool {
	return p.isProcessed(intentID)
}

// ProcessedIntentRecord is the local correlation retained for a completed
// intent. It lets in-process retry transports return the original event ID
// even after a canonical entity has been tombstoned.
type ProcessedIntentRecord struct {
	Actor       string         `json:"actor"`
	OrgID       string         `json:"org_id"`
	Domain      string         `json:"domain"`
	Op          string         `json:"op"`
	Coordinate  string         `json:"coordinate"`
	EventID     string         `json:"event_id"`
	ContentHash string         `json:"content_hash,omitempty"`
	Result      map[string]any `json:"result,omitempty"`
}

// ProcessedIntent returns the durable idempotency marker for an intent ID.
func (p *IntentProcessor) ProcessedIntent(intentID string) *ProcessedIntentRecord {
	if p.store == nil || intentID == "" {
		return nil
	}
	filter := nostr.Filter{Kinds: []nostr.Kind{30078}, Tags: nostr.TagMap{"d": {"intent-processed:" + intentID}}, Limit: 1}
	for marker := range p.store.QueryEvents(filter) {
		var record ProcessedIntentRecord
		if err := json.Unmarshal([]byte(marker.Content), &record); err == nil {
			return &record
		}
	}
	return nil
}

// isFleetOperator reports whether pubkey is a fleet operator.
func (p *IntentProcessor) isFleetOperator(pubkey string) bool {
	for _, pk := range p.trustSet.FleetOps() {
		if pk == pubkey {
			return true
		}
	}
	return false
}

// isProcessed checks whether an intent_id has already been processed.
// Uses the local bbolt store for persistence across restarts.
func (p *IntentProcessor) isProcessed(intentID string) bool {
	if p.store == nil || intentID == "" {
		return false
	}
	filter := nostr.Filter{
		Tags: nostr.TagMap{"intent_id": {intentID}},
	}
	// Look for a stored intent-processed marker in the local store.
	// We use a convention: kind 30078 (NIP-78 app-specific) with
	// d = "intent-processed:<intent_id>".
	filter.Kinds = []nostr.Kind{30078}
	filter.Tags = nostr.TagMap{"d": {"intent-processed:" + intentID}}
	filter.Limit = 1
	for range p.store.QueryEvents(filter) {
		return true
	}
	return false
}

// markProcessed durably records that an intent_id has been processed.
func (p *IntentProcessor) markProcessed(intent *Intent) {
	if p.store == nil || intent == nil || intent.IntentID == "" {
		return
	}
	intentID := intent.IntentID
	result := intent.Result
	if intent.Domain == "deployment" && intent.Op == "preview" {
		// A full preview can contain runtime environment values. The marker is
		// plaintext local state, so never persist that response in it.
		result = nil
	}
	record := ProcessedIntentRecord{Actor: intent.Actor, OrgID: intent.OrgID.String(), Domain: intent.Domain, Op: intent.Op, Coordinate: intent.Coordinate, Result: result}
	if requiresStrictIntentReplay(intent) {
		record.ContentHash = intentContentHash(intent.Content)
	}
	if intent.Event != nil {
		record.EventID = intent.Event.ID.Hex()
	}
	content, _ := json.Marshal(record)
	// Store a kind 30078 marker event in the local store.
	marker := nostr.Event{
		Kind:      30078,
		CreatedAt: nostr.Now(),
		Tags: nostr.Tags{
			{"d", "intent-processed:" + intentID},
			{"intent_id", intentID},
		},
		Content: string(content),
	}
	// The marker doesn't need a real signature; it's local-only.
	// Set a deterministic ID to make it addressable.
	marker.ID = marker.GetID()
	if _, err := p.store.SaveEvent(marker); err != nil {
		p.logger.Warn("failed to persist intent-processed marker",
			zap.String("intent_id", intentID),
			zap.Error(err),
		)
	}
}

func intentContentHash(content map[string]any) string {
	encoded, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

func requiresStrictIntentReplay(intent *Intent) bool {
	switch intent.Domain {
	case kinds.VirtualizationDomain, "hostname":
		return true
	case "hiveci-policy":
		return true
	case "backup":
		return intent.Op == "run"
	case "org":
		return intent.Op == "rekey"
	case "build":
		return intent.Op == "request"
	case "tool":
		return intent.Op == "approval-response" || intent.Op == "request"
	case "llm":
		return isLLMLifecycleIntent(intent)
	case "adoption":
		return intent.Op == "scan"
	case "ml":
		switch intent.Op {
		case "model-import", "recipe-apply", "recipe-run", "inference-deploy", "inference-approval", "inference-rollback":
			return true
		}
	}
	return false
}

type intentReplayConflictError struct{ intentID string }

func (e *intentReplayConflictError) Error() string {
	return "intent_id " + e.intentID + " conflicts with previously accepted content"
}

type intentStateConflictError struct{ message string }

func (e *intentStateConflictError) Error() string { return e.message }

// ParseIntent extracts a validated Intent from a kind 30900 event.
func ParseIntent(ev *nostr.Event) (*Intent, error) {
	if ev == nil {
		return nil, fmt.Errorf("nil event")
	}
	if int(ev.Kind) != 30900 {
		return nil, fmt.Errorf("expected kind 30900, got %d", ev.Kind)
	}

	// Check for bahia-intent tag.
	hasBahiaIntent := false
	for _, tag := range ev.Tags {
		if len(tag) >= 2 && tag[0] == "t" && tag[1] == "bahia-intent" {
			hasBahiaIntent = true
			break
		}
	}
	if !hasBahiaIntent {
		return nil, fmt.Errorf("missing t=bahia-intent tag")
	}

	intent := &Intent{Event: ev}

	// Extract tags.
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			intent.Coordinate = tag[1]
		case "domain":
			intent.Domain = tag[1]
		case "op":
			intent.Op = tag[1]
		case "schema":
			intent.Schema = tag[1]
		case "org":
			parsed, err := uuid.Parse(tag[1])
			if err != nil {
				return nil, fmt.Errorf("invalid org tag: %w", err)
			}
			intent.OrgID = parsed
		case "intent_id":
			intent.IntentID = tag[1]
		}
	}

	// Validate required tags.
	if intent.Coordinate == "" {
		return nil, fmt.Errorf("missing d tag")
	}
	if intent.Domain == "" {
		return nil, fmt.Errorf("missing domain tag")
	}
	if intent.IntentID == "" {
		return nil, fmt.Errorf("missing intent_id tag")
	}
	if intent.OrgID == uuid.Nil && (intent.Domain != "org" || intent.Op != "rekey") && intent.Domain != "dns" && intent.Domain != "ml" && intent.Domain != "worker" &&
		intent.Domain != "adoption" && intent.Domain != "tool" && intent.Domain != "security" && intent.Domain != "sbom" && intent.Domain != "relay" && intent.Domain != "hiveci-policy" {
		return nil, fmt.Errorf("missing or invalid org tag")
	}

	// Parse content.
	if ev.Content != "" {
		var content map[string]interface{}
		decoder := json.NewDecoder(strings.NewReader(ev.Content))
		decoder.UseNumber()
		if err := decoder.Decode(&content); err != nil {
			return nil, fmt.Errorf("invalid content JSON: %w", err)
		}
		var trailing any
		if err := decoder.Decode(&trailing); err != io.EOF {
			return nil, fmt.Errorf("invalid content JSON: trailing data")
		}
		intent.Content = content

		// Check for expected_updated_at in content.
		if raw, ok := content["expected_updated_at"]; ok {
			revision, err := parseIntentRevision(raw)
			if err != nil {
				return intent, err
			}
			intent.ExpectedUpdatedAt = revision
		}
	}

	// Default op.
	if intent.Op == "" {
		intent.Op = "update"
	}

	return intent, nil
}

// parseIntentRevision accepts the wire representation of a canonical updated_at.
// Numeric epochs have no defined unit in the intent protocol and are rejected.
func parseIntentRevision(raw any) (*time.Time, error) {
	value, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("invalid expected_updated_at: must be an RFC3339 timestamp string, got %T", raw)
	}
	revision, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, fmt.Errorf("invalid expected_updated_at: %w", err)
	}
	return &revision, nil
}

// RevisionMatches compares an intent token with the precision published in
// canonical records (Postgres timestamptz microseconds).
func (intent *Intent) RevisionMatches(recordUpdatedAt time.Time) bool {
	return intent.ExpectedUpdatedAt != nil && domain.SameRevision(recordUpdatedAt, *intent.ExpectedUpdatedAt)
}

// IntentDomainEnabled reports whether a domain is in the enabled set.
func IntentDomainEnabled(enabledDomains []string, domain string) bool {
	for _, d := range enabledDomains {
		if strings.EqualFold(d, domain) {
			return true
		}
	}
	return false
}

// RegisteredIntentDomains is the set of intent handlers wired in app.New.
// Keep this list in sync with every RegisterHandler call in internal/app/app.go.
var RegisteredIntentDomains = []string{
	"service", "environment", "policy", "package", "backup", "llm", "ml",
	"dns", "worker", "deployment", "runtime", "org", "secret", "notification",
	"artifact", "adoption",
	"build", "tool",
	"security", "sbom", "relay", "virtualization", "hiveci-policy", "hostname",
}

// BuildEnabledDomains enables every registered domain except explicit opt-outs.
func BuildEnabledDomains(disabled []string) map[string]bool {
	m := make(map[string]bool, len(RegisteredIntentDomains))
	for _, domain := range RegisteredIntentDomains {
		m[domain] = true
	}
	for _, domain := range disabled {
		delete(m, strings.ToLower(strings.TrimSpace(domain)))
	}
	return m
}
