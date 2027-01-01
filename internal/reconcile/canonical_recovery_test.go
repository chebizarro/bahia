package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/adapters/build"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/nostrutil"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func awaitRecovery(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(8 * time.Second):
		t.Fatal("controller failed to make event-driven progress")
	}
}
func runRecovery(t *testing.T, run func(context.Context) error) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := run(ctx); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); awaitRecovery(t, done) }) }
	t.Cleanup(stop)
	return stop
}
func finalWake(t *testing.T, outbox *localstore.Outbox, phase string, scope ...string) <-chan struct{} {
	t.Helper()
	ch := make(chan struct{}, 1)
	unsubscribe := outbox.SubscribeChanges(func(change localstore.Change) {
		if change.Event == nil || (len(scope) > 0 && !strings.Contains(tagValue(change.Event.Tags, "d"), ":"+scope[0]+":")) {
			return
		}
		var body struct {
			Phase string `json:"phase"`
		}
		if json.Unmarshal([]byte(change.Event.Content), &body) == nil && body.Phase == phase {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	})
	t.Cleanup(unsubscribe)
	return ch
}

type notifyingRecoveryLock struct {
	service.EnvironmentApplyTryLocker
	contended chan struct{}
}

func (l notifyingRecoveryLock) TryLock(ctx context.Context, id uuid.UUID) (func(), bool, error) {
	unlock, ok, err := l.EnvironmentApplyTryLocker.TryLock(ctx, id)
	if err == nil && !ok {
		select {
		case l.contended <- struct{}{}:
		default:
		}
	}
	return unlock, ok, err
}
func (l notifyingRecoveryLock) SubscribeRelease(fn func(uuid.UUID)) func() {
	return l.EnvironmentApplyTryLocker.(*service.RuntimeApplyLock).SubscribeRelease(fn)
}

type retryGateway struct {
	*llmGatewayStub
	remaining atomic.Int32
	failed    chan struct{}
}

func (g *retryGateway) GetRoute(ctx context.Context, ref, name string) (*llmadapter.GatewayRouteObservation, error) {
	if g.remaining.Add(-1) >= 0 {
		select {
		case g.failed <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("observer connection unavailable: %w", syscall.ECONNREFUSED)
	}
	return g.llmGatewayStub.GetRoute(ctx, ref, name)
}

type retryLLMSealer struct {
	llmSealer
	remaining atomic.Int32
	failed    chan struct{}
}

func (s *retryLLMSealer) DecryptConfidential(ctx context.Context, cipher string, kind int, d, topic string) ([]byte, error) {
	if s.remaining.Add(-1) >= 0 {
		select {
		case s.failed <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("local decryption source unavailable: %w", secretstore.ErrUnavailable)
	}
	return s.llmSealer.DecryptConfidential(ctx, cipher, kind, d, topic)
}
func TestCanonicalLLMRunRecoversSafeOperationsWithoutNewRequest(t *testing.T) {
	for _, failure := range []string{"lock", "source", "secret-source", "observer"} {
		t.Run(failure, func(t *testing.T) {
			f := newLLMFixture(t, false, failure == "secret-source")
			f.deploy(t)
			failed := make(chan struct{}, 1)
			var release func()
			switch failure {
			case "lock":
				var err error
				release, err = f.controller.Lock.Lock(t.Context(), f.envID)
				require.NoError(t, err)
				f.controller.Lock = notifyingRecoveryLock{EnvironmentApplyTryLocker: f.controller.Lock, contended: failed}
			case "secret-source":
				records := &retrySecretRecords{Records: f.controller.Records, failed: failed}
				records.remaining.Store(1)
				f.controller.Records = records
			case "source":
				source := &retryLLMSealer{failed: failed}
				source.remaining.Store(1)
				f.controller.Encryptor = source
			case "observer":
				gateway := &retryGateway{llmGatewayStub: f.gateway, failed: failed}
				gateway.remaining.Store(1)
				f.controller.Gateway = gateway
			}
			completed := finalWake(t, f.outbox, "terminal")
			stop := runRecovery(t, f.controller.Run)
			awaitRecovery(t, failed)
			if release != nil {
				release()
			}
			awaitRecovery(t, completed)
			stop()
			require.Equal(t, 1, f.gateway.calls)
			receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
			require.NoError(t, err)
			require.Equal(t, "terminal", receipt.Phase)
		})
	}
}
func TestCanonicalLLMRunProofArrivalRaceAndCancellation(t *testing.T) {
	for _, when := range []string{"before-run", "during-run"} {
		t.Run(when, func(t *testing.T) {
			f := newLLMFixture(t, false, false)
			request := llmSignedIntent(t, f.actorKey, f.orgID, "deploy", f.routeID.String()+":"+f.envID.String(), map[string]any{"route_id": f.routeID.String(), "environment_id": f.envID.String(), "release_id": f.releaseID.String()})
			_, err := f.store.SaveEvent(*request.Event)
			require.NoError(t, err)
			f.request = request
			require.NoError(t, f.controller.HandleLLMIntent(t.Context(), request))
			complete := finalWake(t, f.outbox, "terminal")
			if when == "before-run" {
				f.accept(t, request)
			}
			proofWait := make(chan struct{}, 1)
			core, _ := observer.New(zap.DebugLevel)
			f.controller.Logger = zap.New(core, zap.Hooks(func(zapcore.Entry) error {
				select {
				case proofWait <- struct{}{}:
				default:
				}
				return nil
			}))
			stop := runRecovery(t, f.controller.Run)
			if when == "during-run" {
				awaitRecovery(t, proofWait)
				f.accept(t, request)
			}
			// Duplicate publisher proof commits compete with the live execution loop.
			f.accept(t, request)
			f.controller.AfterAccepted(t.Context(), request)
			awaitRecovery(t, complete)
			stop()
			require.Equal(t, 1, f.gateway.calls)
		})
	}
	f := newLLMFixture(t, false, false)
	f.deploy(t)
	unlock, err := f.controller.Lock.Lock(t.Context(), f.envID)
	require.NoError(t, err)
	defer unlock()
	contended := make(chan struct{}, 1)
	f.controller.Lock = notifyingRecoveryLock{EnvironmentApplyTryLocker: f.controller.Lock, contended: contended}
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, contended)
	stop()
	require.Zero(t, f.gateway.calls)
}
func TestCanonicalLLMRunStartedEffectNeverRepeats(t *testing.T) {
	f := newLLMFixture(t, false, false)
	f.deploy(t)
	raw, err := f.outbox.GetControlRecord(llmPendingFamily, f.request.IntentID)
	require.NoError(t, err)
	var stage llmPending
	require.NoError(t, json.Unmarshal(raw, &stage))
	digest, err := stage.Snapshot.digest()
	require.NoError(t, err)
	executor := f.controller.executor(nil, nil)
	_, err = executor.checkpoint(t.Context(), stage.Snapshot, digest, "", "effect_started", "")
	require.NoError(t, err)
	recovered := finalWake(t, f.outbox, "recovery_required")
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, recovered)
	stop()
	require.Zero(t, f.gateway.calls)
	require.ErrorIs(t, f.controller.reconcilePending(t.Context()), ErrAutoApplyRecoveryRequired)
	require.Zero(t, f.gateway.calls)
}
func TestCanonicalLLMRunRepairsExactFinalWithoutReadingMutableSources(t *testing.T) {
	f := newLLMFixture(t, false, false)
	f.deploy(t)
	enqueue := f.controller.Enqueue
	f.controller.Enqueue = func(ctx context.Context, event nostr.Event) error {
		var body struct {
			Phase string `json:"phase"`
		}
		require.NoError(t, json.Unmarshal([]byte(event.Content), &body))
		if body.Phase == "terminal" {
			return fmt.Errorf("local checkpoint admission transport unavailable")
		}
		return enqueue(ctx, event)
	}
	require.Error(t, f.controller.reconcilePending(t.Context()))
	prior, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
	require.NoError(t, err)
	require.Equal(t, "terminal", prior.Phase)
	f.controller.Enqueue = enqueue
	// No source/adapter survives. Final repair must not reconstruct canonical inputs.
	f.controller.Gateway = nil
	f.controller.Encryptor = nil
	complete := finalWake(t, f.outbox, "terminal")
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, complete)
	stop()
	final, err := f.controller.executor(nil, nil).readReceipt(prior.Snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, prior.Checkpoint.ID, final.Checkpoint.ID)
	require.Equal(t, prior.Sequence, final.Sequence)
	require.Equal(t, 1, f.gateway.calls)
}

type retryToolDecryptor struct {
	remaining atomic.Int32
	failed    chan struct{}
}

func (d *retryToolDecryptor) DecryptConfidential(context.Context, string, int, string, string) ([]byte, error) {
	if d.remaining.Add(-1) >= 0 {
		select {
		case d.failed <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("denylist key temporarily unavailable: %w", secretstore.ErrUnavailable)
	}
	return []byte(`{"package_name":"not-jq","manager":"apt"}`), nil
}

type retryToolBuilder struct {
	*toolBuildStub
	remaining atomic.Int32
	failed    chan struct{}
}

func (b *retryToolBuilder) CheckImageExists(ctx context.Context, hash string) (string, bool, error) {
	if b.remaining.Add(-1) >= 0 {
		select {
		case b.failed <- struct{}{}:
		default:
		}
		return "", false, fmt.Errorf("builder observer unavailable: %w", syscall.ECONNRESET)
	}
	return b.toolBuildStub.CheckImageExists(ctx, hash)
}
func (b *retryToolBuilder) BuildImage(ctx context.Context, request build.BuildRequest) (*build.BuildResult, error) {
	return b.toolBuildStub.BuildImage(ctx, request)
}
func TestCanonicalToolRunRecoversSafeOperationsAndProofWithoutRestart(t *testing.T) {
	for _, failure := range []string{"lock", "source", "secret-source", "observer"} {
		t.Run(failure, func(t *testing.T) {
			f := newToolFixture(t, "approve", failure == "secret-source")
			failed := make(chan struct{}, 1)
			d := &retryToolDecryptor{failed: failed}
			f.controller.Decryptor = d
			saveCanonicalRuntimeEvent(t, f.store, f.serviceKey, kinds.ToolDenylistState, "tool-denylist:test", false, "sealed", 100, nil)
			require.NoError(t, f.controller.Decide(t.Context(), f.approval))
			var release func()
			switch failure {
			case "secret-source":
				records := &retrySecretRecords{Records: f.controller.Base.Records, failed: failed}
				records.remaining.Store(1)
				f.controller.Base.Records = records
			case "source":
				d.remaining.Store(1)
			case "observer":
				builder := &retryToolBuilder{toolBuildStub: f.build, failed: failed}
				builder.remaining.Store(1)
				f.controller.Builder = builder
			case "lock":
				var err error
				release, err = f.controller.Lock.Lock(t.Context(), f.envID)
				require.NoError(t, err)
				f.controller.Lock = notifyingRecoveryLock{EnvironmentApplyTryLocker: f.controller.Lock, contended: failed}
			}
			complete := finalWake(t, f.outbox, "terminal", "tool-deploy")
			stop := runRecovery(t, f.controller.Run)
			toolStatusProof(t, f.store, f.outbox, f.serviceKey, f.approval)
			awaitRecovery(t, failed)
			decision, err := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision").readReceipt(f.controllerID())
			require.NoError(t, err)
			require.Nil(t, decision)
			if release != nil {
				release()
			}
			awaitRecovery(t, complete)
			stop()
			require.Equal(t, 1, f.build.calls)
			require.Equal(t, 1, f.deploy.calls)
		})
	}
}

func TestRecoveryClassificationsAndBackoffBounds(t *testing.T) {
	for _, err := range []error{ErrAutoApplyRecoveryRequired, ErrFreshDecisionRequired, ErrAutoApplyIntegrity, ErrGatewayTransitionRequired, errAcceptanceProofPending, context.Canceled} {
		require.False(t, recoveryRetry(err))
	}
	require.True(t, recoveryRetry(service.ErrEnvironmentApplyLockContended))
	require.False(t, recoveryRetry(errors.New("unclassified source failure")))
	require.True(t, recoveryRetry(secretstore.ErrUnavailable))
	prior := time.Duration(0)
	for attempt := 0; attempt < 12; attempt++ {
		delay := recoveryDelay("intent", attempt)
		require.GreaterOrEqual(t, delay, time.Second)
		require.LessOrEqual(t, delay, 60*time.Second)
		require.GreaterOrEqual(t, delay, prior)
		prior = delay
	}
}

func TestCanonicalRecoveryDirtyGenerationSurvivesCoalescedWake(t *testing.T) {
	outbox, err := localstore.OpenOutbox(t.TempDir() + "/outbox.bolt")
	require.NoError(t, err)
	defer func() { require.NoError(t, outbox.Close()) }()
	_, err = outbox.UpdateControlRecord("admissions", "intent", func([]byte) ([]byte, error) { return []byte(`{"revision":1}`), nil })
	require.NoError(t, err)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	var calls atomic.Int32
	runner := &canonicalRecovery{outbox: outbox, family: "admissions", reconcile: func(ctx context.Context, id string, raw []byte) error {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			require.JSONEq(t, `{"revision":3}`, string(raw))
			done <- struct{}{}
		}
		return nil
	}}
	stop := runRecovery(t, runner.run)
	awaitRecovery(t, entered)
	for _, raw := range []string{`{"revision":2}`, `{"revision":3}`} {
		_, err = outbox.UpdateControlRecord("admissions", "intent", func([]byte) ([]byte, error) { return []byte(raw), nil })
		require.NoError(t, err)
	}
	close(release)
	awaitRecovery(t, done)
	stop()
	require.Equal(t, int32(2), calls.Load())
}
func TestCanonicalRecoveryHeldOperationsHaveNoTimer(t *testing.T) {
	for name, cause := range map[string]error{
		"acceptance-proof": errAcceptanceProofPending, "delivery-proof": nostrutil.ErrPublishIncomplete,
		"corrupt-input": errCanonicalIntegrity, "permanent-secret-denial": secretstore.ErrDenied,
		"wrapped-denial": errors.Join(secretstore.ErrUnavailable, secretstore.ErrDenied),
		"unknown":        errors.New("unclassified operation failure"),
	} {
		t.Run(name, func(t *testing.T) {
			outbox, err := localstore.OpenOutbox(t.TempDir() + "/outbox.bolt")
			require.NoError(t, err)
			defer func() { require.NoError(t, outbox.Close()) }()
			_, err = outbox.UpdateControlRecord("admissions", "intent", func([]byte) ([]byte, error) { return []byte(`{}`), nil })
			require.NoError(t, err)
			waiting := make(chan struct{}, 1)
			runner := &canonicalRecovery{outbox: outbox, family: "admissions", reconcile: func(context.Context, string, []byte) error { return cause }, log: func(error) { waiting <- struct{}{} }}
			stop := runRecovery(t, runner.run)
			awaitRecovery(t, waiting)
			runner.mu.Lock()
			require.True(t, runner.items["intent"].deadline.IsZero())
			runner.mu.Unlock()
			stop()
		})
	}
}

type retrySecretRecords struct {
	secretstore.Records
	remaining atomic.Int32
	failed    chan struct{}
}

func (r *retrySecretRecords) CurrentSecretRef(ctx context.Context, id uuid.UUID) (*domain.SecretRef, error) {
	if r.remaining.Add(-1) >= 0 {
		select {
		case r.failed <- struct{}{}:
		default:
		}
		return nil, fmt.Errorf("secret record source temporarily unavailable: %w", secretstore.ErrUnavailable)
	}
	return r.Records.CurrentSecretRef(ctx, id)
}

func TestCanonicalLLMRunRepairsRecoveryCheckpointAfterTransientPublicationFailure(t *testing.T) {
	f := newLLMFixture(t, false, false)
	f.deploy(t)
	f.gateway.blackhole = true
	enqueue := f.controller.Enqueue
	failed := make(chan struct{}, 1)
	var attempts atomic.Int32
	var retained nostr.ID
	f.controller.Enqueue = func(ctx context.Context, event nostr.Event) error {
		var body struct {
			Phase string `json:"phase"`
		}
		require.NoError(t, json.Unmarshal([]byte(event.Content), &body))
		if body.Phase == "recovery_required" && attempts.Add(1) == 1 {
			retained = event.ID
			failed <- struct{}{}
			return fmt.Errorf("local publication temporarily unavailable: %w", syscall.EIO)
		}
		if body.Phase == "recovery_required" {
			require.Equal(t, retained, event.ID, "repair must reuse exact retained recovery checkpoint")
		}
		return enqueue(ctx, event)
	}
	complete := finalWake(t, f.outbox, "recovery_required")
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, failed)
	awaitRecovery(t, complete)
	stop()
	require.Equal(t, 1, f.gateway.calls, "publication retry must not repeat the ambiguous PUT")
	require.ErrorIs(t, f.controller.reconcilePending(t.Context()), ErrAutoApplyRecoveryRequired)
}
func TestRecoveryPublicationMarkersDoNotRetryIntegrityOrDeliveryWaits(t *testing.T) {
	transient := checkpointRepairFailure(fmt.Errorf("storage temporarily unavailable: %w", syscall.EIO))
	require.True(t, recoveryRetry(errors.Join(ErrAutoApplyRecoveryRequired, transient)))
	require.True(t, recoveryRetry(errors.Join(ErrFreshDecisionRequired, transient)))
	unknown := checkpointRepairFailure(errors.New("unclassified local signer failure"))
	require.False(t, recoveryRetry(unknown))
	require.False(t, recoveryRetry(errors.Join(ErrFreshDecisionRequired, unknown)))
	require.False(t, recoveryRetry(errors.Join(ErrAutoApplyRecoveryRequired, unknown)))
	for _, err := range []error{localstore.ErrDeliveryIntegrity, ErrAutoApplyIntegrity, errCanonicalIntegrity,
		secretstore.ErrDenied, secretstore.ErrNotConfigured, secretstore.ErrInvalidRef,
		errors.Join(secretstore.ErrUnavailable, secretstore.ErrDenied),
		&json.SyntaxError{}, &json.UnmarshalTypeError{}, nostrutil.ErrPublishAbandoned, nostrutil.ErrPublishIncomplete} {
		require.False(t, recoveryRetry(checkpointRepairFailure(err)))
		if !errors.Is(err, nostrutil.ErrPublishIncomplete) {
			require.False(t, recoveryRetry(errors.Join(transient, err)), "integrity/explicit abandonment outranks retryable metadata")
		}
	}
}

type retryRefusalSigner struct {
	nostr.Signer
	calls  atomic.Int32
	failed chan struct{}
}

func (s *retryRefusalSigner) SignEvent(ctx context.Context, event *nostr.Event) error {
	if strings.Contains(tagValue(event.Tags, "d"), ":tool-decision:") && s.calls.Add(1) == 1 {
		s.failed <- struct{}{}
		return fmt.Errorf("signer session temporarily unavailable: %w", signet.ErrNotConnected)
	}
	return s.Signer.SignEvent(ctx, event)
}
func TestCanonicalToolRunRepairsMissingDecisionRefusalAfterSignerFailure(t *testing.T) {
	f := newToolFixture(t, "approve")
	_, step := retainedToolStep(t, f, "build", "refused")
	f.controller.Decryptor = toolContentDecryptor{}
	saveCanonicalRuntimeEvent(t, f.store, f.serviceKey, kinds.ToolDenylistState, "tool-denylist:corrupt-after-refusal", false, "{malformed", 100, nil)
	signer := &retryRefusalSigner{Signer: f.controller.Signer, failed: make(chan struct{}, 1)}
	f.controller.Signer = signer
	f.controller.Builder = nil
	f.controller.DeployEffect = nil
	complete := finalWake(t, f.outbox, "refused", "tool-decision")
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, signer.failed)
	awaitRecovery(t, complete)
	stop()
	require.Zero(t, f.build.calls+f.deploy.calls)
	final, err := f.controller.executor(nil, nil, toolBuildReceiptFamily, "tool-build").readReceipt(step.Snapshot.IntentID)
	require.NoError(t, err)
	require.Equal(t, step.Checkpoint.ID, final.Checkpoint.ID)
	require.NoError(t, f.controller.reconcilePending(t.Context()))
}

// A real canonical record is selected and decrypted through the production
// ToolCanonicalSource. Plaintext content here is solely the test decryptor.
type toolContentDecryptor struct{}

func (toolContentDecryptor) DecryptConfidential(_ context.Context, content string, _ int, _, _ string) ([]byte, error) {
	return []byte(content), nil
}

func attentionLogger() (*zap.Logger, *observer.ObservedLogs, <-chan struct{}) {
	core, logs := observer.New(zap.ErrorLevel)
	notified := make(chan struct{}, 1)
	logger := zap.New(core, zap.Hooks(func(zapcore.Entry) error {
		select {
		case notified <- struct{}{}:
		default:
		}
		return nil
	}))
	return logger, logs, notified
}

func attentionError(t *testing.T, logs *observer.ObservedLogs) error {
	t.Helper()
	entries := logs.All()
	require.NotEmpty(t, entries)
	for _, field := range entries[len(entries)-1].Context {
		if field.Key == "error" {
			err, ok := field.Interface.(error)
			require.True(t, ok)
			return err
		}
	}
	t.Fatal("recovery log omitted typed error")
	return nil
}

func TestCanonicalToolRunHoldsCorruptDenylistWithoutRefusalOrTimer(t *testing.T) {
	f := newToolFixture(t, "approve")
	require.NoError(t, f.controller.Decide(t.Context(), f.approval))
	toolStatusProof(t, f.store, f.outbox, f.serviceKey, f.approval)
	admission, err := f.outbox.GetControlRecord(toolPendingFamily, f.controllerID().String())
	require.NoError(t, err)
	require.NotEmpty(t, admission)
	f.controller.Decryptor = toolContentDecryptor{}
	saveCanonicalRuntimeEvent(t, f.store, f.serviceKey, kinds.ToolDenylistState, "tool-denylist:corrupt", false, "{malformed", 100, nil)
	logger, logs, attention := attentionLogger()
	f.controller.Logger = logger
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, attention)
	cause := attentionError(t, logs)
	require.ErrorIs(t, cause, errCanonicalIntegrity)
	require.False(t, recoveryRetry(cause), "real Run's malformed decrypted input must not acquire a retry deadline")
	for _, family := range []string{toolDecisionFamily, toolBuildReceiptFamily, toolDeployReceiptFamily} {
		raw, err := f.outbox.GetControlRecord(family, f.controllerID().String())
		require.NoError(t, err)
		require.Nil(t, raw, "corruption is an attention hold, never a signed refusal or started effect")
	}
	after, err := f.outbox.GetControlRecord(toolPendingFamily, f.controllerID().String())
	require.NoError(t, err)
	require.Equal(t, admission, after)
	// A corrected canonical winner wakes Run. Its new revision requires a new
	// decision; it cannot turn the original admission into effect authority.
	refused := finalWake(t, f.outbox, "refused", "tool-decision")
	saveCanonicalRuntimeEvent(t, f.store, f.serviceKey, kinds.ToolDenylistState, "tool-denylist:corrupt", false, `{"package_name":"not-jq","manager":"apt"}`, 101, nil)
	awaitRecovery(t, refused)
	stop()
	prior, err := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision").readReceipt(f.controllerID())
	require.NoError(t, err)
	require.Equal(t, "refused", prior.Phase)
	// Even another corrupt winner cannot reopen or rewrite that final refusal.
	saveCanonicalRuntimeEvent(t, f.store, f.serviceKey, kinds.ToolDenylistState, "tool-denylist:corrupt", false, "{still-malformed", 102, nil)
	require.NoError(t, f.controller.reconcilePending(t.Context()))
	final, err := f.controller.executor(nil, nil, toolDecisionFamily, "tool-decision").readReceipt(f.controllerID())
	require.NoError(t, err)
	require.Equal(t, prior.Checkpoint.ID, final.Checkpoint.ID)
	require.Equal(t, prior.Sequence, final.Sequence)
	require.Zero(t, f.build.calls+f.deploy.calls)
}

type failedSecretRecords struct {
	secretstore.Records
	err error
}

func (r failedSecretRecords) CurrentSecretRef(context.Context, uuid.UUID) (*domain.SecretRef, error) {
	return nil, r.err
}

func TestCanonicalLLMRunHoldsPermanentAndUnknownSourceFailuresWithoutRefusal(t *testing.T) {
	for name, failure := range map[string]error{
		"denied": secretstore.ErrDenied, "not-configured": secretstore.ErrNotConfigured,
		"invalid-reference":                secretstore.ErrInvalidRef,
		"availability-wrapper-with-denial": errors.Join(secretstore.ErrUnavailable, secretstore.ErrDenied),
		"unknown":                          errors.New("unclassified source failure"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLLMFixture(t, false, true)
			f.deploy(t)
			admission, err := f.outbox.GetControlRecord(llmPendingFamily, f.request.IntentID)
			require.NoError(t, err)
			require.NotEmpty(t, admission)
			f.controller.Records = failedSecretRecords{Records: f.controller.Records, err: failure}
			logger, logs, attention := attentionLogger()
			f.controller.Logger = logger
			stop := runRecovery(t, f.controller.Run)
			awaitRecovery(t, attention)
			cause := attentionError(t, logs)
			require.ErrorIs(t, cause, failure)
			require.False(t, recoveryRetry(cause), "typed permanent and unclassified operations must not get timers")
			stop()
			after, err := f.outbox.GetControlRecord(llmPendingFamily, f.request.IntentID)
			require.NoError(t, err)
			require.Equal(t, admission, after)
			receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
			require.NoError(t, err)
			require.Nil(t, receipt, "permanent source failure is not authority to sign a refusal")
			require.Zero(t, f.gateway.calls)
		})
	}
}

type failedCanonicalSecretStore struct {
	secretstore.SecretStore
	err error
}

func (s failedCanonicalSecretStore) ResolveAll(context.Context, []secretstore.Request) ([]*secretstore.Value, error) {
	return nil, s.err
}

func TestCanonicalLLMRunHoldsPermanentSecretAccessAfterAcceptedCheckpoint(t *testing.T) {
	f := newLLMFixture(t, false, true)
	f.deploy(t)
	resolver := secretstore.NewResolver(failedCanonicalSecretStore{SecretStore: f.secret, err: secretstore.ErrDenied})
	resolver.UseRecords(f.controller.Records)
	f.controller.Secrets = resolver
	logger, logs, attention := attentionLogger()
	f.controller.Logger = logger
	stop := runRecovery(t, f.controller.Run)
	awaitRecovery(t, attention)
	cause := attentionError(t, logs)
	require.ErrorIs(t, cause, secretstore.ErrDenied)
	require.False(t, recoveryRetry(cause))
	stop()
	receipt, err := f.controller.executor(nil, nil).readReceipt(uuid.MustParse(f.request.IntentID))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, "accepted", receipt.Phase, "permanent secret denial cannot rewrite acceptance as a final refusal")
	require.Equal(t, 1, receipt.Sequence)
	require.Zero(t, f.gateway.calls)
}
