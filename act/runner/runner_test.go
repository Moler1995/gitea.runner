// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2020 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/act/common/logging/logtest"
	"gitea.com/gitea/runner/act/container"
	"gitea.com/gitea/runner/act/ghcontext"

	"gitea.dev/actionslib/pkg/model"
	"github.com/joho/godotenv"
	assert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	baseImage        = "node:24-bookworm-slim"
	platforms        map[string]string
	logLevel         = logging.LevelDebug
	workdir          = "testdata"
	secrets          map[string]string
	testCheckoutPins sync.Map
)

func mapPlatformPicker(platforms map[string]string) func([]string) string {
	return func(labels []string) string {
		for _, label := range labels {
			if image := platforms[strings.ToLower(label)]; image != "" {
				return image
			}
		}
		return ""
	}
}

func init() {
	if p := os.Getenv("ACT_TEST_IMAGE"); p != "" {
		baseImage = p
	}

	platforms = map[string]string{
		"ubuntu-latest": baseImage,
	}

	if l := os.Getenv("ACT_TEST_LOG_LEVEL"); l != "" {
		if lvl, err := logging.ParseLevel(l); err == nil {
			logLevel = lvl
		}
	}

	if wd, err := filepath.Abs(workdir); err == nil {
		workdir = wd
	}

	secrets = map[string]string{}
}

func TestNoWorkflowsFoundByPlanner(t *testing.T) {
	planner, err := model.NewWorkflowPlanner(t.TempDir(), true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	out := logging.Output()
	t.Cleanup(func() { logging.SetOutput(out) })
	var buf bytes.Buffer
	logging.SetOutput(&buf)
	logging.SetLevel(logging.LevelDebug)
	plan, err := planner.PlanEvent("pull_request")
	assert.NotNil(t, plan)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act
	assert.Contains(t, buf.String(), "no workflows found by planner")
	buf.Reset()
	plan, err = planner.PlanAll()
	assert.NotNil(t, plan)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act
	assert.Contains(t, buf.String(), "no workflows found by planner")
}

func TestGraphMissingEvent(t *testing.T) {
	planner, err := model.NewWorkflowPlanner("testdata/issue-1595/no-event.yml", true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	out := logging.Output()
	t.Cleanup(func() { logging.SetOutput(out) })
	var buf bytes.Buffer
	logging.SetOutput(&buf)
	logging.SetLevel(logging.LevelDebug)

	plan, err := planner.PlanEvent("push")
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act
	assert.NotNil(t, plan)
	assert.Empty(t, plan.Stages)

	assert.Contains(t, buf.String(), `msg="no events found for workflow" file=no-event.yml`)
}

func TestGraphMissingFirst(t *testing.T) {
	planner, err := model.NewWorkflowPlanner("testdata/issue-1595/no-first.yml", true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	plan, err := planner.PlanEvent("push")
	assert.EqualError(t, err, "unable to build dependency graph for no first (no-first.yml)") //nolint:testifylint // pre-existing issue from nektos/act
	assert.NotNil(t, plan)
	assert.Empty(t, plan.Stages)
}

func TestGraphWithMissing(t *testing.T) {
	planner, err := model.NewWorkflowPlanner("testdata/issue-1595/missing.yml", true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	out := logging.Output()
	t.Cleanup(func() { logging.SetOutput(out) })
	var buf bytes.Buffer
	logging.SetOutput(&buf)
	logging.SetLevel(logging.LevelDebug)

	plan, err := planner.PlanEvent("push")
	assert.NotNil(t, plan)
	assert.Empty(t, plan.Stages)
	assert.EqualError(t, err, "unable to build dependency graph for missing (missing.yml)") //nolint:testifylint // pre-existing issue from nektos/act
	assert.Contains(t, buf.String(), "unable to build dependency graph for missing (missing.yml)")
}

func TestGraphWithSomeMissing(t *testing.T) {
	logging.SetLevel(logging.LevelDebug)

	planner, err := model.NewWorkflowPlanner("testdata/issue-1595/", true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	out := logging.Output()
	t.Cleanup(func() { logging.SetOutput(out) })
	var buf bytes.Buffer
	logging.SetOutput(&buf)
	logging.SetLevel(logging.LevelDebug)

	plan, err := planner.PlanAll()
	assert.Error(t, err, "unable to build dependency graph for no first (no-first.yml)") //nolint:testifylint // pre-existing issue from nektos/act
	assert.NotNil(t, plan)
	assert.Len(t, plan.Stages, 1)
	assert.Contains(t, buf.String(), "unable to build dependency graph for missing (missing.yml)")
	assert.Contains(t, buf.String(), "unable to build dependency graph for no first (no-first.yml)")
}

func TestNewPlanExecutorRequiresRunsOnBeforeRunningAnyJob(t *testing.T) {
	for _, runsOn := range []string{"", "if: false", "runs-on: [ubuntu-latest, '']"} {
		workflow, err := model.ReadWorkflow(strings.NewReader("jobs:\n  first:\n    runs-on: ubuntu-latest\n    steps: [run: echo]\n  test:\n    needs: first\n    " + runsOn + "\n    steps: [run: echo]\n"))
		require.NoError(t, err)
		plan, err := model.CombineWorkflowPlanner(workflow).PlanJob("test")
		require.NoError(t, err)
		require.ErrorContains(t, (&runnerImpl{config: &Config{Env: testCheckoutEnv()}}).NewPlanExecutor(plan)(t.Context()), `job "test" requires a non-empty 'runs-on'`, runsOn)
		assert.Empty(t, workflow.Jobs["first"].Result, runsOn)
	}

	workflow := &model.Workflow{Jobs: map[string]*model.Job{"build": {Result: "success"}}}
	require.NoError(t, (&runnerImpl{config: &Config{Env: testCheckoutEnv()}}).NewPlanExecutor(&model.Plan{Stages: []*model.Stage{{Runs: []*model.Run{{Workflow: workflow, JobID: "build"}}}}})(t.Context()))
	assert.Equal(t, "success", workflow.Jobs["build"].Result)
}

func TestLocalPlanContinuesAfterCancellationAndInvalidJobTimeout(t *testing.T) {
	workflow, err := model.ReadWorkflow(strings.NewReader(`
jobs:
  upstream: {}
  timed: {needs: upstream, if: always(), runs-on: ubuntu-latest, timeout-minutes: 1, steps: [run: exit 1]}
  skipped:
    needs: timed
    runs-on: ubuntu-latest
    timeout-minutes: ${{ fromJSON('invalid') }}
    steps: [run: exit 1]
  unsupported: {needs: timed, if: always(), runs-on: unknown, steps: [run: exit 1]}
  invalid:
    needs: timed
    if: always()
    runs-on: ubuntu-latest
    timeout-minutes: ${{ fromJSON('"abc"') }}
    steps: [run: exit 1]
  downstream: {needs: invalid, runs-on: ubuntu-latest, steps: [run: exit 1]}
`))
	require.NoError(t, err)
	workflow.Jobs["upstream"].Result = "failure"
	plan, err := model.CombineWorkflowPlanner(workflow).PlanAll()
	require.NoError(t, err)
	slow := &containerMock{}
	slow.On("Pull", false).Return(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	slow.On("Remove").Return(noopExecutor)
	slow.On("Close").Return(noopExecutor)
	original := newContainer
	newContainer = func(_input *container.NewContainerInput) container.ExecutionsEnvironment { return slow }
	t.Cleanup(func() { newContainer = original })
	runner := &runnerImpl{config: &Config{Env: testCheckoutEnv(), PlatformPicker: mapPlatformPicker(platforms)}}
	hook := logtest.NewWithLevel(logging.LevelError)
	synctest.Test(t, func(t *testing.T) {
		ctx := common.WithLoggerHandler(common.WithDryrun(t.Context(), true), hook)
		require.ErrorIs(t, runner.NewPlanExecutor(plan)(ctx), context.Canceled)
	})
	for jobID, want := range map[string]string{"timed": "cancelled", "skipped": "skipped", "unsupported": "skipped", "invalid": "failure", "downstream": "skipped"} {
		assert.Equal(t, want, workflow.Jobs[jobID].Result, jobID)
	}
	assert.Contains(t, hook.LastRecord().Message, "Error when evaluating 'timeout-minutes' for job 'invalid'. Unexpected value 'abc'")
}

func TestGraphEvent(t *testing.T) {
	planner, err := model.NewWorkflowPlanner("testdata/basic", true)
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act

	plan, err := planner.PlanEvent("push")
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act
	assert.NotNil(t, plan)
	assert.NotNil(t, plan.Stages)
	assert.Equal(t, len(plan.Stages), 3, "stages")                  //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, len(plan.Stages[0].Runs), 1, "stage0.runs")     //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, len(plan.Stages[1].Runs), 1, "stage1.runs")     //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, len(plan.Stages[2].Runs), 1, "stage2.runs")     //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, plan.Stages[0].Runs[0].JobID, "check", "jobid") //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, plan.Stages[1].Runs[0].JobID, "build", "jobid") //nolint:testifylint // pre-existing issue from nektos/act
	assert.Equal(t, plan.Stages[2].Runs[0].JobID, "test", "jobid")  //nolint:testifylint // pre-existing issue from nektos/act

	plan, err = planner.PlanEvent("release")
	assert.NoError(t, err) //nolint:testifylint // pre-existing issue from nektos/act
	assert.NotNil(t, plan)
	assert.Empty(t, plan.Stages)

	for _, workflowPath := range []string{
		"testdata/workflow_dispatch_no_inputs_mapping/workflow_dispatch.yml",
		"testdata/workflow_dispatch-scalar/workflow_dispatch.yml",
	} {
		planner, err := model.NewWorkflowPlanner(workflowPath, true)
		if !assert.NoError(t, err, workflowPath) { //nolint:testifylint // pre-existing issue from nektos/act
			continue
		}
		plan, err := planner.PlanEvent("workflow_dispatch")
		if !assert.NoError(t, err, workflowPath) || !assert.NotNil(t, plan, workflowPath) { //nolint:testifylint // pre-existing issue from nektos/act
			continue
		}
		if assert.Len(t, plan.Stages, 1, workflowPath) {
			assert.Len(t, plan.Stages[0].Runs, 1, workflowPath)
		}
	}
}

// bounds concurrent plans: each job holds a network, and the daemon's address pool is finite
var planSlots = make(chan struct{}, 4)

type TestJobFileInfo struct {
	workdir      string
	workflowPath string
	eventName    string
	errorMessage string
	platforms    map[string]string
	secrets      map[string]string
}

func (j *TestJobFileInfo) runTest(ctx context.Context, t *testing.T, cfg *Config) {
	ctx = ghcontext.WithPinnedCheckout(ctx, &testCheckoutPins)
	fmt.Printf("::group::%s\n", j.workflowPath) //nolint:forbidigo // pre-existing issue from nektos/act

	logging.SetLevel(logLevel)

	workdir, err := filepath.Abs(j.workdir)
	assert.NoError(t, err, workdir) //nolint:testifylint // pre-existing issue from nektos/act

	fullWorkflowPath := filepath.Join(workdir, j.workflowPath)
	runnerConfig := &Config{
		Workdir:        workdir,
		BindWorkdir:    false,
		EventName:      j.eventName,
		EventPath:      cfg.EventPath,
		PlatformPicker: mapPlatformPicker(j.platforms),
		// 0 would run jobs runtime.NumCPU()-wide, making the network peak machine-dependent
		MaxParallel:           2,
		Env:                   cfg.Env,
		Secrets:               cfg.Secrets,
		GitHubInstance:        "github.com",
		DefaultActionInstance: cfg.DefaultActionInstance,
		ContainerArchitecture: cfg.ContainerArchitecture,
		ContainerMaxLifetime:  time.Hour,
		ValidVolumes:          []string{"**"}, // allow workflow-declared volumes (e.g. container-volumes)
	}

	runner, err := New(runnerConfig)
	assert.NoError(t, err, j.workflowPath) //nolint:testifylint // pre-existing issue from nektos/act

	planner, err := model.NewWorkflowPlanner(fullWorkflowPath, true)
	assert.NoError(t, err, fullWorkflowPath) //nolint:testifylint // pre-existing issue from nektos/act

	plan, err := planner.PlanEvent(j.eventName)
	assert.True(t, (err == nil) != (plan == nil), "PlanEvent should return either a plan or an error") //nolint:testifylint // pre-existing issue from nektos/act
	if err == nil && plan != nil {
		usesDocker := false
		for _, platform := range j.platforms {
			if platform != "-self-hosted" {
				usesDocker = true
				break
			}
		}
		if usesDocker && !common.Dryrun(ctx) {
			planSlots <- struct{}{}
			defer func() { <-planSlots }()
		}
		err = runner.NewPlanExecutor(plan)(ctx)
		if j.errorMessage == "" {
			assert.NoError(t, err, fullWorkflowPath) //nolint:testifylint // pre-existing issue from nektos/act
		} else {
			assert.Error(t, err, j.errorMessage) //nolint:testifylint // pre-existing issue from nektos/act
		}
	}

	fmt.Println("::endgroup::") //nolint:forbidigo // pre-existing issue from nektos/act
}

func TestRunEvent(t *testing.T) {
	requireDocker(t)
	t.Parallel()

	ctx := t.Context()

	tables := []TestJobFileInfo{
		// Shells
		{workdir, "shells/defaults", "push", "", platforms, secrets},
		{workdir, "shells/bash", "push", "", platforms, secrets},
		{workdir, "shells/sh", "push", "", platforms, secrets},

		// Local action
		{workdir, "local-action-docker-url", "push", "", platforms, secrets},
		{workdir, "local-action-dockerfile", "push", "", platforms, secrets},
		{workdir, "local-action-via-composite-dockerfile", "push", "", platforms, secrets},
		{workdir, "local-action-js", "push", "", map[string]string{"ubuntu-latest": "ubuntu:24.04"}, secrets},

		// Uses
		{workdir, "uses-composite", "push", "", platforms, secrets},
		{workdir, "uses-composite-with-error", "push", "Job 'failing-composite-action' failed", platforms, secrets},
		{workdir, "uses-docker-url", "push", "", platforms, secrets},
		{workdir, "uses-step-if-inputs-not-leaked", "push", "", platforms, secrets},
		{workdir, "act-composite-env-test", "push", "", platforms, secrets},

		// Eval
		{workdir, "evalmatrix", "push", "", platforms, secrets},
		{workdir, "evalmatrixneeds", "push", "", platforms, secrets},
		{workdir, "evalmatrixneeds2", "push", "", platforms, secrets},
		{workdir, "evalmatrix-merge-map", "push", "", platforms, secrets},
		{workdir, "evalmatrix-merge-array", "push", "", platforms, secrets},

		{workdir, "basic", "push", "", platforms, secrets},
		{workdir, "fail", "push", "exit with `FAILURE`: 1", platforms, secrets},
		{workdir, "job-container", "push", "", platforms, secrets},
		{workdir, "job-container-invalid-credentials", "push", "failed to handle credentials: failed to interpolate container.credentials.password", platforms, secrets},
		{workdir, "container-hostname", "push", "", platforms, secrets},
		{workdir, "matrix", "push", "", platforms, secrets},
		{workdir, "matrix-exitcode", "push", "Job 'test' failed", platforms, secrets},
		{workdir, "commands", "push", "", platforms, secrets},
		{workdir, "workdir", "push", "", platforms, secrets},
		{workdir, "defaults-run", "push", "", platforms, secrets},
		{workdir, "composite-fail-with-output", "push", "", platforms, secrets},
		{workdir, "issue-597", "push", "", platforms, secrets},
		{workdir, "if-env-act", "push", "", platforms, secrets},
		{workdir, "environment-files", "push", "", platforms, secrets},
		{workdir, "GITHUB_STATE", "push", "", platforms, secrets},
		{workdir, "environment-files-parser-bug", "push", "", platforms, secrets},
		{workdir, "non-existent-action", "push", "Job 'nopanic' failed", platforms, secrets},
		{workdir, "outputs", "push", "", platforms, secrets},
		{workdir, "networking", "push", "", platforms, secrets},
		{workdir, "steps-context", "push", "", platforms, secrets},
		{workdir, "job-status-check", "push", "job 'fail' failed", platforms, secrets},
		{workdir, "if-expressions", "push", "Job 'mytest' failed", platforms, secrets},
		{workdir, "actions-environment-and-context-tests", "push", "", platforms, secrets},
		{workdir, "evalenv", "push", "", platforms, secrets},
		{workdir, "docker-action-custom-path", "push", "", platforms, secrets},
		{workdir, "GITHUB_ENV-use-in-env-ctx", "push", "", platforms, secrets},
		{workdir, "ensure-post-steps", "push", "Job 'second-post-step-should-fail' failed", platforms, secrets},
		{workdir, "workflow_call_inputs", "workflow_call", "", platforms, secrets},
		{workdir, "workflow_dispatch", "workflow_dispatch", "", platforms, secrets},
		{workdir, "workflow_dispatch-scalar-composite-action", "workflow_dispatch", "", platforms, secrets},
		{workdir, "job-needs-context-contains-result", "push", "", platforms, secrets},
		{workdir, "container-volumes", "push", "", platforms, secrets},
		{workdir, "path-handling", "push", "", platforms, secrets},
		{workdir, "do-not-leak-step-env-in-composite", "push", "", platforms, secrets},
		{workdir, "set-env-step-env-override", "push", "", platforms, secrets},
		{workdir, "set-env-new-env-file-per-step", "push", "", platforms, secrets},
		{workdir, "no-panic-on-invalid-composite-action", "push", "jobs failed due to invalid action", platforms, secrets},

		// services
		{workdir, "services", "push", "", platforms, secrets},
		{workdir, "services-with-container", "push", "", platforms, secrets},
		{workdir, "services-empty-image", "push", "", platforms, secrets},
	}

	for _, table := range tables {
		t.Run(table.workflowPath, func(t *testing.T) {
			if table.workflowPath == "container-volumes" {
				// host /proc bind mounts are Linux-Docker-only
				requireLinuxDocker(t)
			}
			t.Parallel()

			config := &Config{
				Secrets: table.secrets,
				Env:     map[string]string{"GITHUB_REPOSITORY": t.Name()},
			}

			eventFile := filepath.Join(workdir, table.workflowPath, "event.json")
			if _, err := os.Stat(eventFile); err == nil {
				config.EventPath = eventFile
			}

			table.runTest(ctx, t, config)
		})
	}
}

func TestRunEventHostEnvironment(t *testing.T) {
	// Runs steps directly on the host (the "-self-hosted" platform), so it needs the shells
	// and tools the workflows invoke. No network gate: every action these workflows reference
	// is a local `./` fixture or the skipped actions/checkout, so the suite runs offline (same
	// as TestRunEvent). Only the broadly-used interpreters are required up front; the pwsh- and
	// nix-specific cases gate on their own tool below so a missing pwsh/nix skips just those.
	requireHostTools(t, "bash", "node")

	ctx := t.Context()

	tables := []TestJobFileInfo{}

	if runtime.GOOS == "linux" {
		platforms := map[string]string{
			"ubuntu-latest": "-self-hosted",
		}

		tables = append(tables, []TestJobFileInfo{
			// Shells
			{workdir, "shells/defaults", "push", "", platforms, secrets},
			{workdir, "shells/pwsh", "push", "", platforms, secrets},
			{workdir, "shells/bash", "push", "", platforms, secrets},
			{workdir, "shells/sh", "push", "", platforms, secrets},

			// Local action
			{workdir, "local-action-js", "push", "", platforms, secrets},

			// Uses
			{workdir, "uses-composite", "push", "", platforms, secrets},
			{workdir, "uses-composite-with-error", "push", "Job 'failing-composite-action' failed", platforms, secrets},
			{workdir, "act-composite-env-test", "push", "", platforms, secrets},

			// Eval
			{workdir, "evalmatrix", "push", "", platforms, secrets},
			{workdir, "evalmatrixneeds", "push", "", platforms, secrets},
			{workdir, "evalmatrixneeds2", "push", "", platforms, secrets},
			{workdir, "evalmatrix-merge-map", "push", "", platforms, secrets},
			{workdir, "evalmatrix-merge-array", "push", "", platforms, secrets},

			{workdir, "matrix", "push", "", platforms, secrets},
			{workdir, "commands", "push", "", platforms, secrets},
			{workdir, "defaults-run", "push", "", platforms, secrets},
			{workdir, "composite-fail-with-output", "push", "", platforms, secrets},
			{workdir, "issue-597", "push", "", platforms, secrets},
			{workdir, "if-env-act", "push", "", platforms, secrets},
			{workdir, "env-and-path", "push", "", platforms, secrets},
			{workdir, "non-existent-action", "push", "Job 'nopanic' failed", platforms, secrets},
			{workdir, "outputs", "push", "", platforms, secrets},
			{workdir, "steps-context", "push", "", platforms, secrets},
			{workdir, "job-status-check", "push", "job 'fail' failed", platforms, secrets},
			{workdir, "if-expressions", "push", "Job 'mytest' failed", platforms, secrets},
			{workdir, "evalenv", "push", "", platforms, secrets},
			{workdir, "ensure-post-steps", "push", "Job 'second-post-step-should-fail' failed", platforms, secrets},
		}...)
	}
	if runtime.GOOS == "windows" {
		platforms := map[string]string{
			"windows-latest": "-self-hosted",
		}

		tables = append(tables, []TestJobFileInfo{
			{workdir, "windows-prepend-path", "push", "", platforms, secrets},
			{workdir, "windows-add-env", "push", "", platforms, secrets},
			{workdir, "windows-shell-cmd", "push", "", platforms, secrets},
		}...)
	} else {
		platforms := map[string]string{
			"self-hosted":   "-self-hosted",
			"ubuntu-latest": "-self-hosted",
		}

		tables = append(tables, []TestJobFileInfo{
			{workdir, "nix-prepend-path", "push", "", platforms, secrets},
			{workdir, "uses-docker-url", "push", "", platforms, secrets},
			{workdir, "local-action-dockerfile", "push", "", platforms, secrets},
			{workdir, "inputs-via-env-context", "push", "", platforms, secrets},
			{workdir, "do-not-leak-step-env-in-composite", "push", "", platforms, secrets},
			{workdir, "set-env-step-env-override", "push", "", platforms, secrets},
			{workdir, "set-env-new-env-file-per-step", "push", "", platforms, secrets},
			{workdir, "github-parity", "push", "", platforms, secrets},
			{workdir, "no-panic-on-invalid-composite-action", "push", "jobs failed due to invalid action", platforms, secrets},
		}...)
	}

	hostPlanSlots := make(chan struct{}, 2)
	for _, table := range tables {
		t.Run(table.workflowPath, func(t *testing.T) {
			switch table.workflowPath {
			case "shells/pwsh":
				requireHostTools(t, "pwsh")
			case "nix-prepend-path":
				requireHostTools(t, "nix")
			case "uses-docker-url", "local-action-dockerfile":
				requireDockerSharingFiles(t)
			}
			t.Parallel()
			hostPlanSlots <- struct{}{}
			defer func() { <-hostPlanSlots }()
			table.runTest(ctx, t, &Config{})
		})
	}
}

func TestDryrunEvent(t *testing.T) {
	t.Setenv("DOCKER_HOST", "://")
	// Dryrun plans without containers or network (shells and local actions only).
	ctx := common.WithDryrun(t.Context(), true)

	tables := []TestJobFileInfo{
		// Shells
		{workdir, "shells/defaults", "push", "", platforms, secrets},
		{workdir, "shells/pwsh", "push", "", platforms, secrets},
		{workdir, "shells/bash", "push", "", platforms, secrets},
		{workdir, "shells/sh", "push", "", platforms, secrets},

		// Local action
		{workdir, "local-action-docker-url", "push", "", platforms, secrets},
		{workdir, "local-action-dockerfile", "push", "", platforms, secrets},
		{workdir, "local-action-via-composite-dockerfile", "push", "", platforms, secrets},
		{workdir, "local-action-js", "push", "", platforms, secrets},
	}

	for _, table := range tables {
		t.Run(table.workflowPath, func(t *testing.T) {
			t.Parallel()
			table.runTest(ctx, t, &Config{})
		})
	}
}

// TestReusableWorkflowCaller exercises the reusable-workflow caller path against a local
// reusable workflow (typed inputs, secrets as both a map and `inherit`, and reading the called
// workflow's outputs via `needs`).
func TestReusableWorkflowCaller(t *testing.T) {
	requireDocker(t)
	t.Parallel()
	table := TestJobFileInfo{workdir, "uses-workflow", "push", "", platforms, map[string]string{"secret": "keep_it_private"}}
	table.runTest(t.Context(), t, &Config{Secrets: table.secrets})
}

func TestRunEventSecrets(t *testing.T) {
	requireDocker(t)
	t.Parallel()
	workflowPath := "secrets"

	tjfi := TestJobFileInfo{
		workdir:      workdir,
		workflowPath: workflowPath,
		eventName:    "push",
		errorMessage: "",
		platforms:    platforms,
	}

	env, err := godotenv.Read(filepath.Join(workdir, workflowPath, ".env"))
	assert.NoError(t, err, "Failed to read .env") //nolint:testifylint // pre-existing issue from nektos/act
	secrets, _ := godotenv.Read(filepath.Join(workdir, workflowPath, ".secrets"))
	assert.NoError(t, err, "Failed to read .secrets") //nolint:testifylint // pre-existing issue from nektos/act

	tjfi.runTest(t.Context(), t, &Config{Secrets: secrets, Env: env})
}

func TestRunEventPullRequest(t *testing.T) {
	t.Parallel()
	requireDocker(t)

	workflowPath := "pull-request"

	tjfi := TestJobFileInfo{
		workdir:      workdir,
		workflowPath: workflowPath,
		eventName:    "pull_request",
		errorMessage: "",
		platforms:    platforms,
	}

	tjfi.runTest(t.Context(), t, &Config{EventPath: filepath.Join(workdir, workflowPath, "event.json")})
}
