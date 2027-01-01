package nostr

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	gonostr "fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/repository"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"go.uber.org/zap"
)

// CanonicalNotificationRepository reads verified service-authored local state
// and commits channel and bounded delivery-window mutations through the outbox.
// It has no SQL dependency: an index cannot authorize a destination or delivery.
type CanonicalNotificationRepository struct {
	publisher *F74bCanonicalPublisher
	mu        sync.Mutex
}

func NewCanonicalNotificationRepository(publisher *F74bCanonicalPublisher) *CanonicalNotificationRepository {
	return &CanonicalNotificationRepository{publisher: publisher}
}

func (r *CanonicalNotificationRepository) Ready() error {
	if r == nil || r.publisher == nil || r.publisher.projector == nil || !r.publisher.projector.Enabled() || r.publisher.encryptor == nil {
		return fmt.Errorf("canonical notifications unavailable: publisher or confidential encryptor is not configured")
	}
	p := r.publisher.projector
	if p.history == nil || p.publisher == nil || p.signer == nil || p.servicePubkey == "" {
		return fmt.Errorf("canonical notifications unavailable: signed local state is not configured")
	}
	if p.stateHashKeys == nil || len(p.stateHashKeys.Refs(secretstore.PurposeConfidentialDedupe)) == 0 {
		return fmt.Errorf("canonical notifications unavailable: confidential-dedupe system key is not configured")
	}
	if loaded, _ := p.stateHashKeys.Status(); !loaded {
		return fmt.Errorf("canonical notifications unavailable: confidential-dedupe system key is not ready")
	}
	return nil
}

// records fails rather than delivering from a partial or unverifiable inventory.
func (r *CanonicalNotificationRepository) records(ctx context.Context, kind int) ([]gonostr.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.Ready(); err != nil {
		return nil, err
	}
	family := cpStateFamilies[kind]
	records, err := r.publisher.projector.history.FindByTag(ctx, "t", family.topic, []int{KindCASControlState}, canonicalViewLimit)
	if err != nil {
		return nil, fmt.Errorf("canonical notifications unavailable: local state read failed")
	}
	if len(records) >= canonicalViewLimit {
		return nil, fmt.Errorf("canonical notifications unavailable: local history limit reached")
	}
	latest := make(map[string]gonostr.Event)
	for _, record := range records {
		ev, e := SignedEventFromRecord(record)
		if e != nil {
			return nil, fmt.Errorf("canonical notifications unavailable: invalid signed state")
		}
		if ev.PubKey.Hex() != r.publisher.projector.servicePubkey {
			continue
		}
		d := tagValue(ev.Tags, "d")
		if int(ev.Kind) != KindCASControlState || d == "" || tagValue(ev.Tags, "t") != family.topic || tagValue(ev.Tags, "domain") != family.domain || tagValue(ev.Tags, "schema") != kinds.CASControlStateSchema || tagValue(ev.Tags, "legacy_kind") != strconv.Itoa(kind) || (tagValue(ev.Tags, "deleted") != "true" && tagValue(ev.Tags, "deleted") != "false") {
			return nil, fmt.Errorf("canonical notifications unavailable: invalid state envelope")
		}
		old, found := latest[d]
		if !found || ev.CreatedAt > old.CreatedAt || (ev.CreatedAt == old.CreatedAt && ev.ID.Hex() < old.ID.Hex()) {
			latest[d] = ev
		}
	}
	out := make([]gonostr.Event, 0, len(latest))
	for _, ev := range latest {
		out = append(out, ev)
	}
	return out, ctx.Err()
}

func (r *CanonicalNotificationRepository) ListChannels(ctx context.Context, enabledOnly bool) ([]domain.NotificationChannel, error) {
	records, err := r.records(ctx, KindNotificationChannelRegistry)
	if err != nil {
		return nil, err
	}
	channels := make([]domain.NotificationChannel, 0, len(records))
	for _, ev := range records {
		if isTombstoneTags(ev.Tags) {
			continue
		}
		d := tagValue(ev.Tags, "d")
		// Authenticate the OCK associated data before reading service-only credentials.
		if _, err := r.publisher.encryptor.DecryptConfidential(ctx, ev.Content, KindNotificationChannelRegistry, d, cpStateFamilies[KindNotificationChannelRegistry].topic); err != nil {
			return nil, fmt.Errorf("canonical notifications unavailable: channel decryption failed")
		}
		plain, err := r.publisher.encryptor.DecryptServiceInner(ctx, ev.Content)
		if err != nil || len(plain) == 0 {
			return nil, fmt.Errorf("canonical notifications unavailable: service-owned channel state missing")
		}
		var ch domain.NotificationChannel
		var envelope struct {
			Scope string `json:"key_org"`
		}
		if json.Unmarshal(plain, &ch) != nil || ch.ID == uuid.Nil || ch.ID.String() != d || json.Unmarshal([]byte(ev.Content), &envelope) != nil || (ch.OrgID != uuid.Nil && envelope.Scope != ch.OrgID.String()) || (ch.OrgID == uuid.Nil && envelope.Scope != kinds.FleetOCKScope) {
			return nil, fmt.Errorf("canonical notifications unavailable: channel identity or scope mismatch")
		}
		if !enabledOnly || ch.Enabled {
			channels = append(channels, ch)
		}
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].ID.String() < channels[j].ID.String() })
	return channels, nil
}

func (r *CanonicalNotificationRepository) GetChannelByID(ctx context.Context, id uuid.UUID) (*domain.NotificationChannel, error) {
	channels, err := r.ListChannels(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, ch := range channels {
		if ch.ID == id {
			return &ch, nil
		}
	}
	return nil, nil
}

func (r *CanonicalNotificationRepository) channelPublisher() *NotificationCanonicalPublisher {
	return NewNotificationCanonicalPublisher(r.publisher.projector, r.publisher.encryptor, r, zap.NewNop())
}

func (r *CanonicalNotificationRepository) ChannelOrgID(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	ch, err := r.GetChannelByID(ctx, id)
	if err != nil {
		return uuid.Nil, err
	}
	if ch != nil {
		return ch.OrgID, nil
	}
	// A retained tombstone still owns its coordinate, so replaying a delete
	// remains idempotent without inventing a fleet-scoped replacement.
	records, err := r.records(ctx, KindNotificationChannelRegistry)
	if err != nil {
		return uuid.Nil, err
	}
	for _, ev := range records {
		if tagValue(ev.Tags, "d") != id.String() || !isTombstoneTags(ev.Tags) {
			continue
		}
		plain, err := r.publisher.encryptor.DecryptConfidential(ctx, ev.Content, KindNotificationChannelRegistry, id.String(), cpStateFamilies[KindNotificationChannelRegistry].topic)
		var content struct {
			ID uuid.UUID `json:"id"`
		}
		var envelope struct {
			Scope string `json:"key_org"`
		}
		if err != nil || json.Unmarshal(plain, &content) != nil || content.ID != id || json.Unmarshal([]byte(ev.Content), &envelope) != nil {
			return uuid.Nil, fmt.Errorf("canonical notifications unavailable: invalid channel tombstone")
		}
		if envelope.Scope == kinds.FleetOCKScope {
			return uuid.Nil, nil
		}
		owner, err := uuid.Parse(envelope.Scope)
		if err != nil || owner == uuid.Nil {
			return uuid.Nil, fmt.Errorf("canonical notifications unavailable: invalid channel scope")
		}
		return owner, nil
	}
	return uuid.Nil, repository.ErrNotFound
}

func (r *CanonicalNotificationRepository) CreateChannel(ctx context.Context, ch *domain.NotificationChannel) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.Ready(); err != nil {
		return err
	}
	if ch == nil || ch.ID == uuid.Nil {
		return fmt.Errorf("notification channel ID is required")
	}
	existing, err := r.GetChannelByID(ctx, ch.ID)
	if err != nil {
		return err
	}
	if existing != nil {
		return fmt.Errorf("notification channel already exists")
	}
	return r.channelPublisher().PublishChannel(ctx, ch)
}

func (r *CanonicalNotificationRepository) UpdateChannel(ctx context.Context, ch *domain.NotificationChannel) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ch == nil {
		return fmt.Errorf("notification channel is required")
	}
	existing, err := r.GetChannelByID(ctx, ch.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return repository.ErrNotFound
	}
	if existing.OrgID != ch.OrgID {
		return fmt.Errorf("notification channel organization cannot change")
	}
	return r.channelPublisher().PublishChannel(ctx, ch)
}

func (r *CanonicalNotificationRepository) DeleteChannel(ctx context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Resolve the owner before publishing the tombstone, never from SQL.
	if _, err := r.ChannelOrgID(ctx, id); err != nil {
		return err
	}
	if err := r.publisher.PublishNotificationWindow(ctx, id, nil, true); err != nil {
		return err
	}
	return r.channelPublisher().PublishChannelDeleted(ctx, id)
}

type notificationWindow struct {
	ChannelID uuid.UUID                `json:"channel_id"`
	Logs      []domain.NotificationLog `json:"logs"`
}

func (r *CanonicalNotificationRepository) allLogs(ctx context.Context) ([]domain.NotificationLog, error) {
	records, err := r.records(ctx, KindNotificationLogState)
	if err != nil {
		return nil, err
	}
	logs := []domain.NotificationLog{}
	for _, ev := range records {
		if isTombstoneTags(ev.Tags) {
			continue
		}
		d := tagValue(ev.Tags, "d")
		plain, err := r.publisher.encryptor.DecryptConfidential(ctx, ev.Content, KindNotificationLogState, d, cpStateFamilies[KindNotificationLogState].topic)
		if err != nil {
			return nil, fmt.Errorf("canonical notifications unavailable: delivery log decryption failed")
		}
		var window notificationWindow
		var envelope struct {
			Scope string `json:"key_org"`
		}
		if json.Unmarshal(plain, &window) != nil || window.ChannelID == uuid.Nil || notificationLogDTag(window.ChannelID) != d || len(window.Logs) > NotificationLogWindowLimit || json.Unmarshal([]byte(ev.Content), &envelope) != nil || envelope.Scope != kinds.FleetOCKScope {
			return nil, fmt.Errorf("canonical notifications unavailable: invalid delivery window")
		}
		for _, log := range window.Logs {
			if log.ID == uuid.Nil || log.ChannelID != window.ChannelID {
				return nil, fmt.Errorf("canonical notifications unavailable: delivery identity mismatch")
			}
		}
		logs = append(logs, window.Logs...)
	}
	sortNotificationLogs(logs)
	return logs, nil
}
func sortNotificationLogs(logs []domain.NotificationLog) {
	sort.Slice(logs, func(i, j int) bool {
		if logs[i].CreatedAt.Equal(logs[j].CreatedAt) {
			return logs[i].ID.String() < logs[j].ID.String()
		}
		return logs[i].CreatedAt.After(logs[j].CreatedAt)
	})
}
func boundNotificationLogs(logs []domain.NotificationLog, limit int) []domain.NotificationLog {
	if limit <= 0 {
		limit = NotificationLogWindowLimit
	}
	if len(logs) > limit {
		return logs[:limit]
	}
	return logs
}

func (r *CanonicalNotificationRepository) channelLogs(ctx context.Context, id uuid.UUID) ([]domain.NotificationLog, error) {
	logs, err := r.allLogs(ctx)
	if err != nil {
		return nil, err
	}
	out := []domain.NotificationLog{}
	for _, log := range logs {
		if log.ChannelID == id {
			out = append(out, log)
		}
	}
	return out, nil
}
func (r *CanonicalNotificationRepository) ListLogsByChannel(ctx context.Context, id uuid.UUID, limit int) ([]domain.NotificationLog, error) {
	logs, err := r.channelLogs(ctx, id)
	return boundNotificationLogs(logs, limit), err
}
func (r *CanonicalNotificationRepository) ListRecentLogs(ctx context.Context, limit int) ([]domain.NotificationLog, error) {
	logs, err := r.allLogs(ctx)
	return boundNotificationLogs(logs, limit), err
}
func (r *CanonicalNotificationRepository) ListRetryable(ctx context.Context, maxAttempts int) ([]domain.NotificationLog, error) {
	logs, err := r.allLogs(ctx)
	if err != nil {
		return nil, err
	}
	out := []domain.NotificationLog{}
	for i := len(logs) - 1; i >= 0; i-- {
		log := logs[i]
		if (log.Status == domain.NotificationStatusPending || log.Status == domain.NotificationStatusRetrying) && log.Attempts < maxAttempts {
			out = append(out, log)
		}
	}
	return boundNotificationLogs(out, 100), nil
}
func (r *CanonicalNotificationRepository) CreateLog(ctx context.Context, log *domain.NotificationLog) error {
	return r.writeLog(ctx, log, true)
}
func (r *CanonicalNotificationRepository) UpdateLog(ctx context.Context, log *domain.NotificationLog) error {
	return r.writeLog(ctx, log, false)
}
func (r *CanonicalNotificationRepository) writeLog(ctx context.Context, log *domain.NotificationLog, create bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if log == nil || log.ChannelID == uuid.Nil {
		return fmt.Errorf("notification log channel is required")
	}
	ch, err := r.GetChannelByID(ctx, log.ChannelID)
	if err != nil {
		return err
	}
	if ch == nil {
		return repository.ErrNotFound
	}
	logs, err := r.channelLogs(ctx, log.ChannelID)
	if err != nil {
		return err
	}
	if log.ID == uuid.Nil {
		if !create {
			return repository.ErrNotFound
		}
		log.ID = uuid.New()
	}
	found := -1
	for i := range logs {
		if logs[i].ID == log.ID {
			found = i
			break
		}
	}
	if create && found >= 0 {
		return repository.ErrNotificationLogAlreadyExists
	}
	if !create && found < 0 {
		return repository.ErrNotFound
	}
	now := time.Now().UTC()
	log.UpdatedAt = now
	if create {
		if log.CreatedAt.IsZero() {
			log.CreatedAt = now
		}
		logs = append(logs, *log)
	} else {
		log.CreatedAt = logs[found].CreatedAt
		logs[found] = *log
	}
	sortNotificationLogs(logs)
	return r.publisher.publishNotificationWindow(ctx, log.ChannelID, logs, false, log.ID)
}

func (r *CanonicalNotificationRepository) GetChannelByIDForOrg(ctx context.Context, id, orgID uuid.UUID) (*domain.NotificationChannel, error) {
	ch, err := r.GetChannelByID(ctx, id)
	if err != nil || ch == nil {
		return nil, err
	}
	if ch.OrgID != orgID {
		return nil, repository.ErrNotFound
	}
	return ch, nil
}

var _ repository.NotificationRepository = (*CanonicalNotificationRepository)(nil)
