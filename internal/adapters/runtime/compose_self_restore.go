package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"go.uber.org/zap"
)

// The helper that replaces the daemon's own container is the only process
// left that can act if the new daemon does not come up: the old daemon is
// stopped and the new one is the thing that failed. After its up, the helper
// therefore waits for Docker's own verdict on the new container and, on a
// bad one, removes it and puts the previous container back exactly as it
// was. Docker decides: a container with a health check is good when Docker
// reports it healthy and bad when Docker reports it unhealthy or it exits; a
// container without one is good when it is running and has not restarted.

// confirmOrRestoreOwn is called by the helper after its up. previous is the
// daemon's container as inspected before the up, since is a time before the
// up began, and upErr is what the up returned.
func (e *SDKComposeExecutor) confirmOrRestoreOwn(ctx context.Context, previous container.InspectResponse, since time.Time, upErr error) error {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return errors.Join(upErr, fmt.Errorf("compose self replace: docker client: %w", err))
	}
	project, service := previous.Config.Labels[composeProjectKey], previous.Config.Labels[composeServiceKey]
	listed, err := docker.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", composeProjectKey+"="+project),
		filters.Arg("label", composeServiceKey+"="+service),
	)})
	if err != nil {
		return errors.Join(upErr, fmt.Errorf("compose self replace: list containers of service %q: %w", service, err))
	}
	var replacement string
	for _, c := range listed {
		if c.ID == previous.ID && c.State == container.StateRunning {
			// The up did not touch the daemon's container.
			return upErr
		}
		if c.ID != previous.ID {
			replacement = c.ID
		}
	}

	reason := ""
	switch {
	case upErr != nil:
		reason = upErr.Error()
	case replacement == "":
		reason = "the up left no container for the service"
	default:
		reason = e.verdictOnReplacement(ctx, docker, replacement, since)
	}
	if reason == "" {
		e.logger.Info("compose self replace: Docker reports the new daemon container good", zap.String("service", service), zap.String("container", replacement))
		return nil
	}

	e.logger.Error("compose self replace: the new daemon container is not good, restoring the previous one",
		zap.String("service", service), zap.String("reason", reason))
	if replacement != "" {
		if tail := e.helperLogTail(ctx, replacement); tail != "" {
			e.logger.Error("compose self replace: last output of the new container", zap.String("output", tail))
		}
		if err := docker.ContainerRemove(ctx, replacement, container.RemoveOptions{Force: true}); err != nil && !dockerclient.IsErrNotFound(err) {
			return fmt.Errorf("the new container of service %q is not good (%s) and could not be removed: %w", service, reason, err)
		}
	}
	if err := restoreContainer(ctx, docker, previous); err != nil {
		return fmt.Errorf("the new container of service %q is not good (%s) and the previous one could not be restored: %w", service, reason, err)
	}
	return fmt.Errorf("the new container of service %q is not good (%s); the previous container was restored", service, reason)
}

// verdictOnReplacement returns "" when Docker reports the container good,
// and the reason otherwise. It subscribes to the container's events from
// before the up, so nothing that happened in between is missed, then reads
// the present state once, then waits for the event that decides.
func (e *SDKComposeExecutor) verdictOnReplacement(ctx context.Context, docker *dockerclient.Client, id string, since time.Time) string {
	watch, stop := context.WithCancel(ctx)
	defer stop()
	messages, failures := docker.Events(watch, events.ListOptions{
		Since: strconv.FormatInt(since.Unix(), 10),
		Filters: filters.NewArgs(
			filters.Arg("type", string(events.ContainerEventType)),
			filters.Arg("container", id),
		),
	})
	inspected, err := docker.ContainerInspect(ctx, id)
	if err != nil {
		return fmt.Sprintf("inspect: %v", err)
	}
	state := inspected.State
	switch {
	case state == nil || !state.Running || state.Restarting:
		return "it is not running" + exitDetail(state)
	case inspected.RestartCount > 0:
		return fmt.Sprintf("it has restarted %d times", inspected.RestartCount)
	case state.Health == nil || state.Health.Status == container.Healthy:
		return ""
	case state.Health.Status == container.Unhealthy:
		return "its health check fails"
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err().Error()
		case err := <-failures:
			return fmt.Sprintf("watching it: %v", err)
		case message := <-messages:
			switch message.Action {
			case events.ActionHealthStatusHealthy:
				return ""
			case events.ActionHealthStatusUnhealthy:
				return "its health check fails"
			case events.ActionDie:
				return "it exited with code " + message.Actor.Attributes["exitCode"]
			}
		}
	}
}

func exitDetail(state *container.State) string {
	if state == nil {
		return ""
	}
	detail := fmt.Sprintf(" (exit code %d)", state.ExitCode)
	if state.Error != "" {
		detail += ": " + state.Error
	}
	return detail
}

// restoreContainer brings previous back. Compose removes the old container
// during a recreate, so it is normally created again from what the inspect
// recorded: same name, configuration, host configuration and network
// attachments. If it still exists it is only started.
func restoreContainer(ctx context.Context, docker *dockerclient.Client, previous container.InspectResponse) error {
	if _, err := docker.ContainerInspect(ctx, previous.ID); err == nil {
		return docker.ContainerStart(ctx, previous.ID, container.StartOptions{})
	} else if !dockerclient.IsErrNotFound(err) {
		return err
	}
	config := *previous.Config
	if strings.HasPrefix(previous.ID, config.Hostname) {
		// Docker's default host name is the container ID; let the new
		// container have its own.
		config.Hostname = ""
	}
	var networking *network.NetworkingConfig
	if previous.HostConfig.NetworkMode.IsUserDefined() && previous.NetworkSettings != nil {
		networking = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
		for name, endpoint := range previous.NetworkSettings.Networks {
			var aliases []string
			for _, alias := range endpoint.Aliases {
				if !strings.HasPrefix(previous.ID, alias) {
					aliases = append(aliases, alias)
				}
			}
			networking.EndpointsConfig[name] = &network.EndpointSettings{
				Aliases: aliases, IPAMConfig: endpoint.IPAMConfig, Links: endpoint.Links, DriverOpts: endpoint.DriverOpts,
			}
		}
	}
	created, err := docker.ContainerCreate(ctx, &config, previous.HostConfig, networking, nil, strings.TrimPrefix(previous.Name, "/"))
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if err := docker.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	return nil
}

const (
	previousDaemonLogDir   = "self-deploy"
	previousDaemonLogTail  = "5000"
	previousDaemonLogsKept = 5
)

// keepPreviousDaemonLog writes the end of the daemon container's log to a
// file under the project's .bahia directory before the up removes that
// container, and its log with it: what the daemon did before it was replaced
// is the evidence for anything that went wrong on the way to this deploy. The
// newest few files are kept. A failure here is logged and never stops the up.
// It returns the file, or "" when nothing was kept.
func (e *SDKComposeExecutor) keepPreviousDaemonLog(ctx context.Context, composeDir string, previous container.InspectResponse, now time.Time) string {
	tail := e.containerLogTail(ctx, previous.ID, previousDaemonLogTail)
	if tail == "" {
		return ""
	}
	dir := filepath.Join(composeDir, bahiaMarkerDir, previousDaemonLogDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.logger.Warn("compose self replace: previous daemon log not kept", zap.Error(err))
		return ""
	}
	short := previous.ID
	if len(short) > 12 {
		short = short[:12]
	}
	name := filepath.Join(dir, now.UTC().Format("20060102T150405Z")+"-"+short+".log")
	if err := os.WriteFile(name, []byte(tail+"\n"), 0o600); err != nil {
		e.logger.Warn("compose self replace: previous daemon log not kept", zap.Error(err))
		return ""
	}
	e.logger.Info("compose self replace: kept the end of the previous daemon's log", zap.String("file", name))
	kept, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		return name
	}
	sort.Strings(kept) // the names start with the time
	for len(kept) > previousDaemonLogsKept {
		_ = os.Remove(kept[0])
		kept = kept[1:]
	}
	return name
}

// followPreviousDaemon appends to file whatever the daemon's container logs
// from since on, until that container stops: the tail kept before the up
// cannot hold what the daemon says while it is being stopped, and that is
// where a daemon that will not stop says why. The returned func is called
// once the up is over and returns when the file is complete.
func (e *SDKComposeExecutor) followPreviousDaemon(ctx context.Context, docker *dockerclient.Client, id, file string, since time.Time) (finish func()) {
	if file == "" {
		return func() {}
	}
	following, stop := context.WithCancel(ctx)
	logs, err := docker.ContainerLogs(following, id, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: true, Since: since.Format(time.RFC3339Nano),
	})
	if err != nil {
		stop()
		e.logger.Warn("compose self replace: previous daemon's last output not kept", zap.Error(err))
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = stdcopy.StdCopy(out, out, logs)
			err = errors.Join(err, out.Close())
		}
		if err = errors.Join(err, logs.Close()); err != nil && following.Err() == nil {
			e.logger.Warn("compose self replace: previous daemon's last output not kept whole", zap.Error(err))
		}
	}()
	return func() {
		// Docker ends the stream when the container stops. A container the up
		// left running would be followed for ever, so that one is cut off here.
		if state, err := docker.ContainerInspect(ctx, id); err == nil && state.State != nil && state.State.Running {
			stop()
		}
		<-done
		stop()
	}
}
