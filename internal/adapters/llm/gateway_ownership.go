package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrGatewayInspectionUnavailable means that absence and collision freedom
// cannot be established. A successful per-route GET does not satisfy inspection.
var ErrGatewayInspectionUnavailable = errors.New("authoritative physical gateway namespace inspection unavailable")

// GatewayNamespaceInspection is a complete, credential-free inventory from the
// adapter's physical control plane, not from Bahia's configured reference names.
// NamespaceID must identify the actual endpoint/tenant across reference aliases.
// Routes includes unmanaged aliases as well as Bahia-managed routes.
type GatewayNamespaceInspection struct {
	NamespaceID string            `json:"namespace_id"`
	Complete    bool              `json:"complete"`
	Routes      []GatewayResource `json:"routes"`
}

type GatewayResource struct {
	RouteName         string `json:"route_name"`
	PublicModel       string `json:"public_model"`
	Path              string `json:"path"`
	ManagedConfigHash string `json:"managed_config_hash"`
}

// GatewayOwnershipInspector is additive: unsupported managers remain readable,
// but cannot authorize canonical effects or local ownership transitions.
type GatewayOwnershipInspector interface {
	InspectNamespace(context.Context, string) (GatewayNamespaceInspection, error)
}

func (i GatewayNamespaceInspection) Validate() error {
	if !i.Complete || !canonicalGatewayIdentity(i.NamespaceID) || len(i.NamespaceID) > 512 {
		return ErrGatewayInspectionUnavailable
	}
	for _, r := range i.Routes {
		if !canonicalGatewayIdentity(r.PublicModel) || !canonicalGatewayIdentity(r.Path) || !strings.HasPrefix(r.Path, "/") ||
			(r.RouteName != "" && !canonicalGatewayIdentity(r.RouteName)) {
			return fmt.Errorf("%w: incomplete or noncanonical alias inventory", ErrGatewayInspectionUnavailable)
		}
	}
	return nil
}

func canonicalGatewayIdentity(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// InspectNamespace requires the companion's complete physical inventory. Neither
// a missing endpoint nor a successful per-route read proves namespace absence.
func (m *HTTPGatewayRouteManager) InspectNamespace(ctx context.Context, gatewayRef string) (GatewayNamespaceInspection, error) {
	body, err := m.request(ctx, http.MethodGet, gatewayRef, "/api/v1/namespace", nil, http.StatusOK)
	if err != nil {
		// Only an explicitly transient HTTP read may acquire a recovery deadline.
		// Keep unsupported, malformed, credential and unknown failures on hold;
		// wrapping a transient status in the hold sentinel would hide its type.
		var status gatewayHTTPStatusError
		var transport gatewayReadTransportError
		if (errors.As(err, &status) && status.Temporary()) || errors.As(err, &transport) {
			return GatewayNamespaceInspection{}, err
		}
		return GatewayNamespaceInspection{}, fmt.Errorf("%w: %w", ErrGatewayInspectionUnavailable, err)
	}
	var inventory GatewayNamespaceInspection
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if !utf8.Valid(body) || uniqueGatewayJSONFields(json.NewDecoder(bytes.NewReader(body))) != nil || decoder.Decode(&inventory) != nil || inventory.Routes == nil {
		return GatewayNamespaceInspection{}, ErrGatewayInspectionUnavailable
	}
	// Decode exactly one complete document, not a valid prefix or a page.
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return GatewayNamespaceInspection{}, ErrGatewayInspectionUnavailable
	}
	if err := inventory.Validate(); err != nil {
		return GatewayNamespaceInspection{}, err
	}
	return inventory, nil
}

// encoding/json otherwise accepts duplicate keys with last-key-wins semantics,
// including case variants of struct fields. Inventory evidence must be unambiguous.
func uniqueGatewayJSONFields(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil || token == nil {
		return ErrGatewayInspectionUnavailable
	}
	delim, container := token.(json.Delim)
	if !container {
		return nil
	}
	seen := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return ErrGatewayInspectionUnavailable
			}
			name, ok := key.(string)
			// Uppercasing also folds the long-s spelling accepted by
			// encoding/json for ASCII struct keys such as namespace_id.
			name = strings.ToUpper(name)
			if !ok || seen[name] {
				return ErrGatewayInspectionUnavailable
			}
			seen[name] = true
		}
		if err := uniqueGatewayJSONFields(decoder); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return ErrGatewayInspectionUnavailable
	}
	return nil
}
