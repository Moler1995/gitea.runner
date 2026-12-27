// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2020 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !(WITHOUT_DOCKER || !(linux || darwin || windows || netbsd || freebsd))

package container

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/logging"

	"github.com/bmatcuk/doublestar/v4"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/opts"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	specs "github.com/opencontainers/image-spec/specs-go/v1"
)

// NewContainer creates a reference to a container
func NewContainer(input *NewContainerInput) ExecutionsEnvironment {
	// Resolved up front because the image pull runs before the container is created.
	cf := createFlagsFromOptions(input.allOptions())
	if cf.platform != "" {
		input.Platform = cf.platform
	}
	return &containerReference{input: input, pullPolicy: cf.pull}
}

// supportsContainerImagePlatform reports whether the Docker server API version
// is 1.41 and beyond
func supportsContainerImagePlatform(ctx context.Context, cli client.APIClient) (bool, error) {
	ver, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return false, fmt.Errorf("get docker API version: %w", err)
	}
	return versions.GreaterThanOrEqualTo(ver.APIVersion, "1.41"), nil
}

func (cr *containerReference) Create(capAdd, capDrop []string) common.Executor {
	return common.
		NewInfoExecutor("docker create image=%s platform=%s entrypoint=%+q cmd=%+q network=%+q", cr.input.Image, cr.input.Platform, cr.input.Entrypoint, cr.input.Cmd, cr.input.NetworkMode).
		Then(
			common.NewPipelineExecutor(
				cr.connect(),
				cr.find(),
				cr.create(capAdd, capDrop),
			).IfNot(common.Dryrun),
		)
}

func (cr *containerReference) Start(attach bool) common.Executor {
	return common.
		NewInfoExecutor("docker run image=%s platform=%s entrypoint=%+q cmd=%+q network=%+q", cr.input.Image, cr.input.Platform, cr.input.Entrypoint, cr.input.Cmd, cr.input.NetworkMode).
		Then(
			common.NewPipelineExecutor(
				cr.connect(),
				cr.find(),
				func(ctx context.Context) error {
					if attach {
						return cr.startAttached(ctx)
					}
					if err := cr.start(ctx); err != nil || cr.input.WorkingDir == "" {
						return err
					}
					var wg sync.WaitGroup
					wg.Go(func() { cr.UID = cr.readID(ctx, "-u") })
					cr.GID = cr.readID(ctx, "-g")
					wg.Wait()
					if cr.UID != 0 || cr.GID != 0 {
						_ = cr.Exec([]string{"chown", "-R", fmt.Sprintf("%d:%d", cr.UID, cr.GID), cr.input.WorkingDir}, nil, "0", "")(ctx)
					}
					return nil
				},
			).IfNot(common.Dryrun),
		)
}

func (cr *containerReference) Pull(forcePull bool) common.Executor {
	if cr.pullPolicy == pullPolicyNever {
		return common.NewInfoExecutor("docker pull skipped image=%s, --pull=never in the options", cr.input.Image)
	}
	forcePull = forcePull || cr.pullPolicy == pullPolicyAlways

	return common.
		NewInfoExecutor("docker pull image=%s platform=%s username=%s forcePull=%t", cr.input.Image, cr.input.Platform, cr.input.Username, forcePull).
		Then(
			NewDockerPullExecutor(NewDockerPullExecutorInput{
				Image:     cr.input.Image,
				ForcePull: forcePull,
				Platform:  cr.input.Platform,
				Username:  cr.input.Username,
				Password:  cr.input.Password,
			}),
		)
}

func (cr *containerReference) Copy(destPath string, files ...*FileEntry) common.Executor {
	return common.NewPipelineExecutor(
		cr.connect(),
		cr.find(),
		cr.copyContent(destPath, files...),
	).IfNot(common.Dryrun)
}

func (cr *containerReference) CopyDir(destPath, srcPath string, useGitIgnore, skipGitDir bool) common.Executor {
	return common.NewPipelineExecutor(
		common.NewInfoExecutor("docker cp src=%s dst=%s", srcPath, destPath),
		cr.connect(),
		cr.find(),
		cr.copyDir(destPath, srcPath, useGitIgnore, skipGitDir),
		func(ctx context.Context) error {
			// If this fails, then folders have wrong permissions on non root container
			if cr.UID != 0 || cr.GID != 0 {
				_ = cr.Exec([]string{"chown", "-R", fmt.Sprintf("%d:%d", cr.UID, cr.GID), destPath}, nil, "0", "")(ctx)
			}
			return nil
		},
	).IfNot(common.Dryrun)
}

// SeedVolume writes volume unless it already holds marker, so a seeded volume is never rewritten under running jobs, and prunes old volumes named prefix*.
func (cr *containerReference) SeedVolume(volume, prefix, marker string, write func(io.Writer) error) common.Executor {
	return cr.connect().Then(func(ctx context.Context) (err error) {
		platform, err := cr.containerPlatform(ctx)
		if err != nil {
			return err
		}

		const seedPath = "/gitea-runner-volume-seed"
		created, err := cr.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Platform: platform,
			Config:   &container.Config{Image: cr.input.Image, Cmd: []string{"true"}},
			HostConfig: &container.HostConfig{
				NetworkMode: "none",
				Mounts: []mount.Mount{{
					Type:          mount.TypeVolume,
					Source:        volume,
					Target:        seedPath,
					VolumeOptions: &mount.VolumeOptions{NoCopy: true},
				}},
			},
		})
		if err != nil {
			return fmt.Errorf("failed to create volume seed container: %w", err)
		}
		helper := &containerReference{cli: cr.cli, id: created.ID}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			err = errors.Join(err, helper.remove()(cleanupCtx))
		}()
		if _, err := cr.cli.ContainerStatPath(ctx, helper.id, client.ContainerStatPathOptions{Path: seedPath + "/" + marker}); err == nil {
			return nil
		}
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() { writer.CloseWithError(write(writer)) }()
		if err := helper.upload(ctx, seedPath, reader); err != nil {
			return err
		}
		pruneSeedVolumes(ctx, cr.cli, volume, prefix, time.Now().Add(-7*24*time.Hour))
		return nil
	}).IfNot(common.Dryrun)
}

func (cr *containerReference) GetContainerArchive(ctx context.Context, srcPath string) (io.ReadCloser, error) {
	if common.Dryrun(ctx) {
		return nil, errors.New("DRYRUN is not supported in GetContainerArchive")
	}
	// Direct entry point (no pipeline) — revalidate cr.id ourselves.
	if err := cr.connect()(ctx); err != nil {
		return nil, err
	}
	if err := cr.find()(ctx); err != nil {
		return nil, err
	}
	if cr.id == "" {
		return nil, cr.missingContainerError("get archive %s", srcPath)
	}
	result, err := cr.cli.CopyFromContainer(ctx, cr.id, client.CopyFromContainerOptions{SourcePath: srcPath})
	if err != nil {
		return nil, err
	}
	return result.Content, nil
}

// Inspect resolves the container by name when its id is not known yet. One the daemon no
// longer knows is reported as ErrContainerNotFound.
func (cr *containerReference) Inspect(ctx context.Context) (*Info, error) {
	if common.Dryrun(ctx) {
		return &Info{Health: HealthNone, Ports: map[string]string{}}, nil
	}
	if err := cr.connect()(ctx); err != nil {
		return nil, err
	}
	if cr.id == "" { // a known id is trusted, find() would spend a call validating it
		if err := cr.find()(ctx); err != nil {
			return nil, err
		}
	}
	if cr.id == "" {
		return nil, cr.missingContainerError("inspect it")
	}

	result, err := cr.cli.ContainerInspect(ctx, cr.id, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil, cr.missingContainerError("inspect it")
	} else if err != nil {
		return nil, err
	}
	if cr.containerEnvID != cr.id && result.Container.Config != nil {
		cr.containerEnv, cr.containerEnvID = opts.ConvertKVStringsToMap(result.Container.Config.Env), cr.id
	}
	return containerInfoFromInspect(result.Container), nil
}

// DumpLogs copies the container's log so far to its output writers.
func (cr *containerReference) DumpLogs(ctx context.Context) error {
	if common.Dryrun(ctx) {
		return nil
	}
	if err := cr.connect()(ctx); err != nil {
		return err
	}
	if cr.id == "" {
		return cr.missingContainerError("read its logs")
	}
	tty, err := cr.containerTTY(ctx)
	if err != nil {
		return err
	}

	logs, err := cr.cli.ContainerLogs(ctx, cr.id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return err
	}
	defer logs.Close()
	return cr.copyOutput(logs, tty)
}

func (cr *containerReference) containerTTY(ctx context.Context) (bool, error) {
	inspect, err := cr.cli.ContainerInspect(ctx, cr.id, client.ContainerInspectOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to inspect container: %w", err)
	}
	return inspect.Container.Config != nil && inspect.Container.Config.Tty, nil
}

// copyOutput writes a container stream to the writers the container was created with,
// demultiplexing it unless the container has a TTY, which sends a single raw stream.
func (cr *containerReference) copyOutput(stream io.Reader, tty bool) error {
	outWriter := cr.input.Stdout
	if outWriter == nil {
		outWriter = os.Stdout
	}
	errWriter := cr.input.Stderr
	if errWriter == nil {
		errWriter = os.Stderr
	}

	var err error
	if !tty || os.Getenv("NORAW") != "" {
		_, err = stdcopy.StdCopy(outWriter, errWriter, stream)
	} else {
		_, err = io.Copy(outWriter, stream)
	}
	// Flush any buffered, not-yet-newline-terminated trailing line so the final line of
	// the output is not lost when it is not newline-terminated.
	common.FlushWriter(outWriter)
	common.FlushWriter(errWriter)
	return err
}

func containerInfoFromInspect(inspect container.InspectResponse) *Info {
	info := &Info{
		ID:     inspect.ID,
		Health: HealthNone,
		Ports:  map[string]string{}, // an empty map, never null, in the expression context
		Mounts: make(map[string]string, len(inspect.Mounts)),
	}
	for _, mountPoint := range inspect.Mounts {
		info.Mounts[mountPoint.Destination] = mountPoint.Source
	}
	if hostConfig := inspect.HostConfig; hostConfig != nil { // Mounts omits --tmpfs targets and subpaths
		for target := range hostConfig.Tmpfs {
			info.Mounts[path.Clean(target)] = ""
		}
		for _, spec := range hostConfig.Mounts {
			subpath := ""
			if spec.VolumeOptions != nil {
				subpath = spec.VolumeOptions.Subpath
			} else if spec.ImageOptions != nil {
				subpath = spec.ImageOptions.Subpath
			}
			if target := path.Clean(spec.Target); subpath != "" && info.Mounts[target] != "" {
				info.Mounts[target] = path.Join(info.Mounts[target], subpath)
			}
		}
	}
	for _, target := range []string{"/etc/hosts", "/etc/hostname", "/etc/resolv.conf"} { // specific to the job's network namespace
		if _, mounted := info.Mounts[target]; !mounted {
			info.Mounts[target] = ""
		}
	}

	if state := inspect.State; state != nil {
		info.State = string(state.Status)
		info.ExitCode = state.ExitCode
		if health := state.Health; health != nil {
			info.Health = string(health.Status)
			if len(health.Log) > 0 {
				info.HealthOutput = strings.TrimSpace(health.Log[len(health.Log)-1].Output)
			}
		}
	}

	if settings := inspect.NetworkSettings; settings != nil {
		for port, bindings := range settings.Ports {
			for _, binding := range bindings { // the last binding wins, a port maps to one host port
				if binding.HostPort != "" {
					info.Ports[port.Port()] = binding.HostPort
				}
			}
		}
	}

	return info
}

func (cr *containerReference) UpdateFromEnv(srcPath string, env *map[string]string) common.Executor {
	return parseEnvFile(cr, srcPath, env, false).IfNot(common.Dryrun)
}

func (cr *containerReference) UpdateFromImageEnv(env *map[string]string) common.Executor {
	envMap := *env
	return common.Executor(func(ctx context.Context) error {
		if cr.containerEnvID != cr.id {
			if _, err := cr.Inspect(ctx); err != nil {
				common.Logger(ctx).Error(err)
				return fmt.Errorf("inspect container: %w", err)
			}
		}
		for key, value := range cr.containerEnv {
			if envMap[key] == "" {
				envMap[key] = value
			} else if key == "PATH" {
				envMap[key] += ":" + value
			}
		}
		return nil
	}).IfNot(common.Dryrun)
}

func (cr *containerReference) Exec(command []string, env map[string]string, user, workdir string) common.Executor {
	run := common.NewPipelineExecutor(
		common.NewInfoExecutor("docker exec cmd=[%s] user=%s workdir=%s", strings.Join(command, " "), user, workdir),
		cr.connect(),
		cr.find(),
		cr.exec(command, env, user, workdir),
	)
	return common.Executor(func(ctx context.Context) error {
		err := run(ctx)
		return cmp.Or(context.Cause(ctx), err)
	}).IfNot(common.Dryrun)
}

func (cr *containerReference) Remove() common.Executor {
	return common.NewPipelineExecutor(
		cr.connect(),
		cr.find(),
	).Finally(
		cr.remove(),
	).IfNot(common.Dryrun)
}

func (cr *containerReference) ReplaceLogWriter(stdout, stderr io.Writer) (io.Writer, io.Writer) {
	out := cr.input.Stdout
	err := cr.input.Stderr

	cr.input.Stdout = stdout
	cr.input.Stderr = stderr

	return out, err
}

type containerReference struct {
	cli            client.APIClient
	id             string
	input          *NewContainerInput
	pullPolicy     string
	daemonOS       string
	UID            int
	GID            int
	containerEnv   map[string]string // fixed at creation, cached by inspect for containerEnvID
	containerEnvID string
	LinuxContainerEnvironmentExtensions
}

func GetDockerClient(ctx context.Context) (client.APIClient, error) {
	cli, _, err := newDockerClient(ctx)
	return cli, err
}

func newDockerClient(ctx context.Context) (cli client.APIClient, daemonOS string, err error) {
	dockerHost := os.Getenv("DOCKER_HOST")

	if strings.HasPrefix(dockerHost, "ssh://") {
		var args []string
		if args, err = sshArgs(dockerHost); err != nil {
			return nil, "", err
		}
		cli, err = client.New(
			client.WithHost("http://docker.example.com"), // the dialer below ignores the address
			client.WithDialContext(func(context.Context, string, string) (net.Conn, error) { return dialCommand("ssh", args...) }),
		)
	} else {
		cli, err = client.New(client.FromEnv)
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to connect to docker daemon: %w", err)
	}
	// Best-effort API version negotiation, matching the old client.NegotiateAPIVersion
	// behaviour. Ping failures here are non-fatal: the connection is exercised again on
	// the first real call, and the client falls back to the daemon's default API version.
	ping, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		common.Logger(ctx).Warnf("docker daemon ping during version negotiation failed, continuing: %v", err)
	}

	return cli, ping.OSType, nil
}

func GetHostInfo(ctx context.Context) (system.Info, error) {
	cli, err := GetDockerClient(ctx)
	if err != nil {
		return system.Info{}, err
	}
	defer cli.Close()

	result, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return system.Info{}, err
	}

	return result.Info, nil
}

// Arch fetches values from docker info and translates architecture to
// GitHub actions compatible runner.arch values
// https://github.com/github/docs/blob/main/data/reusables/actions/runner-arch-description.md
func RunnerArch(ctx context.Context) string {
	info, err := GetHostInfo(ctx)
	if err != nil {
		return ""
	}

	return goArchToActionArch(info.Architecture)
}

func (cr *containerReference) targetOS(ctx context.Context) string {
	if cr.daemonOS == "" {
		cr.daemonOS = "linux"
		if cr.cli != nil {
			if result, err := cr.cli.Info(ctx, client.InfoOptions{}); err == nil && result.Info.OSType != "" {
				cr.daemonOS = result.Info.OSType
			}
		}
	}
	return cr.daemonOS
}

func (cr *containerReference) markExecutable(ctx context.Context) bool {
	return hostOS == "windows" && cr.targetOS(ctx) == "linux"
}

func (cr *containerReference) connect() common.Executor {
	return func(ctx context.Context) error {
		if cr.cli != nil {
			return nil
		}
		cli, daemonOS, err := newDockerClient(ctx)
		if err != nil {
			return err
		}
		cr.cli, cr.daemonOS = cli, daemonOS
		return nil
	}
}

func (cr *containerReference) Close() common.Executor {
	return func(ctx context.Context) error {
		if cr.cli != nil {
			err := cr.cli.Close()
			cr.cli = nil
			cr.daemonOS = ""
			if err != nil {
				return fmt.Errorf("failed to close client: %w", err)
			}
		}
		return nil
	}
}

// missingContainerError is the shared "container X does not exist" error used by ops that
// need a live cr.id, wrapping ErrContainerNotFound so a caller can tell it from a failing daemon.
func (cr *containerReference) missingContainerError(format string, args ...any) error {
	return fmt.Errorf("container %q %w; cannot "+format, append([]any{cr.input.Name, ErrContainerNotFound}, args...)...)
}

func (cr *containerReference) find() common.Executor {
	return func(ctx context.Context) error {
		if cr.id != "" {
			// Validate cached id; clear only on definitive NotFound so a
			// transient daemon error doesn't abort cleanup pipelines.
			_, err := cr.cli.ContainerInspect(ctx, cr.id, client.ContainerInspectOptions{})
			if !cerrdefs.IsNotFound(err) {
				return nil
			}
			cr.id = ""
		}
		result, err := cr.cli.ContainerInspect(ctx, cr.input.Name, client.ContainerInspectOptions{})
		if err == nil && result.Container.Name == "/"+cr.input.Name {
			cr.id = result.Container.ID
			return nil
		} else if cerrdefs.IsNotFound(err) {
			return nil
		}
		containers, err := cr.cli.ContainerList(ctx, client.ContainerListOptions{All: true}) // inspect also matches ids, and podman fails it with a 500 for a container removed mid-request
		if err != nil {
			return fmt.Errorf("failed to list containers: %w", err)
		}
		for _, candidate := range containers.Items {
			if slices.Contains(candidate.Names, "/"+cr.input.Name) {
				cr.id = candidate.ID
				break
			}
		}
		return nil
	}
}

func (cr *containerReference) remove() common.Executor {
	return func(ctx context.Context) error {
		idOrName := cr.id
		if idOrName == "" && cr.input != nil {
			idOrName = cr.input.Name
		}
		if idOrName == "" || cr.cli == nil {
			return nil
		}

		logger := common.Logger(ctx)
		// Kill first so removal never waits out a daemon's stop timeout: Docker kills outright
		// on a forced remove, Podman sends SIGTERM and waits. Only worth it for a container
		// this started, and removal can still deal with one it could not kill.
		if cr.id != "" {
			_, err := cr.cli.ContainerKill(ctx, cr.id, client.ContainerKillOptions{Signal: "SIGKILL"})
			if err != nil && !cerrdefs.IsConflict(err) && !cerrdefs.IsNotFound(err) {
				logger.Debugf("Container %s could not be killed: %v", cr.id, err)
			}
		}
		_, err := cr.cli.ContainerRemove(ctx, idOrName, client.ContainerRemoveOptions{
			RemoveVolumes: true,
			Force:         true,
		})
		if cerrdefs.IsConflict(err) {
			err = cr.waitForRemoval(ctx, idOrName)
		}
		if err != nil && !cerrdefs.IsNotFound(err) {
			return fmt.Errorf("failed to remove container %s: %w", idOrName, err)
		}

		logger.Debugf("Removed container: %v", idOrName)
		cr.id = ""
		return nil
	}
}

func (cr *containerReference) waitForRemoval(ctx context.Context, idOrName string) error {
	// per container, against the one minute the post-job executor allows for the whole
	// cleanup, so a job with several services can spend most of that budget here
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	_, err := waitForContainer(cr.cli.ContainerWait(ctx, idOrName, client.ContainerWaitOptions{
		Condition: container.WaitConditionRemoved,
	}))
	return err
}

func waitForContainer(waitResult client.ContainerWaitResult) (int64, error) {
	select {
	case result := <-waitResult.Result:
		if result.Error != nil {
			return 0, errors.New(result.Error.Message)
		}
		return result.StatusCode, nil
	case err := <-waitResult.Error:
		return 0, err
	}
}

// allOptions puts the runner's options first, so a flag both sources set ends up the workflow's.
func (input *NewContainerInput) allOptions() string {
	return strings.TrimSpace(input.RunnerOptions + " " + input.WorkflowOptions)
}

func (cr *containerReference) mergeContainerConfigs(ctx context.Context, config *container.Config, hostConfig *container.HostConfig) error {
	logger := common.Logger(ctx)
	if cr.input.allOptions() == "" {
		return nil
	}

	// parse configuration from CLI container.options
	flags, copts, cf, err := parseContainerOptions(cr.input.RunnerOptions)
	if err != nil {
		return invalidRunnerOptions(err)
	}
	if flags.Changed("user") {
		cr.input.DaemonSocket = "" // a user the runner enforces gets only the groups it names
	}
	runner := *copts
	// For Gitea, checked here because the parse below is what would read those files
	if err := applyWorkflowOptions(flags, &runner, cr.input.WorkflowOptions, hostConfig.Privileged, logger); err != nil {
		return err
	}
	if err := cf.validate(); err != nil {
		return err
	}

	if len(copts.netMode.Value()) == 0 {
		if err = copts.netMode.Set(cr.input.NetworkMode); err != nil {
			return fmt.Errorf("cannot parse networkmode=%s. This is an internal error and should not happen: '%w'", cr.input.NetworkMode, err)
		}
	}

	// If the `privileged` config has been disabled, `copts.privileged` need to be forced to false,
	// even if the user specifies `--privileged` in the options string.
	if !hostConfig.Privileged && copts.privileged {
		logger.Warnf("container option %q is not allowed when privileged mode is disabled and will be ignored", "--privileged")
		copts.privileged = false
	}

	serverOS := cr.targetOS(ctx)
	copts.memory = cappedLimit(copts.memory, runner.memory)
	swapCeiling := runner.memorySwap
	if swapCeiling == 0 && copts.memorySwap != 0 {
		swapCeiling = 2 * opts.MemSwapBytes(runner.memory) // docker's default when only memory is limited
	}
	copts.memorySwap = cappedLimit(copts.memorySwap, swapCeiling)
	copts.pidsLimit = cappedLimit(copts.pidsLimit, runner.pidsLimit)
	copts.cpus = cappedLimit(copts.cpus, runner.cpus)
	containerConfig, err := parse(flags, copts, serverOS)
	if err != nil {
		return fmt.Errorf("cannot process container options: %w", err)
	}
	// workflow aliases join the runner's own, deduped so a re-create cannot grow the input
	for _, endpoint := range containerConfig.NetworkingConfig.EndpointsConfig {
		cr.input.NetworkAliases = common.AppendUnique(cr.input.NetworkAliases, endpoint.Aliases)
	}

	// For Gitea, forcing --privileged off is not enough, other options reach the host too
	if !hostConfig.Privileged && cr.input.WorkflowOptions != "" {
		trusted, err := cr.input.parseOptionsHostConfig(serverOS)
		if err != nil {
			return invalidRunnerOptions(err)
		}
		sanitizeOptionsHostConfig(logger, containerConfig.HostConfig, trusted)
	}

	overlay(reflect.ValueOf(config).Elem(), reflect.ValueOf(containerConfig.Config).Elem(), true)

	cr.sanitizeConfig(ctx, containerConfig.HostConfig) // a dropped volume must not displace the runner's own
	overlayVolumes(hostConfig, containerConfig.HostConfig)
	binds := hostConfig.Binds
	mounts := hostConfig.Mounts
	networkMode := hostConfig.NetworkMode
	containerConfig.HostConfig.CapDrop = common.AppendUnique(containerConfig.HostConfig.CapDrop, hostConfig.CapDrop)
	overlay(reflect.ValueOf(hostConfig).Elem(), reflect.ValueOf(containerConfig.HostConfig).Elem(), false)
	hostConfig.Binds = binds
	hostConfig.Mounts = mounts
	if containerConfig.HostConfig.MaskedPaths != nil {
		hostConfig.MaskedPaths = containerConfig.HostConfig.MaskedPaths
	}
	if containerConfig.HostConfig.ReadonlyPaths != nil {
		hostConfig.ReadonlyPaths = containerConfig.HostConfig.ReadonlyPaths
	}
	if cf.name != "" {
		logger.Warn("--name in the options will be ignored.")
	}
	// the runner's own network mode was put into copts above, so ask the flags instead
	if flags.Changed("network") || flags.Changed("net") {
		logger.Warn("--network and --net in the options will be ignored.")
	}
	if len(cr.input.Entrypoint) != 0 && flags.Changed("entrypoint") {
		logger.Warn("--entrypoint in the options will be ignored.")
	}
	hostConfig.NetworkMode = networkMode
	return nil
}

func (cr *containerReference) create(capAdd, capDrop []string) common.Executor {
	return func(ctx context.Context) error {
		if cr.id != "" {
			return nil
		}
		logger := common.Logger(ctx)
		input := cr.input
		exposedPorts, err := convertPortSet(input.ExposedPorts)
		if err != nil {
			return err
		}
		portBindings, err := convertPortMap(input.PortBindings)
		if err != nil {
			return err
		}

		config := &container.Config{
			Image:        input.Image,
			WorkingDir:   input.WorkingDir,
			Env:          input.Env,
			ExposedPorts: exposedPorts,
			Tty:          input.AllocatePTY,
		}

		if len(input.Cmd) != 0 {
			config.Cmd = input.Cmd
		}

		mounts := make([]mount.Mount, 0)
		for mountTarget, mountSource := range input.Mounts {
			mounts = append(mounts, mount.Mount{
				Type:   mount.TypeVolume,
				Source: mountSource,
				Target: mountTarget,
			})
		}

		platform, err := cr.containerPlatform(ctx)
		if err != nil {
			return err
		}

		cr.runnerOS = goOsToActionOs(cr.inspectImageOS(ctx, platform))
		if index := slices.Index(config.Env, "RUNNER_OS=Linux"); index >= 0 {
			config.Env[index] = "RUNNER_OS=" + cr.runnerOS
		}

		hostConfig := &container.HostConfig{
			CapAdd:       capAdd,
			CapDrop:      capDrop,
			Binds:        input.Binds,
			Mounts:       mounts,
			NetworkMode:  container.NetworkMode(input.NetworkMode),
			Privileged:   input.Privileged,
			UsernsMode:   container.UsernsMode(input.UsernsMode),
			PortBindings: portBindings,
			AutoRemove:   input.AutoRemove,
		}

		if err := cr.mergeContainerConfigs(ctx, config, hostConfig); err != nil {
			return err
		}
		hostConfig.GroupAdd = append(hostConfig.GroupAdd, socketGroup(input.DaemonSocket)...)

		if len(input.Entrypoint) != 0 {
			config.Entrypoint = input.Entrypoint
		}

		// For Gitea
		cr.sanitizeConfig(ctx, hostConfig)

		var networkingConfig *network.NetworkingConfig
		if isUserDefinedNetwork(hostConfig.NetworkMode) && len(input.NetworkAliases) > 0 {
			networkingConfig = &network.NetworkingConfig{
				EndpointsConfig: map[string]*network.EndpointSettings{
					input.NetworkMode: {Aliases: input.NetworkAliases},
				},
			}
		}

		resp, err := cr.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:           config,
			HostConfig:       hostConfig,
			NetworkingConfig: networkingConfig,
			Platform:         platform,
			Name:             input.Name,
		})
		if err != nil {
			return fmt.Errorf("failed to create container: '%w'", err)
		}

		logger.Debugf("Created container name=%s id=%v from image %v (platform: %s)", input.Name, resp.ID, input.Image, input.Platform)
		logger.Debugf("ENV ==> %v", input.Env)

		cr.id = resp.ID
		return nil
	}
}

func (cr *containerReference) inspectImageOS(ctx context.Context, platform *specs.Platform) string {
	if cr.targetOS(ctx) == "linux" { // its containers run on Linux whatever the image says
		return "linux"
	}
	if platform != nil {
		return platform.OS
	}
	image, err := cr.cli.ImageInspect(ctx, cr.input.Image)
	if err != nil {
		common.Logger(ctx).Debugf("failed to inspect image %s for its OS: %v", cr.input.Image, err)
	}
	return cmp.Or(image.Os, "linux")
}

func (cr *containerReference) containerPlatform(ctx context.Context) (*specs.Platform, error) {
	platform := cr.input.Platform
	if platform != "" {
		// Dropping the platform silently would build for the host arch.
		supported, err := supportsContainerImagePlatform(ctx, cr.cli)
		if err != nil {
			return nil, err
		}
		if !supported {
			platform = ""
		}
	}
	return parsePlatform(platform)
}

func (cr *containerReference) exec(cmd []string, env map[string]string, user, workdir string) common.Executor {
	return func(ctx context.Context) error {
		if cr.id == "" {
			return cr.missingContainerError("exec %v", cmd)
		}
		logger := common.Logger(ctx)
		// Fix slashes when running on Windows
		if runtime.GOOS == "windows" {
			var newCmd []string
			for _, v := range cmd {
				newCmd = append(newCmd, strings.ReplaceAll(v, `\`, `/`))
			}
			cmd = newCmd
		}

		logger.Debugf("Exec command '%s'", cmd)
		isTerminal := cr.input.AllocatePTY
		wd := cr.input.WorkingDir
		if strings.HasPrefix(workdir, "/") {
			wd = workdir
		} else if workdir != "" {
			wd = fmt.Sprintf("%s/%s", cr.input.WorkingDir, workdir)
		}
		logger.Debugf("Working directory '%s'", wd)

		idResp, err := cr.cli.ExecCreate(ctx, cr.id, client.ExecCreateOptions{
			User:         user,
			Cmd:          cmd,
			WorkingDir:   wd,
			Env:          getEnvListFromMap(env),
			TTY:          isTerminal,
			AttachStderr: true,
			AttachStdout: true,
		})
		if err != nil {
			return fmt.Errorf("failed to create exec: %w", err)
		}

		resp, err := cr.cli.ExecAttach(ctx, idResp.ID, client.ExecAttachOptions{
			TTY: isTerminal,
		})
		if err != nil {
			return fmt.Errorf("failed to attach to exec: %w", err)
		}
		defer resp.Close()

		if err := cr.waitForCommand(ctx, resp.HijackedResponse); err != nil {
			return err
		}

		inspectResp, err := cr.cli.ExecInspect(ctx, idResp.ID, client.ExecInspectOptions{})
		if err != nil {
			return fmt.Errorf("failed to inspect exec: %w", err)
		}

		if inspectResp.ExitCode == 0 {
			return nil
		}
		return ExitCodeError(inspectResp.ExitCode)
	}
}

var idOutput = regexp.MustCompile(`\d+\n`)

func (cr *containerReference) readID(ctx context.Context, opt string) int {
	idResp, err := cr.cli.ExecCreate(ctx, cr.id, client.ExecCreateOptions{
		Cmd:          []string{"id", opt},
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0
	}

	resp, err := cr.cli.ExecAttach(ctx, idResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0
	}
	defer resp.Close()
	defer context.AfterFunc(ctx, resp.Close)()

	line, err := resp.Reader.ReadSlice('\n')
	if err != nil {
		return 0
	}
	id, err := strconv.ParseInt(string(bytes.TrimSpace(idOutput.Find(line))), 10, 32)
	if err != nil {
		return 0
	}
	return int(id)
}

func (cr *containerReference) waitForCommand(ctx context.Context, resp client.HijackedResponse) error {
	logger := common.Logger(ctx)

	// Buffered so the copy goroutine never blocks on send if the grace-period
	// drain below times out and no one is left to receive.
	cmdResponse := make(chan error, 1)

	go func() {
		cmdResponse <- cr.copyOutput(resp.Reader, cr.input.AllocatePTY)
	}()

	select {
	case <-ctx.Done():
		drainCtx, cancel := context.WithTimeout(context.Background(), DrainGracePeriod)
		defer cancel()
		defer context.AfterFunc(drainCtx, resp.Close)() // unblocks a CTRL+C write the container never reads
		// send ctrl + c
		_, err := resp.Conn.Write([]byte{3})
		if err != nil {
			logger.Warnf("Failed to send CTRL+C: %+s", err)
		}

		// Give the copy goroutine a brief grace period to drain output already
		// produced by the command before we return, so cancellation does not
		// truncate the tail of the log. The goroutine exits once the hijacked
		// stream is closed by resp.Close() in the caller's defer.
		select {
		case err := <-cmdResponse:
			if err != nil {
				logger.Debugf("Failed to drain command output after cancellation: %v", err)
			}
		case <-drainCtx.Done():
			logger.Warn("Timed out draining command output after cancellation")
		}

		// we return the context canceled error to prevent other steps
		// from executing
		return ctx.Err()
	case err := <-cmdResponse:
		return err
	}
}

func (cr *containerReference) copyDir(dstPath, srcPath string, useGitIgnore, skipGitDir bool) common.Executor {
	dstPath = path.Clean(dstPath)
	return func(ctx context.Context) error {
		if cr.id == "" {
			return cr.missingContainerError("copy directory to %s", dstPath)
		}
		logger := common.Logger(ctx)
		tarFile, err := os.CreateTemp("", "act")
		if err != nil {
			return err
		}
		logger.Debugf("Writing tarball %s from %s", tarFile.Name(), srcPath)
		defer func() {
			if err := tarFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				logger.Error(err)
			}
			if err := os.Remove(tarFile.Name()); err != nil {
				logger.Error(err)
			}
		}()
		extractionRoot := cr.extractionRoot(dstPath)
		if err := writeDirTar(ctx, tarFile, path.Join("/", strings.TrimPrefix(dstPath, extractionRoot)), srcPath, useGitIgnore, skipGitDir, cr.UID, cr.GID, cr.markExecutable(ctx)); err != nil {
			return err
		}

		logger.Debugf("Extracting content from '%s' to '%s'", tarFile.Name(), dstPath)
		if _, err := tarFile.Seek(0, 0); err != nil {
			return fmt.Errorf("failed to seek tar archive: %w", err)
		}
		return cr.upload(ctx, extractionRoot, tarFile)
	}
}

func (cr *containerReference) extractionRoot(dstPath string) string {
	if actPath := cr.GetActPath(); strings.HasPrefix(dstPath+"/", actPath+"/") {
		return actPath // keeps tar entries from crossing the image's /var/run symlink
	}
	return "/"
}

func (cr *containerReference) copyContent(dstPath string, files ...*FileEntry) common.Executor {
	return func(ctx context.Context) error {
		if cr.id == "" {
			return cr.missingContainerError("copy to %s", dstPath)
		}
		var buf bytes.Buffer
		if err := writeFilesTar(ctx, &buf, cr.UID, cr.GID, files...); err != nil {
			return err
		}

		common.Logger(ctx).Debugf("Extracting content to '%s'", dstPath)
		return cr.upload(ctx, dstPath, &buf)
	}
}

func (cr *containerReference) upload(ctx context.Context, dstPath string, content io.Reader) error {
	if _, err := cr.cli.CopyToContainer(ctx, cr.id, client.CopyToContainerOptions{DestinationPath: dstPath, Content: content}); err != nil {
		return fmt.Errorf("failed to copy content to container: %w", err)
	}
	return nil
}

func (cr *containerReference) start(ctx context.Context) error {
	logger := common.Logger(ctx)
	logger.Debugf("Starting container: %v", cr.id)
	if _, err := cr.cli.ContainerStart(ctx, cr.id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("failed to start container: %w", err)
	}
	logger.Debugf("Started container: %v", cr.id)
	return nil
}

func (cr *containerReference) startAttached(ctx context.Context) error {
	tty, err := cr.containerTTY(ctx)
	if err != nil {
		return err
	}
	out, err := cr.cli.ContainerAttach(ctx, cr.id, client.ContainerAttachOptions{
		Stream: true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return fmt.Errorf("failed to attach to container: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	logger := common.Logger(ctx)
	done := make(chan struct{})
	stopClose := context.AfterFunc(ctx, out.Close)
	go func() {
		defer close(done)
		defer out.Close()
		defer stopClose()
		if copyErr := cr.copyOutput(out.Reader, tty); copyErr != nil && ctx.Err() == nil {
			logger.Error(copyErr)
		}
	}()

	condition := container.WaitConditionNextExit
	if cr.input.AutoRemove {
		condition = container.WaitConditionRemoved
	}
	wait := cr.cli.ContainerWait(ctx, cr.id, client.ContainerWaitOptions{Condition: condition})
	if err := cr.start(ctx); err != nil {
		cancel()
		_, _ = waitForContainer(wait) // Moby sends the result on an unbuffered channel
		return err
	}
	statusCode, err := waitForContainer(wait)
	if err != nil {
		return fmt.Errorf("failed to wait for container: %w", err)
	}
	logger.Debugf("Return status: %v", statusCode)

	select {
	case <-done:
	case <-time.After(DrainGracePeriod):
		logger.Warn("Timed out draining container output")
	}
	if statusCode != 0 {
		return ExitCodeError(statusCode)
	}
	return nil
}

// For Gitea
// sanitizeOptionsHostConfig takes back everything a workflow could escape the container with,
// setting each field to trusted, which is what the runner's own options parse to on their own.
// Only for unprivileged mode, since privileged mode grants host access anyway.
func sanitizeOptionsHostConfig(logger *logging.Logger, hostConfig, trusted *container.HostConfig) {
	resetOption(logger, "--pid", &hostConfig.PidMode, trusted.PidMode)
	resetOption(logger, "--ipc", &hostConfig.IpcMode, trusted.IpcMode)
	resetOption(logger, "--uts", &hostConfig.UTSMode, trusted.UTSMode)
	resetOption(logger, "--cgroupns", &hostConfig.CgroupnsMode, trusted.CgroupnsMode)
	resetOption(logger, "--userns", &hostConfig.UsernsMode, trusted.UsernsMode) // --userns=host would undo the remapping the runner asked for
	resetOption(logger, "--cap-add", &hostConfig.CapAdd, trusted.CapAdd)
	resetOption(logger, "--security-opt", &hostConfig.SecurityOpt, trusted.SecurityOpt)
	resetOption(logger, "--device", &hostConfig.Devices, trusted.Devices)
	resetOption(logger, "--device-cgroup-rule", &hostConfig.DeviceCgroupRules, trusted.DeviceCgroupRules)
	resetOption(logger, "--gpus", &hostConfig.DeviceRequests, trusted.DeviceRequests)
	resetOption(logger, "--volumes-from", &hostConfig.VolumesFrom, trusted.VolumesFrom)
	resetOption(logger, "--runtime", &hostConfig.Runtime, trusted.Runtime)
	resetOption(logger, "--cgroup-parent", &hostConfig.CgroupParent, trusted.CgroupParent)
	resetOption(logger, "--sysctl", &hostConfig.Sysctls, trusted.Sysctls)
	resetOption(logger, "--isolation", &hostConfig.Isolation, trusted.Isolation) // windows: process isolation drops the hyper-v boundary
	resetOption(logger, "--volume-driver", &hostConfig.VolumeDriver, trusted.VolumeDriver)
	// systempaths=unconfined lands in these two rather than in SecurityOpt
	resetOption(logger, "--security-opt", &hostConfig.MaskedPaths, trusted.MaskedPaths)
	resetOption(logger, "--security-opt", &hostConfig.ReadonlyPaths, trusted.ReadonlyPaths)
	resetOption(logger, "--log-driver", &hostConfig.LogConfig.Type, trusted.LogConfig.Type) // drivers run in the daemon, egressing from its network
	resetOption(logger, "--log-opt", &hostConfig.LogConfig.Config, trusted.LogConfig.Config)
	resetOption(logger, "--oom-score-adj", &hostConfig.OomScoreAdj, trusted.OomScoreAdj) // -1000 exempts it from the host OOM killer
	resetOption(logger, "--oom-kill-disable", &hostConfig.OomKillDisable, trusted.OomKillDisable)

	// a driver mounts what it likes, e.g. local with device= binds any host path, which
	// valid_volumes never gets to see
	hostConfig.Mounts = slices.DeleteFunc(hostConfig.Mounts, func(mt mount.Mount) bool {
		if mt.VolumeOptions == nil || mt.VolumeOptions.DriverConfig == nil ||
			slices.ContainsFunc(trusted.Mounts, func(t mount.Mount) bool { return reflect.DeepEqual(t, mt) }) {
			return false
		}
		logger.Warnf("volume driver of %q in the workflow is not allowed when privileged mode is disabled and will be ignored", mt.Source)
		return true
	})
}

// resetOption puts a field back to the runner's own value. It compares the values rather than
// the flags, so a field that more than one option feeds cannot slip through.
func resetOption[T any](logger *logging.Logger, option string, field *T, trusted T) {
	if reflect.DeepEqual(*field, trusted) {
		return
	}
	logger.Warnf("container option %q in the workflow is not allowed when privileged mode is disabled and will be ignored", option)
	*field = trusted
}

// parseOptionsHostConfig parses one options string on its own, to see what it alone asks for.
// Even "" goes through the parser, or its empty slices and maps would differ from a real parse.
func (input *NewContainerInput) parseOptionsHostConfig(serverOS string) (*container.HostConfig, error) {
	flags, copts, _, err := parseContainerOptions(input.RunnerOptions)
	if err == nil && len(copts.netMode.Value()) == 0 && input.NetworkMode != "" {
		err = copts.netMode.Set(input.NetworkMode)
	}
	if err != nil {
		return nil, err
	}
	containerConfig, err := parse(flags, copts, serverOS)
	if err != nil {
		return nil, err
	}
	return containerConfig.HostConfig, nil
}

func (cr *containerReference) sanitizeConfig(ctx context.Context, hostConfig *container.HostConfig) {
	logger := common.Logger(ctx)
	matcher := newValidVolumeMatcher(ctx, cr.input.ValidVolumes)

	if len(cr.input.ValidVolumes) > 0 {
		// sanitize binds
		sanitizedBinds := make([]string, 0, len(hostConfig.Binds))
		for _, bind := range hostConfig.Binds {
			parsed, err := ParseVolume(bind)
			if err != nil {
				logger.Warnf("parse volume [%s] error: %v", bind, err)
				continue
			}
			if parsed.Source == "" {
				// anonymous volume
				sanitizedBinds = append(sanitizedBinds, bind)
				continue
			}
			if matcher.isValid(parsed.Source, parsed.Type, parsed.ReadOnly) {
				if matcher.needsNoCopy(parsed.Source, parsed.Type) && !parsed.NoCopy {
					bind += ",nocopy"
				}
				sanitizedBinds = append(sanitizedBinds, bind)
			} else {
				logger.Warnf("[%s] is not a valid volume, will be ignored", parsed.Source)
			}
		}
		hostConfig.Binds = sanitizedBinds
	} else {
		for _, bind := range hostConfig.Binds {
			logger.Warnf("[%s] is not a valid volume, will be ignored", bind)
		}
		hostConfig.Binds = []string{}
	}
	// sanitize mounts
	sanitizedMounts := make([]mount.Mount, 0, len(hostConfig.Mounts))
	for _, mt := range hostConfig.Mounts {
		readOnly := mt.ReadOnly && (mt.BindOptions == nil || !mt.BindOptions.ReadOnlyNonRecursive) // bind-recursive=writable leaves submounts writable
		if matcher.isValid(mt.Source, mt.Type, readOnly) {
			if matcher.needsNoCopy(mt.Source, mt.Type) {
				mt.VolumeOptions = cmp.Or(mt.VolumeOptions, &mount.VolumeOptions{})
				mt.VolumeOptions.NoCopy = true
			}
			sanitizedMounts = append(sanitizedMounts, mt)
		} else {
			logger.Warnf("[%s] is not a valid volume, will be ignored", mt.Source)
		}
	}
	hostConfig.Mounts = sanitizedMounts
}

func SanitizeBinds(ctx context.Context, validVolumes, binds []string) []string {
	cr := &containerReference{input: &NewContainerInput{ValidVolumes: validVolumes}}
	hostConfig := &container.HostConfig{Binds: binds}
	cr.sanitizeConfig(ctx, hostConfig)
	return hostConfig.Binds
}

func overlay(dst, src reflect.Value, appendSlices bool) {
	switch dst.Kind() {
	case reflect.Struct:
		opaque := true
		for i := range dst.NumField() {
			if dst.Type().Field(i).IsExported() {
				opaque = false
				overlay(dst.Field(i), src.Field(i), appendSlices)
			}
		}
		if opaque {
			dst.Set(src)
		}
	case reflect.Map:
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.MakeMap(dst.Type()))
		}
		for key, value := range src.Seq2() {
			dst.SetMapIndex(key, value)
		}
	case reflect.Slice:
		if appendSlices {
			dst.Set(reflect.AppendSlice(dst, src))
		} else if src.Len() > 0 {
			dst.Set(src)
		}
	case reflect.Pointer:
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(src)
			return
		}
		overlay(dst.Elem(), src.Elem(), appendSlices)
	case reflect.Array:
		dst.Set(src)
	default:
		if !src.IsZero() {
			dst.Set(src)
		}
	}
}

// bindTarget returns the container path a bind mounts onto, empty if it cannot be parsed.
func bindTarget(bind string) string {
	parsed, err := ParseVolume(bind)
	if err != nil {
		return ""
	}
	return parsed.Target
}

// overlayVolumes appends src's volumes to dst, dropping the dst ones they mount over. Docker
// rejects two mounts on one target, so the volumes declared last have to win.
func overlayVolumes(dst, src *container.HostConfig) {
	claimed := map[string]bool{}
	for _, bind := range src.Binds {
		if target := bindTarget(bind); target != "" {
			claimed[target] = true
		}
	}
	for _, mt := range src.Mounts {
		claimed[mt.Target] = true
	}

	dst.Binds = append(slices.DeleteFunc(slices.Clone(dst.Binds),
		func(bind string) bool { return claimed[bindTarget(bind)] }), src.Binds...)
	dst.Mounts = append(slices.DeleteFunc(slices.Clone(dst.Mounts),
		func(mt mount.Mount) bool { return claimed[mt.Target] }), src.Mounts...)
}

type validVolumeMatcher struct {
	allowAll         bool
	allowAllReadOnly bool
	named            []validVolumeRule
	host             []validVolumeRule
}

type validVolumeRule struct {
	pattern  string
	readOnly bool
}

func newValidVolumeMatcher(ctx context.Context, validVolumes []string) validVolumeMatcher {
	logger := common.Logger(ctx)
	ret := validVolumeMatcher{
		named: make([]validVolumeRule, 0, len(validVolumes)),
		host:  make([]validVolumeRule, 0, len(validVolumes)),
	}

	for _, v := range validVolumes {
		v, readOnly := strings.CutSuffix(v, ":ro")
		if v == "**" {
			if readOnly {
				ret.allowAllReadOnly = true
			} else {
				ret.allowAll = true
			}
			continue
		}
		if !isHostVolumePattern(v) {
			if doublestar.ValidatePattern(v) {
				ret.named = append(ret.named, validVolumeRule{pattern: v, readOnly: readOnly})
			} else {
				logger.Errorf("invalid volume pattern %s", v)
			}
			continue
		}
		normalized, err := normalizeHostVolumePath(v)
		if err != nil {
			logger.Errorf("normalize volume pattern %s error: %v", v, err)
			continue
		}
		if doublestar.ValidatePathPattern(normalized) {
			ret.host = append(ret.host, validVolumeRule{pattern: normalized, readOnly: readOnly})
		} else {
			logger.Errorf("invalid volume pattern %s", normalized)
		}
	}

	return ret
}

func (m validVolumeMatcher) isValid(source string, sourceType mount.Type, readOnly bool) bool {
	if m.allowAll || (m.allowAllReadOnly && readOnly) {
		return true
	}
	if sourceType == mount.TypeTmpfs && source == "" { // backed by memory, exposes nothing from the host, same as --tmpfs
		return true
	}
	rules, match := m.named, doublestar.MatchUnvalidated
	if isHostVolumeSource(source, sourceType) {
		normalized, err := normalizeHostVolumePath(source)
		if err != nil {
			return false
		}
		rules, match, source = m.host, doublestar.PathMatchUnvalidated, normalized
	}
	for _, rule := range rules {
		if (readOnly || !rule.readOnly) && match(rule.pattern, source) {
			return true
		}
	}
	return false
}

// needsNoCopy reports a volume only `:ro` rules allow, as dockerd fills an empty volume from the image even when mounted read-only.
func (m validVolumeMatcher) needsNoCopy(source string, sourceType mount.Type) bool {
	return sourceType == mount.TypeVolume && !m.isValid(source, sourceType, false)
}

func isHostVolumePattern(pattern string) bool {
	return filepath.IsAbs(pattern) ||
		strings.HasPrefix(pattern, "."+string(filepath.Separator)) ||
		strings.HasPrefix(pattern, ".."+string(filepath.Separator)) ||
		strings.Contains(pattern, "/") ||
		strings.Contains(pattern, `\`)
}

func isHostVolumeSource(source string, sourceType mount.Type) bool {
	if sourceType == mount.TypeBind {
		return true
	}
	if sourceType == mount.TypeVolume {
		return false
	}
	return isHostVolumePattern(source)
}

func normalizeHostVolumePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return evalSymlinksExistingPrefix(abs)
}

func evalSymlinksExistingPrefix(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	current := path
	var missing []string
	for {
		_, err := os.Lstat(current)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for _, name := range slices.Backward(missing) {
				resolved = filepath.Join(resolved, name)
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(path), nil
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}
