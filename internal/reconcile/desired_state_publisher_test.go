package reconcile

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	gonostr "fiatjaf.com/nostr"
	"github.com/google/uuid"
	nostrAdapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/events"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// deployedService is one service whose state record is on the relay, with
// the database rows the deploy paths write beside it.
type deployedService struct {
	t                *testing.T
	store            *localstore.Store
	key              gonostr.SecretKey
	source           *CanonicalRuntimeSource
	serviceID, envID uuid.UUID
	rows             *fakeStateRepo
	relay            *storingRuntimeStatePublisher
}

func newDeployedService(t *testing.T) *deployedService {
	t.Helper()
	store, err := localstore.Open(filepath.Join(t.TempDir(), "events.bolt"))
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	key := gonostr.Generate()
	source, err := NewCanonicalRuntimeSource(store, key.Public().Hex())
	require.NoError(t, err)
	s := &deployedService{t: t, store: store, key: key, source: source, serviceID: uuid.New(), envID: uuid.New(),
		rows: &fakeStateRepo{}, relay: &storingRuntimeStatePublisher{t: t, store: store, key: key}}
	canonicalRuntimeFixture(t, store, key, s.serviceID, s.envID, "", "")
	return s
}

// wanting returns a valid state of the service that desires the given image.
func (s *deployedService) wanting(image string, drift domain.DriftStatus) *domain.EnvironmentServiceState {
	artifactID := uuid.New()
	spec := &domain.DesiredServiceSpec{SchemaVersion: "4", ServiceID: s.serviceID, EnvironmentID: s.envID,
		ArtifactID: artifactID, StableServiceKey: "api", ImageRef: image}
	spec.ComputeDesiredHash()
	return &domain.EnvironmentServiceState{ServiceID: s.serviceID, EnvironmentID: s.envID, DriftStatus: drift,
		DesiredArtifactID: &artifactID, DesiredRuntimeState: spec, DesiredHash: spec.DesiredHash}
}

// onRelay puts a state record of the service on the relay, as adoption does.
func (s *deployedService) onRelay(state *domain.EnvironmentServiceState, at gonostr.Timestamp) {
	s.t.Helper()
	tags, content := nostrAdapter.RuntimeStateRecord(state, nil)
	saveCanonicalRuntimeEvent(s.t, s.store, s.key, kinds.ServiceState,
		nostrAdapter.ServiceStateDTag(s.serviceID, s.envID), false, content, at, tags)
}

func (s *deployedService) published() *domain.EnvironmentServiceState {
	s.t.Helper()
	state, err := s.source.state(context.Background(), s.serviceID, s.envID)
	require.NoError(s.t, err)
	require.NotNil(s.t, state)
	return &state.EnvironmentServiceState
}

// deployed returns the row a deployment of the given image leaves: a valid
// state written after every record already on the relay.
func (s *deployedService) deployed(image string) *domain.EnvironmentServiceState {
	row := s.wanting(image, domain.DriftStatusDeploying)
	row.UpdatedAt = time.Now().UTC()
	return row
}

func (s *deployedService) publisher() *DesiredStatePublisher {
	return NewDesiredStatePublisher(s.rows, &fakeObservationRepo{}, s.source, s.relay, zap.NewNop())
}

// stateChanged announces on the event bus that the service's row changed.
func (s *deployedService) stateChanged(deleted bool) {
	bus := &capturingBus{}
	s.publisher().SetupSubscriptions(bus)
	bus.handler(context.Background(), events.Event{
		Type: events.EventEnvironmentServiceStateChanged,
		Data: events.ResourceData{ServiceID: s.serviceID.String(), EnvironmentID: s.envID.String(), Deleted: deleted},
	})
}

type capturingBus struct {
	events.NoopPublisher
	handler events.Handler
}

func (b *capturingBus) Subscribe(_ events.EventType, h events.Handler) { b.handler = h }

func (s *deployedService) reconciler() *Reconciler {
	services, environments, states, observations, units := CanonicalRuntimeRepositories(s.source, nil, nil, s.rows, nil, nil)
	r := NewReconciler(services, environments, nil, units, observations, states,
		&mockRuntimeResolver{rt: &mockRuntime{observeNormHash: "observed", observeHealth: domain.HealthStatusHealthy}},
		&mockPublisher{}, time.Minute, zap.NewNop())
	r.SetRuntimeStatePublisher(s.relay)
	r.SetDesiredStatePublisher(s.publisher())
	return r
}

func TestADeploymentReplacesTheDesiredStateOnTheRelay(t *testing.T) {
	s := newDeployedService(t)
	adopted := s.wanting("registry.example/api@sha256:adopted", domain.DriftStatusInSync)
	s.onRelay(adopted, 100)
	deployed := s.deployed("registry.example/api@sha256:built")
	intentID := uuid.New()
	deployed.DesiredIntentID = &intentID
	s.rows.states = []domain.EnvironmentServiceState{*deployed}

	s.stateChanged(false)

	require.Equal(t, 1, s.relay.count)
	require.Equal(t, deployed.DesiredArtifactID, s.published().DesiredArtifactID)
	require.Equal(t, deployed.DesiredHash, s.published().DesiredHash)
	require.Equal(t, deployed.DesiredIntentID, s.published().DesiredIntentID)

	s.stateChanged(false)
	require.Equal(t, 1, s.relay.count, "the record already says what the row says")
}

func TestARowIsNotPublishedUnlessADeploymentChangedIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		row     func(s *deployedService, adopted *domain.EnvironmentServiceState) *domain.EnvironmentServiceState
		deleted bool
		noRelay bool
	}{
		{name: "the row differs from the record only in what the reconciler observed",
			row: func(_ *deployedService, adopted *domain.EnvironmentServiceState) *domain.EnvironmentServiceState {
				lagging := *adopted
				lagging.DriftStatus = domain.DriftStatusDrifted
				lagging.UpdatedAt = time.Now().UTC()
				return &lagging
			}},
		{name: "the row's desired state does not match its hash",
			row: func(s *deployedService, _ *domain.EnvironmentServiceState) *domain.EnvironmentServiceState {
				broken := s.deployed("registry.example/api@sha256:built")
				broken.DesiredHash = "sha256:other"
				return broken
			}},
		{name: "the row was written before the record and so only lags it",
			row: func(s *deployedService, _ *domain.EnvironmentServiceState) *domain.EnvironmentServiceState {
				return s.wanting("registry.example/api@sha256:built", domain.DriftStatusDeploying)
			}},
		{name: "the state was deleted", deleted: true,
			row: func(s *deployedService, _ *domain.EnvironmentServiceState) *domain.EnvironmentServiceState {
				return s.deployed("registry.example/api@sha256:built")
			}},
		{name: "the service has no record on the relay", noRelay: true,
			row: func(s *deployedService, _ *domain.EnvironmentServiceState) *domain.EnvironmentServiceState {
				return s.deployed("registry.example/api@sha256:built")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDeployedService(t)
			adopted := s.wanting("registry.example/api@sha256:adopted", domain.DriftStatusInSync)
			if !tc.noRelay {
				s.onRelay(adopted, 100)
			}
			s.rows.states = []domain.EnvironmentServiceState{*tc.row(s, adopted)}

			s.stateChanged(tc.deleted)

			require.Zero(t, s.relay.count)
			if !tc.noRelay {
				require.Equal(t, adopted.DesiredArtifactID, s.published().DesiredArtifactID)
			}
		})
	}
}

func TestAReconcileCycleDoesNotWriteBackTheDesiredStateItStartedWith(t *testing.T) {
	s := newDeployedService(t)
	s.onRelay(s.wanting("registry.example/api@sha256:adopted", domain.DriftStatusInSync), 100)
	heldByTheCycle := *s.published()
	deployed := s.wanting("registry.example/api@sha256:built", domain.DriftStatusInSync)
	s.onRelay(deployed, 150)

	require.NoError(t, s.reconciler().reconcileOne(context.Background(), &heldByTheCycle))

	require.Zero(t, s.relay.count)
	require.Equal(t, deployed.DesiredArtifactID, s.published().DesiredArtifactID)
}

func TestADeploymentWithoutAnIntentIsObservedAgain(t *testing.T) {
	s := newDeployedService(t)
	s.onRelay(s.wanting("registry.example/api@sha256:built", domain.DriftStatusDeploying), 100)

	require.NoError(t, s.reconciler().reconcileOne(context.Background(), s.published()))

	require.Equal(t, 1, s.relay.count)
	require.NotEqual(t, domain.DriftStatusDeploying, s.published().DriftStatus)
}

// The daemon replaces itself by a deployment and its first seconds spend the
// outbound budget, so the relays refuse the record of that very deployment.
func TestADeploymentTheRelaysRefusedIsOfferedAgainByTheNextCycle(t *testing.T) {
	s := newDeployedService(t)
	s.onRelay(s.wanting("registry.example/api@sha256:adopted", domain.DriftStatusInSync), 100)
	heldByTheCycle := *s.published()
	deployed := s.deployed("registry.example/api@sha256:built")
	s.rows.states = []domain.EnvironmentServiceState{*deployed}

	s.relay.refuse = errors.New("outbound publication budget exhausted")
	s.stateChanged(false)
	require.NoError(t, s.reconciler().reconcileOne(context.Background(), &heldByTheCycle))
	require.Zero(t, s.relay.count, "the cycle must not write the old desired state over the pending deployment")
	require.Zero(t, s.rows.upserts, "the row still holds the deployment")

	s.relay.refuse = nil
	require.NoError(t, s.reconciler().reconcileOne(context.Background(), &heldByTheCycle))
	require.Equal(t, 1, s.relay.count)
	require.Equal(t, deployed.DesiredArtifactID, s.published().DesiredArtifactID)
}
