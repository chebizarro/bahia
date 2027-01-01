package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/openagentsinc/bahia/internal/domain"
)

// GatewayRouteSpec is the Bahia-owned desired route shape sent to an inference gateway.
type GatewayRouteSpec struct {
	RouteName      string            `json:"route_name"`
	PublicModel    string            `json:"public_model"`
	Path           string            `json:"path,omitempty"`
	TargetURL      string            `json:"target_url"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Metadata       map[string]any    `json:"metadata,omitempty"`
}

// CanonicalPath returns the route path managed by Bahia.
func (s GatewayRouteSpec) CanonicalPath() string {
	if path := strings.TrimSpace(s.Path); path != "" {
		if strings.HasPrefix(path, "/") {
			return path
		}
		return "/" + path
	}
	name := strings.Trim(strings.TrimSpace(s.RouteName), "/")
	if name == "" {
		return ""
	}
	return "/v1/models/" + name
}

// Validate rejects ambiguous normalized header names and metadata which cannot
// be represented as JSON. Errors never include header values or metadata.
func (s GatewayRouteSpec) Validate() error {
	seen := make(map[string]struct{}, len(s.Headers))
	for name := range s.Headers {
		normalized := strings.ToLower(strings.TrimSpace(name))
		if normalized == "" {
			return fmt.Errorf("gateway header name is empty")
		}
		if _, exists := seen[normalized]; exists {
			return fmt.Errorf("gateway header names collide after normalization")
		}
		seen[normalized] = struct{}{}
	}
	if _, err := json.Marshal(s.Metadata); err != nil {
		return fmt.Errorf("gateway metadata is not valid JSON")
	}
	return nil
}

// ManagedConfigHash returns the existing Go struct-ordered JSON hash. Invalid
// specs have no hash; they must be refused rather than hashed as an empty input.
func (s GatewayRouteSpec) ManagedConfigHash() string {
	b, err := s.managedConfigJSON()
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s GatewayRouteSpec) managedConfigJSON() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(s.Headers))
	for k, v := range s.Headers {
		headers[strings.ToLower(strings.TrimSpace(k))] = v
	}
	headerKeys := make([]string, 0, len(headers))
	for k := range headers {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)
	orderedHeaders := make([][2]string, 0, len(headerKeys))
	for _, k := range headerKeys {
		orderedHeaders = append(orderedHeaders, [2]string{k, headers[k]})
	}
	payload := struct {
		RouteName      string         `json:"route_name"`
		PublicModel    string         `json:"public_model"`
		Path           string         `json:"path"`
		TargetURL      string         `json:"target_url"`
		TimeoutSeconds int            `json:"timeout_seconds,omitempty"`
		Headers        [][2]string    `json:"headers,omitempty"`
		Metadata       map[string]any `json:"metadata,omitempty"`
	}{
		RouteName:      strings.TrimSpace(s.RouteName),
		PublicModel:    strings.TrimSpace(s.PublicModel),
		Path:           s.CanonicalPath(),
		TargetURL:      strings.TrimRight(strings.TrimSpace(s.TargetURL), "/"),
		TimeoutSeconds: s.TimeoutSeconds,
		Headers:        orderedHeaders,
		Metadata:       s.Metadata,
	}
	return json.Marshal(payload)
}

// GatewayRouteObservation is a normalized view of route state returned by a gateway.
type GatewayRouteObservation struct {
	RouteName         string                    `json:"route_name"`
	PublicModel       string                    `json:"public_model,omitempty"`
	Path              string                    `json:"path,omitempty"`
	TargetURL         string                    `json:"target_url,omitempty"`
	Status            domain.GatewayRouteStatus `json:"status"`
	GatewayConfigHash string                    `json:"gateway_config_hash,omitempty"`
	Metadata          map[string]any            `json:"metadata,omitempty"`
	ObservedRaw       json.RawMessage           `json:"observed_raw,omitempty"`
}

// GatewayRouteManager reconciles Bahia-owned LLM route state into an inference gateway.
type GatewayRouteManager interface {
	UpsertRoute(ctx context.Context, gatewayRef string, spec GatewayRouteSpec) (*GatewayRouteObservation, error)
	GetRoute(ctx context.Context, gatewayRef, routeName string) (*GatewayRouteObservation, error)
	DeleteRoute(ctx context.Context, gatewayRef, routeName string) error
}
