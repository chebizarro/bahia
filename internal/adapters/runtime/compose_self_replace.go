package runtime

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/pkg/stdcopy"
	"go.uber.org/zap"
)

// Recreating a Compose service stops its old container before the new one is
// started. When that container is the one this process runs in, the process
// dies at the stop and nothing starts the replacement. The up for the
// daemon's own service therefore runs in a short-lived helper container that
// shares this container's volumes and outlives it. If the daemon is replaced,
// the next daemon finds the unfinished deployment run at start, applies it
// again (nothing is left to change) and records the outcome.

// ComposeUpServiceCommand is the first argument that makes the server binary
// run one Compose service up and exit, instead of starting the daemon.
const ComposeUpServiceCommand = "compose-up-service"

const (
	selfReplaceLabel   = "bahia.self_replace"
	composeProjectKey  = "com.docker.compose.project"
	composeServiceKey  = "com.docker.compose.service"
	selfReplaceLogTail = "40"
)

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

// ownServiceContainer returns this process's container when it is a running
// container of the given Compose service, and nil otherwise.
func (e *SDKComposeExecutor) ownServiceContainer(ctx context.Context, projectName, serviceName string) (*container.InspectResponse, error) {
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
		filters.Arg("label", composeProjectKey+"="+projectName),
		filters.Arg("label", composeServiceKey+"="+serviceName),
	)})
	if err != nil {
		return nil, fmt.Errorf("compose self replace: list service containers: %w", err)
	}
	for _, c := range listed {
		if c.ID != id {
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

// upOwnServiceInHelper runs the service up in a helper container created from
// this container's image and volumes, and waits for it. It returns nil when
// the helper succeeded and this process is still alive, which means the
// service needed no replacement.
func (e *SDKComposeExecutor) upOwnServiceInHelper(ctx context.Context, own *container.InspectResponse, composeDir, fragmentFile, serviceKey, pullPolicy string) error {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return fmt.Errorf("compose self replace: docker client: %w", err)
	}
	project := own.Config.Labels[composeProjectKey]
	name := "bahia-self-replace-" + project + "-" + serviceKey
	// A helper left by a daemon that was replaced mid-wait has done its work.
	if err := docker.ContainerRemove(ctx, name, container.RemoveOptions{Force: true}); err != nil && !strings.Contains(err.Error(), "No such container") {
		return fmt.Errorf("compose self replace: remove previous helper: %w", err)
	}

	args := []string{ComposeUpServiceCommand, "-compose-dir", composeDir, "-fragment", fragmentFile, "-service", serviceKey, "-pull-policy", pullPolicy}
	if host := strings.TrimSpace(e.runtime.dockerHost); host != "" {
		args = append(args, "-docker-host", host)
	}
	created, err := docker.ContainerCreate(ctx,
		&container.Config{
			Image:      own.Image,
			Entrypoint: []string{"bahia-server"},
			Cmd:        args,
			User:       own.Config.User,
			Labels:     map[string]string{selfReplaceLabel: project + "/" + serviceKey},
		},
		&container.HostConfig{VolumesFrom: []string{own.ID}, GroupAdd: own.HostConfig.GroupAdd},
		nil, nil, name)
	if err != nil {
		return fmt.Errorf("compose self replace: create helper: %w", err)
	}
	e.logger.Info("compose fragment apply: replacing own service through a helper container",
		zap.String("service_key", serviceKey), zap.String("helper", name), zap.String("own_container", own.ID))
	if err := docker.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("compose self replace: start helper: %w", err)
	}

	statusCh, errCh := docker.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return fmt.Errorf("compose self replace: wait for helper: %w", err)
	case status := <-statusCh:
		if status.StatusCode != 0 {
			return fmt.Errorf("compose self replace: helper exited %d: %s", status.StatusCode, e.helperLogTail(ctx, created.ID))
		}
	}
	if err := docker.ContainerRemove(ctx, created.ID, container.RemoveOptions{}); err != nil {
		e.logger.Warn("compose self replace: helper not removed", zap.String("helper", name), zap.Error(err))
	}
	return nil
}

func (e *SDKComposeExecutor) helperLogTail(ctx context.Context, id string) string {
	docker, err := e.runtime.getDockerClient()
	if err != nil {
		return ""
	}
	logs, err := docker.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true, Tail: selfReplaceLogTail})
	if err != nil {
		return ""
	}
	defer logs.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	return strings.TrimSpace(out.String())
}

// RunComposeUpService is the helper's side: it parses the arguments after
// ComposeUpServiceCommand and runs that one service up in this process.
func RunComposeUpService(ctx context.Context, args []string, logger *zap.Logger) error {
	flags := flag.NewFlagSet(ComposeUpServiceCommand, flag.ContinueOnError)
	composeDir := flags.String("compose-dir", "", "directory holding the rendered Compose project")
	fragment := flags.String("fragment", "", "service fragment file")
	service := flags.String("service", "", "Compose service to bring up")
	pullPolicy := flags.String("pull-policy", "", "Compose pull policy")
	dockerHost := flags.String("docker-host", "", "Docker endpoint")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *composeDir == "" || *fragment == "" || *service == "" {
		return fmt.Errorf("%s: -compose-dir, -fragment and -service are required", ComposeUpServiceCommand)
	}
	executor := NewSDKComposeExecutor(NewComposeRuntimeWithDockerHost(*composeDir, *dockerHost, logger), logger)
	defer func() { _ = executor.Close() }()
	return executor.upService(ctx, *composeDir, *fragment, *service, *pullPolicy, false)
}
