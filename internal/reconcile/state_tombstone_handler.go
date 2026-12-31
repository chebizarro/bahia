package reconcile

import (
	"context"

	"github.com/openagentsinc/bahia/internal/events"
	"go.uber.org/zap"
)

// StateTombstoneHandler subscribes to EventEnvironmentServiceStateChanged on
// the in-process event bus and publishes a cp-state tombstone to relays when
// the event carries Deleted: true. This replaces the projector's handleEvent
// state tombstone case.
type StateTombstoneHandler struct {
	publisher RuntimeStatePublisher
	logger    *zap.Logger
}

// NewStateTombstoneHandler creates a handler that publishes state tombstones.
func NewStateTombstoneHandler(publisher RuntimeStatePublisher, logger *zap.Logger) *StateTombstoneHandler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &StateTombstoneHandler{publisher: publisher, logger: logger}
}

// SetupSubscriptions registers the tombstone handler on the event bus.
func (h *StateTombstoneHandler) SetupSubscriptions(bus events.Publisher) {
	bus.Subscribe(events.EventEnvironmentServiceStateChanged, func(ctx context.Context, e events.Event) {
		h.handleEvent(ctx, e)
	})
}

func (h *StateTombstoneHandler) handleEvent(ctx context.Context, e events.Event) {
	serviceID, envID, deleted, ok := stateEventCoordinate(e)
	if !ok || !deleted {
		return
	}
	if pubErr := h.publisher.PublishStateTombstone(ctx, serviceID, envID); pubErr != nil {
		h.logger.Warn("publish state tombstone failed",
			zap.String("service_id", serviceID.String()),
			zap.String("environment_id", envID.String()),
			zap.Error(pubErr))
	}
}
