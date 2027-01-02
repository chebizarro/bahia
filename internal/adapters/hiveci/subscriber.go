package hiveci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	nostrAdapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/telemetry"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/trustepoch"
	"go.uber.org/zap"
)

// Compatibility names remain package-local for existing adapter tests; their
// values come from Bahia's centralized kind catalog.
const (
	kindWorkflowRun    = kinds.HiveCIWorkflowRun
	kindWorkflowResult = kinds.HiveCIWorkflowResult
)

// ResultConsumer is invoked after a valid workflow result has been persisted.
type ResultConsumer func(ctx context.Context, resultEventID string)

type WorkflowRunDispatch struct {
	RunEventID     string
	RepoCoordinate string
	Repository     string
	Ref            string
	Workflow       string
	CommitSHA      string
	Release        bool
}

type RunConsumer func(ctx context.Context, run WorkflowRunDispatch)

// AcceptedReleaseConsumer is invoked once after a new kind-4903 release attestation crosses
// validation and durable replay protection. Exact relay replays do not invoke it.
type AcceptedReleaseConsumer func(ctx context.Context, commit domain.HiveCIReleaseCommitResult)

type ReleaseIngestAuditor interface {
	AuditReleaseRejection(context.Context, *nostr.Event, error) error
}

type relaySubscriber interface {
	SubscribeAllWithEOSE(context.Context, []nostr.Filter) (*nostrAdapter.MergedSubscription, error)
	AuthenticateRelay(context.Context, string) error
	WaitForTopologyChange(context.Context) error
}

// Subscriber ingests Hive-CI retired-kind/retired-kind events from relays and persists parsed records.
type Subscriber struct {
	pool           relaySubscriber
	repo           repository.HiveCIRepository
	logger         *zap.Logger
	trusted        map[string]struct{}
	trustedResults map[string]struct{}
	decisionCount  atomic.Uint64
	onResult       ResultConsumer
	onRun          RunConsumer
	releases       *ReleaseIngestor
	onRelease      AcceptedReleaseConsumer
	attestors      map[string]struct{}
	releaseAuditor ReleaseIngestAuditor
	// attestor, when set, attests the releases that trusted builds produce;
	// attestations publishes them to the relays.
	attestor     *ReleaseAttestor
	attestations ReleasePublisher
	// evidence is the local event store: the verified relay copy of every
	// signed run, result and release attestation the subscriber admits
	// Release admission and retry read it; no SQL mirror is
	// consulted.
	evidence      EvidenceStore
	trustVerifier *trustepoch.Verifier
	serviceID     string
	now           func() time.Time
}

func (s *Subscriber) SetRunConsumer(consumer RunConsumer) { s.onRun = consumer }

// SetTrustedResultPubkeys admits worker-signed 5402 results produced by
// Bahia-dispatched loom-ci jobs that carried no publisher key. The ephemeral-publisher
// correlation remains accepted for grasp-gitea-dispatched jobs.
func (s *Subscriber) SetTrustedResultPubkeys(pubkeys []string) {
	s.trustedResults = make(map[string]struct{}, len(pubkeys))
	for _, pubkey := range pubkeys {
		pubkey = strings.ToLower(strings.TrimSpace(pubkey))
		if pubkey != "" {
			s.trustedResults[pubkey] = struct{}{}
		}
	}
}

func (s *Subscriber) SetReleaseIngestor(ingestor *ReleaseIngestor, consumer AcceptedReleaseConsumer) {
	s.releases = ingestor
	s.onRelease = consumer
}

// SetReleaseAttestors scopes the kind-4903 release-attestation subscription
// to the configured trusted attestor pubkeys.
func (s *Subscriber) SetReleaseAttestors(pubkeys []string) {
	s.attestors = make(map[string]struct{}, len(pubkeys))
	for _, pubkey := range pubkeys {
		pubkey = strings.ToLower(strings.TrimSpace(pubkey))
		if pubkey != "" {
			s.attestors[pubkey] = struct{}{}
		}
	}
}

func (s *Subscriber) SetReleaseAuditor(auditor ReleaseIngestAuditor) { s.releaseAuditor = auditor }

// ReleasePublisher publishes a signed release attestation to the relays.
type ReleasePublisher interface {
	Publish(context.Context, nostr.Event) (int, error)
}

// SetReleaseAttestor makes the subscriber attest every accepted build result
// that carries complete release evidence.
func (s *Subscriber) SetReleaseAttestor(attestor *ReleaseAttestor, publisher ReleasePublisher) {
	s.attestor, s.attestations = attestor, publisher
}

// attestRelease attests the build result if it is a release, publishes the
// attestation and takes it in like any other. A result that is not a release
// is left alone; a release that cannot be attested is reported with the reason.
func (s *Subscriber) attestRelease(ctx context.Context, resultEventID string) {
	if s.attestor == nil {
		return
	}
	event, err := s.attestor.Attest(ctx, resultEventID)
	if errors.Is(err, ErrNoReleaseEvidence) {
		return
	}
	if err != nil {
		s.warnDecision("release not attested", releaseRejectionReason(err),
			zap.String("result_event_id", resultEventID), zap.Error(err))
		return
	}
	if s.attestations != nil {
		if _, err := s.attestations.Publish(ctx, *event); err != nil {
			s.logger.Warn("release attestation was not published to the relays; it is recorded locally",
				zap.String("event_id", event.ID.Hex()), zap.Error(err))
		}
	}
	s.handleReleaseAttestation(ctx, event)
}

// SetEvidenceStore makes the subscriber retain every admitted signed event in
// the local event store before acting on it.
func (s *Subscriber) SetEvidenceStore(events EvidenceStore) {
	s.evidence = events
}

// SetTrustEpoch applies the operator-root service identity decision before a
// workflow run or result can reach the canonical repository.
func (s *Subscriber) SetTrustEpoch(verifier *trustepoch.Verifier, serviceID string) {
	s.trustVerifier, s.serviceID = verifier, serviceID
}

func NewSubscriber(pool *nostrAdapter.RelayPool, repo repository.HiveCIRepository, trustedCIPubkeys []string, logger *zap.Logger, onResult ResultConsumer) *Subscriber {
	trusted := make(map[string]struct{}, len(trustedCIPubkeys))
	for _, pk := range trustedCIPubkeys {
		pk = strings.ToLower(strings.TrimSpace(pk))
		if pk != "" {
			trusted[pk] = struct{}{}
		}
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	s := &Subscriber{
		repo:     repo,
		logger:   logger.Named("hiveci-subscriber"),
		trusted:  trusted,
		onResult: onResult,
		now:      func() time.Time { return time.Now().UTC() },
	}
	if pool != nil {
		s.pool = pool
	}
	return s
}

func (s *Subscriber) Name() string { return "hiveci-subscriber" }

func (s *Subscriber) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		err := s.subscribe(ctx)
		if ctx.Err() != nil {
			return nil
		}
		s.logger.Warn("hiveci subscription ended, reconnecting", zap.Error(err), zap.Duration("delay", backoff))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (s *Subscriber) subscribe(ctx context.Context) error {
	if s.serviceID != "" {
		if s.trustVerifier == nil {
			return fmt.Errorf("Hive-CI trust epoch verifier unavailable")
		}
		if _, err := s.trustVerifier.ServiceIdentity(ctx, s.serviceID); err != nil {
			return err
		}
	}
	filters := s.subscriptionFilters()
	if s.pool == nil {
		return fmt.Errorf("hiveci relay pool is not configured")
	}
	merged, err := s.pool.SubscribeAllWithEOSE(ctx, filters)
	if err != nil {
		return err
	}
	return s.consumeSubscription(ctx, merged)
}

func (s *Subscriber) subscriptionFilters() []nostr.Filter {
	authors := make([]nostr.PubKey, 0, len(s.trusted))
	if s.serviceID == "" {
		for raw := range s.trusted {
			if author, err := nostr.PubKeyFromHex(raw); err == nil {
				authors = append(authors, author)
			}
		}
	}
	// With an epoch, 5401 must include future service keys without polling or
	// trusting a stale author filter. Each delivered run is independently
	// judged and then checked against the trusted CI identities.
	// 5402 authors cannot be fully scoped:
	// grasp-gitea uses a per-run ephemeral publisher, while Bahia-dispatched
	// jobs use configured Loom worker keys. Correlation is enforced after load.
	filters := []nostr.Filter{
		{Kinds: []nostr.Kind{kinds.HiveCIWorkflowRun}, Authors: authors},
		{Kinds: []nostr.Kind{kinds.HiveCIWorkflowResult}},
	}
	// Terminal release attestations are kind 4903 (domain=release) signed by
	// the configured trusted attestors; hive-ci-protocol 5402 is never one.
	if len(s.attestors) > 0 {
		attestors := make([]nostr.PubKey, 0, len(s.attestors))
		for raw := range s.attestors {
			if author, err := nostr.PubKeyFromHex(raw); err == nil {
				attestors = append(attestors, author)
			}
		}
		filters = append(filters, nostr.Filter{
			Kinds: []nostr.Kind{kinds.CASAudit}, Authors: attestors,
			Tags: nostr.TagMap{"t": []string{domain.ReleaseAttestationTopic}},
		})
	}
	return filters
}

func (s *Subscriber) warnDecision(message, reason string, fields ...zap.Field) {
	count := s.decisionCount.Add(1)
	fields = append(fields, zap.String("reason", reason), zap.Uint64("decision_count", count))
	s.logger.Warn(message, fields...)
}

func releaseRejectionReason(err error) string {
	switch {
	case errors.Is(err, ErrUntrustedReleaseAttestor):
		return "unauthorized_signer"
	case errors.Is(err, ErrReleasePolicyDenied):
		return "unmapped_repository_or_policy"
	case errors.Is(err, ErrReleaseWorkerNotAdmitted):
		return "unauthorized_worker"
	case errors.Is(err, ErrReleaseArtifactUnavailable):
		return "artifact_unavailable"
	case errors.Is(err, ErrReleaseLineagePending):
		return "lineage_pending"
	case err != nil && strings.Contains(err.Error(), "descriptor is incomplete"):
		return "missing_or_invalid_digest"
	case errors.Is(err, ErrInvalidRelease):
		return "envelope_validation_failed"
	default:
		return "release_registration_rejected"
	}
}

func (s *Subscriber) consumeSubscription(ctx context.Context, merged *nostrAdapter.MergedSubscription) error {
	if merged == nil {
		return nil
	}
	defer merged.Close()
	for merged.Events != nil || merged.EndOfStoredEvents != nil || merged.RelayEOSE != nil || merged.Closed != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case eose, ok := <-merged.RelayEOSE:
			if ok {
				s.handleRelayEOSE(eose)
			} else {
				merged.RelayEOSE = nil
			}
		case closed, ok := <-merged.Closed:
			if ok {
				// NIP-42 AUTH is handled by the relay pool internally.
				s.logger.Warn("hiveci relay closed subscription",
					zap.String("relay", closed.RelayURL),
					zap.String("subscription_id", closed.SubscriptionID),
					zap.String("reason", closed.Reason),
				)
			} else {
				merged.Closed = nil
			}
		case <-merged.EndOfStoredEvents:
			s.handleEOSE()
			merged.EndOfStoredEvents = nil
		case ev, ok := <-merged.Events:
			if !ok {
				if gaveUp := merged.GaveUp(); gaveUp != nil {
					s.logger.Error("hiveci subscription gave up — waiting for topology change", zap.Error(gaveUp))
					if err := s.pool.WaitForTopologyChange(ctx); err != nil {
						return err
					}
					return nil // outer loop will resubscribe
				}
				return nil
			}
			s.handleEvent(ctx, ev)
		}
	}
	return nil
}

func (s *Subscriber) handleRelayEOSE(eose nostrAdapter.RelayEOSE) {
	s.logger.Debug("hiveci relay sent EOSE",
		zap.String("relay", eose.RelayURL),
		zap.String("subscription_id", eose.SubscriptionID),
	)
}

func (s *Subscriber) handleEOSE() {
	s.logger.Info("hiveci EOSE received: caught up with stored workflow events")
}

func (s *Subscriber) handleEvent(ctx context.Context, ev *nostr.Event) {
	if err := nostrAdapter.ValidateInboundEvent(ev, s.now(), nostrAdapter.InboundEventMaxFutureSkew); err != nil {
		eventID := ""
		kind := 0
		if ev != nil {
			eventID = nostrutil.EventIDHex(ev)
			kind = int(ev.Kind)
		}
		if isArtifactCandidate(ev) {
			s.warnDecision("dropping invalid Hive-CI artifact candidate before persistence", "inbound_validation_failed",
				zap.String("event_id", eventID), zap.Int("kind", kind), zap.Error(err))
		} else {
			s.logger.Warn("dropping invalid hiveci event before persistence",
				zap.String("event_id", eventID), zap.Int("kind", kind), zap.Error(err))
		}
		if IsReleaseCandidate(ev) && s.releaseAuditor != nil {
			if auditErr := s.releaseAuditor.AuditReleaseRejection(ctx, ev, err); auditErr != nil {
				s.logger.Error("failed to persist invalid Hive-CI release audit", zap.Error(auditErr))
			}
		}
		return
	}
	if s.serviceID != "" {
		if s.trustVerifier == nil {
			s.logger.Error("Hive-CI trust epoch verifier unavailable")
			return
		}
		decision, serviceEvent, err := s.trustVerifier.JudgeServiceEvent(ctx, s.serviceID, *ev)
		if err != nil || (serviceEvent && decision == trustepoch.Hostile) {
			s.logger.Warn("Hive-CI service event rejected by trust epoch", zap.String("event_id", ev.ID.Hex()), zap.Error(err))
			return
		}
	}

	// Continue the release-spine trace carried by the inbound 5401/5402 so
	// ingest, evidence resolution, and the downstream promotion all land in the
	// trace that started at the git push. Invalid or absent context is ignored.
	ctx = telemetry.ExtractTraceContext(ctx, ev.Tags)

	switch int(ev.Kind) {
	case kinds.CASAudit:
		if IsReleaseCandidate(ev) {
			s.handleReleaseAttestation(ctx, ev)
		}
	case kinds.HiveCIWorkflowRun:
		s.handleWorkflowRun(ctx, ev, true)
	case kinds.HiveCIWorkflowResult:
		s.handleWorkflowResult(ctx, ev)
	}
}

// handleWorkflowRun ingests a kind-5401 Workflow Run. dispatch is false for a
// run fetched because its result is already here: such a run has been built
// and must not be handed to the run consumer again.
func (s *Subscriber) handleWorkflowRun(ctx context.Context, ev *nostr.Event, dispatch bool) {
	eventID := nostrutil.EventIDHex(ev)
	pubkey := nostrutil.EventPubKeyHex(ev)
	_, ok := s.trusted[pubkey]
	if !ok && s.serviceID != "" && s.trustVerifier != nil {
		if _, legacyTrusted := s.trusted[s.trustVerifier.LegacyPubkey]; legacyTrusted {
			resolved, err := s.trustVerifier.ServiceIdentity(ctx, s.serviceID)
			ok = err == nil && resolved.Pubkey == pubkey
		}
	}
	if !ok {
		s.warnDecision("ignoring untrusted hiveci workflow run", "unauthorized_signer",
			zap.String("event_id", eventID), zap.Int("kind", kinds.HiveCIWorkflowRun), zap.String("pubkey", pubkey))
		return
	}
	existing, err := s.repo.GetRunByEventID(ctx, eventID)
	if err != nil {
		s.logger.Warn("failed to load existing hiveci workflow run", zap.String("event_id", eventID), zap.Error(err))
		return
	}

	run, err := parseWorkflowRunEvent(ev)
	if err != nil {
		var parse *parseError
		if errors.As(err, &parse) && parse.reason == parseReasonContent {
			s.warnDecision("invalid Hive-CI workflow run content envelope", parse.reason,
				zap.String("event_id", eventID), zap.Int("kind", kinds.HiveCIWorkflowRun), zap.Error(err))
		} else {
			s.logger.Warn("invalid hiveci workflow run", zap.String("event_id", eventID), zap.Error(err))
		}
		return
	}
	repoCoordinate, commit, workflow := run.RepoCoordinate, run.CommitSHA, run.WorkflowPath
	if !s.retainEvidence(ev) {
		return
	}
	// hive-ci-protocol identity: one (a, commit, workflow) tuple is one build.
	// A second signed run for the same tuple (for example Bahia's own
	// build/request racing grasp-gitea's push trigger) is persisted as
	// evidence but must never fan out into another Loom job.
	var duplicateOf *domain.HiveCIWorkflowRun
	if existing == nil {
		prior, lookupErr := s.repo.FindWorkflowRun(ctx, repoCoordinate, commit, workflow)
		if lookupErr != nil {
			s.logger.Warn("failed to check hiveci workflow run identity tuple", zap.String("event_id", eventID), zap.Error(lookupErr))
			return
		}
		if prior != nil && prior.RunEventID != eventID {
			duplicateOf = prior
		}
	}
	if err := s.repo.UpsertWorkflowRun(ctx, run); err != nil {
		s.logger.Warn("failed to persist hiveci workflow run", zap.String("event_id", eventID), zap.Error(err))
		return
	}
	if duplicateOf != nil {
		s.warnDecision("duplicate Hive-CI workflow run for an already-ingested commit/workflow; not dispatching", "duplicate_workflow_run",
			zap.String("run_event_id", eventID), zap.String("existing_run_event_id", duplicateOf.RunEventID),
			zap.String("repo_coordinate", repoCoordinate), zap.String("commit", commit), zap.String("workflow", workflow))
	}
	// A merged relay subscription can deliver the same signed event once per
	// relay. Persisting is idempotent, and dispatch must be as well: otherwise
	// one workflow event can fan out into multiple Loom jobs and competing 5402
	// results for the same run.
	if dispatch && existing == nil && duplicateOf == nil && s.onRun != nil {
		s.onRun(ctx, WorkflowRunDispatch{
			RunEventID:     eventID,
			RepoCoordinate: repoCoordinate,
			Repository:     optionalTag(ev, "repo"),
			Ref:            optionalTag(ev, "ref"),
			Workflow:       workflow,
			CommitSHA:      commit,
			Release:        optionalTag(ev, "release") == "true",
		})
	}
	s.logger.Info("hiveci workflow run ingested", zap.String("run_event_id", eventID), zap.String("workflow", workflow), zap.String("commit", commit))

	// Check for any orphaned results that arrived before this run.
	s.processOrphanedResults(ctx, eventID)
	s.processOrphanedReleases(ctx, eventID)
}

func (s *Subscriber) processOrphanedResults(ctx context.Context, runEventID string) {
	orphans, err := s.repo.ListOrphanedResultsByRun(ctx, runEventID)
	if err != nil {
		s.logger.Warn("failed to list orphaned results", zap.String("run_event_id", runEventID), zap.Error(err))
		return
	}
	for _, result := range orphans {
		run, err := s.repo.GetRunByEventID(ctx, runEventID)
		if err != nil {
			s.logger.Warn("failed to load hiveci workflow run for orphaned result", zap.String("run_event_id", runEventID), zap.Error(err))
			continue
		}
		_, trustedWorker := s.trustedResults[result.PublisherPubkey]
		if run == nil || (result.PublisherPubkey != run.PublisherPubkey && !trustedWorker) {
			expected := ""
			if run != nil {
				expected = run.PublisherPubkey
			}
			s.warnDecision("orphaned Hive-CI result signer is not authorized, rejecting", "unauthorized_signer",
				zap.String("run_event_id", runEventID),
				zap.String("result_event_id", result.ResultEventID),
				zap.String("expected_ephemeral_publisher", expected),
				zap.String("actual", result.PublisherPubkey))
			_ = s.repo.UpdateResultState(ctx, result.ResultEventID, domain.HiveCIProcessingStateRejected)
			continue
		}
		// Transition to pending_result so it can be picked up
		if err := s.repo.UpdateResultState(ctx, result.ResultEventID, domain.HiveCIProcessingStatePendingResult); err != nil {
			s.logger.Warn("failed to transition orphaned result", zap.String("result_event_id", result.ResultEventID), zap.Error(err))
			continue
		}
		s.logger.Info("orphaned result matched to run", zap.String("run_event_id", runEventID), zap.String("result_event_id", result.ResultEventID))
		// Invoke callback to process the result
		if s.onResult != nil {
			s.onResult(ctx, result.ResultEventID)
		}
		s.attestRelease(ctx, result.ResultEventID)
	}
}

// retainEvidence saves a validated signed event in the local event store. It
// reports false, after logging, when the store is configured but refused it:
// an event the daemon cannot retain must not be acted on, since every later
// decision about it reads the store.
func (s *Subscriber) retainEvidence(ev *nostr.Event) bool {
	if s.evidence == nil {
		return true
	}
	if _, err := s.evidence.SaveEvent(*ev); err != nil {
		s.logger.Warn("failed to retain signed Hive-CI evidence", zap.String("event_id", nostrutil.EventIDHex(ev)), zap.Int("kind", int(ev.Kind)), zap.Error(err))
		return false
	}
	return true
}

func (s *Subscriber) recordReleaseCandidate(ev *nostr.Event) error {
	if s.evidence == nil {
		return fmt.Errorf("release evidence store is not configured")
	}
	if _, err := s.evidence.SaveEvent(*ev); err != nil {
		return fmt.Errorf("persist signed release candidate: %w", err)
	}
	return nil
}

// processOrphanedReleases re-ingests the retained release attestations that
// name the run, now that its signed lineage is here.
func (s *Subscriber) processOrphanedReleases(ctx context.Context, runEventID string) {
	if s.releases == nil || s.evidence == nil {
		return
	}
	authors := make([]nostr.PubKey, 0, len(s.attestors))
	for raw := range s.attestors {
		if author, err := nostr.PubKeyFromHex(raw); err == nil {
			authors = append(authors, author)
		}
	}
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(kinds.CASAudit)}, Authors: authors, Limit: evidenceQueryLimit}
	for ev := range s.evidence.QueryEvents(filter) {
		candidate := ev
		if !IsReleaseCandidate(&candidate) || optionalTag(&candidate, "run") != runEventID {
			continue
		}
		s.handleReleaseAttestation(ctx, &candidate)
	}
}

// handleReleaseAttestation ingests a kind-4903 domain=release attestation
// (cascadia-nips release_attestation). It is durably retained before any
// decision so an attestation that arrives ahead of its 5401 lineage can be
// reprocessed deterministically.
func (s *Subscriber) handleReleaseAttestation(ctx context.Context, ev *nostr.Event) {
	eventID := nostrutil.EventIDHex(ev)
	{
		if err := s.recordReleaseCandidate(ev); err != nil {
			s.logger.Warn("failed to durably retain release attestation", zap.String("event_id", eventID), zap.Error(err))
			if s.releaseAuditor != nil {
				_ = s.releaseAuditor.AuditReleaseRejection(ctx, ev, err)
			}
			return
		}
		if s.releases == nil {
			err := fmt.Errorf("release ingestor is not configured")
			s.warnDecision("dropping release attestation", "release_ingestor_disabled",
				zap.String("event_id", eventID), zap.String("pubkey", ev.PubKey.Hex()), zap.Error(err))
			if s.releaseAuditor != nil {
				_ = s.releaseAuditor.AuditReleaseRejection(ctx, ev, err)
			}
			return
		}
		commit, err := s.releases.Ingest(ctx, ev)
		if errors.Is(err, ErrReleaseLineagePending) {
			s.logger.Info("retaining orphaned release attestation until signed workflow lineage arrives",
				zap.String("event_id", eventID), zap.Error(err))
			return
		}
		if err != nil {
			s.warnDecision("rejecting release attestation", releaseRejectionReason(err),
				zap.String("event_id", eventID), zap.String("pubkey", ev.PubKey.Hex()), zap.Error(err))
			if s.releaseAuditor != nil {
				if auditErr := s.releaseAuditor.AuditReleaseRejection(ctx, ev, err); auditErr != nil {
					s.logger.Error("failed to persist Hive-CI release rejection audit", zap.Error(auditErr))
				}
			}
			return
		}
		if s.onRelease != nil {
			s.onRelease(ctx, commit)
		}
		s.logger.Info("release attestation accepted", zap.String("event_id", eventID), zap.Bool("replay", commit.Replay))
	}
}

// missingRunFetchTimeout bounds the request for a run a result names.
const missingRunFetchTimeout = 15 * time.Second

// fetchMissingRun asks the relays for one Workflow Run by its event id and
// ingests it under the same trust checks as a delivered run, without
// dispatching it. It makes one request per result arrival and waits no longer
// than missingRunFetchTimeout; a run no relay holds yet leaves the result an
// orphan for the run's own arrival, as before.
func (s *Subscriber) fetchMissingRun(ctx context.Context, runEventID string) {
	id, err := nostr.IDFromHex(runEventID)
	if err != nil || s.pool == nil {
		return
	}
	fetchCtx, cancel := context.WithTimeout(ctx, missingRunFetchTimeout)
	defer cancel()
	merged, err := s.pool.SubscribeAllWithEOSE(fetchCtx, []nostr.Filter{{IDs: []nostr.ID{id}, Kinds: []nostr.Kind{kinds.HiveCIWorkflowRun}}})
	if err != nil || merged == nil {
		s.logger.Warn("could not ask relays for the run a result names", zap.String("run_event_id", runEventID), zap.Error(err))
		return
	}
	defer merged.Close()
	for {
		select {
		case <-fetchCtx.Done():
			return
		case ev, ok := <-merged.Events:
			if !ok || s.ingestFetchedRun(ctx, ev, id) {
				return
			}
		case <-merged.EndOfStoredEvents:
			// Every relay has answered: take the run if it is already queued.
			select {
			case ev := <-merged.Events:
				s.ingestFetchedRun(ctx, ev, id)
			default:
			}
			return
		}
	}
}

// ingestFetchedRun ingests ev when it is the requested run.
func (s *Subscriber) ingestFetchedRun(ctx context.Context, ev *nostr.Event, id nostr.ID) bool {
	if ev == nil || ev.ID != id || int(ev.Kind) != kinds.HiveCIWorkflowRun || !ev.CheckID() || !ev.VerifySignature() {
		return false
	}
	s.logger.Info("fetched the run a result names", zap.String("run_event_id", id.Hex()))
	s.handleWorkflowRun(ctx, ev, false)
	return true
}

// handleWorkflowResult ingests an ordinary hive-ci-protocol kind-5402
// Workflow Result. It is never a release: release evidence is the kind-4903
// attestation handled above.
func (s *Subscriber) handleWorkflowResult(ctx context.Context, ev *nostr.Event) {
	eventID := nostrutil.EventIDHex(ev)
	existing, err := s.repo.GetResultByEventID(ctx, eventID)
	if err != nil {
		s.logger.Warn("failed to load existing hiveci workflow result", zap.String("event_id", eventID), zap.Error(err))
		return
	}
	if existing != nil && isTerminalHiveCIResultState(existing.ProcessingState) {
		s.logger.Debug("ignoring replayed terminal hiveci workflow result",
			zap.String("event_id", eventID),
			zap.String("processing_state", string(existing.ProcessingState)),
		)
		return
	}
	result, contentErr, err := parseWorkflowResultEvent(ev)
	if err != nil {
		s.warnDecision("invalid Hive-CI workflow result", parseReasonInvalid, zap.String("event_id", eventID), zap.Error(err))
		return
	}
	pubkey, runEventID, status := result.PublisherPubkey, result.RunEventID, result.Status
	if contentErr != nil {
		s.warnDecision("ignoring malformed Hive-CI result content and falling back to signed tags", parseReasonContent,
			zap.String("event_id", eventID), zap.String("run_event_id", runEventID),
			zap.String("pubkey", pubkey), zap.Error(contentErr))
	}

	run, err := s.repo.GetRunByEventID(ctx, runEventID)
	if err != nil {
		s.logger.Warn("failed to load hiveci workflow run for result", zap.String("run_event_id", runEventID), zap.Error(err))
		return
	}
	if run == nil {
		// The result names its run. A run event that was not delivered would
		// otherwise leave the result waiting until the next restart, so ask
		// the relays for it now, once, on the result's arrival.
		s.fetchMissingRun(ctx, runEventID)
		if run, err = s.repo.GetRunByEventID(ctx, runEventID); err != nil {
			s.logger.Warn("failed to load hiveci workflow run for result", zap.String("run_event_id", runEventID), zap.Error(err))
			return
		}
	}
	if run != nil && pubkey != run.PublisherPubkey {
		if _, trustedWorker := s.trustedResults[pubkey]; !trustedWorker {
			s.warnDecision("hiveci workflow result signer is not authorized, rejecting", "unauthorized_signer",
				zap.String("run_event_id", runEventID),
				zap.String("result_event_id", eventID),
				zap.String("expected_ephemeral_publisher", run.PublisherPubkey),
				zap.String("actual", pubkey))
			_ = s.repo.UpdateResultState(ctx, eventID, domain.HiveCIProcessingStateRejected)
			return
		}
	}
	if !s.retainEvidence(ev) {
		return
	}

	// Determine processing state: pending_run if run hasn't arrived yet, pending_result otherwise
	processingState := domain.HiveCIProcessingStatePendingResult
	if run == nil {
		// Result arrived before run - store as orphan to be processed when run arrives
		processingState = domain.HiveCIProcessingStatePendingRun
		s.logger.Info("hiveci workflow result arrived before run, storing as orphan", zap.String("run_event_id", runEventID), zap.String("result_event_id", eventID))
	}

	result.ProcessingState = processingState

	if err := s.repo.UpsertWorkflowResult(ctx, result); err != nil {
		s.logger.Warn("failed to persist hiveci workflow result", zap.String("event_id", eventID), zap.Error(err))
		return
	}
	// Only invoke callback if we have the run (otherwise wait for run to arrive)
	if run != nil && s.onResult != nil {
		s.onResult(ctx, result.ResultEventID)
	}
	if run != nil {
		s.attestRelease(ctx, result.ResultEventID)
	}
	s.logger.Info("hiveci workflow result ingested", zap.String("run_event_id", runEventID), zap.String("result_event_id", eventID), zap.String("status", status), zap.String("processing_state", string(processingState)))
}

type workflowResultContent struct {
	ImageRepo      string `json:"image_repo"`
	ImageTag       string `json:"image_tag"`
	ImageDigest    string `json:"image_digest"`
	PSTFGateName   string `json:"pstf_gate_name"`
	PSTFGateStatus string `json:"pstf_gate_status"`
}

// parseWorkflowResultContent accepts the signed JSON result envelope and the
// Loom stdout contract emitted by repository-native workflows. Loom prefixes
// workflow output under act, so the marker may appear after log text.
func parseWorkflowResultContent(raw string) (workflowResultContent, error) {
	var content workflowResultContent
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &content); err != nil {
			return workflowResultContent{}, err
		}
		return content, nil
	}
	const marker = "BAHIA_ARTIFACT="
	for _, line := range strings.Split(raw, "\n") {
		offset := strings.Index(line, marker)
		if offset < 0 {
			continue
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(line[offset+len(marker):])), &content); err != nil {
			return workflowResultContent{}, err
		}
		return content, nil
	}
	return workflowResultContent{}, fmt.Errorf("Hive-CI result content is neither JSON nor a %s marker", marker)
}

func isTerminalHiveCIResultState(state domain.HiveCIProcessingState) bool {
	return state.Terminal()
}

func isArtifactCandidate(event *nostr.Event) bool {
	return IsReleaseCandidate(event) ||
		(event != nil && int(event.Kind) == kinds.HiveCIWorkflowResult && optionalTag(event, "status") == "success")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func requiredTag(ev *nostr.Event, key string) (string, error) {
	for _, tag := range ev.Tags {
		if len(tag) >= 2 && tag[0] == key {
			v := strings.TrimSpace(tag[1])
			if v == "" {
				return "", fmt.Errorf("required tag %q is empty", key)
			}
			return v, nil
		}
	}
	return "", fmt.Errorf("missing required tag %q", key)
}

func optionalTag(ev *nostr.Event, key string) string {
	for _, tag := range ev.Tags {
		if len(tag) >= 2 && tag[0] == key {
			return strings.TrimSpace(tag[1])
		}
	}
	return ""
}
