package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/notifications"
	"go.uber.org/zap"
)

type testNotificationRepo struct {
	channels map[uuid.UUID]*domain.NotificationChannel
	logs     map[uuid.UUID]*domain.NotificationLog
}

func newTestNotificationRepo() *testNotificationRepo {
	return &testNotificationRepo{
		channels: make(map[uuid.UUID]*domain.NotificationChannel),
		logs:     make(map[uuid.UUID]*domain.NotificationLog),
	}
}

func (r *testNotificationRepo) CreateChannel(_ context.Context, ch *domain.NotificationChannel) error {
	if ch.ID == uuid.Nil {
		ch.ID = uuid.New()
	}
	if ch.CreatedAt.IsZero() {
		ch.CreatedAt = time.Now().UTC()
	}
	if ch.UpdatedAt.IsZero() {
		ch.UpdatedAt = ch.CreatedAt
	}
	copy := *ch
	r.channels[ch.ID] = &copy
	return nil
}

func (r *testNotificationRepo) GetChannelByID(_ context.Context, id uuid.UUID) (*domain.NotificationChannel, error) {
	ch, ok := r.channels[id]
	if !ok {
		return nil, nil
	}
	copy := *ch
	return &copy, nil
}

func (r *testNotificationRepo) ListChannels(_ context.Context, enabledOnly bool) ([]domain.NotificationChannel, error) {
	out := make([]domain.NotificationChannel, 0, len(r.channels))
	for _, ch := range r.channels {
		if enabledOnly && !ch.Enabled {
			continue
		}
		out = append(out, *ch)
	}
	return out, nil
}

func (r *testNotificationRepo) UpdateChannel(_ context.Context, ch *domain.NotificationChannel) error {
	if _, ok := r.channels[ch.ID]; !ok {
		return nil
	}
	copy := *ch
	r.channels[ch.ID] = &copy
	return nil
}

func (r *testNotificationRepo) DeleteChannel(_ context.Context, id uuid.UUID) error {
	delete(r.channels, id)
	return nil
}

func (r *testNotificationRepo) CreateLog(_ context.Context, log *domain.NotificationLog) error {
	if log.ID == uuid.Nil {
		log.ID = uuid.New()
	}
	if log.CreatedAt.IsZero() {
		log.CreatedAt = time.Now().UTC()
	}
	if log.UpdatedAt.IsZero() {
		log.UpdatedAt = log.CreatedAt
	}
	copy := *log
	r.logs[log.ID] = &copy
	return nil
}

func (r *testNotificationRepo) UpdateLog(_ context.Context, log *domain.NotificationLog) error {
	copy := *log
	r.logs[log.ID] = &copy
	return nil
}

func (r *testNotificationRepo) ListLogsByChannel(_ context.Context, channelID uuid.UUID, limit int) ([]domain.NotificationLog, error) {
	out := make([]domain.NotificationLog, 0)
	for _, log := range r.logs {
		if log.ChannelID == channelID {
			out = append(out, *log)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *testNotificationRepo) ListRecentLogs(_ context.Context, limit int) ([]domain.NotificationLog, error) {
	out := make([]domain.NotificationLog, 0, len(r.logs))
	for _, log := range r.logs {
		out = append(out, *log)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *testNotificationRepo) ListRetryable(_ context.Context, maxAttempts int) ([]domain.NotificationLog, error) {
	out := make([]domain.NotificationLog, 0)
	for _, log := range r.logs {
		if (log.Status == domain.NotificationStatusPending || log.Status == domain.NotificationStatusRetrying) && log.Attempts < maxAttempts {
			out = append(out, *log)
		}
	}
	return out, nil
}

type testNotificationSender struct {
	sent []string
}

func (s *testNotificationSender) Send(_ context.Context, ch *domain.NotificationChannel, eventType string, _ map[string]any) error {
	s.sent = append(s.sent, fmt.Sprintf("%s:%s", ch.Name, eventType))
	return nil
}

func newTestMCPNotificationServer() (*Server, *testNotificationRepo, *testNotificationSender) {
	repo := newTestNotificationRepo()
	dispatcher := notifications.NewDispatcher(repo, zap.NewNop())
	sender := &testNotificationSender{}
	dispatcher.RegisterSender(domain.ChannelTypeWebhook, sender)
	server := newTestServerWithOptions(nil, zap.NewNop(), ServerDeps{
		NotificationRepo:       repo,
		NotificationDispatcher: dispatcher,
	})
	return server, repo, sender
}

func TestGetTools_IncludesNotificationChannelCRUDAndTest(t *testing.T) {
	server, _, _ := newTestMCPNotificationServer()
	required := map[string]bool{
		"bahia_list_notification_channels":  false,
		"bahia_get_notification_channel":    false,
		"bahia_create_notification_channel": false,
		"bahia_update_notification_channel": false,
		"bahia_delete_notification_channel": false,
		"bahia_test_notification_channel":   false,
		"bahia_list_notifications":          false,
		"bahia_mark_notification_read":      false,
	}

	for _, tool := range server.GetTools() {
		if _, ok := required[tool.Name]; ok {
			required[tool.Name] = true
		}
	}
	for name, present := range required {
		if !present {
			t.Fatalf("missing tool %s", name)
		}
	}
}

func TestCallTool_NotificationChannelValidation(t *testing.T) {
	ctx := authorizedMCPContext()
	server, _, _ := newTestMCPNotificationServer()

	result, err := server.CallTool(ctx, "bahia_create_notification_channel", map[string]interface{}{
		"name":         "bad",
		"channel_type": "email",
		"config":       map[string]interface{}{"address": "ops@example.com"},
	})
	if err != nil {
		t.Fatalf("call err: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected invalid channel type to return error")
	}

	result, err = server.CallTool(ctx, "bahia_get_notification_channel", map[string]interface{}{"channel_id": "not-a-uuid"})
	if err != nil {
		t.Fatalf("call err: %v", err)
	}
	if !result.IsError {
		t.Fatalf("expected invalid channel_id to return error")
	}
}

func TestGetTools_IncludesNotificationLogHandlers(t *testing.T) {
	server, _, _ := newTestMCPNotificationServer()
	required := map[string]bool{
		"bahia_list_notifications":     false,
		"bahia_get_notification":       false,
		"bahia_mark_notification_read": false,
		"bahia_dismiss_notification":   false,
	}

	for _, tool := range server.GetTools() {
		if _, ok := required[tool.Name]; ok {
			required[tool.Name] = true
			if tool.InputSchema["required"] == nil && tool.Name != "bahia_list_notifications" {
				t.Fatalf("%s missing required schema", tool.Name)
			}
		}
	}
	for name, present := range required {
		if !present {
			t.Fatalf("missing tool %s", name)
		}
	}
}

func TestCallTool_NotificationLogListAndMarkRead(t *testing.T) {
	ctx := authorizedMCPContext()
	server, _, _ := newTestMCPNotificationServer()
	fixture := attachCanonicalMCPFixture(t, server)
	encryptor := fixture.confidentialEncryptor(t, server)
	server.notificationRepo = nostrpool.NewCanonicalNotificationRepository(nostrpool.NewF74bCanonicalPublisher(fixture.projector, encryptor))
	channelID := uuid.New()
	if err := nostrpool.NewNotificationCanonicalPublisher(fixture.projector, encryptor, nil, zap.NewNop()).PublishChannel(ctx, &domain.NotificationChannel{ID: channelID, OrgID: uuid.New(), Name: "alerts", ChannelType: domain.ChannelTypeNostrDM}); err != nil {
		t.Fatal(err)
	}
	pendingDeployID := uuid.New()
	pendingBillingID := uuid.New()
	sentDeployID := uuid.New()
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)

	logs := []domain.NotificationLog{
		{
			ID:        pendingDeployID,
			ChannelID: channelID,
			EventType: "deployment.failed",
			Payload:   map[string]any{"service": "api"},
			Status:    domain.NotificationStatusPending,
			Attempts:  0,
			CreatedAt: now,
			UpdatedAt: now,
		},
		{
			ID:        pendingBillingID,
			ChannelID: channelID,
			EventType: "billing.low_balance",
			Payload:   map[string]any{"balance": 42},
			Status:    domain.NotificationStatusRetrying,
			Attempts:  2,
			LastError: "rate limited",
			CreatedAt: now.Add(time.Minute),
			UpdatedAt: now.Add(time.Minute),
		},
		{
			ID:        sentDeployID,
			ChannelID: channelID,
			EventType: "deployment.failed",
			Payload:   map[string]any{"service": "worker"},
			Status:    domain.NotificationStatusSent,
			Attempts:  1,
			CreatedAt: now.Add(2 * time.Minute),
			UpdatedAt: now.Add(2 * time.Minute),
		},
	}
	for i := range logs {
		if err := server.notificationRepo.CreateLog(ctx, &logs[i]); err != nil {
			t.Fatalf("create log: %v", err)
		}
	}

	listRes, err := server.CallTool(ctx, "bahia_list_notifications", map[string]interface{}{
		"status":     "unread",
		"event_type": "deployment.failed",
		"limit":      float64(10),
	})
	if err != nil {
		t.Fatalf("list err: %v", err)
	}
	if listRes.IsError {
		t.Fatalf("list returned error: %s", listRes.Content[0].Text)
	}
	listPayload := decodeResultMap(t, listRes)
	if int(listPayload["total"].(float64)) != 1 {
		t.Fatalf("expected one unread deployment notification, got %#v", listPayload)
	}
	notifications := listPayload["notifications"].([]interface{})
	notification := notifications[0].(map[string]interface{})
	if notification["id"] != pendingDeployID.String() || notification["status"] != string(domain.NotificationStatusPending) {
		t.Fatalf("unexpected notification payload: %#v", notification)
	}
	if _, ok := notification["last_error"]; ok {
		t.Fatalf("unexpected last_error on pending notification: %#v", notification)
	}

	retryListRes, err := server.CallTool(ctx, "bahia_list_notifications", map[string]interface{}{
		"status":     "unread",
		"event_type": "billing.low_balance",
	})
	if err != nil {
		t.Fatalf("retry list err: %v", err)
	}
	if retryListRes.IsError {
		t.Fatalf("retry list returned error: %s", retryListRes.Content[0].Text)
	}
	retryPayload := decodeResultMap(t, retryListRes)
	retryNotifications := retryPayload["notifications"].([]interface{})
	retryNotification := retryNotifications[0].(map[string]interface{})
	if retryNotification["last_error"] != "rate limited" {
		t.Fatalf("expected last_error for retrying notification, got %#v", retryNotification)
	}

	markRes, err := server.CallTool(ctx, "bahia_mark_notification_read", map[string]interface{}{
		"notification_id": pendingDeployID.String(),
	})
	if err != nil {
		t.Fatalf("mark read err: %v", err)
	}
	if !markRes.IsError || !strings.Contains(markRes.Content[0].Text, "delivery status") {
		t.Fatalf("mark-read must not manufacture completion: %#v", markRes)
	}

	storedLogs, readErr := server.notificationRepo.ListLogsByChannel(ctx, channelID, 50)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pendingRetained := false
	for _, log := range storedLogs {
		if log.ID == pendingDeployID {
			pendingRetained = log.Status == domain.NotificationStatusPending
		}
	}
	if !pendingRetained {
		t.Fatal("expected canonical pending delivery to remain unresolved")
	}

	readListRes, err := server.CallTool(ctx, "bahia_list_notifications", map[string]interface{}{"status": "read"})
	if err != nil {
		t.Fatalf("read list err: %v", err)
	}
	if readListRes.IsError {
		t.Fatalf("read list returned error: %s", readListRes.Content[0].Text)
	}
	readPayload := decodeResultMap(t, readListRes)
	if int(readPayload["total"].(float64)) != 1 {
		t.Fatalf("mark-read must not change delivery outcomes, got %#v", readPayload)
	}
}

func TestCallTool_NotificationLogUnsupportedAndValidation(t *testing.T) {
	ctx := authorizedMCPContext()
	server, _, _ := newTestMCPNotificationServer()
	attachCanonicalMCPFixture(t, server)

	result, err := server.CallTool(ctx, "bahia_get_notification", map[string]interface{}{"notification_id": uuid.New().String()})
	if err != nil {
		t.Fatalf("get call err: %v", err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "notification not found") {
		t.Fatalf("expected missing get error, got %#v", result)
	}

	result, err = server.CallTool(ctx, "bahia_dismiss_notification", map[string]interface{}{"notification_id": uuid.New().String()})
	if err != nil {
		t.Fatalf("dismiss call err: %v", err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "immutable audit records") {
		t.Fatalf("expected unsupported dismiss error, got %#v", result)
	}

	result, err = server.CallTool(ctx, "bahia_mark_notification_read", map[string]interface{}{})
	if err != nil {
		t.Fatalf("mark missing id call err: %v", err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "notification_id is required") {
		t.Fatalf("expected missing notification_id error, got %#v", result)
	}

	result, err = server.CallTool(ctx, "bahia_mark_notification_read", map[string]interface{}{"notification_id": "not-a-uuid"})
	if err != nil {
		t.Fatalf("mark invalid id call err: %v", err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "invalid notification_id") {
		t.Fatalf("expected invalid notification_id error, got %#v", result)
	}

	result, err = server.CallTool(ctx, "bahia_mark_notification_read", map[string]interface{}{"notification_id": uuid.New().String()})
	if err != nil {
		t.Fatalf("mark missing log call err: %v", err)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "notification not found") {
		t.Fatalf("expected notification not found error, got %#v", result)
	}

	unconfigured := newTestServerWithOptions(nil, zap.NewNop(), ServerDeps{})
	result, err = unconfigured.CallTool(ctx, "bahia_list_notifications", map[string]interface{}{})
	if err != nil {
		t.Fatalf("unconfigured call err: %v", err)
	}
	if result.IsError || !strings.Contains(result.Content[0].Text, `"notifications": []`) {
		t.Fatalf("expected empty canonical log result, got %#v", result)
	}
}
