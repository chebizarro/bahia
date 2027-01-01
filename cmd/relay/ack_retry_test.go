package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/relaysidecar"
	"github.com/openagentsinc/bahia/internal/trustepoch"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type retryRuntime struct {
	supervisorTestRuntime
	retries chan struct{}
}

func (r *retryRuntime) RetryTrustEpochAcknowledgment() { r.retries <- struct{}{} }

func TestSIGUSR1DispatchesToActiveSidecarWithoutReloadOrRestart(t *testing.T) {
	reload, retry, stopSignals := sidecarControlSignals()
	defer stopSignals()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime := &retryRuntime{supervisorTestRuntime: supervisorTestRuntime{started: make(chan struct{})}, retries: make(chan struct{}, 1)}
	supervisor := &runtimeSupervisor{rootCtx: ctx, logger: zap.NewNop()}
	supervisor.start(runtime)
	<-runtime.started
	done := make(chan error, 1)
	go func() { done <- supervisor.serve("not-reloaded.yaml", reload, retry) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("signal loop did not stop")
		}
	}()
	for i := 0; i < 2; i++ {
		if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
			t.Fatal(err)
		}
		select {
		case <-runtime.retries:
		case <-time.After(5 * time.Second):
			t.Fatal("SIGUSR1 did not reach active sidecar retry method")
		}
	}
	if runtime.stopped.Load() {
		t.Fatal("retry signal stopped or reloaded the active runtime")
	}
}

// Exercise the complete production chain with the supported local/dev custody
// path; remote-session failure/recovery is covered in relaysidecar's worker tests.
func TestSIGUSR1RecoversRealSidecarAcknowledgmentWithoutNewEpoch(t *testing.T) {
	cfg := config.Defaults().Nostr
	cfg.ServiceID = "deployment-a"
	cfg.PrivateKey = strings.Repeat("2", 64)
	cfg.PublicKey = nostr.MustSecretKeyFromHex(cfg.PrivateKey).Public().Hex()
	cfg.OperatorRootPubkey = nostr.MustSecretKeyFromHex(strings.Repeat("1", 64)).Public().Hex()
	cfg.Sidecar.DataDir = t.TempDir()
	cfg.Sidecar.ListenAddr = "127.0.0.1:0"
	cfg.Sidecar.AckPrivateKeyFile = filepath.Join(t.TempDir(), "ack.key")
	failures, published := make(chan struct{}, 1), make(chan nostr.Event, 1)
	core, _ := observer.New(zap.ErrorLevel)
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "sidecar trust epoch acknowledgment signer unavailable or publication failed" {
			failures <- struct{}{}
		}
		return nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	signer, err := openServiceSigner(ctx, cfg, nil, logger)
	require.NoError(t, err)
	runtime, err := newSidecar(ctx, cfg, signer.keyer, logger)
	require.NoError(t, err)
	server := runtime.(*relaysidecar.Server)
	previous := server.Relay().OnEventSaved
	server.Relay().OnEventSaved = func(ctx context.Context, ev nostr.Event) {
		previous(ctx, ev)
		if ev.Tags.GetD() == "trust-epoch-ack:deployment-a:sidecar" {
			published <- ev
		}
	}
	reload, retry, stopSignals := sidecarControlSignals()
	defer stopSignals()
	supervisor := &runtimeSupervisor{rootCtx: ctx, logger: logger, signer: signer}
	supervisor.start(runtime)
	done := make(chan error, 1)
	go func() { done <- supervisor.serve("not-reloaded.yaml", reload, retry) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
			require.NoError(t, supervisor.shutdown())
		case <-time.After(5 * time.Second):
			t.Error("sidecar signal loop did not stop")
		}
	}()
	var fixture struct {
		Epoch nostr.Event `json:"epoch"`
	}
	raw, err := os.ReadFile("../../web/tests/fixtures/trust-epoch-envelopes.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &fixture))
	_, err = server.Relay().AddEvent(t.Context(), fixture.Epoch)
	require.NoError(t, err)
	select {
	case <-failures:
	case <-time.After(5 * time.Second):
		t.Fatal("missing signer did not fail the real acknowledgment worker")
	}
	ackKey := nostr.MustSecretKeyFromHex(strings.Repeat("4", 64))
	require.NoError(t, os.WriteFile(cfg.Sidecar.AckPrivateKeyFile, []byte(ackKey.Hex()), 0o600))
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGUSR1))
	select {
	case ack := <-published:
		body, err := trustepoch.Parse(fixture.Epoch, cfg.ServiceID, cfg.OperatorRootPubkey)
		require.NoError(t, err)
		resolved := trustepoch.Resolution{ServiceID: cfg.ServiceID, Pubkey: body.NewPubkey, Epoch: body.Epoch, Record: &body, EventID: fixture.Epoch.ID.Hex()}
		require.NoError(t, trustepoch.VerifyAcknowledgmentAuthority(ack, resolved, "sidecar", ackKey.Public().Hex(), false))
		var retained []nostr.Event
		for ev := range server.Relay().QueryStored(t.Context(), nostr.Filter{IDs: []nostr.ID{ack.ID}}) {
			retained = append(retained, ev)
		}
		require.Len(t, retained, 1, "signal-triggered receipt is durably retained")
		require.Equal(t, ack.ID, retained[0].ID)
	case <-time.After(5 * time.Second):
		t.Fatal("SIGUSR1 did not recover acknowledgment for the unchanged epoch")
	}
}
