// Package main is the entrypoint for the Bahia deployment registry server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openagentsinc/bahia/internal/adapters/runtime"
	"github.com/openagentsinc/bahia/internal/app"
	"github.com/openagentsinc/bahia/internal/config"
	"go.uber.org/zap"
)

func main() {
	logger, loggerErr := zap.NewDevelopment()
	if loggerErr != nil {
		fmt.Fprintln(os.Stderr, loggerErr)
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == runtime.ComposeUpCommand {
		if err := runtime.RunComposeUp(context.Background(), os.Args[2:], os.Stdin, logger); err != nil {
			logger.Error(fmt.Sprintf("%s: %v", runtime.ComposeUpCommand, err))
			os.Exit(1)
		}
		return
	}
	configPath := flag.String("config", "", "path to config YAML file")
	flag.Parse()
	if err := run(*configPath); err != nil {
		logger.Error(fmt.Sprintf("application error: %v", err), zap.Error(err))
		os.Exit(1)
	}
}

type serverApplication interface {
	RunContext(context.Context) error
}

type inPlaceConfigReloader interface {
	ReloadConfig(*config.Config) (bool, error)
}

type serverSignalSource struct {
	root   context.Context
	reload <-chan os.Signal
	stop   func()
}

type serverDependencies struct {
	loadConfig func(string) (*config.Config, error)
	// newApplication builds an application. On reload, running is the
	// application the candidate will replace, so it can take over resources
	// such as an unchanged service signer session; it is nil at startup.
	newApplication func(cfg *config.Config, running serverApplication) (serverApplication, error)
	newSignals     func() serverSignalSource
	logf           func(string, ...any)
	// stopAllowance ends when an application asked to stop for a reload has
	// had long enough. Nil means reloadStopAllowance.
	stopAllowance func(*config.Config) <-chan time.Time
}

// reloadStopAllowance gives the application being replaced four shutdown
// timeouts: its HTTP server, its workflow coordinator, its background runners
// and its closers each get one.
func reloadStopAllowance(cfg *config.Config) <-chan time.Time {
	each := 15 * time.Second
	if cfg != nil && cfg.Server.ShutdownTimeout > 0 {
		each = cfg.Server.ShutdownTimeout
	}
	return time.After(4 * each)
}

func run(configPath string) error {
	return runWithDependencies(configPath, serverDependencies{
		loadConfig: config.Load,
		newApplication: func(cfg *config.Config, running serverApplication) (serverApplication, error) {
			current, _ := running.(*app.App)
			return app.New(cfg, app.Replacing(current))
		},
		newSignals: productionSignalSource,
		logf:       zap.S().Infof,
	})
}

func productionSignalSource() serverSignalSource {
	rootCtx, stopRoot := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	return serverSignalSource{
		root:   rootCtx,
		reload: reload,
		stop: func() {
			signal.Stop(reload)
			stopRoot()
		},
	}
}

func runWithDependencies(configPath string, deps serverDependencies) error {
	cfg, err := deps.loadConfig(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	application, err := deps.newApplication(cfg, nil)
	if err != nil {
		return fmt.Errorf("initialize application: %w", err)
	}

	signals := deps.newSignals()
	if signals.stop != nil {
		defer signals.stop()
	}
	logf := deps.logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	stopAllowance := deps.stopAllowance
	if stopAllowance == nil {
		stopAllowance = reloadStopAllowance
	}

	for {
		runCtx, cancel := context.WithCancel(signals.root)
		done := make(chan error, 1)
		go func(current serverApplication) { done <- current.RunContext(runCtx) }(application)

	running:
		for {
			select {
			case <-signals.root.Done():
				cancel()
				return <-done
			case err := <-done:
				cancel()
				return err
			case <-signals.reload:
				candidateConfig, loadErr := deps.loadConfig(configPath)
				if loadErr != nil {
					logf("config reload rejected; keeping current application: %v", loadErr)
					continue
				}
				if reloader, ok := application.(inPlaceConfigReloader); ok {
					handled, reloadErr := reloader.ReloadConfig(candidateConfig)
					if reloadErr != nil {
						logf("config reload rejected; keeping current application: %v", reloadErr)
						continue
					}
					if handled {
						logf("config reload applied in place from %s", configPath)
						continue
					}
				}
				candidate, initErr := deps.newApplication(candidateConfig, application)
				if initErr != nil {
					logf("config reload initialization rejected; keeping current application: %v", initErr)
					continue
				}
				cancel()
				// The running application has closed its HTTP server by now.
				// If it never finishes stopping, the replacement can never
				// start and the process would sit there serving nothing and
				// reading no further reload. Leaving instead lets the
				// supervisor start a fresh process on the new configuration.
				select {
				case runErr := <-done:
					if runErr != nil {
						return runErr
					}
				case <-stopAllowance(cfg):
					return errors.New("config reload: the running application did not finish stopping; exiting so the process is restarted on the new configuration")
				}
				cfg = candidateConfig
				application = candidate
				logf("config reload applied from %s", configPath)
				break running
			}
		}
	}
}
