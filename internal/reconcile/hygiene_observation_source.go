package reconcile

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	cascontextvm "git.sharegap.net/cascadia/cascadia-go/contextvm"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"go.uber.org/zap"
)

const (
	defaultHygienePendingLimit = 4096
	defaultHygienePendingTTL   = 2 * time.Hour
)

type hygienePendingRequest struct {
	correlation controlplane.MaintenanceRequestCorrelation
	sequence    uint64
	expires     time.Time
}

// ContextVMHygieneObservationSource correlates authenticated NIP-59 worker
// responses with requests issued by this process. It retires request
// correlations without retaining payloads or exposing them to the reconciler.
type ContextVMHygieneObservationSource struct {
	mu            sync.Mutex
	servicePubKey string
	pending       map[string]hygienePendingRequest
	nextSequence  uint64
	pendingLimit  int
	pendingTTL    time.Duration
	now           func() time.Time
	logger        *zap.Logger
}

func NewContextVMHygieneObservationSource(servicePubKey string, logger *zap.Logger) (*ContextVMHygieneObservationSource, error) {
	servicePubKey = strings.ToLower(strings.TrimSpace(servicePubKey))
	if !validHexIdentifier(servicePubKey, 32) {
		return nil, fmt.Errorf("hygiene observation source requires a valid Bahia service pubkey")
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &ContextVMHygieneObservationSource{
		servicePubKey: servicePubKey,
		pending:       make(map[string]hygienePendingRequest),
		pendingLimit:  defaultHygienePendingLimit,
		pendingTTL:    defaultHygienePendingTTL,
		now:           time.Now,
		logger:        logger.Named("hygiene-observations"),
	}, nil
}

// RegisterMaintenanceRequest records the exact finalized request rumor before
// it is published, closing the response-before-Publish-return race.
func (s *ContextVMHygieneObservationSource) RegisterMaintenanceRequest(c controlplane.MaintenanceRequestCorrelation) (func(), error) {
	if s == nil {
		return nil, fmt.Errorf("hygiene observation source is not configured")
	}
	c.Method = strings.TrimSpace(c.Method)
	switch c.Method {
	case controlplane.MaintenanceWorkerRPCMethodScan, controlplane.MaintenanceWorkerRPCMethodPressure,
		controlplane.MaintenanceWorkerRPCMethodReport, controlplane.MaintenanceWorkerRPCMethodQuarantine,
		controlplane.MaintenanceWorkerRPCMethodRestore, controlplane.MaintenanceWorkerRPCMethodRelocate,
		controlplane.MaintenanceWorkerRPCMethodPurge, controlplane.MaintenanceWorkerRPCMethodGC:
	default:
		return nil, fmt.Errorf("unsupported maintenance method %q", c.Method)
	}
	c.WorkerPubKey = strings.ToLower(strings.TrimSpace(c.WorkerPubKey))
	c.RequestPubKey = strings.ToLower(strings.TrimSpace(c.RequestPubKey))
	c.RequestEventID = strings.ToLower(strings.TrimSpace(c.RequestEventID))
	c.DTag = strings.TrimSpace(c.DTag)
	if !validHexIdentifier(c.WorkerPubKey, 32) {
		return nil, fmt.Errorf("invalid maintenance worker pubkey")
	}
	if c.RequestPubKey != s.servicePubKey {
		return nil, fmt.Errorf("maintenance request was not authored by this Bahia service")
	}
	if !validHexIdentifier(c.RequestEventID, 32) {
		return nil, fmt.Errorf("invalid maintenance request rumor id")
	}
	if c.DTag == "" {
		return nil, fmt.Errorf("maintenance request JSON-RPC id is required")
	}

	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	if len(s.pending) >= s.pendingLimit {
		return nil, fmt.Errorf("hygiene request correlation capacity exhausted")
	}
	if _, exists := s.pending[c.RequestEventID]; exists {
		return nil, fmt.Errorf("maintenance request rumor is already registered")
	}
	s.nextSequence++
	entry := hygienePendingRequest{
		correlation: c,
		sequence:    s.nextSequence,
		expires:     now.Add(s.pendingTTL),
	}
	s.pending[c.RequestEventID] = entry

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if current, ok := s.pending[c.RequestEventID]; ok && current.sequence == entry.sequence {
				delete(s.pending, c.RequestEventID)
			}
			s.mu.Unlock()
		})
	}, nil
}

// AcknowledgeMaintenanceResponse checks request binding and retires the
// correlation without materializing an observation.
func (s *ContextVMHygieneObservationSource) AcknowledgeMaintenanceResponse(_ context.Context, response controlplane.ContextVMResponseEnvelope) {
	if s == nil || response.Event == nil || response.EnvelopeFormat != cascontextvm.EnvelopeFormatNIP59 {
		return
	}
	requestID, ok := soleTagValue(response.Event.Tags, "e")
	if !ok {
		return
	}
	requestID = strings.ToLower(strings.TrimSpace(requestID))

	now := s.now().UTC()
	s.mu.Lock()
	s.pruneExpiredLocked(now)
	pending, ok := s.pending[requestID]
	s.mu.Unlock()
	if !ok {
		return
	}

	// Do not let an unauthenticated or misaddressed event consume a legitimate
	// pending request. For NIP-59 rumors Event.PubKey is authenticated by the
	// signed seal verified in UnwrapAny.
	if strings.ToLower(response.Event.PubKey.Hex()) != pending.correlation.WorkerPubKey {
		return
	}
	recipient, ok := soleTagValue(response.Event.Tags, "p")
	if !ok || strings.ToLower(strings.TrimSpace(recipient)) != pending.correlation.RequestPubKey {
		return
	}

	if response.JSONRPC != cascontextvm.JSONRPCVersion || response.MethodPresent || !response.IDPresent {
		s.logRejected(pending, "invalid JSON-RPC envelope")
		return
	}
	var responseID string
	if err := json.Unmarshal(response.ID, &responseID); err != nil || responseID != pending.correlation.DTag {
		s.logRejected(pending, "JSON-RPC id mismatch")
		return
	}
	// Only a fully bound response is terminal. A later result for the same
	// request cannot replace it, even if this result's payload is invalid.
	s.mu.Lock()
	current, stillPending := s.pending[requestID]
	if !stillPending || current.sequence != pending.sequence {
		s.mu.Unlock()
		return
	}
	delete(s.pending, requestID)
	s.mu.Unlock()

}

func (s *ContextVMHygieneObservationSource) pruneExpiredLocked(now time.Time) {
	for id, pending := range s.pending {
		if !now.Before(pending.expires) {
			delete(s.pending, id)
		}
	}
}

func (s *ContextVMHygieneObservationSource) logRejected(pending hygienePendingRequest, reason string) {
	s.logger.Warn("rejected correlated hygiene response",
		zap.String("worker", pending.correlation.WorkerPubKey),
		zap.String("method", pending.correlation.Method),
		zap.String("reason", reason),
	)
}

func soleTagValue(tags nostr.Tags, name string) (string, bool) {
	value := ""
	count := 0
	for _, tag := range tags {
		if len(tag) == 0 || tag[0] != name {
			continue
		}
		count++
		if count > 1 || len(tag) < 2 || strings.TrimSpace(tag[1]) == "" {
			return "", false
		}
		value = tag[1]
	}
	return value, count == 1
}

func validHexIdentifier(value string, bytes int) bool {
	if len(value) != bytes*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == bytes
}
