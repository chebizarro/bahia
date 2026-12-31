package reconcile

import (
	"context"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/repository"
	"go.uber.org/zap"
)

// DesiredStatePublisher publishes the state record of a service when a
// deployment has changed what is desired of it.
//
// The reconciler reads desired state from the published record and writes
// what it read back, to the relay and to the database row. The deploy paths
// change the row and announce it on the event bus. Without a publisher for
// that announcement the reconciler's next cycle restores the row from the
// record, and the service is recorded as wanting the artifact it had when
// it was first published, whatever has been deployed since.
//
// Only a change of what the deploy paths own is published: the desired
// artifact, hash, intent and unit, and the last successful run. Observation
// and drift stay the reconciler's, so a row that merely lags the record is
// never signed.
type DesiredStatePublisher struct {
	rows         repository.EnvironmentServiceStateRepository
	observations repository.RuntimeObservationRepository
	published    *CanonicalRuntimeSource
	publisher    RuntimeStatePublisher
	logger       *zap.Logger
}

// NewDesiredStatePublisher reads rows and observations from the database the
// deploy paths write, and the published record from the canonical source.
func NewDesiredStatePublisher(rows repository.EnvironmentServiceStateRepository, observations repository.RuntimeObservationRepository, published *CanonicalRuntimeSource, publisher RuntimeStatePublisher, logger *zap.Logger) *DesiredStatePublisher {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &DesiredStatePublisher{rows: rows, observations: observations, published: published, publisher: publisher, logger: logger}
}

// SetupSubscriptions registers the publisher on the event bus.
func (p *DesiredStatePublisher) SetupSubscriptions(bus events.Publisher) {
	bus.Subscribe(events.EventEnvironmentServiceStateChanged, func(ctx context.Context, e events.Event) {
		serviceID, envID, deleted, ok := stateEventCoordinate(e)
		if ok && !deleted {
			p.PublishPending(ctx, serviceID, envID)
		}
	})
}

// PublishPending publishes the service's row if it holds a deployment the
// published record does not, and reports whether the row holds one.
//
// A relay can refuse the record, as it does while the daemon's start-up
// burst has spent the outbound budget. The deployment then stays pending in
// the row. The reconciler calls this for every state of every cycle and
// leaves a pending row alone, so the record is offered again each cycle
// until a relay takes it.
func (p *DesiredStatePublisher) PublishPending(ctx context.Context, serviceID, envID uuid.UUID) bool {
	logger := p.logger.With(zap.String("service_id", serviceID.String()), zap.String("environment_id", envID.String()))
	row, err := p.rows.Get(ctx, serviceID, envID)
	if err != nil {
		logger.Error("desired state not published: reading the state row failed", zap.Error(err))
		return false
	}
	published, err := p.published.state(ctx, serviceID, envID)
	if err != nil {
		logger.Error("desired state not published: reading the published record failed", zap.Error(err))
		return false
	}
	// A row alone never creates a record: adoption and the registry publish
	// the first one, and a deleted coordinate stays deleted. A row no newer
	// than the record is an index that lags it, not a deployment.
	if row == nil || published == nil || sameDeployment(row, &published.EnvironmentServiceState) ||
		!row.UpdatedAt.After(published.UpdatedAt) {
		return false
	}
	// The reconciler refuses every state it reads if one record fails this
	// check, so a row that would fail it is not published.
	if err := validateCanonicalDesiredState(row); err != nil {
		logger.Error("desired state not published: the state row is not a valid record", zap.Error(err))
		return false
	}
	var observation *domain.RuntimeObservation
	if row.CurrentObservationID != nil {
		observation, err = p.observations.GetByID(ctx, *row.CurrentObservationID)
		if err != nil {
			logger.Error("desired state not published: reading its observation failed", zap.Error(err))
			return true
		}
	}
	if err := p.publisher.PublishState(ctx, row, observation); err != nil {
		logger.Error("publishing desired state failed; it is offered again on the next reconcile cycle", zap.Error(err))
	}
	return true
}

// sameDeployment reports whether two states agree on everything a deployment
// decides.
func sameDeployment(a, b *domain.EnvironmentServiceState) bool {
	return a.DesiredHash == b.DesiredHash &&
		sameID(a.DesiredArtifactID, b.DesiredArtifactID) &&
		sameID(a.DesiredIntentID, b.DesiredIntentID) &&
		sameID(a.DeploymentUnitID, b.DeploymentUnitID) &&
		sameID(a.LastSuccessfulRunID, b.LastSuccessfulRunID)
}

func sameID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stateEventCoordinate reads the service and environment a state-changed
// event is about, and whether it reports the state's deletion.
func stateEventCoordinate(e events.Event) (serviceID, envID uuid.UUID, deleted, ok bool) {
	res, isValue := e.Data.(events.ResourceData)
	if !isValue {
		ptr, isPointer := e.Data.(*events.ResourceData)
		if !isPointer || ptr == nil {
			return uuid.Nil, uuid.Nil, false, false
		}
		res = *ptr
	}
	serviceID, err := uuid.Parse(res.ServiceID)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false
	}
	envID, err = uuid.Parse(res.EnvironmentID)
	if err != nil {
		return uuid.Nil, uuid.Nil, false, false
	}
	return serviceID, envID, res.Deleted, true
}
