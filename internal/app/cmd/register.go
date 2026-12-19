// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	goruntime "runtime"
	"strings"

	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/internal/app/run"
	"gitea.com/gitea/runner/internal/pkg/client"
	"gitea.com/gitea/runner/internal/pkg/config"
	"gitea.com/gitea/runner/internal/pkg/labels"
	"gitea.com/gitea/runner/internal/pkg/lock"
	"gitea.com/gitea/runner/internal/pkg/ver"

	pingv1 "gitea.dev/actionslib/ping/v1"
	runnerv1 "gitea.dev/actionslib/runner/v1"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// runRegister registers a runner to the server
func runRegister(ctx context.Context, regArgs *registerArgs, configFile *string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _args []string) error {
		logging.SetReportCaller(false)
		isTerm := term.IsTerminal(int(os.Stdout.Fd()))
		logging.SetTextFormat(logging.TextOptions{
			DisableColors:    !isTerm,
			DisableTimestamp: true,
		})
		logging.SetLevel(logging.LevelDebug)

		logging.Infof("Registering runner, arch=%s, os=%s, version=%s.",
			goruntime.GOARCH, goruntime.GOOS, ver.Version())

		// runner always needs root permission
		if os.Getuid() != 0 {
			// TODO: use a better way to check root permission
			logging.Warnf("Runner in user-mode.")
		}

		cfg, err := config.LoadDefault(*configFile)
		if err != nil {
			return fmt.Errorf("failed to load config: %w", err)
		}
		register := func() error {
			reg, parsed, err := regArgs.registration(cfg, cmd.InOrStdin())
			if err != nil || reg == nil {
				return err
			}
			if !regArgs.NoInteractive {
				logging.Infof("Registering runner, name=%s, instance=%s, labels=%v.", reg.Name, reg.Address, reg.Labels)
			}
			if err := doRegister(ctx, cfg, reg, parsed); err != nil {
				return fmt.Errorf("failed to register runner: %w", err)
			}
			logging.Info("Runner registered successfully.")
			return nil
		}
		if regArgs.NoInteractive {
			return register()
		}

		result := make(chan error, 1)
		go func() { result <- register() }()
		select {
		case err := <-result:
			return err
		case <-ctx.Done():
			return nil
		}
	}
}

// registerArgs represents the arguments for register command
type registerArgs struct {
	NoInteractive bool
	InstanceAddr  string
	Token         string
	TokenFile     string
	RunnerName    string
	Labels        string
	Ephemeral     bool
}

const registerTokenEnvVar = "GITEA_RUNNER_REGISTRATION_TOKEN"

var defaultLabels = []string{
	"ubuntu-latest:docker://docker.gitea.com/runner-images:ubuntu-latest",
	"ubuntu-26.04:docker://docker.gitea.com/runner-images:ubuntu-26.04",
	"ubuntu-24.04:docker://docker.gitea.com/runner-images:ubuntu-24.04",
	"ubuntu-22.04:docker://docker.gitea.com/runner-images:ubuntu-22.04",
}

func (args *registerArgs) registration(cfg *config.Config, input io.Reader) (*config.Registration, labels.Labels, error) {
	token := args.Token
	if args.TokenFile != "" {
		data, err := os.ReadFile(args.TokenFile)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot read the token file: %s, %w", args.TokenFile, err)
		}
		token = string(data)
	} else if token == "" {
		token = os.Getenv(registerTokenEnvVar)
		if token == "" && args.NoInteractive {
			return nil, nil, fmt.Errorf("missing token, token-file argument, or %s environment variable", registerTokenEnvVar)
		}
	}

	reg := &config.Registration{
		Address:   strings.TrimSpace(args.InstanceAddr),
		Token:     strings.TrimSpace(token),
		Name:      strings.TrimSpace(args.RunnerName),
		Ephemeral: args.Ephemeral,
	}
	reader := bufio.NewReader(input)
	ask := func(prompt string) (string, error) {
		logging.Info(prompt)
		line, err := reader.ReadString('\n')
		return strings.TrimSpace(line), err
	}
	if args.NoInteractive {
		if reg.Address == "" {
			return nil, nil, errors.New("instance address is empty")
		}
		if reg.Token == "" {
			return nil, nil, errors.New("token is empty")
		}
	} else {
		if info, err := os.Stat(cfg.Runner.File); err == nil && !info.IsDir() {
			answer, err := ask("Runner is already registered, overwrite local config? [y/N]")
			if err != nil || !strings.EqualFold(answer, "y") {
				return nil, nil, err
			}
		}
		var err error
		for reg.Address == "" {
			if reg.Address, err = ask("Enter the Gitea instance URL (for example, https://gitea.com/):"); err != nil {
				return nil, nil, err
			}
		}
		for reg.Token == "" {
			if reg.Token, err = ask("Enter the runner token:"); err != nil {
				return nil, nil, err
			}
		}
	}

	if reg.Name == "" {
		reg.Name, _ = os.Hostname()
		if !args.NoInteractive {
			name, err := ask(fmt.Sprintf("Enter the runner name (leave blank for %s):", reg.Name))
			if err != nil {
				return nil, nil, err
			}
			if name != "" {
				reg.Name = name
			}
		}
	}

	raw := strings.TrimSpace(args.Labels)
	configured := len(cfg.Runner.Labels) > 0
	if configured && raw != "" {
		logging.Warn("Ignoring --labels in favor of runner.labels in the config file.")
	}

retry:
	for {
		if !configured && raw == "" && !args.NoInteractive {
			var err error
			if raw, err = ask("Enter the runner labels, comma-separated (leave blank for the default labels):"); err != nil {
				return nil, nil, err
			}
		}
		values := defaultLabels
		if configured {
			values = cfg.Runner.Labels
		} else if raw != "" {
			values = strings.Split(raw, ",")
		}

		reg.Labels = nil
		var parsed labels.Labels
		for _, value := range values {
			value = strings.TrimSpace(value)
			label, err := labels.Parse(value)
			switch {
			case err == nil:
				reg.Labels = append(reg.Labels, value)
				parsed = append(parsed, label)
			case args.NoInteractive:
				return nil, nil, fmt.Errorf("failed to register runner: failed to parse label %q: %w", value, err)
			case configured:
				logging.WithError(err).Warnf("ignored invalid label %q", value)
			default:
				logging.Info("Invalid labels, please input again.")
				raw = ""
				continue retry
			}
		}
		if len(parsed) == 0 {
			logging.Warn("no valid labels configured in config file, runner may not be able to pick up jobs")
		}
		return reg, parsed, nil
	}
}

func lockRunnerFile(file string) (func(), error) {
	release, err := lock.TryLock(file)
	if errors.Is(err, lock.ErrLocked) {
		return nil, fmt.Errorf("%q: %w, each runner process needs its own runner file (runner.file)", file, err)
	}
	if err != nil {
		logging.Warnf("could not lock runner file %q, continuing without the single-process guard: %v", file, err)
		return func() {}, nil
	}
	return func() { _ = release() }, nil
}

func doRegister(ctx context.Context, cfg *config.Config, reg *config.Registration, parsed labels.Labels) error {
	unlock, err := lockRunnerFile(cfg.Runner.File)
	if err != nil {
		return err
	}
	defer unlock()

	cli := client.New(
		reg.Address,
		cfg.Runner.TLSConfig(),
		"",
		"",
		config.RequestTimeout,
		cfg.Runner.ExtraHeaders,
	)

	if _, err := cli.Ping(ctx, &pingv1.PingRequest{
		Data: reg.Name,
	}); err != nil {
		return fmt.Errorf("cannot ping the Gitea instance server: %w", err)
	}
	logging.Debug("Successfully pinged the Gitea instance server")

	resp, err := cli.Register(ctx, &runnerv1.RegisterRequest{
		Name:         reg.Name,
		Token:        reg.Token,
		Version:      ver.Version(),
		Labels:       parsed.Names(),
		Ephemeral:    reg.Ephemeral,
		Capabilities: run.RunnerCapabilities(),
	})
	if err != nil {
		logging.WithError(err).Error("poller: cannot register new runner")
		return err
	}

	reg.ID = resp.Runner.Id
	reg.UUID = resp.Runner.Uuid
	reg.Name = resp.Runner.Name
	reg.Token = resp.Runner.Token

	if reg.Ephemeral != resp.Runner.Ephemeral {
		// TODO we cannot remove the configuration via runner api, if we return an error here we just fill the database
		logging.Error("poller: cannot register new runner as ephemeral upgrade Gitea to gain security, run-once will be used automatically")
	}

	if err := config.SaveRegistration(cfg.Runner.File, reg); err != nil {
		return fmt.Errorf("failed to save runner config: %w", err)
	}
	return nil
}
