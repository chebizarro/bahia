// Package main is the entrypoint for the Bahia Khatru relay sidecar.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"fiatjaf.com/nostr"
	nostrAdapter "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/relayguard"
	"github.com/openagentsinc/bahia/internal/relaysidecar"
	"github.com/openagentsinc/bahia/internal/servicesigner"
	"go.uber.org/zap"
)

func main() {
	configPath := flag.String("config", "", "path to config YAML file")
	flag.Parse()

	if err := run(*configPath); err != nil {
		logger, loggerErr := zap.NewDevelopment()
		if loggerErr != nil {
			fmt.Fprintln(os.Stderr, loggerErr)
			os.Exit(1)
		}
		logger.Error(fmt.Sprintf("relay sidecar error: %v", err), zap.Error(err))
		os.Exit(1)
	}
}

type sidecarRuntime interface {
	Run(context.Context) error
	RetryTrustEpochAcknowledgment()
	Close() error
}

type sidecarFactory func(context.Context, config.NostrConfig, nostr.Signer, *zap.Logger) (sidecarRuntime, error)

// signerOpener opens the service signer nostr.signer configures, admitting
// its NIP-46 requests through admission; cancelling ctx aborts a pending open
// but not the opened session.
type signerOpener func(context.Context, config.NostrConfig, *nostrout.Admission, *zap.Logger) (*serviceSigner, error)

// admissionInit returns the process's outbound admission controller for the
// given settings: nostrout.InitDefault in production.
type admissionInit func(nostrout.Config) (*nostrout.Admission, error)

// serviceSigner is an open service identity and the config it was opened
// from. Exactly one owner closes it.
type serviceSigner struct {
	cfg   config.NostrConfig
	keyer nostr.Keyer
	close func()
}

func (s *serviceSigner) Close() {
	if s != nil {
		s.close()
	}
}

// openServiceSigner opens the configured service signer; its session lasts
// until Close, so a SIGTERM cannot end it while the runtime still signs. The
// sidecar always runs as the service identity (NIP-11 pubkey, write and read
// admission, config acknowledgements), so an unconfigured signer is an
// error. NIP-46 requests pass admission.
func openServiceSigner(ctx context.Context, cfg config.NostrConfig, admission *nostrout.Admission, logger *zap.Logger) (*serviceSigner, error) {
	lifetime, cancel := context.WithCancel(context.Background())
	abortOpen := context.AfterFunc(ctx, cancel)
	keyer, err := servicesigner.Open(lifetime, cfg, servicesigner.Options{
		Admission: admission,
		OnAuthURL: func(authURL string) { logger.Warn(servicesigner.AuthURLMessage, zap.String("url", authURL)) },
	})
	if !abortOpen() && err == nil {
		err = ctx.Err()
		closeKeyer(keyer)
	}
	if err != nil {
		cancel()
		if errors.Is(err, servicesigner.ErrNotConfigured) {
			return nil, fmt.Errorf("relay sidecar requires the service identity: configure nostr.signer (or nostr.private_key for the local signer): %w", err)
		}
		return nil, err
	}
	return &serviceSigner{cfg: cfg, keyer: keyer, close: func() {
		cancel()
		closeKeyer(keyer)
	}}, nil
}

func closeKeyer(keyer nostr.Keyer) {
	if closer, ok := keyer.(io.Closer); ok {
		_ = closer.Close()
	}
}

type activeRuntime struct {
	runtime sidecarRuntime
	cancel  context.CancelFunc
	done    <-chan error
}

// runtimeSupervisor runs one sidecar runtime at a time and owns the service
// signer it signs with. All methods run on the reload loop's goroutine.
type runtimeSupervisor struct {
	rootCtx       context.Context
	logger        *zap.Logger
	factory       sidecarFactory
	openSigner    signerOpener
	initAdmission admissionInit
	active        *activeRuntime
	signer        *serviceSigner
}

// withSoulFactoryReaders returns the relay settings with the SoulFactory
// controller key and every pinned runtime key added to the readers. The
// daemon sends these keys their control requests over this relay and trusts
// what they sign; a runtime that may not read here never hears a request.
func withSoulFactoryReaders(cfg *config.Config) config.NostrConfig {
	nostrCfg := cfg.Nostr
	readers := slices.Clone(nostrCfg.Sidecar.ReadAuthAllowedPubkeys)
	if controller := cfg.SoulFactory.SoulFactoryPubkey; controller != "" {
		readers = append(readers, controller)
	}
	for _, target := range slices.Sorted(maps.Keys(cfg.SoulFactory.RuntimePubkeys)) {
		readers = append(readers, cfg.SoulFactory.RuntimePubkeys[target]...)
	}
	nostrCfg.Sidecar.ReadAuthAllowedPubkeys = readers
	return nostrCfg
}

// prepare builds the runtime for cfg without disturbing the active one. It
// reuses the open signer when cfg leaves the service signer unchanged and
// opens a new one otherwise; a new signer is closed here if the runtime
// fails, so the active signer is untouched by a failed reload. Outbound
// admission is fixed by the first config: a reload that changes
// nostr.outbound is rejected, as in bahia-server.
func (s *runtimeSupervisor) prepare(cfg *config.Config) (sidecarRuntime, *serviceSigner, error) {
	admission, err := s.initAdmission(cfg.Nostr.Outbound.Admission())
	if err != nil {
		return nil, nil, fmt.Errorf("configuring nostr outbound admission: %w", err)
	}
	if !cfg.Nostr.Sidecar.Enabled {
		return nil, nil, nil
	}
	// Compare and open the client key the key file holds now, so a rotated
	// key file opens a new session instead of keeping the old key.
	signerCfg, err := servicesigner.ResolveClientKeyFile(cfg.Nostr)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Nostr.ServiceID != "" {
		resolved, err := relaysidecar.PreflightTrustEpoch(s.rootCtx, cfg.Nostr, s.logger)
		if err != nil {
			return nil, nil, fmt.Errorf("preflight sidecar trust epoch: %w", err)
		}
		signerCfg.PublicKey = resolved
	}
	signer := s.signer
	if signer == nil || !servicesigner.SameSigner(signer.cfg, signerCfg) {
		opened, err := s.openSigner(s.rootCtx, signerCfg, admission, s.logger)
		if err != nil {
			return nil, nil, err
		}
		signer = opened
	}
	runtime, err := s.factory(s.rootCtx, withSoulFactoryReaders(cfg), signer.keyer, s.logger)
	if err != nil {
		s.discard(signer)
		return nil, nil, err
	}
	return runtime, signer, nil
}

// discard closes signer unless it is the one the supervisor owns.
func (s *runtimeSupervisor) discard(signer *serviceSigner) {
	if signer != s.signer {
		signer.Close()
	}
}

func (s *runtimeSupervisor) start(runtime sidecarRuntime) {
	if runtime == nil {
		s.active = nil
		s.logger.Info("relay sidecar disabled; waiting for config reload")
		return
	}
	runCtx, cancel := context.WithCancel(s.rootCtx)
	done := make(chan error, 1)
	s.active = &activeRuntime{runtime: runtime, cancel: cancel, done: done}
	go func() { done <- runtime.Run(runCtx) }()
}

func (s *runtimeSupervisor) stop() error {
	if s.active == nil {
		return nil
	}
	active := s.active
	active.cancel()
	err := <-active.done
	s.active = nil
	return err
}

// replace swaps in the runtime for cfg. The previous signer is closed only
// after the runtime that signed with it has stopped and the swap succeeded.
func (s *runtimeSupervisor) replace(cfg *config.Config) error {
	replacement, signer, err := s.prepare(cfg)
	if err != nil {
		return err
	}
	if err := s.stop(); err != nil {
		if replacement != nil {
			_ = replacement.Close()
		}
		s.discard(signer)
		return err
	}
	if signer != s.signer {
		s.signer.Close()
		s.signer = signer
	}
	s.start(replacement)
	return nil
}

// shutdown stops the runtime, then closes the signer it signed with.
func (s *runtimeSupervisor) shutdown() error {
	err := s.stop()
	s.signer.Close()
	s.signer = nil
	return err
}

// exited records that the active runtime returned on its own.
func (s *runtimeSupervisor) exited() {
	s.active.cancel()
	s.active = nil
}

func (s *runtimeSupervisor) done() <-chan error {
	if s.active == nil {
		return nil
	}
	return s.active.done
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger, err := newLogger(cfg.Log)
	if err != nil {
		return fmt.Errorf("initialize logger: %w", err)
	}
	defer logger.Sync() //nolint:errcheck

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reload, retry, stopSignals := sidecarControlSignals()
	defer stopSignals()

	supervisor := &runtimeSupervisor{
		rootCtx:       rootCtx,
		logger:        logger,
		factory:       newSidecar,
		openSigner:    openServiceSigner,
		initAdmission: nostrout.InitDefault,
	}
	defer func() { _ = supervisor.shutdown() }()
	if err := supervisor.replace(cfg); err != nil {
		return fmt.Errorf("initialize relay sidecar: %w", err)
	}

	return supervisor.serve(configPath, reload, retry)
}

// sidecarControlSignals keeps retry distinct from reload and shutdown. The OS
// authorizes signal delivery; no remote input can request this operation.
func sidecarControlSignals() (<-chan os.Signal, <-chan os.Signal, func()) {
	reload, retry := make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	signal.Notify(retry, syscall.SIGUSR1)
	return reload, retry, func() { signal.Stop(reload); signal.Stop(retry) }
}

func (supervisor *runtimeSupervisor) serve(configPath string, reload, retry <-chan os.Signal) error {
	for {
		select {
		case <-supervisor.rootCtx.Done():
			return supervisor.shutdown()
		case runErr := <-supervisor.done():
			supervisor.exited()
			return runErr
		case <-retry:
			if supervisor.active != nil {
				supervisor.active.runtime.RetryTrustEpochAcknowledgment()
			}
		case <-reload:
			candidate, loadErr := config.Load(configPath)
			if loadErr != nil {
				supervisor.logger.Warn("config reload rejected; keeping current sidecar", zap.Error(loadErr))
				continue
			}
			if replaceErr := supervisor.replace(candidate); replaceErr != nil {
				supervisor.logger.Warn("config reload initialization failed; keeping current sidecar", zap.Error(replaceErr))
				continue
			}
			supervisor.logger.Info("config reload applied", zap.String("path", configPath))
		}
	}
}

type mirrorPoolTransport struct{ pool *nostrAdapter.RelayPool }

func (m *mirrorPoolTransport) Connect(ctx context.Context) { m.pool.Connect(ctx) }
func (m *mirrorPoolTransport) PublishToRelaysWithResults(ctx context.Context, event nostr.Event, relays []string) ([]nostrout.Result, error) {
	return m.pool.PublishToRelaysWithResults(ctx, event, relays)
}
func (m *mirrorPoolTransport) ConnectionStatus() []relaysidecar.MirrorConnectionStatus {
	snapshot := m.pool.HealthSnapshot()
	status := make([]relaysidecar.MirrorConnectionStatus, 0, len(snapshot.Relays))
	for _, relay := range snapshot.Relays {
		status = append(status, relaysidecar.MirrorConnectionStatus{
			RelayURL: relay.URL, Connected: relay.Connected, LastError: relay.LastError,
		})
	}
	return status
}
func (m *mirrorPoolTransport) Close() { m.pool.Close() }

func newSidecar(ctx context.Context, cfg config.NostrConfig, signer nostr.Signer, logger *zap.Logger) (sidecarRuntime, error) {
	if !cfg.Sidecar.MirrorExternal {
		return relaysidecar.New(ctx, cfg, signer, logger)
	}
	targets, err := cfg.MirrorExternalRelays()
	if err != nil {
		return nil, err
	}
	service, err := signer.GetPublicKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("read sidecar mirror service pubkey: %w", err)
	}
	guard, err := relayguard.New(service, cfg.ControlledRelaySet())
	if err != nil {
		return nil, err
	}
	pool := nostrAdapter.NewRelayPool(targets, logger,
		nostrAdapter.WithAuthSigner(signer),
		nostrAdapter.WithControlPlaneRelayGuard(guard),
		nostrAdapter.WithControlPlanePurpose(),
		nostrAdapter.WithRetryableClosedBudget(cfg.ClosedRetryBudget))
	runtime, err := relaysidecar.New(ctx, cfg, signer, logger,
		relaysidecar.WithMirrorTransport(&mirrorPoolTransport{pool: pool}))
	if err != nil {
		pool.Close()
	}
	return runtime, err
}

func newLogger(cfg config.LogConfig) (*zap.Logger, error) {
	if cfg.Format == "console" {
		return zap.NewDevelopment()
	}
	return zap.NewProduction()
}
