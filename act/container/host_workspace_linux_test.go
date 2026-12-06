// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package container

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestUseWorkspaceGivesConcurrentJobsOnePathAndHandsTheHostViewOn(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "workspaces")
	workspace := filepath.Join(root, "owner", "repo", "repo")
	require.ErrorContains(t, (&HostEnvironment{Root: dir}).UseWorkspace(root, "owner/.."), "unsafe")

	start := func(name string) *HostEnvironment {
		env := &HostEnvironment{Root: filepath.Join(dir, name), TrackingID: name}
		err := env.UseWorkspace(root, "owner/repo")
		if errors.Is(err, unix.EPERM) {
			t.Skip("needs CAP_SYS_ADMIN")
		}
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(env.HostPath(filepath.Join(env.Path, "name")), []byte(name), 0o644))
		return env
	}
	read := func(env *HostEnvironment) string {
		var out bytes.Buffer
		env.StdOut = &out
		require.NoError(t, env.Exec([]string{"cat", "name"}, map[string]string{"PATH": os.Getenv("PATH")}, "", "")(t.Context()))
		return out.String()
	}
	first, second := start("first"), start("second")
	assert.Equal(t, workspace, second.Path)
	assert.Equal(t, "first", read(first))
	assert.Equal(t, "second", read(second))
	shown, err := os.ReadFile(filepath.Join(workspace, "name"))
	require.NoError(t, err)
	assert.Equal(t, "first", string(shown))

	require.NoError(t, first.Remove()(t.Context()))
	assert.Equal(t, "second", read(second))
	assert.Eventually(t, func() bool {
		shown, _ := os.ReadFile(filepath.Join(workspace, "name"))
		return string(shown) == "second"
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, second.Remove()(t.Context()))
}

func TestHostStepsGetNoAmbientCapability(t *testing.T) {
	const roleEnv = "GITEA_RUNNER_TEST_AMBIENT"
	role := os.Getenv(roleEnv)
	if role == "" {
		cmd := exec.Command("/proc/self/exe", "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), roleEnv+"=host")
		cmd.SysProcAttr = &unix.SysProcAttr{AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN}}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, unix.EPERM) {
			t.Skip("needs CAP_SYS_ADMIN")
		}
		require.NoError(t, err, string(out))
		return
	}
	ambient, err := unix.PrctlRetInt(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_IS_SET, unix.CAP_SYS_ADMIN, 0, 0)
	require.NoError(t, err)
	require.Equal(t, role == "host", ambient == 1, "ambient CAP_SYS_ADMIN in %s", role)
	if role == "host" {
		require.NoError(t, (&HostEnvironment{StdOut: t.Output()}).Exec(os.Args, map[string]string{roleEnv: "step"}, "", "")(t.Context()))
	}
}
