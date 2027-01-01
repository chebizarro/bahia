package soulfactory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"fiatjaf.com/nostr"

	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
)

const (
	OpenClawControllerListKind   = nostr.Kind(30000)
	OpenClawControllerListDTag   = "service:openclaw-soulfactory-sidecar:controllers"
	OpenClawControllerServiceID  = "openclaw-soulfactory-sidecar"
	OpenClawControllerListSchema = "cascadia.config.membership.v1"
)

var openClawSoulFactoryMethods = []string{
	RuntimeMethodProvision,
	RuntimeMethodUpdate,
	RuntimeMethodSuspend,
	RuntimeMethodResume,
	RuntimeMethodRedeploy,
	RuntimeMethodRevoke,
	RuntimeMethodAvatarGenerate,
	RuntimeMethodAvatarSet,
	RuntimeMethodAvatarList,
	RuntimeMethodAvatarStatus,
	RuntimeMethodVoiceConfigure,
	RuntimeMethodVoicePreview,
	RuntimeMethodVoiceSample,
	RuntimeMethodVoiceList,
	RuntimeMethodMemoryConfigure,
	RuntimeMethodMemoryStatus,
	RuntimeMethodMemoryReindex,
	RuntimeMethodPersonaConfigure,
	RuntimeMethodPersonaPreview,
	RuntimeMethodPersonaUpdate,
	RuntimeMethodConfigReload,
}

var openClawCommandDriverDefaultMethods = []string{
	RuntimeMethodProvision,
	RuntimeMethodUpdate,
	RuntimeMethodPersonaUpdate,
	RuntimeMethodConfigReload,
	RuntimeMethodMemoryReindex,
	RuntimeMethodRedeploy,
	RuntimeMethodRevoke,
}

// OpenClawControlDriver is the owned sidecar seam into local OpenClaw control
// surfaces. Implementations may wrap OpenClaw CLI/gateway-local commands,
// plugin SDK entrypoints, or test fakes, but must not expose REST lifecycle
// control for SoulFactory.
type OpenClawControlDriver interface {
	Methods() []string
	Execute(context.Context, OpenClawControlInvocation) (*OpenClawControlOutcome, error)
}

type OpenClawControlInvocation struct {
	Event    *nostr.Event           `json:"-"`
	Envelope RuntimeControlEnvelope `json:"envelope"`
	Method   string                 `json:"method"`
	AgentID  string                 `json:"agent_id"`
	SoulID   string                 `json:"soul_id"`
	SpecHash string                 `json:"spec_hash"`
	Params   map[string]interface{} `json:"params"`
}

type OpenClawControlOutcome struct {
	Status string                 `json:"status"`
	Result map[string]interface{} `json:"result,omitempty"`
	Error  *RuntimeControlError   `json:"error"`
}

type OpenClawCommandDriver struct {
	Command     string
	Args        []string
	Dir         string
	Env         []string
	MethodsList []string
}

func (d OpenClawCommandDriver) Methods() []string {
	if len(d.MethodsList) > 0 {
		return uniqueStrings(d.MethodsList)
	}
	return append([]string{}, openClawCommandDriverDefaultMethods...)
}

func (d OpenClawCommandDriver) Execute(ctx context.Context, invocation OpenClawControlInvocation) (*OpenClawControlOutcome, error) {
	if strings.TrimSpace(d.Command) == "" {
		return nil, fmt.Errorf("openclaw command driver is not configured")
	}
	payload, err := json.Marshal(invocation)
	if err != nil {
		return nil, fmt.Errorf("marshal OpenClaw invocation: %w", err)
	}
	cmd := exec.CommandContext(ctx, d.Command, d.Args...)
	cmd.Dir = d.Dir
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = append(os.Environ(), d.Env...)
	cmd.Env = append(cmd.Env,
		"SOULFACTORY_METHOD="+invocation.Method,
		"SOULFACTORY_AGENT_ID="+invocation.AgentID,
		"SOULFACTORY_SPEC_HASH="+invocation.SpecHash,
	)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("openclaw command failed: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	var outcome OpenClawControlOutcome
	if err := json.Unmarshal(bytes.TrimSpace(out), &outcome); err != nil {
		return nil, fmt.Errorf("parse openclaw command result: %w", err)
	}
	return normalizeOpenClawOutcome(invocation, &outcome), nil
}

type OpenClawSidecarConfig struct {
	Runtime                  domain.RuntimeTarget
	RuntimePubkey            string
	Signer                   soulClientSigner
	TrustedControllerPubkeys []string
	ControllerPolicy         OpenClawControllerPolicy
	Identifier               string
	Relays                   []string
	RelayHints               domain.SoulRelayPolicySpec
	Transport                RuntimeAdapterTransport
	Driver                   OpenClawControlDriver
	IdempotencyStore         OpenClawIdempotencyStore
	Logger                   *zap.Logger
	Now                      func() time.Time
	CapabilityAdditionalTags nostr.Tags
}

type OpenClawSidecar struct {
	runtime             domain.RuntimeTarget
	serviceID           string
	controllerListDTag  string
	runtimePubkey       string
	signer              soulClientSigner
	controllerPolicy    OpenClawControllerPolicy
	identifier          string
	relays              []string
	relayHints          domain.SoulRelayPolicySpec
	transport           RuntimeAdapterTransport
	driver              OpenClawControlDriver
	store               OpenClawIdempotencyStore
	logger              *zap.Logger
	now                 func() time.Time
	methods             []string
	capabilityTags      nostr.Tags
	readinessMu         sync.RWMutex
	capabilityPublished bool
	subscriptionEOSE    bool
	lastReadinessError  string

	// inFlight tracks idempotency keys whose Execute is still running.
	// A re-drive (restart rebuild) with the same idempotency key while the
	// original is still executing waits for the in-flight result instead of
	// executing a second time. See the runtime-contract comment below.
	inFlightMu sync.Mutex
	inFlight   map[string]chan struct{}
}

type OpenClawSidecarReadiness struct {
	Ready               bool   `json:"ready"`
	CapabilityPublished bool   `json:"capability_published"`
	SubscriptionEOSE    bool   `json:"subscription_eose"`
	LastError           string `json:"last_error,omitempty"`
}

func NewOpenClawSidecar(config OpenClawSidecarConfig) (*OpenClawSidecar, error) {
	if config.Runtime == "" {
		config.Runtime = domain.RuntimeTargetOpenClaw
	}
	if config.Runtime != domain.RuntimeTargetOpenClaw && config.Runtime != domain.RuntimeTargetFleetWorker {
		return nil, fmt.Errorf("unsupported sidecar runtime %q", config.Runtime)
	}
	serviceID, controllerListDTag := OpenClawControllerServiceID, OpenClawControllerListDTag
	if config.Runtime == domain.RuntimeTargetFleetWorker {
		serviceID = "fleet-worker-soulfactory-sidecar"
		controllerListDTag = "service:" + serviceID + ":controllers"
	}
	if strings.TrimSpace(config.RuntimePubkey) == "" {
		return nil, fmt.Errorf("OpenClaw runtime pubkey is required")
	}
	if config.Signer == nil {
		return nil, fmt.Errorf("OpenClaw runtime signer is required")
	}
	if config.Driver == nil {
		return nil, fmt.Errorf("OpenClaw sidecar control driver is required")
	}
	controllerPolicy := config.ControllerPolicy
	if controllerPolicy == nil {
		var err error
		controllerPolicy, err = newMemoryOpenClawControllerPolicy(config.TrustedControllerPubkeys)
		if err != nil {
			return nil, err
		}
	}
	if len(controllerPolicy.Controllers()) == 0 {
		return nil, fmt.Errorf("at least one trusted SoulFactory controller pubkey is required")
	}
	logger := config.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	methods := uniqueStrings(config.Driver.Methods())
	if len(methods) == 0 {
		return nil, fmt.Errorf("OpenClaw sidecar driver must support at least one SoulFactory method")
	}
	if config.Runtime == domain.RuntimeTargetFleetWorker && (len(methods) != 1 || methods[0] != RuntimeMethodProvision) {
		return nil, fmt.Errorf("fleet-worker sidecar supports provision only")
	}
	sort.Strings(methods)
	identifier := strings.TrimSpace(config.Identifier)
	if identifier == "" {
		identifier = serviceID
	}
	store := config.IdempotencyStore
	if store == nil {
		store = NewMemoryOpenClawIdempotencyStore()
	}
	transport := config.Transport
	if transport == nil {
		relays := normalizeSoulRelays(config.Relays)
		if len(relays) == 0 {
			return nil, fmt.Errorf("at least one relay is required when no sidecar transport is supplied")
		}
		relayClient, err := NewRelayClient(relays, WithRelaySigner(config.Signer), WithRelayLogger(logger))
		if err != nil {
			return nil, err
		}
		transport = relayClient
	}
	return &OpenClawSidecar{
		runtime: config.Runtime, serviceID: serviceID, controllerListDTag: controllerListDTag,
		runtimePubkey:    strings.TrimSpace(config.RuntimePubkey),
		signer:           config.Signer,
		controllerPolicy: controllerPolicy,
		identifier:       identifier,
		relays:           normalizeSoulRelays(config.Relays),
		relayHints:       config.RelayHints,
		transport:        transport,
		driver:           config.Driver,
		store:            store,
		logger:           logger.With(zap.String("component", "openclaw-soulfactory-sidecar")),

		now:            firstNowFunc(config.Now),
		methods:        methods,
		capabilityTags: append(nostr.Tags{}, config.CapabilityAdditionalTags...),
	}, nil
}

func (s *OpenClawSidecar) Close() {
	if s != nil && s.transport != nil {
		s.transport.Close()
	}
}

func (s *OpenClawSidecar) isTrustedController(pubkey string) bool {
	for _, trusted := range s.controllerPolicy.Controllers() {
		if trusted == strings.ToLower(strings.TrimSpace(pubkey)) {
			return true
		}
	}
	return false
}

func (s *OpenClawSidecar) ReloadControllerPolicy() error {
	if s == nil || s.controllerPolicy == nil {
		return fmt.Errorf("controller policy is not configured")
	}
	return s.controllerPolicy.Reload()
}

type controllerPolicyIntent struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  struct {
		Pubkey string `json:"pubkey"`
	} `json:"params"`
}

func (s *OpenClawSidecar) HandleControllerTrustList(ctx context.Context, event *nostr.Event) error {
	if event == nil || event.Kind != OpenClawControllerListKind || !validSignedEvent(event) {
		return fmt.Errorf("invalid signed NIP-51 controller trust list")
	}
	if !s.isTrustedController(event.PubKey.Hex()) {
		return fmt.Errorf("controller trust-list author is not currently trusted")
	}
	dTag, err := requiredSingleTag(event.Tags, "d")
	if err != nil || dTag != s.controllerListDTag {
		return fmt.Errorf("invalid controller trust-list d tag")
	}
	serviceID, err := requiredSingleTag(event.Tags, "service")
	if err != nil || serviceID != s.serviceID {
		return fmt.Errorf("invalid controller trust-list service tag")
	}
	scope, err := requiredSingleTag(event.Tags, "scope")
	if err != nil || !validControllerConfigScope(scope) {
		return fmt.Errorf("invalid controller trust-list scope")
	}
	schema, err := requiredSingleTag(event.Tags, "schema")
	if err != nil || schema != OpenClawControllerListSchema {
		return fmt.Errorf("unsupported controller trust-list schema")
	}
	versionTag, err := requiredSingleTag(event.Tags, "version")
	if err != nil {
		return err
	}
	version, err := strconv.Atoi(versionTag)
	if err != nil || version < 1 {
		return fmt.Errorf("controller trust-list version must be a positive integer")
	}
	var content struct {
		ServiceID string `json:"service_id"`
		Scope     string `json:"scope"`
		Version   int    `json:"version"`
		Schema    string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(event.Content), &content); err != nil {
		return fmt.Errorf("parse controller trust-list content: %w", err)
	}
	if content.ServiceID != serviceID || content.Scope != scope || content.Version != version || content.Schema != schema {
		return fmt.Errorf("controller trust-list tag/content mismatch")
	}
	controllers := make([]string, 0)
	for _, tag := range event.Tags {
		if len(tag) >= 2 && tag[0] == "p" {
			controllers = append(controllers, tag[1])
		}
	}
	if len(controllers) == 0 {
		return fmt.Errorf("controller trust list requires at least one p tag")
	}
	if err := s.controllerPolicy.ApplyList(controllers, event.PubKey.Hex(), event.ID.Hex(), version, int64(event.CreatedAt)); err != nil {
		return err
	}
	if err := s.PublishCapability(ctx); err != nil {
		return fmt.Errorf("publish capability after controller trust-list apply: %w", err)
	}
	return nil
}

func requiredSingleTag(tags nostr.Tags, name string) (string, error) {
	value := ""
	count := 0
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == name {
			count++
			value = strings.TrimSpace(tag[1])
		}
	}
	if count != 1 || value == "" {
		return "", fmt.Errorf("controller trust list requires exactly one %s tag", name)
	}
	return value, nil
}

func validControllerConfigScope(scope string) bool {
	return scope == "prod" || scope == "staging" || scope == "fleet" ||
		(strings.HasPrefix(scope, "host:") && len(strings.TrimPrefix(scope, "host:")) > 0)
}

func (s *OpenClawSidecar) HandleControllerPolicyIntent(ctx context.Context, event *nostr.Event) error {
	if event == nil || event.Kind != nostr.Kind(kinds.ContextVMMessage) || !validSignedEvent(event) {
		return fmt.Errorf("invalid signed controller policy intent")
	}
	if tagValue(event.Tags, tagPubkey) != s.runtimePubkey {
		return fmt.Errorf("controller policy intent is not addressed to this runtime")
	}
	if !s.isTrustedController(event.PubKey.Hex()) {
		return fmt.Errorf("controller policy intent signer is not trusted")
	}
	var intent controllerPolicyIntent
	if err := json.Unmarshal([]byte(event.Content), &intent); err != nil {
		return fmt.Errorf("parse controller policy intent: %w", err)
	}
	if intent.JSONRPC != "2.0" || len(intent.ID) == 0 ||
		(intent.Method != OpenClawControllerGrantMethod &&
			intent.Method != OpenClawControllerRevokeMethod) ||
		tagValue(event.Tags, tagMethod) != intent.Method {
		return fmt.Errorf("invalid controller policy ContextVM method")
	}
	if err := s.controllerPolicy.Apply(
		intent.Method, intent.Params.Pubkey, event.ID.Hex(), int64(event.CreatedAt)); err != nil {
		return err
	}
	capabilityPublished := s.PublishCapability(ctx) == nil
	response, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      intent.ID,
		"result": map[string]interface{}{
			"applied":              true,
			"capability_published": capabilityPublished,
			"controller_count":     len(s.controllerPolicy.Controllers()),
		},
	})
	if err != nil {
		return err
	}
	reply := nostr.Event{
		Kind:      nostr.Kind(kinds.ContextVMMessage),
		CreatedAt: nostr.Timestamp(s.now().Unix()),
		Tags: nostr.Tags{
			{tagPubkey, event.PubKey.Hex()},
			{tagEvent, event.ID.Hex()},
			{tagMethod, intent.Method},
		},
		Content: string(response),
	}
	if err := signGoNostrEvent(ctx, s.signer, &reply); err != nil {
		return fmt.Errorf("sign controller policy response: %w", err)
	}
	accepted, err := s.transport.Publish(ctx, reply)
	if err != nil {
		return fmt.Errorf("publish controller policy response: %w", err)
	}
	if accepted == 0 {
		return fmt.Errorf("controller policy response was not accepted by any relay")
	}
	return nil
}

// topologyNotifier is an optional interface implemented by transports backed
// by a relay pool. It allows the sidecar to wait for relay topology changes
// (connect/remove) before resubscribing after a GaveUp error.
type topologyNotifier interface {
	WaitForTopologyChange(ctx context.Context) error
}

func (s *OpenClawSidecar) Run(ctx context.Context) error {
	s.resetReadiness()
	defer s.clearSubscriptionReadiness()
	if err := s.PublishCapability(ctx); err != nil {
		s.setReadinessError(err)
		return err
	}
	// Authors are intentionally not fixed in the relay filter: persisted grants
	// must take effect without rebuilding the subscription. Every event remains
	// narrowly addressed and is signature-checked against the live policy.
	filters := []nostr.Filter{
		{
			Kinds: []nostr.Kind{nostr.Kind(domain.KindRuntimeControlRequest)},
			Tags: nostr.TagMap{
				tagPubkey: []string{s.runtimePubkey},
				tagSchema: []string{domain.SoulFactoryRuntimeControlSchema},
				tagMethod: s.methods,
			},
		},
		{
			Kinds: []nostr.Kind{OpenClawControllerListKind},
			Tags: nostr.TagMap{
				"d": []string{s.controllerListDTag},
			},
		},
		{
			Kinds: []nostr.Kind{nostr.Kind(kinds.ContextVMMessage)},
			Tags: nostr.TagMap{
				tagPubkey: []string{s.runtimePubkey},
				tagMethod: []string{
					OpenClawControllerGrantMethod,
					OpenClawControllerRevokeMethod,
				},
			},
		},
	}
	for {
		if err := s.subscribeAndConsume(ctx, filters); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		// GaveUp was handled and topology changed; resubscribe
	}
}

func (s *OpenClawSidecar) subscribeAndConsume(ctx context.Context, filters []nostr.Filter) error {
	sub, err := s.transport.SubscribeAllWithEOSE(ctx, filters)
	if err != nil {
		s.setReadinessError(err)
		return fmt.Errorf("subscribe OpenClaw SoulFactory sidecar: %w", err)
	}
	defer sub.Close()
	eose := sub.EndOfStoredEvents
	// The subscription itself is long-lived; the backfill deadline only bounds
	// how long readiness stays silent about relays that have not answered.
	backfillDeadline := time.NewTimer(relayStoredEventsTimeout)
	defer backfillDeadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-backfillDeadline.C:
			if eose != nil {
				err := sub.StoredEventsIncomplete(context.DeadlineExceeded)
				s.logger.Warn("OpenClaw SoulFactory sidecar backfill still incomplete", zap.Error(err))

				s.setReadinessError(err)
			}
		case <-eose:
			eose = nil
			if err := sub.StoredEventsIncomplete(nil); err != nil {
				s.logger.
					// A relay CLOSED the REQ: control requests it holds are unseen.
					Warn("OpenClaw SoulFactory sidecar backfill incomplete", zap.Error(err))

				s.setReadinessError(err)
				continue
			}
			s.logger.Info("OpenClaw SoulFactory sidecar backfill complete")
			s.markSubscriptionEOSE()
		case event, ok := <-sub.Events:
			if !ok {
				if gaveUp := sub.GaveUp(); gaveUp != nil {
					s.logger.Error("OpenClaw SoulFactory sidecar subscription gave up — waiting for topology change", zap.NamedError("error", gaveUp))

					s.setReadinessError(gaveUp)
					if tn, ok := s.transport.(topologyNotifier); ok {
						if err := tn.WaitForTopologyChange(ctx); err != nil {
							return err
						}
						return nil // outer loop will resubscribe
					}
					return fmt.Errorf("OpenClaw SoulFactory sidecar subscription gave up: %w", gaveUp)
				}
				err := fmt.Errorf("OpenClaw SoulFactory sidecar subscription closed")
				s.setReadinessError(err)
				return err
			}
			var err error
			if event.Kind == OpenClawControllerListKind {
				err = s.HandleControllerTrustList(ctx, event)
			} else if event.Kind == nostr.Kind(kinds.ContextVMMessage) {
				err = s.HandleControllerPolicyIntent(ctx, event)
			} else {
				_, err = s.HandleControlEvent(ctx, event)
			}
			if err != nil {
				s.logger.Warn("OpenClaw SoulFactory request rejected or failed", zap.Any("event", event.ID), zap.Error(err))

			}
		}
	}
}

func (s *OpenClawSidecar) PublishCapability(ctx context.Context) error {
	event, err := s.BuildCapabilityEvent(ctx)
	if err != nil {
		return err
	}
	accepted, err := s.transport.Publish(ctx, *event)
	if err != nil {
		return fmt.Errorf("publish OpenClaw runtime capability: %w", err)
	}
	if accepted == 0 {
		return fmt.Errorf("OpenClaw runtime capability was not accepted by any relay")
	}
	s.markCapabilityPublished()
	return nil
}

func (s *OpenClawSidecar) Readiness() OpenClawSidecarReadiness {
	if s == nil {
		return OpenClawSidecarReadiness{LastError: "sidecar is not configured"}
	}
	s.readinessMu.RLock()
	defer s.readinessMu.RUnlock()
	return OpenClawSidecarReadiness{
		Ready:               s.capabilityPublished && s.subscriptionEOSE,
		CapabilityPublished: s.capabilityPublished,
		SubscriptionEOSE:    s.subscriptionEOSE,
		LastError:           s.lastReadinessError,
	}
}

func (s *OpenClawSidecar) markCapabilityPublished() {
	s.readinessMu.Lock()
	s.capabilityPublished = true
	s.lastReadinessError = ""
	s.readinessMu.Unlock()
}

func (s *OpenClawSidecar) markSubscriptionEOSE() {
	s.readinessMu.Lock()
	s.subscriptionEOSE = true
	s.lastReadinessError = ""
	s.readinessMu.Unlock()
}

func (s *OpenClawSidecar) setReadinessError(err error) {
	s.readinessMu.Lock()
	if err != nil {
		s.lastReadinessError = err.Error()
	}
	s.readinessMu.Unlock()
}

func (s *OpenClawSidecar) resetReadiness() {
	s.readinessMu.Lock()
	s.capabilityPublished = false
	s.subscriptionEOSE = false
	s.lastReadinessError = ""
	s.readinessMu.Unlock()
}

func (s *OpenClawSidecar) clearSubscriptionReadiness() {
	s.readinessMu.Lock()
	s.subscriptionEOSE = false
	s.readinessMu.Unlock()
}

func (s *OpenClawSidecar) BuildCapabilityEvent(ctx context.Context) (*nostr.Event, error) {
	controllers := s.controllerPolicy.Controllers()
	content, err := json.Marshal(map[string]interface{}{
		"schema":             domain.SoulFactoryRuntimeCapabilitySchema,
		"runtime":            string(s.runtime),
		"methods":            s.methods,
		"control_schema":     domain.SoulFactoryRuntimeControlSchema,
		"controller_pubkeys": controllers,
		"relay_hints": map[string]interface{}{
			"read":    s.relayHints.Read,
			"write":   s.relayHints.Write,
			"control": s.relayHints.Control,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal OpenClaw capability: %w", err)
	}
	tags := nostr.Tags{
		{tagParameterizedD, s.identifier},
		{tagRuntime, string(s.runtime)},
		{tagSchema, domain.SoulFactoryRuntimeCapabilitySchema},
		{"control-schema", domain.SoulFactoryRuntimeControlSchema},
	}
	for _, method := range s.methods {
		tags = append(tags, nostr.Tag{tagMethod, method})
	}
	for _, controller := range controllers {
		tags = append(tags, nostr.Tag{"controller", controller})
	}
	appendRelayTags := func(scope string, relays []string) {
		for _, relay := range normalizeSoulRelays(relays) {
			tags = append(tags, nostr.Tag{"relay", relay, scope})
		}
	}
	appendRelayTags("read", s.relayHints.Read)
	appendRelayTags("write", s.relayHints.Write)
	appendRelayTags("control", s.relayHints.Control)
	tags = append(tags, s.capabilityTags...)
	event := &nostr.Event{Kind: nostr.Kind(domain.KindRuntimeCapability), CreatedAt: nostr.Timestamp(s.now().Unix()), Tags: tags, Content: string(content)}
	if err := signGoNostrEvent(ctx, s.signer, event); err != nil {
		return nil, fmt.Errorf("sign OpenClaw capability: %w", err)
	}
	if event.PubKey.Hex() != s.runtimePubkey {
		return nil, fmt.Errorf("OpenClaw capability signed by %s, want runtime pubkey %s", event.PubKey.Hex(), s.runtimePubkey)
	}
	return event, nil
}

func (s *OpenClawSidecar) HandleControlEvent(ctx context.Context, event *nostr.Event) (*RuntimeControlResultEnvelope, error) {
	// A relay replays stored requests on every reconnect. A request event is
	// answered once; a controller that wants the result again sends a new
	// request with the same idempotency key.
	if event != nil && s.store.Answered(event.ID.Hex()) {
		return nil, nil
	}
	request, validationErr := s.ValidateControlEvent(event)
	if validationErr != nil {
		if request != nil && request.Envelope != nil {
			result, publishErr := s.publishRejected(ctx, event, *request.Envelope, validationErr)
			if publishErr != nil {
				return result, publishErr
			}
			return result, fmt.Errorf("%s: %s", validationErr.Code, validationErr.Message)
		}
		return nil, fmt.Errorf("%s: %s", validationErr.Code, validationErr.Message)
	}
	fingerprint := request.Fingerprint()
	if cached, ok := s.store.Get(request.Envelope.IdempotencyKey); ok {
		if cached.Fingerprint != fingerprint {
			conflict := &RuntimeControlError{Code: "duplicate_conflict", Message: "idempotency key was reused for a conflicting OpenClaw request", Retryable: false}
			return s.publishRejected(ctx, event, *request.Envelope, conflict)
		}
		return s.publishOutcome(ctx, event, *request.Envelope, cached.Outcome)
	}
	// Runtime idempotency-key contract:
	//
	// The sidecar stores a completed result keyed by IdempotencyKey, so a
	// re-drive with the same key after the original completed replays the
	// cached result. But a re-drive that arrives while the original is still
	// executing would find no cached entry and start a second execution: the
	// store is post-execution only. This matters for restart re-drives where
	// the SoulFactory restarts while the runtime keeps running.
	//
	// Guard: track in-flight keys. When a second request with the same key
	// arrives while the first is executing, wait for the first to finish and
	// then return the cached result.
	idemKey := request.Envelope.IdempotencyKey
	s.inFlightMu.Lock()
	if s.inFlight == nil {
		s.inFlight = make(map[string]chan struct{})
	}
	if wait, running := s.inFlight[idemKey]; running {
		s.inFlightMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// The original finished; return its cached result.
		if cached, ok := s.store.Get(idemKey); ok {
			return s.publishOutcome(ctx, event, *request.Envelope, cached.Outcome)
		}
		// Original finished without a cached result (shouldn't happen). Fall
		// through to execute.
		s.inFlightMu.Lock()
	}
	done := make(chan struct{})
	s.inFlight[idemKey] = done
	s.inFlightMu.Unlock()
	defer func() {
		close(done)
		s.inFlightMu.Lock()
		delete(s.inFlight, idemKey)
		s.inFlightMu.Unlock()
	}()
	invocation := OpenClawControlInvocation{
		Event:    event,
		Envelope: *request.Envelope,
		Method:   request.Envelope.Method,
		AgentID:  request.Envelope.Target.AgentID,
		SoulID:   request.Envelope.Soul.ID,
		SpecHash: request.Envelope.Soul.SpecHash,
		Params:   request.Envelope.Params,
	}
	outcome, err := s.driver.Execute(ctx, invocation)
	if err != nil {
		outcome = &OpenClawControlOutcome{Status: "failed", Error: &RuntimeControlError{Code: "execution_failed", Message: err.Error(), Retryable: true}}
	}
	outcome = normalizeOpenClawOutcome(invocation, outcome)
	if err := s.store.Put(request.Envelope.IdempotencyKey, OpenClawStoredResult{Fingerprint: fingerprint, Outcome: outcome}); err != nil {
		persisted := &OpenClawControlOutcome{Status: "failed", Error: &RuntimeControlError{Code: "execution_failed", Message: "persist OpenClaw idempotency result: " + err.Error(), Retryable: true}}
		return s.publishOutcome(ctx, event, *request.Envelope, persisted)
	}
	return s.publishOutcome(ctx, event, *request.Envelope, outcome)
}

type OpenClawValidatedRequest struct {
	Event    *nostr.Event
	Envelope *RuntimeControlEnvelope
}

func (r OpenClawValidatedRequest) Fingerprint() string {
	if r.Envelope == nil {
		return ""
	}
	data, err := json.Marshal(r.Envelope)
	if err != nil {
		parts := []string{
			r.Envelope.Controller.Pubkey,
			r.Envelope.Method,
			r.Envelope.Operator.RequestEvent,
			r.Envelope.Target.RuntimePubkey,
			r.Envelope.Target.AgentID,
			r.Envelope.Soul.ID,
			r.Envelope.Soul.SpecHash,
			fmt.Sprint(r.Envelope.Params),
		}
		return strings.Join(parts, "\x00")
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *OpenClawSidecar) ValidateControlEvent(event *nostr.Event) (*OpenClawValidatedRequest, *RuntimeControlError) {
	if event == nil {
		return nil, controlError("invalid_schema", "nil runtime control request", false)
	}
	if event.Kind != nostr.Kind(domain.KindRuntimeControlRequest) {
		return nil, controlError("invalid_schema", fmt.Sprintf("unexpected runtime control kind %d", event.Kind), false)
	}
	if !validSignedEvent(event) {
		return nil, controlError("invalid_signature", "runtime control request has invalid id, signature, or timestamp", false)
	}
	envelope, err := ParseRuntimeControlRequestEvent(event)
	if err != nil {
		return nil, controlError("invalid_schema", err.Error(), false)
	}
	request := &OpenClawValidatedRequest{Event: event, Envelope: envelope}
	if event.PubKey.Hex() == s.runtimePubkey {
		return request, controlError("unauthorized_controller", "runtime must not accept self-authored control requests", false)
	}
	for _, tag := range []string{tagPubkey, tagMethod, tagEvent, tagSoul, tagAgentID, "controller", tagIdempotencyKey, tagSpecHash, tagSchema} {
		if tagValue(event.Tags, tag) == "" {
			return request, controlError("missing_required_tag", "missing required tag: "+tag, false)
		}
	}
	if envelope.Schema != domain.SoulFactoryRuntimeControlSchema || tagValue(event.Tags, tagSchema) != domain.SoulFactoryRuntimeControlSchema {
		return request, controlError("unsupported_schema_version", "unsupported SoulFactory runtime control schema", false)
	}
	if envelope.Target.Runtime != s.runtime {
		return request, controlError("misaddressed_request", "request target runtime is not "+string(s.runtime), false)
	}
	if tagValue(event.Tags, tagPubkey) != s.runtimePubkey || envelope.Target.RuntimePubkey != s.runtimePubkey {
		return request, controlError("misaddressed_request", "request is not addressed to this OpenClaw runtime pubkey", false)
	}
	if tagValue(event.Tags, "controller") != envelope.Controller.Pubkey || envelope.Controller.Pubkey != event.PubKey.Hex() {
		return request, controlError("unauthorized_controller", "controller tag/content must match the signing pubkey", false)
	}
	if !s.isTrustedController(event.PubKey.Hex()) {
		return request, controlError("unauthorized_controller", "controller pubkey is not trusted by this OpenClaw sidecar", false)
	}
	if !stringInSlice(envelope.Method, s.methods) || tagValue(event.Tags, tagMethod) != envelope.Method {
		return request, controlError("unsupported_method", "SoulFactory method is not supported by this OpenClaw sidecar", false)
	}
	if tagValue(event.Tags, tagEvent) != envelope.Operator.RequestEvent || envelope.Operator.RequestEvent == "" || envelope.Operator.Pubkey == "" {
		return request, controlError("invalid_schema", "operator pubkey and request event correlation are required", false)
	}
	if tagValue(event.Tags, tagSoul) != envelope.Soul.ID || envelope.Soul.ID == "" {
		return request, controlError("invalid_schema", "soul tag/content mismatch", false)
	}
	if tagValue(event.Tags, tagAgentID) != envelope.Target.AgentID || envelope.Target.AgentID == "" {
		return request, controlError("invalid_schema", "agent-id tag/content mismatch", false)
	}
	if tagValue(event.Tags, tagIdempotencyKey) != envelope.IdempotencyKey || envelope.IdempotencyKey == "" {
		return request, controlError("invalid_schema", "idempotency-key tag/content mismatch", false)
	}
	if tagValue(event.Tags, tagSpecHash) != envelope.Soul.SpecHash || envelope.Soul.SpecHash == "" {
		return request, controlError("spec_hash_mismatch", "spec-hash tag/content mismatch", false)
	}
	if envelope.RequestedAt != 0 {
		now := s.now().Unix()
		if envelope.RequestedAt > now+600 || envelope.RequestedAt < now-365*24*60*60 {
			return request, controlError("stale_request", "runtime control requested_at is outside policy window", false)
		}
	}
	if err := validateOpenClawMethodParams(envelope.Method, envelope.Params); err != nil {
		return request, err
	}
	return request, nil
}

func (s *OpenClawSidecar) publishRejected(ctx context.Context, requestEvent *nostr.Event, envelope RuntimeControlEnvelope, ctrlErr *RuntimeControlError) (*RuntimeControlResultEnvelope, error) {
	outcome := &OpenClawControlOutcome{Status: "rejected", Error: ctrlErr}
	return s.publishOutcome(ctx, requestEvent, envelope, outcome)
}

func (s *OpenClawSidecar) publishOutcome(ctx context.Context, requestEvent *nostr.Event, envelope RuntimeControlEnvelope, outcome *OpenClawControlOutcome) (*RuntimeControlResultEnvelope, error) {
	outcome = normalizeOpenClawOutcome(OpenClawControlInvocation{Envelope: envelope, Method: envelope.Method, AgentID: envelope.Target.AgentID, SoulID: envelope.Soul.ID, SpecHash: envelope.Soul.SpecHash, Params: envelope.Params}, outcome)
	result := RuntimeControlResultEnvelope{
		Schema:               domain.SoulFactoryRuntimeControlSchema,
		Method:               envelope.Method,
		IdempotencyKey:       envelope.IdempotencyKey,
		RequestEvent:         requestEvent.ID.Hex(),
		OperatorRequestEvent: envelope.Operator.RequestEvent,
		Status:               outcome.Status,
		Result:               outcome.Result,
		Error:                outcome.Error,
	}
	content, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal OpenClaw runtime result: %w", err)
	}
	tags := nostr.Tags{
		{tagPubkey, envelope.Controller.Pubkey},
		{tagEvent, requestEvent.ID.Hex()},
		{tagMethod, envelope.Method},
		{tagIdempotencyKey, envelope.IdempotencyKey},
		{tagAgentID, envelope.Target.AgentID},
		{tagSoul, envelope.Soul.ID},
		{tagSpecHash, envelope.Soul.SpecHash},
		{tagSchema, domain.SoulFactoryRuntimeControlSchema},
		{tagStatus, outcome.Status},
	}
	event := &nostr.Event{Kind: nostr.Kind(domain.KindRuntimeControlResult), CreatedAt: nostr.Timestamp(s.now().Unix()), Tags: tags, Content: string(content)}
	if err := signGoNostrEvent(ctx, s.signer, event); err != nil {
		return nil, fmt.Errorf("sign OpenClaw runtime result: %w", err)
	}
	if event.PubKey.Hex() != s.runtimePubkey {
		return nil, fmt.Errorf("OpenClaw result signed by %s, want runtime pubkey %s", event.PubKey.Hex(), s.runtimePubkey)
	}
	accepted, err := s.transport.Publish(ctx, *event)
	if err != nil {
		return nil, fmt.Errorf("publish OpenClaw runtime result: %w", err)
	}
	if accepted == 0 {
		return nil, fmt.Errorf("OpenClaw runtime result was not accepted by any relay")
	}
	if err := s.store.MarkAnswered(requestEvent.ID.Hex()); err != nil {
		// The result is out. Unrecorded, the request is answered once more
		// when a relay replays it.
		s.logger.Warn("OpenClaw SoulFactory answered request was not recorded", zap.String("request", requestEvent.ID.Hex()), zap.Error(err))
	}
	result.Event = event
	return &result, nil
}

type OpenClawStoredResult struct {
	Fingerprint string
	Outcome     *OpenClawControlOutcome
}

// OpenClawIdempotencyStore keeps what the sidecar must remember across
// restarts: the outcome of each idempotency key, and which request events
// already have a published result.
type OpenClawIdempotencyStore interface {
	Get(string) (OpenClawStoredResult, bool)
	Put(string, OpenClawStoredResult) error
	Answered(requestEventID string) bool
	MarkAnswered(requestEventID string) error
}

type memoryOpenClawIdempotencyStore struct {
	mu       sync.Mutex
	results  map[string]OpenClawStoredResult
	answered map[string]struct{}
}

func NewMemoryOpenClawIdempotencyStore() OpenClawIdempotencyStore {
	return &memoryOpenClawIdempotencyStore{results: map[string]OpenClawStoredResult{}}
}

// fileOpenClawIdempotencyStore keeps outcomes in one JSON file and answered
// request event ids, one a line, in a file beside it that is only appended to.
type fileOpenClawIdempotencyStore struct {
	mu       sync.Mutex
	path     string
	results  map[string]OpenClawStoredResult
	answered map[string]struct{}
}

func (s *fileOpenClawIdempotencyStore) answeredPath() string { return s.path + ".answered" }

func NewFileOpenClawIdempotencyStore(path string) (OpenClawIdempotencyStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("idempotency store path is required")
	}
	store := &fileOpenClawIdempotencyStore{path: path, results: map[string]OpenClawStoredResult{}, answered: map[string]struct{}{}}
	answered, err := os.ReadFile(store.answeredPath())
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, id := range strings.Fields(string(answered)) {
		store.answered[id] = struct{}{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return store, nil
	}
	if err := json.Unmarshal(data, &store.results); err != nil {
		return nil, fmt.Errorf("parse OpenClaw idempotency store %s: %w", path, err)
	}
	return store, nil
}

func (s *memoryOpenClawIdempotencyStore) Get(key string) (OpenClawStoredResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, ok := s.results[key]
	return result, ok
}

func (s *memoryOpenClawIdempotencyStore) Put(key string, result OpenClawStoredResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[key] = result
	return nil
}

func (s *memoryOpenClawIdempotencyStore) Answered(requestEventID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.answered[requestEventID]
	return ok
}

func (s *memoryOpenClawIdempotencyStore) MarkAnswered(requestEventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answered == nil {
		s.answered = map[string]struct{}{}
	}
	s.answered[requestEventID] = struct{}{}
	return nil
}

func (s *fileOpenClawIdempotencyStore) Answered(requestEventID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.answered[requestEventID]
	return ok
}

func (s *fileOpenClawIdempotencyStore) MarkAnswered(requestEventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.answered[requestEventID]; ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(s.answeredPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(requestEventID + "\n")
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if s.answered == nil {
		s.answered = map[string]struct{}{}
	}
	s.answered[requestEventID] = struct{}{}
	return nil
}

func (s *fileOpenClawIdempotencyStore) Get(key string) (OpenClawStoredResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, ok := s.results[key]
	return result, ok
}

func (s *fileOpenClawIdempotencyStore) Put(key string, result OpenClawStoredResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]OpenClawStoredResult, len(s.results)+1)
	for existingKey, existingResult := range s.results {
		next[existingKey] = existingResult
	}
	next[key] = result
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := atomicWriteFileMode(s.path, data, 0o600); err != nil {
		return err
	}
	s.results = next
	return nil
}

func atomicWriteFileMode(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func validateOpenClawMethodParams(method string, params map[string]interface{}) *RuntimeControlError {
	if params == nil {
		params = map[string]interface{}{}
	}
	requireObject := func(name string) *RuntimeControlError {
		if _, ok := params[name].(map[string]interface{}); ok {
			return nil
		}
		return controlError("missing_required_param", "missing required object param: "+name, false)
	}
	requireString := func(name string) *RuntimeControlError {
		if value, ok := params[name].(string); ok && strings.TrimSpace(value) != "" {
			return nil
		}
		return controlError("missing_required_param", "missing required string param: "+name, false)
	}
	switch method {
	case RuntimeMethodProvision:
		for _, name := range []string{"identity", "runtime", "permissions", "relay_policy", "workspace", "assets"} {
			if err := requireObject(name); err != nil {
				return err
			}
		}
	case RuntimeMethodUpdate:
		if _, hasPatch := params["patch"]; !hasPatch {
			if _, hasResolved := params["resolved_spec"]; !hasResolved {
				return controlError("missing_required_param", "update requires patch or resolved_spec", false)
			}
		}
		for _, name := range []string{"previous_spec_hash", "new_spec_hash", "update_mode"} {
			if err := requireString(name); err != nil {
				return err
			}
		}
	case RuntimeMethodSuspend, RuntimeMethodResume:
		return requireString("reason")
	case RuntimeMethodRedeploy:
		if err := requireString("reason"); err != nil {
			return err
		}
		if strategy, ok := params["strategy"].(string); !ok || !stringInSlice(strategy, []string{"restart", "rebuild", "migrate"}) {
			return controlError("missing_required_param", "redeploy requires strategy restart, rebuild, or migrate", false)
		}
	case RuntimeMethodRevoke:
		if err := requireString("reason"); err != nil {
			return err
		}
		if _, ok := params["revoke_runtime_credentials"].(bool); !ok {
			return controlError("missing_required_param", "revoke requires revoke_runtime_credentials boolean", false)
		}
	case RuntimeMethodAvatarGenerate:
		if _, ok := params["generation"].(map[string]interface{}); !ok {
			if err := requireString("prompt"); err != nil {
				return controlError("missing_required_param", "avatar.generate requires generation object or prompt string", false)
			}
		}
	case RuntimeMethodAvatarSet:
		return requireString("avatar_ref")
	case RuntimeMethodAvatarList, RuntimeMethodAvatarStatus:
		// Optional params only.
	case RuntimeMethodVoiceConfigure:
		if hasVoiceRuntimeConfig(params) {
			return nil
		}
		return controlError("missing_required_param", "voice.configure requires voice config, proposed voice, or openclaw config", false)
	case RuntimeMethodVoicePreview, RuntimeMethodVoiceSample:
		if hasVoiceRuntimeConfig(params) {
			return nil
		}
		return controlError("missing_required_param", "voice preview requires voice config, proposed voice, or openclaw config", false)
	case RuntimeMethodVoiceList:
		// Optional params only.
	case RuntimeMethodMemoryConfigure:
		if _, ok := params["memory_config"].(map[string]interface{}); !ok {
			return controlError("missing_required_param", "memory.configure requires memory_config object", false)
		}
	case RuntimeMethodMemoryStatus:
		// Optional params only.
	case RuntimeMethodMemoryReindex:
		if schema, ok := params["schema"].(string); !ok || schema != SoulFactoryMemoryReindexSchema {
			return controlError("invalid_reindex_request", "memory.reindex requires soulfactory-memory-reindex/v1 schema", false)
		}
		if mode, ok := params["mode"].(string); !ok || normalizeMemoryReindexMode(mode) == "" {
			return controlError("invalid_reindex_request", "memory.reindex mode must be incremental or full", false)
		}
		if _, ok := params["memory_config"].(map[string]interface{}); !ok {
			return controlError("missing_required_param", "memory.reindex requires memory_config object", false)
		}
	case RuntimeMethodPersonaConfigure, RuntimeMethodPersonaPreview, RuntimeMethodPersonaUpdate:
		if _, err := ParsePersonaRuntimeParams(params); err != nil {
			return controlError("invalid_persona_request", err.Error(), false)
		}
	case RuntimeMethodConfigReload:
		if _, err := ParseConfigReloadRequest(params); err != nil {
			return controlError("invalid_reload_request", err.Error(), false)
		}
	default:
		return controlError("unsupported_method", "unsupported SoulFactory method", false)
	}
	return nil
}

func hasVoiceRuntimeConfig(params map[string]interface{}) bool {
	if params == nil {
		return false
	}
	if _, ok := params["openclaw"].(map[string]interface{}); ok {
		return true
	}
	if _, ok := params["voice_config"].(map[string]interface{}); ok {
		return true
	}
	if _, ok := params["voice"].(map[string]interface{}); ok {
		return true
	}
	if proposed, ok := params["proposed"].(map[string]interface{}); ok {
		if _, ok := proposed["voice"]; ok {
			return true
		}
	}
	return false
}

func normalizeOpenClawOutcome(invocation OpenClawControlInvocation, outcome *OpenClawControlOutcome) *OpenClawControlOutcome {
	if outcome == nil {
		outcome = &OpenClawControlOutcome{Status: "success"}
	}
	if outcome.Status == "" {
		outcome.Status = "success"
	}
	if outcome.Status == "success" {
		outcome.Error = nil
		if outcome.Result == nil {
			outcome.Result = map[string]interface{}{}
		}
		if _, ok := outcome.Result["agent_id"]; !ok {
			outcome.Result["agent_id"] = invocation.AgentID
		}
		runtime := invocation.Envelope.Target.Runtime
		if runtime == "" {
			runtime = domain.RuntimeTargetOpenClaw
		}
		if _, ok := outcome.Result["runtime"]; !ok {
			outcome.Result["runtime"] = string(runtime)
		}
		if _, ok := outcome.Result["runtime_binding"]; !ok {
			outcome.Result["runtime_binding"] = string(runtime) + "://agents/" + invocation.AgentID
		}
		if _, ok := outcome.Result["state"]; !ok {
			outcome.Result["state"] = "running"
		}
		if _, ok := outcome.Result["spec_hash"]; !ok {
			outcome.Result["spec_hash"] = invocation.SpecHash
		}
		if _, ok := outcome.Result["observed_at"]; !ok {
			outcome.Result["observed_at"] = time.Now().Unix()
		}
		if _, ok := outcome.Result["warnings"]; !ok {
			outcome.Result["warnings"] = []string{}
		}
	}
	if outcome.Status != "success" && outcome.Error == nil {
		outcome.Error = &RuntimeControlError{Code: "execution_failed", Message: "OpenClaw sidecar execution did not succeed", Retryable: true}
	}
	return outcome
}

func controlError(code, message string, retryable bool) *RuntimeControlError {
	return &RuntimeControlError{Code: code, Message: message, Retryable: retryable}
}
