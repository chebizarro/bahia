package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/soulfactory"
)

type staticReadiness struct {
	state soulfactory.OpenClawSidecarReadiness
}

func (s staticReadiness) Readiness() soulfactory.OpenClawSidecarReadiness { return s.state }

func TestLoadPrivateKeyUsesFile(t *testing.T) {
	t.Setenv("OPENCLAW_SOULFACTORY_PRIVATE_KEY", "")
	path := filepath.Join(t.TempDir(), "nostr.key")
	if err := os.WriteFile(path, []byte("  file-secret\n"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	if got, err := config.LoadPrivateKey(path, "OPENCLAW_SOULFACTORY_PRIVATE_KEY"); err != nil || got != "file-secret" {
		t.Fatalf("file key = %q, err = %v", got, err)
	}
}

func TestHealthServerReadinessRequiresCapabilityAndEOSE(t *testing.T) {
	notReady := newHealthServer("", staticReadiness{state: soulfactory.OpenClawSidecarReadiness{CapabilityPublished: true}})
	recorder := httptest.NewRecorder()
	notReady.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("not-ready status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	var state soulfactory.OpenClawSidecarReadiness
	if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode readiness: %v", err)
	}
	if state.Ready || !state.CapabilityPublished || state.SubscriptionEOSE {
		t.Fatalf("unexpected readiness: %+v", state)
	}

	ready := newHealthServer("", staticReadiness{state: soulfactory.OpenClawSidecarReadiness{Ready: true, CapabilityPublished: true, SubscriptionEOSE: true}})
	recorder = httptest.NewRecorder()
	ready.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("ready status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestLoadPrivateKeyRejectsLegacyEnvironmentSource(t *testing.T) {
	t.Setenv("OPENCLAW_SOULFACTORY_PRIVATE_KEY", "legacy-secret")
	path := filepath.Join(t.TempDir(), "nostr.key")
	if err := os.WriteFile(path, []byte("file-secret"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	if _, err := config.LoadPrivateKey(path, "OPENCLAW_SOULFACTORY_PRIVATE_KEY"); err == nil {
		t.Fatal("expected deprecated private-key environment source error")
	}
}

// The health endpoints answer while the sidecar runs and stop when it stops.
// They used to be shut down before the sidecar started.
func TestHealthIsServedWhileTheSidecarRuns(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String() + "/health"
	server := newHealthServer("", staticReadiness{state: soulfactory.OpenClawSidecarReadiness{Ready: true}})
	during := 0
	runErr, healthErr := runWithHealth(t.Context(), func() {}, server, listener, func(context.Context) error {
		resp, err := http.Get(url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		during = resp.StatusCode
		return nil
	})
	if runErr != nil || healthErr != nil || during != http.StatusOK {
		t.Fatalf("while running: status %d, run %v, health %v", during, runErr, healthErr)
	}
	if resp, err := http.Get(url); err == nil {
		resp.Body.Close()
		t.Fatal("health was still served after the sidecar stopped")
	}
}
