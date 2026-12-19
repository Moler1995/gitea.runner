// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/internal/pkg/config"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

type cancelRegistrationPrompt struct {
	cancel context.CancelFunc
}

func (w cancelRegistrationPrompt) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("Enter the Gitea instance URL")) {
		w.cancel()
	}
	return len(data), nil
}

func TestRunRegisterCancelsWhilePrompting(t *testing.T) {
	t.Setenv(registerTokenEnvVar, "")
	t.Chdir(t.TempDir())
	stdin, input := io.Pipe()
	defer input.Close()
	defer stdin.Close()
	cmd := &cobra.Command{}
	cmd.SetIn(stdin)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previousOutput := logging.Output()
	logging.SetOutput(cancelRegistrationPrompt{cancel})
	t.Cleanup(func() { logging.SetOutput(previousOutput) })
	require.NoError(t, runRegister(ctx, &registerArgs{}, new(string))(cmd, nil))
}

func TestRegisterNonInteractiveReturnsLabelValidationError(t *testing.T) {
	t.Chdir(t.TempDir())
	err := runRegister(t.Context(), &registerArgs{
		NoInteractive: true,
		InstanceAddr:  "http://localhost:3000",
		Token:         "token",
		Labels:        "ubuntu:host,,broken",
	}, new(string))(&cobra.Command{}, nil)
	require.ErrorContains(t, err, "empty label")
}

func TestRegistrationPrompts(t *testing.T) {
	t.Setenv(registerTokenEnvVar, "")
	cfg := &config.Config{}
	cfg.Runner.File = filepath.Join(t.TempDir(), ".runner")
	require.NoError(t, os.WriteFile(cfg.Runner.File, nil, 0o600))
	answers := func(lines ...string) io.Reader {
		return strings.NewReader(strings.Join(lines, "\n") + "\n")
	}
	args := &registerArgs{}
	reg, _, err := args.registration(cfg, answers(""))
	require.NoError(t, err)
	require.Nil(t, reg)

	reg, parsed, err := args.registration(cfg, answers("Y", " ", " http://localhost:3000 ", "", " from-input ", "", "ubuntu:host,,broken", "pool:e57e18d4 , ubuntu:host"))
	require.NoError(t, err)
	require.Equal(t, "http://localhost:3000", reg.Address)
	require.Equal(t, "from-input", reg.Token)
	hostname, _ := os.Hostname()
	require.Equal(t, hostname, reg.Name)
	require.Equal(t, []string{"pool:e57e18d4", "ubuntu:host"}, reg.Labels)
	require.Equal(t, []string{"pool:e57e18d4", "ubuntu"}, parsed.Names())

	args = &registerArgs{InstanceAddr: reg.Address, Token: reg.Token, RunnerName: "runner", Labels: "bad,,"}
	reg, _, err = args.registration(cfg, answers("y", ""))
	require.NoError(t, err)
	require.Equal(t, defaultLabels, reg.Labels)

	cfg.Runner.Labels = []string{" ubuntu:host ", " ", "pool:e57e18d4"}
	reg, _, err = args.registration(cfg, answers("y"))
	require.NoError(t, err)
	require.Equal(t, []string{"ubuntu:host", "pool:e57e18d4"}, reg.Labels)

	args.NoInteractive = true
	cfg.Runner.Labels = []string{" ubuntu:host "}
	reg, _, err = args.registration(cfg, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"ubuntu:host"}, reg.Labels)
}

func TestRegistrationInputs(t *testing.T) {
	t.Setenv(registerTokenEnvVar, "")
	cfg := &config.Config{}
	missingTokenFile := filepath.Join(t.TempDir(), "missing-token")
	_, _, err := (&registerArgs{NoInteractive: true, TokenFile: missingTokenFile}).registration(cfg, nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "cannot read the token file: "+missingTokenFile)

	for _, tc := range []struct {
		name, address, token, wantErr string
	}{
		{name: "missing token", wantErr: "missing token, token-file argument, or GITEA_RUNNER_REGISTRATION_TOKEN environment variable"},
		{name: "empty token", address: "http://localhost:3000", token: " ", wantErr: "token is empty"},
		{name: "empty instance", token: "token", wantErr: "instance address is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := &registerArgs{NoInteractive: true, InstanceAddr: tc.address, Token: tc.token}
			_, _, err := args.registration(cfg, nil)
			require.EqualError(t, err, tc.wantErr)
		})
	}

	t.Setenv(registerTokenEnvVar, "from-env")
	tokenFile := filepath.Join(t.TempDir(), "from-file")
	require.NoError(t, os.WriteFile(tokenFile, []byte("from-file\n"), 0o600))
	for _, tc := range []struct {
		name, token, file, want string
	}{
		{"environment", "", "", "from-env"},
		{"argument", " from-plain-arg\n", "", "from-plain-arg"},
		{"file", "from-plain-arg", tokenFile, "from-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := &registerArgs{
				InstanceAddr: " http://localhost:3000 ",
				Token:        tc.token,
				TokenFile:    tc.file,
				RunnerName:   "runner\n",
				Ephemeral:    true,
				Labels:       " ubuntu:host , ubuntu:docker://node:18 ",
			}
			reg, _, err := args.registration(cfg, strings.NewReader(""))
			require.NoError(t, err)
			require.Equal(t, "http://localhost:3000", reg.Address)
			require.Equal(t, tc.want, reg.Token)
			require.Equal(t, "runner", reg.Name)
			require.True(t, reg.Ephemeral)
			require.Equal(t, []string{"ubuntu:host", "ubuntu:docker://node:18"}, reg.Labels)
		})
	}
}

func TestDoRegisterReturnsPingErrorWithoutRetrying(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.Runner.File = filepath.Join(t.TempDir(), ".runner")
	err := doRegister(t.Context(), cfg, &config.Registration{Address: server.URL, Name: "runner"}, nil)
	require.ErrorContains(t, err, "cannot ping the Gitea instance server")
	require.Equal(t, int32(1), requests.Load())
}
