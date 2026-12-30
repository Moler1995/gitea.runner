// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/logging"
	actrunner "gitea.com/gitea/runner/act/runner"
	"gitea.com/gitea/runner/internal/app/poll"
	"gitea.com/gitea/runner/internal/app/run"
	"gitea.com/gitea/runner/internal/pkg/client"
	"gitea.com/gitea/runner/internal/pkg/config"
	"gitea.com/gitea/runner/internal/pkg/envcheck"
	"gitea.com/gitea/runner/internal/pkg/labels"
	"gitea.com/gitea/runner/internal/pkg/metrics"
	"gitea.com/gitea/runner/internal/pkg/report"
	"gitea.com/gitea/runner/internal/pkg/telemetry"
	"gitea.com/gitea/runner/internal/pkg/ver"

	"connectrpc.com/connect/v2"
	runnerv1 "gitea.dev/actionslib/runner/v1"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func runDaemon(ctx context.Context, daemArgs *daemonArgs, configFile *string) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadDefault(*configFile)
		if err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}

		initLogging(cfg)
		logging.Info("Starting runner daemon")

		unlock, err := lockRunnerFile(cfg.Runner.File)
		if err != nil {
			return err
		}
		defer unlock()

		reg, err := config.LoadRegistration(cfg.Runner.File)
		if os.IsNotExist(err) {
			logging.Error("registration file not found, please register the runner first")
			return err
		} else if err != nil {
			return fmt.Errorf("failed to load registration file: %w", err)
		}

		shutdownTelemetry, err := telemetry.Setup(ctx, reg.UUID, reg.Name, metrics.Registry)
		if err != nil {
			logging.WithError(err).Warn("OpenTelemetry export failed to start")
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := shutdownTelemetry(ctx); err != nil {
				logging.WithError(err).Warn("OpenTelemetry export failed to flush")
			}
		}()

		lbls := resolveLabels(daemArgs.Labels, cfg.Runner.Labels, reg.Labels)

		ls := labels.Labels{}
		for _, l := range lbls {
			label, err := labels.Parse(l)
			if err != nil {
				logging.WithError(err).Warnf("ignored invalid label %q", l)
				continue
			}
			ls = append(ls, label)
		}
		if len(ls) == 0 {
			logging.Warn("no labels configured, runner may not be able to pick up jobs")
		}

		// Host jobs can also use Docker
		if dockerSocketPath, err := getDockerSocketPath(cfg.Container.DockerHost); err == nil {
			run.BypassProxyForDockerHost(dockerSocketPath)
		} else {
			logging.Debugf("cannot resolve the docker socket path, so Docker API calls are not exempted from the proxy: %v", err)
		}

		if ls.RequireDocker() || cfg.Container.RequireDocker {
			dockerSocketPath, err := waitForDocker(ctx, cfg.Container.DockerHost, cfg.Container.DockerTimeout)
			if err != nil {
				return err
			}
			os.Setenv("DOCKER_HOST", dockerSocketPath)
			run.WarnIfDaemonHasNoProxy(ctx)
			if cfg.Container.DockerHost == "" {
				cfg.Container.DockerHost = dockerSocketPath
			}
			if scheme, _, ok := strings.Cut(cfg.Container.DockerHost, "://"); ok && !strings.EqualFold(scheme, "npipe") && !strings.EqualFold(scheme, "unix") {
				cfg.Container.DockerHost = "-"
			}
		}

		if !ls.Equal(reg.Labels) {
			reg.Labels = ls.ToStrings()
			if err := config.SaveRegistration(cfg.Runner.File, reg); err != nil {
				return fmt.Errorf("failed to save runner config: %w", err)
			}
			logging.Infof("labels updated to: %v", reg.Labels)
		}

		cli := client.New(
			reg.Address,
			cfg.Runner.TLSConfig(),
			reg.UUID,
			reg.Token,
			config.RequestTimeout,
			cfg.Runner.ExtraHeaders,
		)

		if cfg.Runner.NodeDownload == nil || *cfg.Runner.NodeDownload {
			has := func(scheme string) bool {
				return slices.ContainsFunc(ls, func(label *labels.Label) bool { return label.Schema == scheme })
			}
			actrunner.PrefetchNode(cfg.Host.WorkdirParent, cfg.Runner.NodeVersion, has(labels.SchemeHost), has(labels.SchemeDocker), has(labels.SchemeKubernetes))
		}
		runner := run.NewRunner(cfg, reg, cli)
		defer func() {
			if err := runner.Close(); err != nil {
				logging.Warnf("runner %s: cache server shutdown: %v", reg.Name, err)
			}
		}()

		// declare the labels of the runner before fetching tasks
		var resp *runnerv1.DeclareResponse
		for attempt := 0; ; attempt++ {
			resp, err = runner.Declare(ctx, ls.Names())
			if err == nil || !shouldRetryDeclare(err) || ctx.Err() != nil {
				break
			}
			if attempt == 0 {
				logging.WithError(err).Warn("fail to invoke Declare, retrying until Gitea is reachable")
			} else {
				logging.WithError(err).Debug("fail to invoke Declare, retrying")
			}
			select {
			case <-time.After(declareRetryDelay):
			case <-ctx.Done():
			}
		}
		switch {
		case err != nil && ctx.Err() != nil && !client.IsRegistrationRejected(err):
			return nil
		case err != nil && connect.CodeOf(err) == connect.CodeUnimplemented:
			logging.Errorf("Your Gitea version is too old to support runner declare, please upgrade to v%s or later", ver.MinGiteaVersion)
			return err
		case err != nil:
			logging.WithError(err).Error("fail to invoke Declare")
			if client.IsRegistrationRejected(err) {
				setAsideRegistration(cfg.Runner.File)
			}
			return err
		default:
			logging.Infof("runner: %s, with version: %s, with labels: %v, declare successfully",
				resp.Runner.Name, resp.Runner.Version, resp.Runner.Labels)
		}

		poller := poll.New(cfg, cli, runner)

		metrics.Init() // OTLP exports the registry even without the server
		metrics.RunnerInfo.WithLabelValues(ver.Version(), resp.Runner.Name).Set(1)
		metrics.RunnerCapacity.Set(float64(cfg.Runner.Capacity))
		metrics.RegisterUptimeFunc(time.Now())
		metrics.RegisterRunningJobsFunc(runner.RunningCount, cfg.Runner.Capacity)
		metrics.RegisterStateFunc(func() string {
			if runner.RunningCount() > 0 {
				return metrics.LabelStateBusy
			}
			if ready, _ := poller.Ready(cfg.Metrics.ReadinessGrace); !ready {
				return metrics.LabelStateUnavailable
			}
			return metrics.LabelStateIdle
		})
		if cfg.Metrics.Enabled {
			metrics.StartServer(ctx, cfg.Metrics.Addr, func() (bool, string) {
				return poller.Ready(cfg.Metrics.ReadinessGrace)
			})
		}

		if daemArgs.Once || reg.Ephemeral {
			go poller.PollOnce(func() { removeEphemeralRegistration(reg, cfg.Runner.File) })
		} else {
			go poller.Poll()
		}

		select {
		case <-ctx.Done():
		case <-poller.Done():
		}

		logging.Infof("runner: %s shutdown initiated, waiting %s for running jobs to complete before shutting down", resp.Runner.Name, cfg.Runner.ShutdownTimeout)

		ctx, cancel := context.WithTimeout(context.Background(), cfg.Runner.ShutdownTimeout)
		defer cancel()

		err = poller.Shutdown(ctx)
		if err != nil {
			logging.Warnf("runner: %s cancelled in progress jobs during shutdown", resp.Runner.Name)
		}

		if poller.RegistrationRejected() {
			setAsideRegistration(cfg.Runner.File)
		}

		if poller.Unregistered() {
			return errors.New("runner is no longer registered with the server; please register it again")
		}

		return nil
	}
}

func removeEphemeralRegistration(reg *config.Registration, file string) {
	if !reg.Ephemeral {
		return
	}
	if err := os.Remove(file); err == nil {
		logging.Infof("removed the spent ephemeral registration %q", file)
	} else if !os.IsNotExist(err) {
		logging.WithError(err).Warn("failed to remove the spent ephemeral registration")
	}
}

func setAsideRegistration(file string) {
	rejected := file + ".rejected"
	if err := os.Rename(file, rejected); err != nil { // TODO: delete instead once https://github.com/go-gitea/gitea/pull/41276 tells deleted runners apart
		logging.WithError(err).Warn("failed to set the rejected registration aside")
	} else {
		logging.Warnf("Gitea rejected the registration, moved it to %q", rejected)
	}
}

type daemonArgs struct {
	Once   bool
	Labels string
}

// resolveLabels picks the labels to run with: --labels/GITEA_RUNNER_LABELS > config > .runner.
// The flag lets a registered runner change its labels without deleting the .runner file.
func resolveLabels(argLabels string, cfgLabels, regLabels []string) []string {
	lbls := trimLabels(strings.Split(argLabels, ","))
	if lbls = slices.DeleteFunc(lbls, func(label string) bool { return label == "" }); len(lbls) > 0 {
		return lbls
	}
	if len(cfgLabels) > 0 {
		regLabels = cfgLabels
	}
	return trimLabels(slices.Clone(regLabels))
}

func trimLabels(lbls []string) []string {
	for i := range lbls {
		lbls[i] = strings.TrimSpace(lbls[i])
	}
	return lbls
}

// initLogging sets up the process-wide logger.
func initLogging(cfg *config.Config) {
	callPrettyfier := func(f *runtime.Frame) (string, string) {
		_, filename := path.Split(f.File)
		return "[" + f.Function[strings.LastIndexByte(f.Function, '.')+1:] + "]", "[" + filename + ":" + strconv.Itoa(f.Line) + "]"
	}

	isTerm := term.IsTerminal(int(os.Stdout.Fd()))
	logging.SetTextFormat(logging.TextOptions{
		DisableColors:    !isTerm,
		FullTimestamp:    true,
		CallerPrettyfier: callPrettyfier,
		Filter:           report.MaskGlobal,
	})

	l := cfg.Log.Level
	if l == "" {
		logging.Infof("Log level not set, sticking to info")
		return
	}

	level, err := logging.ParseLevel(l)
	if err != nil {
		logging.WithError(err).
			Errorf("invalid log level: %q", l)
	}

	// debug level
	switch level {
	case logging.LevelDebug, logging.LevelTrace:
		logging.SetReportCaller(true) // Only in debug or trace because it takes a performance toll
		logging.Infof("Log level %s requested, setting up report caller for further debugging", level)
	}

	if logging.GetLevel() != level {
		logging.Infof("log level set to %v", level)
		logging.SetLevel(level)
	}
}

var declareRetryDelay = 30 * time.Second

func shouldRetryDeclare(err error) bool {
	if errors.As(err, new(*tls.CertificateVerificationError)) || errors.As(err, new(tls.AlertError)) || errors.Is(err, http.ErrSchemeMismatch) || errors.Is(err, common.ErrCredentialRedirect) { // misconfigurations never heal
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodeUnimplemented, connect.CodePermissionDenied, connect.CodeInvalidArgument:
		return false
	default:
		return !client.IsRegistrationRejected(err)
	}
}

func waitForDocker(ctx context.Context, host string, timeout time.Duration) (string, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for {
		socket, err := getDockerSocketPath(host)
		if err == nil {
			err = envcheck.CheckIfDockerRunning(ctx, socket)
		}
		if err == nil {
			return socket, nil
		}
		if timeout > 0 && ctx.Err() == nil {
			logging.WithError(err).Warn("Waiting for Docker")
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				continue
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", ctx.Err()
		}
		return "", err
	}
}

var commonSocketPaths = []string{
	"/var/run/docker.sock",
	"/run/podman/podman.sock",
	"$HOME/.colima/docker.sock",
	"$XDG_RUNTIME_DIR/docker.sock",
	"$XDG_RUNTIME_DIR/podman/podman.sock",
	`\\.\pipe\docker_engine`,
	"$HOME/.docker/run/docker.sock",
}

func getDockerSocketPath(configDockerHost string) (string, error) {
	// a `-` means don't mount the docker socket to job containers
	if configDockerHost != "" && configDockerHost != "-" {
		return configDockerHost, nil
	}

	socket, found := os.LookupEnv("DOCKER_HOST")
	if found {
		return socket, nil
	}

	for _, p := range commonSocketPaths {
		socket := os.ExpandEnv(p)
		if _, err := os.Lstat(socket); err == nil {
			if strings.HasPrefix(p, `\\.\`) {
				return "npipe://" + filepath.ToSlash(socket), nil
			}
			return "unix://" + filepath.ToSlash(socket), nil
		}
	}

	return "", errors.New("daemon Docker Engine socket not found and docker_host config was invalid")
}
