// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !(WITHOUT_DOCKER || !(linux || darwin || windows || netbsd || freebsd))

package container

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	runtime.LockOSThread()
}

func TestSSHArgs(t *testing.T) {
	args, err := sshArgs("ssh://me@host:2222/run/user/1000/my docker.sock")
	require.NoError(t, err)
	assert.Equal(t, []string{"-l", "me", "-p", "2222", "-o", "ConnectTimeout=30", "-T", "--", "host", "docker '--host=unix:///run/user/1000/my docker.sock' system dial-stdio"}, args)

	args, err = sshArgs("ssh://[::1]")
	require.NoError(t, err)
	assert.Equal(t, []string{"-o", "ConnectTimeout=30", "-T", "--", "::1", "docker system dial-stdio"}, args)

	for _, invalid := range []string{"ssh://me:secret@host", "ssh://host?x=1", "ssh://host#x", "ssh://"} {
		_, err := sshArgs(invalid)
		assert.Error(t, err, invalid)
	}
}

func TestDialCommandOutlivesItsThreadAndReportsExit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs a POSIX shell")
	}
	var conn net.Conn
	var thread string
	dialed := make(chan error)
	go func() {
		runtime.LockOSThread()
		var err error
		conn, err = dialCommand("sh", "-c", "cat")
		if err == nil && runtime.GOOS == "linux" {
			thread, err = os.Readlink("/proc/thread-self")
		}
		dialed <- err
	}()
	require.NoError(t, <-dialed)
	if thread != "" {
		require.Eventually(t, func() bool {
			_, err := os.Stat("/proc/" + thread)
			return errors.Is(err, os.ErrNotExist)
		}, 10*time.Second, 10*time.Millisecond)
	}
	_, err := conn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.(interface{ CloseWrite() error }).CloseWrite())
	echoed, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(echoed))
	require.NoError(t, conn.Close())

	conn, err = dialCommand("sh", "-c", "exec 3<&0; cat <&3 >/dev/null & printf '%0*d' 65536 0 >&2; echo 'no route to host' >&2; exit 255")
	require.NoError(t, err)
	_, err = io.ReadAll(conn)
	require.ErrorContains(t, err, "no route to host")
	assert.Less(t, len(err.Error()), 1<<16)
	require.NoError(t, conn.Close())
}
