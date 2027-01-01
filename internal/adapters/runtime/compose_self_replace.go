package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/openagentsinc/bahia/internal/domain"
	"go.uber.org/zap"
)

// Recreating a Compose service stops its old container before the new one is
// started. When that container is the one this process runs in, the process
// dies at the stop and nothing starts the replacement. The up for the
// daemon's own service therefore runs in a short-lived helper container that
// shares this container's volumes and outlives it. That holds for a
// single-service up and for a whole-project up alike. If the daemon is replaced,
// the next daemon finds the unfinished deployment run at start, sees that it
// is itself the desired container, and records the outcome without another up.

// ComposeUpCommand is the first argument that makes the server binary run
// one Compose up and exit, instead of starting the daemon.
const ComposeUpCommand = "compose-up"

const (
	selfReplaceLabel   = "bahia.self_replace"
	composeProjectKey  = "com.docker.compose.project"
	composeServiceKey  = "com.docker.compose.service"
	selfReplaceLogTail = "40"
	desiredHashLabel   = "bahia.desired_hash"
)

// ErrSelfDeployNotResumed ends a deployment run that was found unfinished at
// start and would replace the daemon that found it. A daemon never replaces
// itself from a recovered run. If the swap had worked, this daemon would
// already be the desired container. It is not, so either the swap failed or
// an operator put this daemon here on purpose, and replacing it again at every
// start would undo that with no way to stop it. The run fails; the next build
// deploys normally.
var ErrSelfDeployNotResumed = errors.New("the interrupted deployment would replace the running daemon and is not resumed at start; deploy again")

var mountinfoContainerID = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)

// ownContainerID returns the ID of the container this process runs in, read
// from the files Docker mounts into every container, or "" outside one.
func ownContainerID() string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	if match := mountinfoContainerID.FindSubmatch(data); match != nil {
		return string(match[1])
	}
	return ""
}

// ownContainerIn returns this process's container when it is a running
// container of one of the project's services, and nil otherwise.
func (e *SDKComposeExecutor) ownContainerIn(ctx context.Context, project *types.Project) (*container.InspectResponse, error) {
	self := ownContainerID
	if e.ownContainerID != nil {
		self = e.ownContainerID
	}
	id := self()
	if id == "" {
		return nil, nil
	}
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return nil, fmt.Errorf("compose self replace: docker client: %w", err)
	}
	listed, err := docker.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(
		filters.Arg("label", composeProjectKey+"="+project.Name),
	)})
	if err != nil {
		return nil, fmt.Errorf("compose self replace: list project containers: %w", err)
	}
	for _, c := range listed {
		if _, selected := project.Services[c.Labels[composeServiceKey]]; c.ID != id || !selected {
			continue
		}
		inspected, err := docker.ContainerInspect(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("compose self replace: inspect own container: %w", err)
		}
		return &inspected, nil
	}
	return nil, nil
}

// upThroughHelper handles an up whose project includes this process's own
// container: it pulls the images here, where the registry credentials are,
// and runs the up itself in a helper container created from this container's
// image and volumes. handled is false when the project does not include this
// process, and the caller then does the up in-process. A nil error with
// handled true means the helper succeeded and this process is still alive:
// nothing of its own needed replacing.
//
// The helper gets the apply itself, rendered project and secrets included, on
// its standard input: nothing is written to disk for it to read.
func (e *SDKComposeExecutor) upThroughHelper(ctx context.Context, svc api.Compose, project *types.Project, in composeApply) (handled bool, err error) {
	own, err := e.ownContainerIn(ctx, project)
	if err != nil || own == nil {
		return err != nil, err
	}
	desired := project.Services[own.Config.Labels[composeServiceKey]].Labels[desiredHashLabel]
	if desired != "" && own.Config.Labels[desiredHashLabel] == desired {
		// This daemon is already the container the up asks for: it is the
		// result of the swap, and there is nothing to replace.
		e.logger.Info("compose apply: this daemon already runs the desired definition", zap.String("project", project.Name))
		return true, nil
	}
	if domain.IsRecoveredDeploymentRun(ctx) {
		return true, e.notResumed(ctx, "bahia-self-replace-"+project.Name)
	}
	if in.PullPolicy == "" {
		applyComposePullPolicy(project, "missing")
	}
	if err := svc.Pull(ctx, project, api.PullOptions{Quiet: true}); err != nil {
		return true, fmt.Errorf("compose self replace: pull images: %w", err)
	}

	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return true, fmt.Errorf("compose self replace: docker client: %w", err)
	}
	// From here on this process is about to be stopped. Wait for the applies
	// it is running for other services, and start no new one.
	defer composeApplies.replaceSelf()()
	name := "bahia-self-replace-" + project.Name
	if err := e.clearPreviousHelper(ctx, name); err != nil {
		return true, err
	}
	// The helper finds every image present, so it never needs credentials.
	in.PullPolicy = "missing"
	order, err := json.Marshal(in)
	if err != nil {
		return true, fmt.Errorf("compose self replace: encode the apply for the helper: %w", err)
	}
	args := []string{ComposeUpCommand, "-own-container", own.ID}
	if host := strings.TrimSpace(e.runtime.dockerHost); host != "" {
		args = append(args, "-docker-host", host)
	}
	created, err := docker.ContainerCreate(ctx,
		&container.Config{
			Image:       own.Image,
			Entrypoint:  []string{"bahia-server"},
			Cmd:         args,
			User:        own.Config.User,
			Labels:      map[string]string{selfReplaceLabel: project.Name},
			OpenStdin:   true,
			StdinOnce:   true,
			AttachStdin: true,
		},
		&container.HostConfig{VolumesFrom: []string{own.ID}, GroupAdd: own.HostConfig.GroupAdd},
		nil, nil, name)
	if err != nil {
		return true, fmt.Errorf("compose self replace: create helper: %w", err)
	}
	stdin, err := docker.ContainerAttach(ctx, created.ID, container.AttachOptions{Stream: true, Stdin: true})
	if err != nil {
		// Nothing was started and this daemon is untouched; leave no helper behind.
		return true, errors.Join(fmt.Errorf("compose self replace: attach to helper: %w", err),
			docker.ContainerRemove(ctx, created.ID, container.RemoveOptions{Force: true}))
	}
	defer stdin.Close()
	e.logger.Info("compose apply: project includes this daemon, running up in a helper container",
		zap.String("project", project.Name), zap.String("helper", name), zap.String("own_container", own.ID))
	if err := docker.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return true, fmt.Errorf("compose self replace: start helper: %w", err)
	}
	if _, err := stdin.Conn.Write(order); err != nil {
		return true, fmt.Errorf("compose self replace: hand the apply to the helper: %w", err)
	}
	if err := stdin.CloseWrite(); err != nil {
		return true, fmt.Errorf("compose self replace: end the helper's input: %w", err)
	}

	statusCh, errCh := docker.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return true, fmt.Errorf("compose self replace: wait for helper: %w", err)
	case status := <-statusCh:
		if status.StatusCode != 0 {
			return true, fmt.Errorf("compose self replace: helper exited %d: %s", status.StatusCode, e.helperLogTail(ctx, created.ID))
		}
	}
	if err := docker.ContainerRemove(ctx, created.ID, container.RemoveOptions{}); err != nil {
		e.logger.Warn("compose self replace: helper not removed", zap.String("helper", name), zap.Error(err))
	}
	return true, nil
}

// notResumed is the refusal of a recovered run, with the reason the last
// helper gave when it failed: that helper is what restored this daemon.
func (e *SDKComposeExecutor) notResumed(ctx context.Context, helper string) error {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return ErrSelfDeployNotResumed
	}
	last, err := docker.ContainerInspect(ctx, helper)
	if err != nil || last.State == nil || last.State.Running || last.State.ExitCode == 0 {
		return ErrSelfDeployNotResumed
	}
	return fmt.Errorf("%w: the last self-deploy failed: %s", ErrSelfDeployNotResumed, e.helperLogTail(ctx, last.ID))
}

// clearPreviousHelper makes the helper's name free. A helper that has exited
// was left by a daemon that was replaced mid-wait, and is removed. A helper
// that is still RUNNING is in the middle of a swap: removing it would leave
// the old container stopped with nothing to start the new one, so this waits
// for it to finish instead.
func (e *SDKComposeExecutor) clearPreviousHelper(ctx context.Context, name string) error {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return fmt.Errorf("compose self replace: docker client: %w", err)
	}
	previous, err := docker.ContainerInspect(ctx, name)
	if dockerclient.IsErrNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("compose self replace: inspect previous helper: %w", err)
	}
	if previous.State != nil && previous.State.Running {
		e.logger.Info("compose apply: a helper is already bringing this project up, waiting for it", zap.String("helper", name))
		statusCh, errCh := docker.ContainerWait(ctx, previous.ID, container.WaitConditionNotRunning)
		select {
		case err := <-errCh:
			return fmt.Errorf("compose self replace: wait for the helper already running: %w", err)
		case <-statusCh:
		}
	}
	if err := docker.ContainerRemove(ctx, previous.ID, container.RemoveOptions{}); err != nil && !dockerclient.IsErrNotFound(err) {
		return fmt.Errorf("compose self replace: remove previous helper: %w", err)
	}
	return nil
}

func (e *SDKComposeExecutor) helperLogTail(ctx context.Context, id string) string {
	return e.containerLogTail(ctx, id, selfReplaceLogTail)
}

// containerLogTail returns the last lines of a container's output, with
// Docker's timestamps, or "" when they cannot be read.
func (e *SDKComposeExecutor) containerLogTail(ctx context.Context, id, lines string) string {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return ""
	}
	logs, err := docker.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Tail: lines})
	if err != nil {
		return ""
	}
	defer logs.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	return strings.TrimSpace(out.String())
}

// RunComposeUp is the helper's side: it reads the apply from input (see
// upThroughHelper) and runs it in this process.
func RunComposeUp(ctx context.Context, args []string, input io.Reader, logger *zap.Logger) error {
	flags := flag.NewFlagSet(ComposeUpCommand, flag.ContinueOnError)
	dockerHost := flags.String("docker-host", "", "Docker endpoint")
	ownContainer := flags.String("own-container", "", "container of the daemon that asked; if the up replaces it and the new one is not good, it is restored")
	if err := flags.Parse(args); err != nil {
		return err
	}
	order, err := io.ReadAll(input)
	if err != nil {
		return fmt.Errorf("%s: read the apply: %w", ComposeUpCommand, err)
	}
	var in composeApply
	if err := json.Unmarshal(order, &in); err != nil {
		return fmt.Errorf("%s: decode the apply: %w", ComposeUpCommand, err)
	}
	if strings.TrimSpace(in.WorkingDir) == "" || len(in.ComposeYAML) == 0 {
		return fmt.Errorf("%s: the apply names no working directory or project", ComposeUpCommand)
	}
	executor := NewSDKComposeExecutor(NewComposeRuntimeWithDockerHost(in.WorkingDir, *dockerHost, logger), logger)
	defer func() { _ = executor.Close() }()
	run := func() error { return executor.applyRendered(ctx, in, false) }
	if *ownContainer == "" {
		return run()
	}
	docker, err := executor.runtime.getDockerClient()
	if err != nil {
		return fmt.Errorf("%s: docker client: %w", ComposeUpCommand, err)
	}
	previous, err := docker.ContainerInspect(ctx, *ownContainer)
	if err != nil {
		return fmt.Errorf("%s: inspect the daemon's container before the up: %w", ComposeUpCommand, err)
	}
	since := time.Now().Add(-time.Second)
	kept := executor.keepPreviousDaemonLog(ctx, in.WorkingDir, previous, time.Now())
	lastOutputKept := executor.followPreviousDaemon(ctx, docker, previous.ID, kept, time.Now())
	upErr := run()
	lastOutputKept()
	return executor.confirmOrRestoreOwn(ctx, previous, since, upErr)
}
