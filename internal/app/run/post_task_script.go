// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/internal/pkg/config"
	"gitea.com/gitea/runner/internal/pkg/metrics"
	"gitea.com/gitea/runner/internal/pkg/process"
	"gitea.com/gitea/runner/internal/pkg/report"

	runnerv1 "gitea.dev/actionslib/runner/v1"
)

func (r *Runner) runPostTaskScript(ctx context.Context, reporter *report.Reporter, task *runnerv1.Task, workdir string) {
	script := r.cfg.Runner.PostTaskScript
	if script == "" {
		return
	}

	timeout := r.cfg.Runner.PostTaskScriptTimeout
	if timeout <= 0 {
		timeout = config.DefaultPostTaskScriptTimeout
	}

	scriptCtx, cancel := postTaskScriptContext(ctx, timeout)
	defer cancel()

	logging.Infof("running post-task script %q for task %d", script, task.Id)
	cmd := scriptCommand(scriptCtx, script)
	cmd.Stdout = postTaskScriptLogWriter("stdout")
	cmd.Stderr = postTaskScriptLogWriter("stderr")
	err := runScript(cmd, r.postTaskScriptEnv(reporter, task, workdir), func(err error) {
		logging.Warnf("post-task script %q for task %d: process tree kill setup failed, falling back to single-process kill: %v", script, task.Id, err)
	})
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		logging.Warnf("post-task script %q for task %d exited with code %d", script, task.Id, exitErr.ExitCode())
	} else if err != nil {
		logging.Warnf("post-task script %q for task %d: %v", script, task.Id, err)
	}
}

func runScript(cmd *exec.Cmd, env map[string]string, onCaptureError func(error)) error {
	cmd.Env = make([]string, 0, len(env))
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	treeKill := process.NewTreeKill(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	if killer, err := treeKill.Capture(cmd.Process); err == nil {
		defer killer.Close()
	} else if onCaptureError != nil {
		onCaptureError(err)
	}
	err := cmd.Wait()
	common.FlushWriter(cmd.Stdout)
	common.FlushWriter(cmd.Stderr)
	return err
}

func scriptCommand(ctx context.Context, script string) *exec.Cmd { // Windows batch files need cmd.exe, CreateProcess cannot start them
	if ext := strings.ToLower(filepath.Ext(script)); runtime.GOOS == "windows" && (ext == ".bat" || ext == ".cmd") {
		cmd := exec.CommandContext(ctx, "cmd.exe")
		cmd.SysProcAttr = process.SysProcAttr(`cmd.exe /d /s /c ""`+script+`""`, false)
		return cmd
	}
	cmd := exec.CommandContext(ctx, script)
	cmd.SysProcAttr = process.SysProcAttr("", false)
	return cmd
}

func postTaskScriptContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	// Detach from the task context's deadline and cancellation: the task has
	// already finished by the time the post-task script runs, so the script must
	// get its full configured timeout. Inheriting the task deadline would silently
	// truncate that budget when the job completed close to its own timeout (and an
	// already-cancelled task context would skip the script entirely).
	// context.WithoutCancel keeps the context values while dropping the deadline.
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func (r *Runner) postTaskScriptEnv(reporter *report.Reporter, task *runnerv1.Task, workdir string) map[string]string {
	env := r.cloneEnvs()
	env["GITEA_TASK_ID"] = strconv.FormatInt(task.Id, 10)
	env["GITEA_WORKSPACE"] = workdir
	// GITEA_JOB_RESULT shares the runner's canonical result vocabulary
	// (success/failure/cancelled/skipped/unknown), the same strings the reporter
	// parses and the metrics labels use.
	env["GITEA_JOB_RESULT"] = metrics.ResultToStatusLabel(reporter.Result())
	if v := task.Context.Fields["run_id"].GetStringValue(); v != "" {
		env["GITEA_RUN_ID"] = v
	}
	if v := task.Context.Fields["repository"].GetStringValue(); v != "" {
		env["GITEA_REPOSITORY"] = v
	}
	return env
}

func postTaskScriptLogWriter(stream string) io.Writer {
	return common.NewLineWriter(func(line string) bool {
		logging.Infof("post-task script %s: %s", stream, strings.TrimRight(line, "\r\n"))
		return true
	})
}
