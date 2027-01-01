package relaysidecar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/trustepoch"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type retryAckSigner struct {
	nostr.Keyer
	reads  chan struct{}
	sign   func(context.Context, *nostr.Event) error
	closed atomic.Bool
}

func (s *retryAckSigner) GetPublicKey(ctx context.Context) (nostr.PubKey, error) {
	s.reads <- struct{}{}
	return s.Keyer.GetPublicKey(ctx)
}
func (s *retryAckSigner) SignEvent(ctx context.Context, ev *nostr.Event) error {
	return s.sign(ctx, ev)
}
func (s *retryAckSigner) Close() error { s.closed.Store(true); return nil }

func awaitAckEvent(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		t.Fatal("acknowledgment operation did not reach expected event")
	}
}

// Each read occurs inside the worker's operation lock. After observing it,
// acquiring that lock is a completion barrier, not a sleep/readiness poll.
func awaitAckAttempt(t *testing.T, server *Server, reads <-chan struct{}) string {
	t.Helper()
	awaitAckEvent(t, reads)
	server.ack.mu.Lock()
	status := server.ack.status
	server.ack.mu.Unlock()
	return status
}

func runAckServer(t *testing.T, server *Server) (context.CancelFunc, chan error) {
	t.Helper()
	server.cfg.ListenAddr = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("sidecar did not stop its acknowledgment worker")
		}
	})
	return cancel, done
}

func retryAckServer(t *testing.T, cfg config.NostrConfig, opener ackSignerOpener, logger *zap.Logger) *Server {
	t.Helper()
	server, err := New(t.Context(), cfg, localSigner(t, nostr.MustSecretKeyFromHex(strings.Repeat("3", 64))), logger,
		func(o *serverOptions) { o.ackSignerOpener = opener })
	require.NoError(t, err)
	return server
}

func TestSidecarOperatorRetryRecoversSignerAndDeduplicates(t *testing.T) {
	cfg, _, ackKey := activatedAckFixture(t)
	reads := make(chan struct{}, 16)
	var signs atomic.Int32
	var sessions []*retryAckSigner
	opener := func(_ context.Context, got config.NostrConfig) (nostr.Keyer, error) {
		require.Equal(t, cfg.Sidecar.AckSigner.PublicKey, got.PublicKey)
		keyer, err := nostrutil.NewLocalKeyer(ackKey.Hex())
		session := &retryAckSigner{Keyer: keyer, reads: reads}
		session.sign = func(ctx context.Context, ev *nostr.Event) error {
			if signs.Add(1) == 1 {
				return errors.New("signer offline")
			}
			return keyer.SignEvent(ctx, ev)
		}
		sessions = append(sessions, session)
		return session, err
	}
	server := retryAckServer(t, cfg, opener, zap.NewNop())
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "unavailable", server.ack.health())
	require.True(t, sessions[0].closed.Load())
	require.Empty(t, sidecarAcks(t, server, ackKey.Public()))
	for i := 0; i < 100; i++ {
		server.RetryTrustEpochAcknowledgment()
	}
	runAckServer(t, server)
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "ok", server.ack.health())
	ack := sidecarAcks(t, server, ackKey.Public())
	require.Len(t, ack, 1)
	for i := 0; i < 3; i++ {
		server.RetryTrustEpochAcknowledgment()
		awaitAckAttempt(t, server, reads)
		require.Equal(t, ack[0].ID, sidecarAcks(t, server, ackKey.Public())[0].ID)
	}
	require.EqualValues(t, 2, signs.Load(), "one failed signature and one successful signature")
	require.Len(t, sessions, 2, "successful session is reused")
}

func TestSidecarOperatorRetryAfterUncertainInsertReusesExactAck(t *testing.T) {
	cfg, _, ackKey := activatedAckFixture(t)
	reads := make(chan struct{}, 16)
	var signs atomic.Int32
	opener := func(context.Context, config.NostrConfig) (nostr.Keyer, error) {
		keyer, err := nostrutil.NewLocalKeyer(ackKey.Hex())
		return &retryAckSigner{Keyer: keyer, reads: reads, sign: func(ctx context.Context, ev *nostr.Event) error {
			if signs.Add(1) == 1 {
				return errors.New("offline")
			}
			return keyer.SignEvent(ctx, ev)
		}}, err
	}
	server := retryAckServer(t, cfg, opener, zap.NewNop())
	awaitAckAttempt(t, server, reads)
	save := server.relay.ReplaceEvent
	server.relay.ReplaceEvent = func(ctx context.Context, ev nostr.Event) error {
		if err := save(ctx, ev); err != nil {
			return err
		}
		return errors.New("local insert result uncertain")
	}
	runAckServer(t, server)
	server.RetryTrustEpochAcknowledgment()
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "unavailable", server.ack.health())
	stored := sidecarAcks(t, server, ackKey.Public())
	require.Len(t, stored, 1)
	server.RetryTrustEpochAcknowledgment()
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "ok", server.ack.health())
	require.Equal(t, stored[0].ID, sidecarAcks(t, server, ackKey.Public())[0].ID)
	require.EqualValues(t, 2, signs.Load(), "uncertain persistence must not trigger another signature")
}

func TestSidecarOperatorRetryRejectsWrongSigner(t *testing.T) {
	cfg, _, ackKey := activatedAckFixture(t)
	reads := make(chan struct{}, 16)
	wrong := nostr.MustSecretKeyFromHex(strings.Repeat("5", 64))
	var signs atomic.Int32
	opener := func(context.Context, config.NostrConfig) (nostr.Keyer, error) {
		keyer, err := nostrutil.NewLocalKeyer(wrong.Hex())
		return &retryAckSigner{Keyer: keyer, reads: reads, sign: func(ctx context.Context, ev *nostr.Event) error {
			signs.Add(1)
			return keyer.SignEvent(ctx, ev)
		}}, err
	}
	server := retryAckServer(t, cfg, opener, zap.NewNop())
	awaitAckAttempt(t, server, reads)
	runAckServer(t, server)
	server.RetryTrustEpochAcknowledgment()
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "unavailable", server.ack.health())
	require.Zero(t, signs.Load())
	require.Empty(t, sidecarAcks(t, server, ackKey.Public()))
	require.Empty(t, sidecarAcks(t, server, wrong.Public()))
}

func nextAckHead(t *testing.T, head nostr.Event) nostr.Event {
	t.Helper()
	var body trustepoch.Epoch
	require.NoError(t, json.Unmarshal([]byte(head.Content), &body))
	body.Epoch++
	body.OldPubkey, body.NewPubkey = body.NewPubkey, nostr.MustSecretKeyFromHex(strings.Repeat("5", 64)).Public().Hex()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	head.Content, head.CreatedAt = string(raw), head.CreatedAt+1
	head.Tags = append(nostr.Tags{}, head.Tags...)
	for i, tag := range head.Tags {
		if tag[0] == "epoch" {
			head.Tags[i] = nostr.Tag{"epoch", "2"}
		}
	}
	require.NoError(t, head.Sign(nostr.MustSecretKeyFromHex(strings.Repeat("1", 64))))
	return head
}

func TestSidecarOperatorRetryHeadChangesDuringSigning(t *testing.T) {
	cfg, head, ackKey := activatedAckFixture(t)
	reads, signing, release := make(chan struct{}, 16), make(chan struct{}), make(chan struct{})
	var signs atomic.Int32
	opener := func(context.Context, config.NostrConfig) (nostr.Keyer, error) {
		keyer, err := nostrutil.NewLocalKeyer(ackKey.Hex())
		return &retryAckSigner{Keyer: keyer, reads: reads, sign: func(ctx context.Context, ev *nostr.Event) error {
			switch signs.Add(1) {
			case 1:
				return errors.New("offline")
			case 2:
				close(signing)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return keyer.SignEvent(ctx, ev)
		}}, err
	}
	server := retryAckServer(t, cfg, opener, zap.NewNop())
	awaitAckAttempt(t, server, reads)
	runAckServer(t, server)
	server.RetryTrustEpochAcknowledgment()
	awaitAckEvent(t, signing)
	newHead := nextAckHead(t, head)
	// Exercise actual admission/persistence without the save callback wake:
	// the operator's next retry must repair this head, not the in-flight one.
	reject, reason := server.admission.acceptEvent(t.Context(), newHead)
	require.False(t, reject, reason)
	require.NoError(t, server.store.Save(t.Context(), newHead))
	close(release)
	awaitAckAttempt(t, server, reads)
	require.NotEqual(t, "ok", server.ack.health(), "old signing result cannot make a newer head healthy")

	stored := sidecarAcks(t, server, ackKey.Public())
	require.Len(t, stored, 1)
	require.Error(t, trustepoch.VerifyAcknowledgmentAuthority(stored[0], server.trustEpoch.snapshot(), "sidecar", ackKey.Public().Hex(), false), "old receipt must not verify against current head")
	previousAckTime := stored[0].CreatedAt
	server.RetryTrustEpochAcknowledgment()
	awaitAckAttempt(t, server, reads)
	require.Equal(t, "ok", server.ack.health())
	stored = sidecarAcks(t, server, ackKey.Public())
	require.Len(t, stored, 1)
	require.Greater(t, stored[0].CreatedAt, previousAckTime, "successive heads preserve addressable coordinate ordering")
	require.NoError(t, trustepoch.VerifyAcknowledgmentAuthority(stored[0], server.trustEpoch.snapshot(), "sidecar", ackKey.Public().Hex(), false))
	// Poison also invalidates already-completed health without a retry.
	server.trustEpoch.mu.Lock()
	server.trustEpoch.poisoned = true
	server.trustEpoch.mu.Unlock()
	require.Equal(t, "unavailable", server.ack.health())
}

func TestSidecarOperatorRetryRefusesPoisonWithoutOpeningSigner(t *testing.T) {
	cfg, head, ackKey := activatedAckFixture(t)
	failures := make(chan struct{}, 16)
	core, _ := observer.New(zap.ErrorLevel)
	logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "sidecar trust epoch acknowledgment signer unavailable or publication failed" {
			failures <- struct{}{}
		}
		return nil
	}))
	var opens atomic.Int32
	server := retryAckServer(t, cfg, func(context.Context, config.NostrConfig) (nostr.Keyer, error) {
		opens.Add(1)
		return nil, errors.New("offline")
	}, logger)
	awaitAckEvent(t, failures)
	head.Content = "{}"
	reject, _ := server.admission.acceptEvent(t.Context(), head)
	require.True(t, reject)
	_, err := server.trustEpoch.snapshotForAck()
	require.Error(t, err)
	runAckServer(t, server)
	server.RetryTrustEpochAcknowledgment()
	awaitAckEvent(t, failures)
	server.ack.mu.Lock()
	status := server.ack.status
	server.ack.mu.Unlock()
	require.Equal(t, "unavailable", status)
	require.EqualValues(t, 1, opens.Load(), "poison must be refused before signer contact")
	require.True(t, server.trustEpoch.isPoisoned())
	require.Equal(t, "unavailable", server.ack.health())
	require.Empty(t, sidecarAcks(t, server, ackKey.Public()))
}

func TestSidecarOperatorRetryShutdownCancelsSignerWork(t *testing.T) {
	for _, phase := range []string{"open", "sign"} {
		t.Run(phase, func(t *testing.T) {
			cfg, _, ackKey := activatedAckFixture(t)
			started, exited := make(chan struct{}), make(chan struct{})
			reads := make(chan struct{}, 16)
			var opens atomic.Int32
			var session *retryAckSigner
			var sessionCtx context.Context
			opener := func(ctx context.Context, _ config.NostrConfig) (nostr.Keyer, error) {
				if opens.Add(1) == 1 {
					return nil, errors.New("offline")
				}
				sessionCtx = ctx
				keyer, err := nostrutil.NewLocalKeyer(ackKey.Hex())
				session = &retryAckSigner{Keyer: keyer, reads: reads, sign: func(ctx context.Context, _ *nostr.Event) error {
					close(started)
					<-ctx.Done()
					close(exited)
					return ctx.Err()
				}}
				if phase == "open" {
					close(started)
					<-ctx.Done()
					close(exited)
					return session, ctx.Err()
				}
				return session, err
			}
			server := retryAckServer(t, cfg, opener, zap.NewNop())
			cancel, done := runAckServer(t, server)
			server.RetryTrustEpochAcknowledgment()
			awaitAckEvent(t, started)
			cancel()
			awaitAckEvent(t, exited)
			// Observe shutdown completion before checking session ownership.
			select {
			case err := <-done:
				require.NoError(t, err)
				done <- err
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not join acknowledgment worker")
			}
			require.True(t, session.closed.Load())
			require.ErrorIs(t, sessionCtx.Err(), context.Canceled)
			require.Equal(t, "unavailable", server.ack.health())
		})
	}
}

func TestSidecarReadinessDoesNotReuseHealthyAckForNewHead(t *testing.T) {
	cfg, head, ackKey := activatedAckFixture(t)
	server := retryAckServer(t, cfg, func(context.Context, config.NostrConfig) (nostr.Keyer, error) {
		return nostrutil.NewLocalKeyer(ackKey.Hex())
	}, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	require.Equal(t, "ok", server.ack.health())
	_, err := server.Relay().AddEvent(t.Context(), nextAckHead(t, head))
	require.NoError(t, err)
	ready := httptest.NewRecorder()
	server.Handler().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Contains(t, ready.Body.String(), `"ack_signer":"configured"`)
	require.Contains(t, ready.Body.String(), `"status":"warn"`)
}
