package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/service"
)

const llmGatewayOwnershipFamily = "canonical-llm-gateway-ownership-v1"

var ErrGatewayTransitionRequired = errors.New("physical gateway ownership requires explicit offline operator transition")

// GatewayOwnershipClaim freezes public resource keys for one environment.
// Retired claims remain as tombstones; no operation here deletes gateway state.
type GatewayOwnershipClaim struct {
	RouteID       uuid.UUID `json:"route_id"`
	EnvironmentID uuid.UUID `json:"environment_id"`
	RouteName     string    `json:"route_name"`
	PublicModel   string    `json:"public_model"`
	Path          string    `json:"path"`
	Revision      uint64    `json:"revision"`
	State         string    `json:"state"`
	Evidence      string    `json:"evidence"`
}

type GatewayOwnershipRecord struct {
	NamespaceID string                           `json:"namespace_id"`
	Writer      string                           `json:"writer"`
	Claims      map[string]GatewayOwnershipClaim `json:"claims"`
}

// GatewayOwnership manages one journal's claims. The namespace must have one
// authorized Bahia writer; this local fence cannot coordinate separate journals.
type GatewayOwnership struct {
	Outbox     *localstore.Outbox
	Gateway    llmadapter.GatewayRouteManager
	GatewayRef string
	Writer     string
	Lock       service.EnvironmentApplyTryLocker
}

func (o GatewayOwnership) Inspect(ctx context.Context) (llmadapter.GatewayNamespaceInspection, *GatewayOwnershipRecord, error) {
	inspector, ok := o.Gateway.(llmadapter.GatewayOwnershipInspector)
	if !ok {
		return llmadapter.GatewayNamespaceInspection{}, nil, llmadapter.ErrGatewayInspectionUnavailable
	}
	inventory, err := inspector.InspectNamespace(ctx, o.GatewayRef)
	if err != nil {
		return inventory, nil, err
	}
	if err = inventory.Validate(); err != nil {
		return inventory, nil, err
	}
	record, err := o.record(inventory.NamespaceID)
	return inventory, record, err
}

func (o GatewayOwnership) record(namespace string) (*GatewayOwnershipRecord, error) {
	raw, err := o.Outbox.GetControlRecord(llmGatewayOwnershipFamily, namespace)
	if err != nil || raw == nil {
		return nil, err
	}
	var record GatewayOwnershipRecord
	if json.Unmarshal(raw, &record) != nil || record.NamespaceID != namespace || namespace == "" || namespace != strings.TrimSpace(namespace) || record.Writer == "" || record.Claims == nil {
		return nil, fmt.Errorf("%w: corrupt ownership record", ErrGatewayTransitionRequired)
	}
	for key, claim := range record.Claims {
		if key != claim.RouteID.String() || claim.RouteID == uuid.Nil || claim.EnvironmentID == uuid.Nil || claim.RouteName != key || claim.Revision == 0 ||
			strings.TrimSpace(claim.PublicModel) == "" || claim.PublicModel != strings.TrimSpace(claim.PublicModel) ||
			!strings.HasPrefix(claim.Path, "/") || claim.Path != strings.TrimSpace(claim.Path) || (claim.State != "active" && claim.State != "retired" && claim.State != "transition_required") {
			return nil, fmt.Errorf("%w: corrupt ownership claim", ErrGatewayTransitionRequired)
		}
	}
	return &record, nil
}

func gatewayClaim(snapshot ApplySnapshot) (GatewayOwnershipClaim, error) {
	if snapshot.LLM == nil || snapshot.LLM.Route.GatewayConfig == nil || snapshot.Spec.EnvironmentID == uuid.Nil || snapshot.LLM.Route.ID == uuid.Nil {
		return GatewayOwnershipClaim{}, ErrFreshDecisionRequired
	}
	config := snapshot.LLM.Route.GatewayConfig
	spec := llmadapter.GatewayRouteSpec{RouteName: snapshot.LLM.Route.ID.String(), PublicModel: config.PublicModel, Path: config.Path}
	// The hash trims model names; admitting a padded spelling would otherwise
	// give the same physical key two distinct journal identities. Do not rewrite
	// a signed or retained key silently.
	if strings.TrimSpace(spec.PublicModel) == "" || spec.PublicModel != strings.TrimSpace(spec.PublicModel) {
		return GatewayOwnershipClaim{}, ErrFreshDecisionRequired
	}
	return GatewayOwnershipClaim{RouteID: snapshot.LLM.Route.ID, EnvironmentID: snapshot.Spec.EnvironmentID,
		RouteName: spec.RouteName, PublicModel: spec.PublicModel, Path: spec.CanonicalPath(), State: "active"}, nil
}

func claimKeysEqual(a, b GatewayOwnershipClaim) bool {
	return a.RouteID == b.RouteID && a.EnvironmentID == b.EnvironmentID && a.RouteName == b.RouteName && a.PublicModel == b.PublicModel && a.Path == b.Path
}
func resourceCollides(r llmadapter.GatewayResource, c GatewayOwnershipClaim) bool {
	return r.RouteName == c.RouteName || r.PublicModel == c.PublicModel || r.Path == c.Path
}
func claimCollides(a, b GatewayOwnershipClaim) bool {
	return a.RouteName == b.RouteName || a.PublicModel == b.PublicModel || a.Path == b.Path
}

// Fence discovers identity before locking, then verifies it again under the
// physical namespace fence. Aliases to the same namespace use the same lock.
func (o GatewayOwnership) Fence(ctx context.Context, env uuid.UUID) (func(), string, error) {
	inventory, _, err := o.Inspect(ctx)
	if err != nil {
		return nil, "", err
	}
	lock := gatewayApplyLock{base: o.Lock, namespace: inventory.NamespaceID}
	unlock, acquired, err := lock.TryLock(ctx, env)
	if err != nil {
		return nil, "", err
	}
	if !acquired {
		return nil, "", service.ErrEnvironmentApplyLockContended
	}
	checked, _, err := o.Inspect(ctx)
	if err != nil || checked.NamespaceID != inventory.NamespaceID {
		unlock()
		if err != nil {
			return nil, "", err
		}
		return nil, "", ErrGatewayTransitionRequired
	}
	return unlock, inventory.NamespaceID, nil
}

// Bind runs under Fence. Staging ownership confers no effect authority.
func (o GatewayOwnership) Bind(ctx context.Context, snapshot ApplySnapshot, namespace string) (*GatewayOwnershipClaim, error) {
	if err := o.noUncertainReceipts(namespace, snapshot); err != nil {
		return nil, err
	}
	return o.change(ctx, snapshot, namespace, "bind", "")
}

// Transition runs only with the daemon stopped and the storage/fence locks
// held by local administration. expectedHash is the operator-confirmed exact
// managed config hash ("absent" for a verified empty candidate).
func (o GatewayOwnership) Transition(ctx context.Context, snapshot ApplySnapshot, namespace, operation, expectedHash string) (*GatewayOwnershipClaim, error) {
	if operation != "adopt" && operation != "retire" {
		return nil, ErrGatewayTransitionRequired
	}
	if err := o.noUncertainReceipts(namespace, snapshot); err != nil {
		return nil, err
	}
	return o.change(ctx, snapshot, namespace, operation, expectedHash)
}

func (o GatewayOwnership) noUncertainReceipts(namespace string, snapshot ApplySnapshot) error {
	rows, err := o.Outbox.ControlRecordsByID(llmRouteReceiptFamily)
	if err != nil {
		return err
	}
	for key, raw := range rows {
		var r autoApplyReceipt
		if json.Unmarshal(raw, &r) != nil || r.Snapshot.IntentID.String() != key || !r.Checkpoint.CheckID() || !r.Checkpoint.VerifySignature() {
			return fmt.Errorf("%w: corrupt retained receipt", ErrGatewayTransitionRequired)
		}
		if r.Snapshot.LLM == nil {
			return ErrGatewayTransitionRequired
		}
		if r.Snapshot.LLM.GatewayNamespaceID != "" && r.Snapshot.LLM.GatewayNamespaceID != namespace && r.Snapshot.LLM.Route.ID != snapshot.LLM.Route.ID {
			continue
		}
		switch r.Phase {
		case "effect_started", "effect_observed", "recovery_required", "superseded":
			return fmt.Errorf("%w: retained effect requires recovery", ErrGatewayTransitionRequired)
		case "accepted", "terminal", "refused":
		default:
			return fmt.Errorf("%w: unknown retained effect phase", ErrGatewayTransitionRequired)
		}
	}
	return nil
}

func (o GatewayOwnership) change(ctx context.Context, snapshot ApplySnapshot, namespace, operation, hash string) (*GatewayOwnershipClaim, error) {
	candidate, err := gatewayClaim(snapshot)
	if err != nil {
		return nil, err
	}
	inventory, _, err := o.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	if inventory.NamespaceID != namespace || o.Writer == "" {
		return nil, ErrGatewayTransitionRequired
	}
	if err := o.checkNamespace(namespace, operation == "adopt"); err != nil {
		return nil, err
	}
	raw, err := o.Outbox.UpdateControlRecord(llmGatewayOwnershipFamily, namespace, func(previous []byte) ([]byte, error) {
		record := GatewayOwnershipRecord{NamespaceID: namespace, Writer: o.Writer, Claims: map[string]GatewayOwnershipClaim{}}
		if previous != nil {
			if json.Unmarshal(previous, &record) != nil || record.NamespaceID != namespace || record.Writer != o.Writer || record.Claims == nil {
				return nil, ErrGatewayTransitionRequired
			}
		}
		prior, exists := record.Claims[candidate.RouteName]
		if operation == "bind" && exists {
			if prior.State != "active" || !claimKeysEqual(prior, candidate) {
				return nil, ErrGatewayTransitionRequired
			}
			candidate = prior
		} else {
			if exists && prior.State != "retired" && operation == "adopt" {
				return nil, ErrGatewayTransitionRequired
			}
			if operation == "retire" {
				if !exists || prior.State == "retired" || !claimKeysEqual(prior, candidate) || hash != "absent" {
					return nil, ErrGatewayTransitionRequired
				}
				candidate = prior
				candidate.State = "retired"
			}
			candidate.Revision = prior.Revision + 1
			candidate.Evidence = "authoritative-absence"
		}
		for name, other := range record.Claims {
			if name != candidate.RouteName && other.State != "retired" && claimCollides(other, candidate) {
				return nil, ErrGatewayTransitionRequired
			}
		}
		matched := false
		for _, resource := range inventory.Routes {
			if !resourceCollides(resource, candidate) {
				continue
			}
			if operation == "retire" || (operation == "bind" && !exists) {
				return nil, ErrGatewayTransitionRequired
			}
			if resource.RouteName != candidate.RouteName || resource.PublicModel != candidate.PublicModel || resource.Path != candidate.Path || resource.ManagedConfigHash == "" {
				return nil, ErrGatewayTransitionRequired
			}
			if operation == "adopt" && resource.ManagedConfigHash != hash {
				return nil, ErrGatewayTransitionRequired
			}
			if matched {
				return nil, ErrGatewayTransitionRequired
			}
			matched = true
			candidate.Evidence = resource.ManagedConfigHash
		}
		if operation == "adopt" && ((!matched && hash != "absent") || (matched && hash == "absent")) {
			return nil, ErrGatewayTransitionRequired
		}
		record.Claims[candidate.RouteName] = candidate
		return json.Marshal(record)
	})
	if err != nil {
		return nil, err
	}
	var record GatewayOwnershipRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	result := record.Claims[candidate.RouteName]
	return &result, nil
}

func (o GatewayOwnership) Pin(ctx context.Context, snapshot *ApplySnapshot, allowUnbound bool) error {
	inventory, record, err := o.Inspect(ctx)
	if err != nil {
		return err
	}
	if err := o.checkNamespace(inventory.NamespaceID, false); err != nil {
		return err
	}
	candidate, err := gatewayClaim(*snapshot)
	if err != nil {
		return err
	}
	if record == nil {
		if allowUnbound {
			return nil
		}
		return ErrGatewayTransitionRequired
	}
	if record.Writer != o.Writer {
		return ErrGatewayTransitionRequired
	}
	claim, ok := record.Claims[candidate.RouteName]
	if !ok {
		if allowUnbound {
			return nil
		}
		return ErrGatewayTransitionRequired
	}
	if claim.State != "active" || !claimKeysEqual(claim, candidate) {
		return ErrGatewayTransitionRequired
	}
	matched := false
	for _, resource := range inventory.Routes {
		if resourceCollides(resource, claim) {
			if matched {
				return ErrGatewayTransitionRequired
			}
			matched = true
		}
		if resourceCollides(resource, claim) && (resource.RouteName != claim.RouteName || resource.PublicModel != claim.PublicModel || resource.Path != claim.Path || resource.ManagedConfigHash == "") {
			return ErrGatewayTransitionRequired
		}
	}
	snapshot.LLM.GatewayNamespaceID = inventory.NamespaceID
	snapshot.LLM.GatewayOwnershipRevision = claim.Revision
	return nil
}
func (o GatewayOwnership) Validate(ctx context.Context, snapshot ApplySnapshot) error {
	if snapshot.LLM == nil || snapshot.LLM.GatewayNamespaceID == "" || snapshot.LLM.GatewayOwnershipRevision == 0 {
		return ErrFreshDecisionRequired
	}
	expectedNamespace, expectedRevision := snapshot.LLM.GatewayNamespaceID, snapshot.LLM.GatewayOwnershipRevision
	input := *snapshot.LLM
	snapshot.LLM = &input
	if err := o.Pin(ctx, &snapshot, false); err != nil {
		return err
	}
	if snapshot.LLM.GatewayNamespaceID != expectedNamespace || snapshot.LLM.GatewayOwnershipRevision != expectedRevision {
		return ErrFreshDecisionRequired
	}
	return nil
}

type gatewayApplyLock struct {
	base      service.EnvironmentApplyTryLocker
	namespace string
}

func (l gatewayApplyLock) Lock(ctx context.Context, env uuid.UUID) (func(), error) {
	unlock, ok, err := l.TryLock(ctx, env)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, service.ErrEnvironmentApplyLockContended
	}
	return unlock, nil
}
func (l gatewayApplyLock) TryLock(ctx context.Context, env uuid.UUID) (func(), bool, error) {
	if l.base == nil || l.namespace == "" {
		return nil, false, llmadapter.ErrGatewayInspectionUnavailable
	}
	id := gatewayNamespaceLockID(l.namespace)
	physical, ok, err := l.base.TryLock(ctx, id)
	if err != nil || !ok {
		return nil, ok, err
	}
	environment, ok, err := l.base.TryLock(ctx, env)
	if err != nil || !ok {
		physical()
		return nil, ok, err
	}
	var once sync.Once
	return func() { once.Do(func() { environment(); physical() }) }, true, nil
}

// GatewayOwnershipBinding reads the service-signed local route/environment for
// offline administration. It never authorizes a deployment or loads credentials.
func GatewayOwnershipBinding(ctx context.Context, store *localstore.Store, writer string, routeID, envID uuid.UUID) (ApplySnapshot, error) {
	source, err := NewCanonicalRuntimeSource(store, writer)
	if err != nil {
		return ApplySnapshot{}, err
	}
	routeEvent, err := (&LLMCanonicalSource{Runtime: source}).winner(ctx, kinds.LLMRouteRegistry, routeID.String())
	if err != nil {
		return ApplySnapshot{}, err
	}
	route, ok := decodeCanonical[domain.LLMRoute](routeEvent, routeID.String())
	if !ok || route.Deleted || route.Value.ID != routeID {
		return ApplySnapshot{}, ErrFreshDecisionRequired
	}
	envEvent, err := (&LLMCanonicalSource{Runtime: source}).winner(ctx, kinds.EnvironmentRegistry, envID.String())
	if err != nil {
		return ApplySnapshot{}, err
	}
	env, ok := decodeCanonical[canonicalEnvironment](envEvent, envID.String())
	if !ok || env.Deleted || env.Value.ID != envID {
		return ApplySnapshot{}, ErrFreshDecisionRequired
	}
	return ApplySnapshot{LLM: &LLMEffectInput{Route: route.Value}, Environment: env.Value.Environment,
		Spec: domain.DesiredServiceSpec{ServiceID: routeID, EnvironmentID: envID}}, nil
}

// The canonical controller has one configured default gateway. Its journal
// retains that physical enrollment across reference renames and endpoint moves.
func (o GatewayOwnership) checkNamespace(namespace string, transition bool) error {
	rows, err := o.Outbox.ControlRecordsByID(llmGatewayOwnershipFamily)
	if err != nil {
		return err
	}
	_, current := rows[namespace]
	hasOther := false
	for key := range rows {
		record, err := o.record(key)
		if err != nil {
			return err
		}
		if record == nil {
			return ErrGatewayTransitionRequired
		}
		if key == namespace {
			if record.Writer != o.Writer {
				return ErrGatewayTransitionRequired
			}
			continue
		}
		if record.Writer != o.Writer {
			return ErrGatewayTransitionRequired
		}
		hasOther = true
		for _, claim := range record.Claims {
			if claim.State != "retired" {
				return ErrGatewayTransitionRequired
			}
		}
	}
	if hasOther && !current && !transition {
		return ErrGatewayTransitionRequired
	}
	return nil
}

func gatewayNamespaceLockID(namespace string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("bahia:llm-physical-gateway:v1\x00"+namespace))
}
