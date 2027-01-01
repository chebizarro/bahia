package app

import (
	"fiatjaf.com/nostr"
	adapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/notifications"
	"go.uber.org/zap"
)

func newNotificationSystem(canonical *adapter.F74bCanonicalPublisher, relays *adapter.RelayPool, signer nostr.Keyer, publisher events.Publisher, logger *zap.Logger) (*adapter.CanonicalNotificationRepository, *notifications.Dispatcher) {
	repo := adapter.NewCanonicalNotificationRepository(canonical)
	dispatcher := notifications.NewDispatcher(repo, logger)
	dispatcher.RegisterSender(domain.ChannelTypeWebhook, notifications.NewWebhookSender())
	if signer != nil {
		dispatcher.RegisterSender(domain.ChannelTypeNostrDM, notifications.NewNostrDMSender(relays, signer, logger))
	}
	dispatcher.SetupSubscriptions(publisher)
	return repo, dispatcher
}
