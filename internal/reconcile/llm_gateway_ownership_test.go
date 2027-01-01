package reconcile

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/stretchr/testify/require"
)

type namespaceGateway struct {
	mu        sync.Mutex
	namespace string
	complete  bool
	resources []llmadapter.GatewayResource
}

func (g *namespaceGateway) InspectNamespace(context.Context, string) (llmadapter.GatewayNamespaceInspection, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return llmadapter.GatewayNamespaceInspection{NamespaceID: g.namespace, Complete: g.complete, Routes: append([]llmadapter.GatewayResource(nil), g.resources...)}, nil
}
func (*namespaceGateway) UpsertRoute(context.Context, string, llmadapter.GatewayRouteSpec) (*llmadapter.GatewayRouteObservation, error) {
	panic("ownership must not apply")
}
func (*namespaceGateway) GetRoute(context.Context, string, string) (*llmadapter.GatewayRouteObservation, error) {
	panic("per-route GET is not inventory")
}
func (*namespaceGateway) DeleteRoute(context.Context, string, string) error {
	panic("ownership must not delete")
}
func ownershipFixture(t *testing.T) (GatewayOwnership, *namespaceGateway, ApplySnapshot) {
	t.Helper()
	path := t.TempDir() + "/outbox.bolt"
	outbox, err := localstore.OpenOutbox(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, outbox.Close()) })
	lock, err := service.NewRuntimeApplyLock(path)
	require.NoError(t, err)
	gateway := &namespaceGateway{namespace: "actual-tenant", complete: true}
	route, env := uuid.New(), uuid.New()
	return GatewayOwnership{Outbox: outbox, Gateway: gateway, GatewayRef: "primary", Writer: "service-writer", Lock: lock}, gateway, ApplySnapshot{
		IntentID: uuid.New(), Spec: domain.DesiredServiceSpec{ServiceID: route, EnvironmentID: env}, LLM: &LLMEffectInput{Route: domain.LLMRoute{ID: route, GatewayConfig: &domain.LLMGatewayRouteConfig{PublicModel: "chat", Path: "/chat"}}}}
}

func bindOwnership(t *testing.T, o GatewayOwnership, s ApplySnapshot) *GatewayOwnershipClaim {
	t.Helper()
	unlock, namespace, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
	require.NoError(t, err)
	defer unlock()
	claim, err := o.Bind(t.Context(), s, namespace)
	require.NoError(t, err)
	return claim
}
func TestGatewayOwnershipPhysicalAliasAndEnvironmentFence(t *testing.T) {
	o, _, s := ownershipFixture(t)
	claim := bindOwnership(t, o, s)
	require.Equal(t, uint64(1), claim.Revision)
	alias := o
	alias.GatewayRef = "other-config-reference"
	other := s
	other.Spec.EnvironmentID = uuid.New()
	unlock, ns, err := alias.Fence(t.Context(), other.Spec.EnvironmentID)
	require.NoError(t, err)
	_, err = alias.Bind(t.Context(), other, ns)
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	unlock()
	// A held physical fence blocks another reference AND another environment.
	unlock, _, err = o.Fence(t.Context(), s.Spec.EnvironmentID)
	require.NoError(t, err)
	_, _, err = alias.Fence(t.Context(), other.Spec.EnvironmentID)
	require.ErrorIs(t, err, service.ErrEnvironmentApplyLockContended)
	unlock()
	for _, key := range []string{"model", "path"} {
		collision := s
		input := *s.LLM
		route := input.Route
		config := *route.GatewayConfig
		input.Route = route
		input.Route.GatewayConfig = &config
		collision.LLM = &input
		collision.LLM.Route.ID = uuid.New()
		collision.Spec.ServiceID = collision.LLM.Route.ID
		if key == "model" {
			config.Path = "/different"
		} else {
			config.PublicModel = "different"
		}
		unlock, ns, err = o.Fence(t.Context(), collision.Spec.EnvironmentID)
		require.NoError(t, err)
		_, err = o.Bind(t.Context(), collision, ns)
		require.ErrorIs(t, err, ErrGatewayTransitionRequired, key)
		unlock()
	}
}
func TestGatewayOwnershipLegacyTransitionAndRevision(t *testing.T) {
	o, g, s := ownershipFixture(t)
	g.resources = []llmadapter.GatewayResource{{RouteName: s.LLM.Route.ID.String(), PublicModel: "chat", Path: "/chat", ManagedConfigHash: "observed-exact-hash"}}
	unlock, ns, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
	require.NoError(t, err)
	defer unlock()
	_, err = o.Bind(t.Context(), s, ns)
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	_, err = o.Transition(t.Context(), s, ns, "adopt", "wrong-hash")
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	claim, err := o.Transition(t.Context(), s, ns, "adopt", "observed-exact-hash")
	require.NoError(t, err)
	require.Equal(t, "observed-exact-hash", claim.Evidence)
	s.LLM.GatewayNamespaceID = ns
	s.LLM.GatewayOwnershipRevision = claim.Revision
	require.NoError(t, o.Validate(t.Context(), s))
	_, err = o.Transition(t.Context(), s, ns, "retire", "absent")
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	g.resources = nil
	claim, err = o.Transition(t.Context(), s, ns, "retire", "absent")
	require.NoError(t, err)
	require.Equal(t, "retired", claim.State)
	_, err = o.Bind(t.Context(), s, ns)
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	claim, err = o.Transition(t.Context(), s, ns, "adopt", "absent")
	require.NoError(t, err)
	require.Equal(t, uint64(3), claim.Revision)
	require.ErrorIs(t, o.Validate(t.Context(), s), ErrFreshDecisionRequired)
	record, err := o.record(ns)
	require.NoError(t, err)
	require.Len(t, record.Claims, 1)
}
func TestGatewayOwnershipAmbiguousInventoryAndPhysicalMove(t *testing.T) {
	for _, mode := range []string{"incomplete", "alias", "duplicate", "identity-move"} {
		t.Run(mode, func(t *testing.T) {
			o, g, s := ownershipFixture(t)
			if mode == "incomplete" {
				g.complete = false
				_, _, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
				require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
				return
			}
			if mode == "identity-move" {
				bindOwnership(t, o, s)
				g.namespace = "different-physical-tenant"
				unlock, ns, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
				require.NoError(t, err)
				defer unlock()
				_, err = o.Bind(t.Context(), s, ns)
				require.ErrorIs(t, err, ErrGatewayTransitionRequired)
				return
			}
			resource := llmadapter.GatewayResource{RouteName: s.LLM.Route.ID.String(), PublicModel: "chat", Path: "/chat", ManagedConfigHash: "hash"}
			g.resources = []llmadapter.GatewayResource{resource}
			if mode == "alias" {
				resource.RouteName = "unmanaged-other-route"
			}
			g.resources = append(g.resources, resource)
			unlock, ns, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
			require.NoError(t, err)
			defer unlock()
			_, err = o.Transition(t.Context(), s, ns, "adopt", "hash")
			require.ErrorIs(t, err, ErrGatewayTransitionRequired)
		})
	}
}
func TestGatewayOwnershipLegacyStartedReceiptBlocksAdoption(t *testing.T) {
	o, _, s := ownershipFixture(t)
	old := s
	old.LLM = &LLMEffectInput{Route: domain.LLMRoute{ID: uuid.New()}}
	raw, err := json.Marshal(autoApplyReceipt{Snapshot: old, Phase: "effect_started"})
	require.NoError(t, err)
	require.NoError(t, o.Outbox.PutControlRecord(llmRouteReceiptFamily, old.IntentID.String(), raw))
	unlock, ns, err := o.Fence(t.Context(), s.Spec.EnvironmentID)
	require.NoError(t, err)
	defer unlock()
	_, err = o.Transition(t.Context(), s, ns, "adopt", "absent")
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
	_, err = o.Bind(t.Context(), s, ns)
	require.ErrorIs(t, err, ErrGatewayTransitionRequired)
}
func TestLegacyLLMOwnershipFieldsPreserveOmission(t *testing.T) {
	input := LLMEffectInput{}
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "gateway_namespace_id")
	require.NotContains(t, string(raw), "gateway_ownership_revision")
}

func TestGatewayOwnershipRejectsNoncanonicalModelInsteadOfSplittingPhysicalKey(t *testing.T) {
	for _, model := range []string{" chat ", "chat\t", "\nchat", " "} {
		t.Run(model, func(t *testing.T) {
			o, _, snapshot := ownershipFixture(t)
			bindOwnership(t, o, snapshot)
			prior, err := o.Outbox.GetControlRecord(llmGatewayOwnershipFamily, "actual-tenant")
			require.NoError(t, err)
			snapshot.LLM.Route.ID = uuid.New()
			snapshot.Spec.ServiceID = snapshot.LLM.Route.ID
			snapshot.Spec.EnvironmentID = uuid.New()
			snapshot.LLM.Route.GatewayConfig.PublicModel = model
			snapshot.LLM.Route.GatewayConfig.Path = "/different"
			padded := llmadapter.GatewayRouteSpec{RouteName: snapshot.LLM.Route.ID.String(), PublicModel: model, Path: "/different"}
			canonical := padded
			canonical.PublicModel = "chat"
			if model != " " {
				require.Equal(t, canonical.ManagedConfigHash(), padded.ManagedConfigHash(), "whitespace is not a distinct physical model key")
			}
			unlock, ns, err := o.Fence(t.Context(), snapshot.Spec.EnvironmentID)
			require.NoError(t, err)
			defer unlock()
			_, err = o.Bind(t.Context(), snapshot, ns)
			require.ErrorIs(t, err, ErrFreshDecisionRequired)
			_, err = o.Transition(t.Context(), snapshot, ns, "adopt", "absent")
			require.ErrorIs(t, err, ErrFreshDecisionRequired)
			after, err := o.Outbox.GetControlRecord(llmGatewayOwnershipFamily, ns)
			require.NoError(t, err)
			require.Equal(t, prior, after, "do not silently trim signed keys or create a second claim")
		})
	}
}

func TestGatewayOwnershipRejectsNoncanonicalRetainedAndInventoryKeysWithoutRewrite(t *testing.T) {
	for _, where := range []string{"current-record", "other-retired-record", "inventory"} {
		t.Run(where, func(t *testing.T) {
			o, gateway, snapshot := ownershipFixture(t)
			claim := *bindOwnership(t, o, snapshot)
			claim.PublicModel = " chat "
			ns := "actual-tenant"
			if where == "other-retired-record" {
				ns, claim.State = "old-tenant", "retired"
			}
			if where == "inventory" {
				gateway.resources = []llmadapter.GatewayResource{{RouteName: "unmanaged", PublicModel: claim.PublicModel, Path: "/other"}}
			} else {
				raw, err := json.Marshal(GatewayOwnershipRecord{NamespaceID: ns, Writer: o.Writer, Claims: map[string]GatewayOwnershipClaim{claim.RouteName: claim}})
				require.NoError(t, err)
				require.NoError(t, o.Outbox.PutControlRecord(llmGatewayOwnershipFamily, ns, raw))
			}
			before, err := o.Outbox.ControlRecordsByID(llmGatewayOwnershipFamily)
			require.NoError(t, err)
			snapshot.LLM.Route.ID = uuid.New()
			snapshot.Spec.ServiceID = snapshot.LLM.Route.ID
			snapshot.Spec.EnvironmentID = uuid.New()
			snapshot.LLM.Route.GatewayConfig.Path = "/new"
			_, err = o.Bind(t.Context(), snapshot, "actual-tenant")
			if where == "inventory" {
				require.ErrorIs(t, err, llmadapter.ErrGatewayInspectionUnavailable)
			} else {
				require.ErrorIs(t, err, ErrGatewayTransitionRequired)
			}
			after, err := o.Outbox.ControlRecordsByID(llmGatewayOwnershipFamily)
			require.NoError(t, err)
			require.Equal(t, before, after, "ambiguous legacy keys require operator action, not rewriting")
		})
	}
}
