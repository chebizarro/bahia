package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/secretstore"
)

// GatewayHTTPEndpointConfig describes one gateway admin endpoint.
type GatewayHTTPEndpointConfig struct {
	// TokenProvider resolves a fresh credential per request; the manager owns and
	// zeroizes the returned buffer. Static tokens remain for noncanonical users.
	TokenProvider func(context.Context) (*secretstore.Value, error) `json:"-" koanf:"-"`
	Type          string                                            `json:"type" koanf:"type"`
	BaseURL       string                                            `json:"base_url" koanf:"base_url"`
	AuthToken     string                                            `json:"auth_token" koanf:"auth_token"`
	Timeout       time.Duration                                     `json:"timeout" koanf:"timeout"`
}

// GatewayHTTPConfig maps stable gateway refs to admin endpoints.
type GatewayHTTPConfig struct {
	Endpoints map[string]GatewayHTTPEndpointConfig `json:"endpoints" koanf:"endpoints"`
}

// HTTPGatewayRouteManager implements GatewayRouteManager against a small Bahia
// admin API:
//   - GET    /api/v1/namespace
//   - PUT    /api/v1/routes/{routeName}
//   - GET    /api/v1/routes/{routeName}
//   - DELETE /api/v1/routes/{routeName}
//
// The request and response body use GatewayRouteSpec-compatible JSON. This
// keeps Bahia's adapter interface stable while the gateway implementation can
// evolve behind this admin shape.
type HTTPGatewayRouteManager struct {
	endpoints map[string]GatewayHTTPEndpointConfig
	client    *http.Client
}

// NewHTTPGatewayRouteManager creates an HTTP-backed route manager.
func NewHTTPGatewayRouteManager(cfg GatewayHTTPConfig, client *http.Client) *HTTPGatewayRouteManager {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	endpoints := make(map[string]GatewayHTTPEndpointConfig, len(cfg.Endpoints))
	for ref, ep := range cfg.Endpoints {
		endpoints[strings.TrimSpace(ref)] = ep
	}
	return &HTTPGatewayRouteManager{endpoints: endpoints, client: client}
}

func (m *HTTPGatewayRouteManager) UpsertRoute(ctx context.Context, gatewayRef string, spec GatewayRouteSpec) (*GatewayRouteObservation, error) {
	spec.RouteName = strings.TrimSpace(spec.RouteName)
	if spec.RouteName == "" {
		return nil, fmt.Errorf("gateway route name is required")
	}
	if spec.TargetURL == "" {
		return nil, fmt.Errorf("gateway route target_url is required")
	}
	spec.Path = spec.CanonicalPath()
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	body, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal gateway route spec failed")
	}
	respBody, err := m.do(ctx, http.MethodPut, gatewayRef, spec.RouteName, body)
	if err != nil {
		return nil, err
	}
	obs, err := decodeGatewayObservation(respBody)
	if err != nil {
		return nil, fmt.Errorf("gateway route upsert was not confirmed: %w", err)
	}
	if obs.RouteName != spec.RouteName {
		return nil, fmt.Errorf("gateway route upsert acknowledgement identity mismatch")
	}
	expectedHash := spec.ManagedConfigHash()
	if obs.GatewayConfigHash == "" {
		return nil, fmt.Errorf("gateway route upsert acknowledgement omitted observed config hash")
	}
	if obs.GatewayConfigHash != expectedHash {
		return nil, fmt.Errorf("gateway route upsert observed config hash mismatch")
	}
	return obs, nil
}

func (m *HTTPGatewayRouteManager) GetRoute(ctx context.Context, gatewayRef, routeName string) (*GatewayRouteObservation, error) {
	routeName = strings.TrimSpace(routeName)
	if routeName == "" {
		return nil, fmt.Errorf("gateway route name is required")
	}
	respBody, err := m.do(ctx, http.MethodGet, gatewayRef, routeName, nil)
	if err != nil {
		if errors.Is(err, ErrGatewayRouteNotFound) {
			return &GatewayRouteObservation{RouteName: routeName, Status: domain.GatewayRouteStatusMissing}, nil
		}
		return nil, err
	}
	obs, err := decodeGatewayObservation(respBody)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway route observation JSON")
	}
	if obs.RouteName != routeName {
		return nil, fmt.Errorf("gateway route observation identity mismatch")
	}
	return obs, nil
}

func (m *HTTPGatewayRouteManager) DeleteRoute(ctx context.Context, gatewayRef, routeName string) error {
	routeName = strings.TrimSpace(routeName)
	if routeName == "" {
		return fmt.Errorf("gateway route name is required")
	}
	_, err := m.do(ctx, http.MethodDelete, gatewayRef, routeName, nil)
	if errors.Is(err, ErrGatewayRouteNotFound) {
		return nil
	}
	return err
}

// ErrGatewayRouteNotFound marks a missing route.
var ErrGatewayRouteNotFound = errors.New("gateway route not found")

func (m *HTTPGatewayRouteManager) do(ctx context.Context, method, gatewayRef, routeName string, body []byte) ([]byte, error) {
	return m.request(ctx, method, gatewayRef, "/api/v1/routes/"+url.PathEscape(routeName), body, 0)
}

// request is the shared administration boundary for route and namespace calls.
func (m *HTTPGatewayRouteManager) request(ctx context.Context, method, gatewayRef, escapedPath string, body []byte, expectedStatus int) ([]byte, error) {
	caller := ctx
	ep, err := m.endpoint(gatewayRef)
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(strings.TrimRight(ep.BaseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("invalid gateway base_url")
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("invalid gateway base_url")
	}
	if ep.TokenProvider != nil && ep.AuthToken != "" {
		return nil, fmt.Errorf("ambiguous gateway credentials")
	}
	if ep.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ep.Timeout)
		defer cancel()
	}
	token := ep.AuthToken
	if ep.TokenProvider != nil {
		value, resolveErr := ep.TokenProvider(ctx)
		if value != nil {
			defer value.Zeroize()
		}
		if resolveErr != nil || value == nil {
			for _, safe := range []error{secretstore.ErrDenied, secretstore.ErrVersionMismatch, secretstore.ErrNotFound, secretstore.ErrRevoked, secretstore.ErrExpired, secretstore.ErrUnavailable, context.Canceled, context.DeadlineExceeded} {
				if errors.Is(resolveErr, safe) {
					return nil, fmt.Errorf("gateway admin credential: %w", safe)
				}
			}
			return nil, fmt.Errorf("gateway admin credential unavailable")
		}
		if !value.LeaseExpiresAt().After(time.Now()) {
			return nil, fmt.Errorf("gateway admin credential lease expired")
		}
		token = string(value.Bytes())
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			return nil, fmt.Errorf("gateway admin credential is not a bearer token")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, value.LeaseExpiresAt())
		defer cancel()
	}
	base.RawPath = strings.TrimRight(base.EscapedPath(), "/") + escapedPath
	if base.Path, err = url.PathUnescape(base.RawPath); err != nil {
		return nil, fmt.Errorf("invalid gateway request path")
	}

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String(), reader)
	if err != nil {
		return nil, fmt.Errorf("create gateway request failed")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	defer req.Header.Del("Authorization")

	client := m.client
	if ep.Timeout > 0 {
		copied := *m.client
		copied.Timeout = ep.Timeout
		client = &copied
	}
	copied := *client
	// Never forward administration credentials to a redirect destination,
	// including same-host redirects where net/http would retain Authorization.
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := copied.Do(req)
	if err != nil {
		return nil, gatewayTransportFailure(caller, method, err, "gateway HTTP request failed")
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if len(respBody) > 1<<20 {
		return nil, fmt.Errorf("gateway response exceeds limit")
	}
	if readErr != nil {
		status := gatewayHTTPStatusError{method: method, status: resp.StatusCode}
		// Interrupted error bodies cannot turn authentication, unsupported or
		// partial-response outcomes into retryable namespace evidence.
		if resp.StatusCode == http.StatusOK || status.Temporary() {
			return nil, gatewayTransportFailure(caller, method, readErr, "read gateway response failed")
		}
		return nil, fmt.Errorf("read gateway response failed")
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrGatewayRouteNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (expectedStatus != 0 && resp.StatusCode != expectedStatus) {
		return nil, gatewayHTTPStatusError{method: method, status: resp.StatusCode}
	}
	return respBody, nil
}

// The private read classification carries only fixed text, never the original
// transport error: URL errors and their causes may contain credentials or paths.
type gatewayReadTransportError struct{ message string }

func (e gatewayReadTransportError) Error() string   { return e.message }
func (e gatewayReadTransportError) Temporary() bool { return true }

func gatewayTransportFailure(caller context.Context, method string, cause error, message string) error {
	held := errors.New(message)
	if method != http.MethodGet || caller.Err() != nil || errors.Is(cause, context.Canceled) {
		return held
	}
	// Follow a single causal chain. Mixed/unknown aggregate failures and TLS
	// verification/configuration failures cannot borrow an incidental EOF.
	for {
		switch cause.(type) {
		case *tls.CertificateVerificationError, x509.SystemRootsError, *x509.SystemRootsError,
			interface{ Unwrap() []error }:
			return held
		}
		if next := errors.Unwrap(cause); next != nil {
			cause = next
			continue
		}
		break
	}
	for _, transient := range []error{context.DeadlineExceeded, os.ErrDeadlineExceeded,
		io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.ECONNREFUSED,
		syscall.ECONNABORTED, syscall.EPIPE, syscall.ETIMEDOUT,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH} {
		if errors.Is(cause, transient) {
			return gatewayReadTransportError{message: message}
		}
	}
	return held
}

// Only a failed read with a defined transient HTTP outcome is safely retryable.
// A write may have reached the gateway even when its response is unavailable.
type gatewayHTTPStatusError struct {
	method string
	status int
}

func (e gatewayHTTPStatusError) Error() string {
	return fmt.Sprintf("gateway %s returned %d", e.method, e.status)
}

func (e gatewayHTTPStatusError) Temporary() bool {
	if e.method != http.MethodGet {
		return false
	}
	switch e.status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (m *HTTPGatewayRouteManager) endpoint(gatewayRef string) (GatewayHTTPEndpointConfig, error) {
	ref := strings.TrimSpace(gatewayRef)
	if ref == "" && len(m.endpoints) == 1 {
		for _, ep := range m.endpoints {
			return ep, validateGatewayEndpoint(ref, ep)
		}
	}
	ep, ok := m.endpoints[ref]
	if !ok {
		return GatewayHTTPEndpointConfig{}, fmt.Errorf("gateway ref %q is not configured", gatewayRef)
	}
	return ep, validateGatewayEndpoint(ref, ep)
}

func validateGatewayEndpoint(ref string, ep GatewayHTTPEndpointConfig) error {
	if typ := strings.TrimSpace(ep.Type); typ != "" && typ != "http" {
		return fmt.Errorf("gateway ref %q has unsupported type %q", ref, ep.Type)
	}
	base, err := url.Parse(ep.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return fmt.Errorf("gateway base_url must be an HTTP(S) URL without userinfo, query or fragment")
	}
	if ep.Timeout < 0 {
		return fmt.Errorf("gateway timeout must not be negative")
	}
	return nil
}

func decodeGatewayObservation(body []byte) (*GatewayRouteObservation, error) {
	obs := &GatewayRouteObservation{Status: domain.GatewayRouteStatusUnknown}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, fmt.Errorf("empty gateway route observation")
	}

	var raw json.RawMessage = append([]byte(nil), body...)
	var envelope struct {
		RouteName         string                    `json:"route_name"`
		Name              string                    `json:"name"`
		PublicModel       string                    `json:"public_model"`
		Path              string                    `json:"path"`
		TargetURL         string                    `json:"target_url"`
		Status            domain.GatewayRouteStatus `json:"status"`
		GatewayConfigHash string                    `json:"gateway_config_hash"`
		ConfigHash        string                    `json:"config_hash"`
		Metadata          map[string]any            `json:"metadata"`
		Route             *GatewayRouteObservation  `json:"route"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("invalid gateway route observation JSON")
	}
	if envelope.Route != nil {
		*obs = *envelope.Route
	} else {
		obs.RouteName = firstNonEmpty(envelope.RouteName, envelope.Name)
		obs.PublicModel = envelope.PublicModel
		obs.Path = envelope.Path
		obs.TargetURL = envelope.TargetURL
		obs.Status = envelope.Status
		obs.GatewayConfigHash = firstNonEmpty(envelope.GatewayConfigHash, envelope.ConfigHash)
		obs.Metadata = envelope.Metadata
	}
	obs.ObservedRaw = raw
	if strings.TrimSpace(obs.RouteName) == "" {
		return nil, fmt.Errorf("gateway route observation omitted route identity")
	}
	if obs.Status == "" {
		obs.Status = domain.GatewayRouteStatusUnknown
	}
	return obs, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
