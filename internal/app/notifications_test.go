package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	adapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestNotificationStartupEventWithoutCanonicalDependencies(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	handled := make(chan struct{}, 3)
	logger := zap.New(zapcore.RegisterHooks(core, func(entry zapcore.Entry) error {
		if entry.Message == "event handler failed" || entry.Message == "event handler panic" {
			handled <- struct{}{}
		}
		return nil
	}))
	bus := events.NewInProcessPublisher(logger)
	repo, dispatcher := newNotificationSystem(adapter.NewF74bCanonicalPublisher(nil, nil), nil, nil, bus, logger)
	require.ErrorContains(t, repo.Ready(), "unavailable")
	require.ErrorContains(t, dispatcher.Dispatch(context.Background(), string(events.EventReconcileCompleted), nil), "unavailable")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bus.Publish(ctx, events.Event{Type: events.EventReconcileCompleted})
	for range 3 {
		select {
		case <-handled:
		case <-ctx.Done():
			t.Fatal("startup event did not report notification unavailability")
		}
	}
	require.Zero(t, logs.FilterMessage("event handler panic").Len())
	failures := logs.FilterMessage("event handler failed").All()
	require.Len(t, failures, 3)
	for _, entry := range failures {
		require.Contains(t, entry.ContextMap()["error"], "canonical notifications unavailable")
	}
}

func TestNotificationDBLessStartupPreservesMissingConfigReadiness(t *testing.T) {
	restore := stubDBHooks(t, errors.New("database unavailable"), nil)
	defer restore()
	cfg := startupTestConfig("emergency")
	cfg.Nostr.PublishEnabled = true
	app, err := New(cfg)
	require.NoError(t, err)
	defer closeRelayPools(app.relayPools...)
	defer syncTestLogger(t, app.Logger)
	require.Nil(t, app.DB)
	requireCheckStatus(t, app.Health.Readiness().Checks, "system_keys", HealthStatusFail)
	response := httptest.NewRecorder()
	app.HTTPServer.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}
