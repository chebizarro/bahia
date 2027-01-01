package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"strings"
	"sync"
	"syscall"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/internal/service"
)

var errCanonicalIntegrity = errors.New("canonical recovery integrity conflict requires attention")
var errAcceptanceProofPending = errors.New("exact acceptance proof pending")
var errCheckpointClockPending = errors.New("canonical checkpoint coordinate clock is ahead")

// canonicalRecovery owns one execution loop. Dirty generations survive coalesced
// wakes; deadlines retry only failed local operations, never relay completion.
type canonicalRecovery struct {
	outbox      *localstore.Outbox
	store       *localstore.Store
	lock        service.EnvironmentApplyTryLocker
	family      string
	accepted    <-chan struct{}
	reconcile   func(context.Context, string, []byte) error
	matches     func([]byte, nostr.Event) bool
	lockMatches func([]byte, uuid.UUID) bool
	fingerprint func(string) (string, error)
	log         func(error)
	mu          sync.Mutex
	items       map[string]*recoveryWork
	wake        chan struct{}
}
type recoveryWork struct {
	raw         []byte
	generation  uint64
	handled     uint64
	deadline    time.Time
	attempt     int
	progress    string
	running     bool
	lockBlocked bool
}

// Unknown errors wait for a relevant event or operator action. A timer is
// reserved for a positively classified operational failure, not failed input
// validation, denied authority or an uncertain effect.
func recoveryRetry(err error) bool {
	if recoveryHold(err) {
		return false
	}
	if errors.Is(err, errCheckpointRepairRetryable) {
		return true
	}
	if errors.Is(err, errAcceptanceProofPending) || errors.Is(err, nostrutil.ErrPublishIncomplete) ||
		errors.Is(err, ErrFreshDecisionRequired) || errors.Is(err, ErrAutoApplyRecoveryRequired) ||
		errors.Is(err, ErrGatewayTransitionRequired) || errors.Is(err, llmadapter.ErrGatewayInspectionUnavailable) {
		return false
	}
	return retryableCanonicalOperation(err)
}

func recoveryHold(err error) bool {
	if err == nil {
		return true
	}
	for _, permanent := range []error{context.Canceled, localstore.ErrReadOnly, ErrAutoApplyIntegrity,
		localstore.ErrDeliveryIntegrity, errCanonicalIntegrity, nostrutil.ErrPublishAbandoned,
		secretstore.ErrDenied, secretstore.ErrNotConfigured, secretstore.ErrInvalidRef,
		secretstore.ErrNotFound, secretstore.ErrNoRecord, secretstore.ErrRevoked,
		secretstore.ErrExpired, secretstore.ErrVersionMismatch, syscall.EACCES, syscall.EPERM} {
		if errors.Is(err, permanent) {
			return true
		}
	}
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	return errors.As(err, &syntax) || errors.As(err, &shape)
}

// This allowlist is shared with exact checkpoint repair: joining a final
// disposition with a retry marker must not turn an unknown/permanent signing
// or storage failure into a timer. Callers retain the original typed cause.
func retryableCanonicalOperation(err error) bool {
	if recoveryHold(err) {
		return false
	}
	for _, transient := range []error{service.ErrEnvironmentApplyLockContended, errCheckpointClockPending, secretstore.ErrUnavailable,
		signet.ErrNotConnected, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF,
		syscall.EINTR, syscall.EAGAIN, syscall.EBUSY, syscall.EIO, syscall.ENOSPC, syscall.EDQUOT,
		syscall.EMFILE, syscall.ENFILE, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EPIPE, syscall.ETIMEDOUT} {
		if errors.Is(err, transient) {
			return true
		}
	}
	var temporary interface{ Temporary() bool }
	return errors.As(err, &temporary) && temporary.Temporary()
}

func recoveryDelay(id string, attempt int) time.Duration {
	base := time.Second << min(attempt, 6)
	if base > 60*time.Second {
		base = 60 * time.Second
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	// Positive bounded jitter preserves the one-second minimum and 60s cap.
	delay := base + time.Duration(h.Sum32()%201)*base/1000
	return min(delay, 60*time.Second)
}
func (r *canonicalRecovery) markLocked(id string) {
	item := r.items[id]
	if item == nil {
		item = &recoveryWork{}
		r.items[id] = item
	}
	item.generation++
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
func (r *canonicalRecovery) change(change localstore.Change) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if change.Family == r.family {
		r.markLocked(change.Key)
		return
	}
	if change.Event == nil {
		return
	}
	for id, item := range r.items {
		if id != "" && (item.raw == nil || r.matches(item.raw, *change.Event)) {
			r.markLocked(id)
		}
	}
}
func (r *canonicalRecovery) run(ctx context.Context) error {
	r.items = make(map[string]*recoveryWork)
	r.wake = make(chan struct{}, 1)
	stopOutbox := r.outbox.SubscribeChanges(r.change)
	defer stopOutbox()
	if r.store != nil {
		stop := r.store.SubscribeChanges(r.change)
		defer stop()
	}
	if lock, ok := r.lock.(interface{ SubscribeRelease(func(uuid.UUID)) func() }); ok {
		stop := lock.SubscribeRelease(func(env uuid.UUID) {
			r.mu.Lock()
			defer r.mu.Unlock()
			for id, item := range r.items {
				if item.lockBlocked && !item.running && r.lockMatches(item.raw, env) {
					r.markLocked(id)
				}
			}
		})
		defer stop()
	}
	// Subscribe before discovery, including when bootstrap has already completed.
	r.mu.Lock()
	r.markLocked("")
	r.mu.Unlock()
	for {
		if ctx.Err() != nil {
			return nil
		}
		now := time.Now()
		id := ""
		found := false
		var next time.Time
		r.mu.Lock()
		for key, item := range r.items {
			if item.generation != item.handled || (!item.deadline.IsZero() && !now.Before(item.deadline)) {
				id, found, item.running = key, true, true
				break
			}
			if !item.deadline.IsZero() && (next.IsZero() || item.deadline.Before(next)) {
				next = item.deadline
			}
		}
		var generation uint64
		if found {
			generation = r.items[id].generation
		}
		r.mu.Unlock()
		if found {
			var err error
			if id == "" {
				var rows map[string][]byte
				rows, err = r.outbox.ControlRecordsByID(r.family)
				if err == nil {
					r.mu.Lock()
					for key, raw := range rows {
						r.markLocked(key)
						r.items[key].raw = raw
					}
					r.mu.Unlock()
				}
			} else {
				var raw []byte
				raw, err = r.outbox.GetControlRecord(r.family, id)
				if err == nil && raw != nil {
					r.mu.Lock()
					r.items[id].raw = raw
					r.mu.Unlock()
					err = r.reconcile(ctx, id, raw)
				}
			}
			// Progress that could not be read is unknown, not changed: the
			// item keeps its place in the retry schedule.
			progress, progressKnown := "", true
			if id != "" && r.fingerprint != nil {
				var readErr error
				if progress, readErr = r.fingerprint(id); readErr != nil {
					progressKnown = false
					if r.log != nil {
						r.log(readErr)
					}
				}
			}
			r.mu.Lock()
			item := r.items[id]
			item.running, item.handled, item.lockBlocked = false, generation, errors.Is(err, service.ErrEnvironmentApplyLockContended)
			if progressKnown && item.progress != progress {
				item.attempt = 0
				item.progress = progress
			}
			item.deadline = time.Time{}
			if recoveryRetry(err) {
				item.deadline = time.Now().Add(recoveryDelay(id, item.attempt))
				item.attempt++
			} else {
				item.attempt = 0
			}
			if id == "" && err == nil {
				delete(r.items, id)
			}
			r.mu.Unlock()
			if err != nil && r.log != nil {
				r.log(err)
			}
			continue
		}
		var timer *time.Timer
		var deadline <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-deadline:
		case <-r.accepted:
			r.mu.Lock()
			for key := range r.items {
				if key != "" {
					r.markLocked(key)
				}
			}
			r.mu.Unlock()
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func recoveryMatches(snapshot ApplySnapshot, request, decision string, event nostr.Event) bool {
	for _, tag := range event.Tags {
		if len(tag) > 1 && tag[0] == "e" && tag[1] != "" {
			for _, id := range []string{request, decision, snapshot.ServiceEventID, snapshot.StateEventID, snapshot.IntentEventID, snapshot.EnvironmentEventID, snapshot.ArtifactEventID, snapshot.RouteEventID, snapshot.ReleaseEventID} {
				if id != "" && tag[1] == id {
					return true
				}
			}
		}
	}
	if event.ID.Hex() == request || event.ID.Hex() == decision || tagValue(event.Tags, "e") == request || tagValue(event.Tags, "e") == decision || tagValue(event.Tags, "intent_id") == snapshot.IntentID.String() {
		return true
	}
	if snapshot.Tool != nil && tagValue(event.Tags, "t") == kinds.CPStateTopicToolDenylist {
		return true
	}
	coordinates := []string{tagValue(event.Tags, "d")}
	for _, tag := range event.Tags {
		if len(tag) > 1 && tag[0] == "a" {
			parts := strings.SplitN(tag[1], ":", 3)
			if len(parts) == 3 {
				coordinates = append(coordinates, parts[2])
			}
		}
	}
	for _, coordinate := range coordinates {
		if snapshot.Tool != nil && strings.HasPrefix(coordinate, "tool-denylist:") {
			return true
		}
		if coordinate != "" && (coordinate == snapshot.Spec.ServiceID.String() || coordinate == snapshot.Spec.EnvironmentID.String() ||
			coordinate == kinds.ServiceStateDTag(snapshot.Spec.ServiceID.String(), snapshot.Spec.EnvironmentID.String()) || coordinate == snapshot.DecisionCoordinate ||
			(snapshot.LLM != nil && coordinate == "llm:release:"+snapshot.LLM.Release.ID.String())) {
			return true
		}
	}
	return false
}

func recoveryFingerprint(outbox *localstore.Outbox, id string, families ...string) (string, error) {
	result := ""
	for _, family := range families {
		raw, err := outbox.GetControlRecord(family, id)
		if err != nil {
			return "", fmt.Errorf("read %s record of %s: %w", family, id, err)
		}
		result += string(raw)
	}
	return result, nil
}
