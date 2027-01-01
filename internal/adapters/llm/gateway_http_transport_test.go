package llm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/stretchr/testify/require"
)

func TestHTTPGatewayReadTransportFailuresAreTypedAndRedacted(t *testing.T) {
	for _, namespace := range []bool{false, true} {
		for _, fault := range []string{"drop", "reset", "truncated", "read-timeout", "refused"} {
			t.Run(fmt.Sprintf("namespace=%t/%s", namespace, fault), func(t *testing.T) {
				ep, authority, requester := adminConfig()
				var requests atomic.Int32
				body := `{"route_name":"chat","status":"synced"}`
				if namespace {
					body = `{"namespace_id":"physical","complete":true,"routes":[]}`
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := requests.Add(1)
					require.Equal(t, fmt.Sprintf("Bearer admin-secret-canary-%d", n), r.Header.Get("Authorization"))
					if n == 1 {
						switch fault {
						case "drop", "reset":
							conn, _, err := http.NewResponseController(w).Hijack()
							require.NoError(t, err)
							if fault == "reset" {
								require.NoError(t, conn.(*net.TCPConn).SetLinger(0))
							}
							require.NoError(t, conn.Close())
							return
						case "truncated":
							w.Header().Set("Content-Length", "4096")
							_, _ = io.WriteString(w, body)
							return // Even valid JSON cannot prove a declared response was complete.
						case "read-timeout":
							w.WriteHeader(http.StatusOK)
							w.(http.Flusher).Flush()
							<-r.Context().Done()
							return
						}
					}
					_, _ = io.WriteString(w, body)
				}))
				defer server.Close()
				if fault == "refused" {
					server.Close()
				}
				ep.BaseURL, ep.Timeout = server.URL+"/private-url-canary", time.Second
				calls := 0
				var values []*secretstore.Value
				var buffers [][]byte
				store := gatewayAdminStore{resolve: func(ctx context.Context, ref domain.SecretCredentialRef, scope secretstore.Scope) (*secretstore.Value, error) {
					require.NoError(t, ctx.Err())
					require.Equal(t, ep.AdminCredential.CredentialID, ref.CredentialID)
					require.Equal(t, ep.AdminCredential.Version, ref.Version)
					require.Equal(t, "bahia-system/gateway-admin/fleet", scope.Want())
					calls++
					buffer := []byte(fmt.Sprintf("admin-secret-canary-%d", calls))
					value := secretstore.NewValue(buffer, time.Now().Add(time.Minute))
					values, buffers = append(values, value), append(buffers, buffer)
					return value, nil
				}}
				bound, _, err := SignetGatewayEndpoint(ep, authority, requester, store)
				require.NoError(t, err)
				client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
				defer client.CloseIdleConnections()
				manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": bound}}, client)
				read := func() error {
					if namespace {
						inventory, err := manager.InspectNamespace(t.Context(), "fleet")
						if err != nil {
							require.Zero(t, inventory)
						}
						return err
					}
					observation, err := manager.GetRoute(t.Context(), "fleet", "chat")
					if err != nil {
						require.Nil(t, observation)
					}
					return err
				}
				err = read()
				require.Error(t, err)
				var temporary interface{ Temporary() bool }
				require.ErrorAs(t, err, &temporary, "a positively identified read transport failure must remain classifiable")
				require.True(t, temporary.Temporary())
				require.NotErrorIs(t, err, ErrGatewayInspectionUnavailable)
				for _, private := range []string{ep.BaseURL, "private-url-canary", "admin-secret-canary"} {
					require.NotContains(t, fmt.Sprintf("%+v %#v", err, err), private)
				}
				require.Nil(t, errors.Unwrap(err), "the raw URL/transport cause must not escape redaction")
				require.Equal(t, 1, calls)
				if fault != "refused" {
					require.EqualValues(t, 1, requests.Load(), "the manager must not retry internally")
					require.NoError(t, read())
					require.Equal(t, 2, calls, "the safe retry resolves a fresh exact-version credential")
					require.EqualValues(t, 2, requests.Load())
				}
				for i, value := range values {
					require.Empty(t, value.Bytes())
					require.Equal(t, make([]byte, len(buffers[i])), buffers[i])
				}
			})
		}
	}
}

type gatewayTransportErrorRoundTripper struct{ err error }

func (r gatewayTransportErrorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, r.err
}

type unknownGatewayTimeout struct{}

func (unknownGatewayTimeout) Error() string   { return "unknown-error-canary" }
func (unknownGatewayTimeout) Timeout() bool   { return true }
func (unknownGatewayTimeout) Temporary() bool { return true }

func TestHTTPGatewayTransportClassificationIsAnAllowlist(t *testing.T) {
	for name, fault := range map[string]struct {
		err   error
		retry bool
	}{
		"EOF": {io.EOF, true}, "truncation": {io.ErrUnexpectedEOF, true},
		"deadline": {context.DeadlineExceeded, true}, "socket deadline": {os.ErrDeadlineExceeded, true},
		"reset": {syscall.ECONNRESET, true}, "refused": {syscall.ECONNREFUSED, true}, "timeout": {syscall.ETIMEDOUT, true},
		"wrapped socket": {&url.Error{Op: "Get", URL: "https://url-canary/private", Err: &net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("transport-error-canary: %w", syscall.ECONNRESET)}}, true},
		"cancelled":      {context.Canceled, false}, "unknown": {errors.New("unknown-error-canary"), false},
		"unknown timeout":  {unknownGatewayTimeout{}, false},
		"mixed unknown":    {errors.Join(io.EOF, errors.New("unknown-error-canary")), false},
		"TLS verification": {&tls.CertificateVerificationError{Err: io.EOF}, false},
		"system roots":     {x509.SystemRootsError{Err: io.EOF}, false},
		"TLS record":       {tls.RecordHeaderError{Msg: "tls-error-canary"}, false},
		"DNS config":       {&net.DNSError{Err: "dns-error-canary", Name: "private-host-canary", IsNotFound: true}, false},
		"permission":       {syscall.EACCES, false}, "config": {syscall.EINVAL, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: "https://url-canary/private"}}}, &http.Client{Transport: gatewayTransportErrorRoundTripper{fault.err}})
				var err error
				switch method {
				case http.MethodGet:
					_, err = manager.InspectNamespace(t.Context(), "fleet")
				case http.MethodPut:
					_, err = manager.UpsertRoute(t.Context(), "fleet", GatewayRouteSpec{RouteName: "chat", PublicModel: "chat", TargetURL: "https://provider.example"})
				case http.MethodDelete:
					err = manager.DeleteRoute(t.Context(), "fleet", "chat")
				}
				require.Error(t, err)
				var temporary interface{ Temporary() bool }
				got := errors.As(err, &temporary) && temporary.Temporary()
				require.Equal(t, method == http.MethodGet && fault.retry, got, method)
				if method == http.MethodGet && !fault.retry {
					require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
				}
				for _, sensitive := range []string{"canary", "https://", "EOF", "connection reset", "permission denied"} {
					require.NotContains(t, err.Error(), sensitive)
				}
			}
		})
	}
}

func TestHTTPGatewayReadTransportPermanentBoundaries(t *testing.T) {
	for _, scenario := range []string{"caller-cancel", "caller-deadline", "TLS", "malformed", "oversize", "auth-truncated", "forbidden-truncated", "missing-truncated", "unsupported-truncated", "redirect-truncated", "partial-truncated", "bad-config"} {
		t.Run(scenario, func(t *testing.T) {
			started := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch scenario {
				case "caller-cancel", "caller-deadline":
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					close(started)
					<-r.Context().Done()
				case "oversize":
					w.Header().Set("Content-Length", fmt.Sprint(2<<20))
					_, _ = io.WriteString(w, strings.Repeat("x", (1<<20)+1))
				case "auth-truncated", "forbidden-truncated", "missing-truncated", "unsupported-truncated", "redirect-truncated", "partial-truncated":
					w.Header().Set("Content-Length", "4096")
					status := http.StatusUnauthorized
					if scenario == "forbidden-truncated" {
						status = http.StatusForbidden
					}
					if scenario == "unsupported-truncated" {
						status = http.StatusNotImplemented
					}
					if scenario == "redirect-truncated" {
						status = http.StatusTemporaryRedirect
						w.Header().Set("Location", "/redirect-url-canary")
					}
					if scenario == "missing-truncated" {
						status = http.StatusNotFound
					}
					if scenario == "partial-truncated" {
						status = http.StatusPartialContent
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "body-error-canary")
				default:
					_, _ = io.WriteString(w, "body-error-canary")
				}
			})
			server := httptest.NewUnstartedServer(handler)
			if scenario == "TLS" {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			base := server.URL + "/url-canary"
			if scenario == "bad-config" {
				base += "?token=credential-canary"
			}
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			defer client.CloseIdleConnections()
			manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: base}}}, client)
			ctx := t.Context()
			var cancel context.CancelFunc
			if scenario == "caller-cancel" {
				ctx, cancel = context.WithCancel(ctx)
			}
			if scenario == "caller-deadline" {
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
			}
			if cancel != nil {
				defer cancel()
			}
			result := make(chan error, 1)
			go func() { _, err := manager.InspectNamespace(ctx, "fleet"); result <- err }()
			if scenario == "caller-cancel" {
				<-started
				cancel()
			}
			err := <-result
			require.ErrorIs(t, err, ErrGatewayInspectionUnavailable)
			var temporary interface{ Temporary() bool }
			require.False(t, errors.As(err, &temporary) && temporary.Temporary())
			require.NotContains(t, err.Error(), "canary")
			require.NotContains(t, err.Error(), server.URL)
			if strings.HasSuffix(scenario, "-truncated") {
				_, routeErr := manager.GetRoute(t.Context(), "fleet", "chat")
				require.Error(t, routeErr)
				require.False(t, errors.As(routeErr, &temporary) && temporary.Temporary())
				require.NotContains(t, routeErr.Error(), "canary")
				require.NotContains(t, routeErr.Error(), server.URL)
			}
		})
	}
}

func TestHTTPGatewayUncertainWriteTransportFailuresStayHeld(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, fault := range []string{"drop", "truncated", "read-timeout", "refused"} {
			t.Run(method+"/"+fault, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					require.Equal(t, method, r.Method)
					_, _ = io.Copy(io.Discard, r.Body)
					switch fault {
					case "drop":
						conn, _, err := http.NewResponseController(w).Hijack()
						require.NoError(t, err)
						require.NoError(t, conn.Close())
					case "truncated":
						w.Header().Set("Content-Length", "4096")
						_, _ = io.WriteString(w, "body-error-canary")
					case "read-timeout":
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					}
				}))
				defer server.Close()
				if fault == "refused" {
					server.Close()
				}
				client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
				defer client.CloseIdleConnections()
				manager := NewHTTPGatewayRouteManager(GatewayHTTPConfig{Endpoints: map[string]GatewayHTTPEndpointConfig{"fleet": {BaseURL: server.URL + "/private-url-canary", Timeout: time.Second, AuthToken: "admin-secret-canary"}}}, client)
				var err error
				if method == http.MethodPut {
					_, err = manager.UpsertRoute(t.Context(), "fleet", GatewayRouteSpec{RouteName: "chat", PublicModel: "chat", TargetURL: "https://provider.example"})
				} else {
					err = manager.DeleteRoute(t.Context(), "fleet", "chat")
				}
				require.Error(t, err)
				var temporary interface{ Temporary() bool }
				require.False(t, errors.As(err, &temporary) && temporary.Temporary(), "uncertain writes never acquire a retry classification")
				require.NotContains(t, err.Error(), "canary")
				require.NotContains(t, err.Error(), server.URL)
				want := int32(1)
				if fault == "refused" {
					want = 0
				}
				require.Equal(t, want, requests.Load(), "the manager cannot repeat a mutation")
			})
		}
	}
}
