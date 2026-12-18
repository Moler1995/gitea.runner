// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitea.com/gitea/runner/act/runner"
	"gitea.com/gitea/runner/internal/pkg/config"

	"gitea.dev/actionslib/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestExecuteArgsResolve(t *testing.T) {
	workdir := t.TempDir()
	args := &executeArgs{workdir: workdir}

	require.Empty(t, args.resolve(""))
	require.Equal(t, filepath.Join(workdir, "sub", "file"), args.resolve("sub/file"))

	abs := filepath.Join(workdir, "abs")
	require.Equal(t, abs, args.resolve(abs))
}

func TestSharedToolCache(t *testing.T) {
	shared, err := sharedToolCache(config.ToolCacheModeShared)
	require.NoError(t, err)
	require.True(t, shared)

	shared, err = sharedToolCache(config.ToolCacheModeNone)
	require.NoError(t, err)
	require.False(t, shared)

	_, err = sharedToolCache("everyone")
	require.ErrorContains(t, err, "tool-cache-mode")
}

func TestExecuteArgsPaths(t *testing.T) {
	workdir := t.TempDir()
	args := &executeArgs{
		workdir:       workdir,
		workflowsPath: ".gitea/workflows",
		envfile:       ".env",
	}

	require.Equal(t, filepath.Join(workdir, ".gitea/workflows"), args.WorkflowsPath())
	require.Equal(t, filepath.Join(workdir, ".env"), args.Envfile())
	require.Equal(t, workdir, args.Workdir())
}

func TestExecuteArgsLoadInputs(t *testing.T) {
	require.Empty(t, (&executeArgs{}).LoadInputs())

	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	require.NoError(t, os.WriteFile(envFile, []byte("BAZ=qux\nOVERRIDE=from_file\n"), 0o600))

	args := &executeArgs{inputs: []string{"FOO=bar", "EMPTY", "WITH=eq=sign", "OVERRIDE=from_cli"}, inputfile: envFile}
	require.Equal(t, map[string]string{
		"FOO":      "bar",
		"EMPTY":    "",
		"WITH":     "eq=sign",
		"BAZ":      "qux",
		"OVERRIDE": "from_cli",
	}, args.LoadInputs())
}

func TestExecuteArgsEventJSON(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name     string
		payload  string
		inputs   []string
		expected string
	}{
		{
			name:     "keeps a payload without inputs to merge",
			payload:  `{"inputs": {"kept": "from_event"}}`,
			expected: `{"inputs": {"kept": "from_event"}}`,
		},
		{
			name:     "overrides the event inputs it names, keeping the rest",
			payload:  `{"inputs": {"kept": "from_event", "named": "from_event"}}`,
			inputs:   []string{"named=from_cli"},
			expected: `{"inputs": {"kept": "from_event", "named": "from_cli"}}`,
		},
		{
			name:     "adds inputs to a payload carrying none",
			payload:  `{"repository": {"name": "test-repo"}}`,
			inputs:   []string{"flag=val"},
			expected: `{"repository": {"name": "test-repo"}, "inputs": {"flag": "val"}}`,
		},
		{
			name:     "handles a null payload",
			payload:  "null",
			inputs:   []string{"flag=val"},
			expected: `{"inputs": {"flag": "val"}}`,
		},
		{
			name:     "builds a payload without an event file",
			inputs:   []string{"flag=val"},
			expected: `{"inputs": {"flag": "val"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var eventpath string
			if tt.payload != "" {
				eventpath = filepath.Join(dir, tt.name+".json")
				require.NoError(t, os.WriteFile(eventpath, []byte(tt.payload), 0o600))
			}
			eventJSON, err := (&executeArgs{eventpath: eventpath, inputs: tt.inputs}).eventJSON()
			require.NoError(t, err)
			require.JSONEq(t, tt.expected, eventJSON)
		})
	}

	args := &executeArgs{inputs: []string{"flag=val"}}
	t.Setenv("Http_Proxy", "http://user:ambient@proxy.test")
	env := map[string]string{"HTTP_PROXY": "http://user:one%40two@proxy.test", "Https_Proxy": "user:three@proxy.test:8080"}
	config, err := args.runnerConfig("workflow_dispatch", env, nil, 0, false)
	require.NoError(t, err)
	for _, mask := range []string{"ambient", "one@two", "one%40two", "three"} {
		require.True(t, slices.Contains(config.ExtraMasks, mask), "missing proxy mask")
	}
	require.JSONEq(t, `{"inputs": {"flag": "val"}}`, config.EventJSON)
	require.Equal(t, "workflow_dispatch", config.EventName) // the inputs context stays empty without it
}

func TestExecuteArgsLoadVars(t *testing.T) {
	require.Empty(t, (&executeArgs{}).LoadVars())

	args := &executeArgs{vars: []string{"FOO=bar", "EMPTY", "WITH=eq=sign"}}
	require.Equal(t, map[string]string{
		"FOO":   "bar",
		"EMPTY": "",
		"WITH":  "eq=sign",
	}, args.LoadVars())
}

func TestExecuteArgsLoadSecrets(t *testing.T) {
	t.Setenv("FROMENV", "from-env-value")

	args := &executeArgs{secrets: []string{"token=abc", "fromenv"}}
	require.Equal(t, map[string]string{
		"TOKEN":   "abc",
		"FROMENV": "from-env-value",
	}, args.LoadSecrets())
}

func TestReadEnvs(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	require.NoError(t, os.WriteFile(envFile, []byte("FOO=bar\nBAZ=qux\n"), 0o600))

	envs := map[string]string{"EXISTING": "keep"}
	require.True(t, readEnvs(envFile, envs))
	require.Equal(t, map[string]string{
		"EXISTING": "keep",
		"FOO":      "bar",
		"BAZ":      "qux",
	}, envs)

	missing := map[string]string{}
	require.False(t, readEnvs(filepath.Join(dir, "does-not-exist"), missing))
	require.Empty(t, missing)
}

func TestExecCacheRepo(t *testing.T) {
	checkout, clone := t.TempDir(), t.TempDir()
	require.Equal(t, checkout, execCacheRepo(t.Context(), checkout))
	for _, dir := range []string{checkout, clone} {
		for _, name := range []string{"objects", "refs"} {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", name), 0o755))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	}
	withOrigin := func(dir, origin string) string {
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[remote \"origin\"]\nurl = "+origin+"\n"), 0o600))
		return execCacheRepo(t.Context(), dir)
	}
	main := withOrigin(checkout, "https://example.test/team/repo")
	require.NotEqual(t, checkout, main)

	t.Setenv("GIT_DIR", filepath.Join(checkout, ".git"))
	require.Equal(t, main, withOrigin(clone, "https://user@example.test/team/repo"))
	require.Equal(t, withOrigin(clone, "user@example.test:team/repo"), withOrigin(clone, "other@example.test:team/repo"))
	require.NotEqual(t, main, withOrigin(clone, "https://other.test/team/repo"))
	require.NoError(t, os.Remove(filepath.Join(clone, ".git", "config")))
	require.Contains(t, filepath.ToSlash(execCacheRepo(t.Context(), clone)), filepath.Base(clone)+"/.git")
}

func TestExecPlan(t *testing.T) {
	push := workflowForList("Push", "push.yml", "push", "build", "Build")
	pr := workflowForList("PR", "pr.yml", "pull_request", "test", "Test")
	pr.Jobs["lint"] = &model.Job{Name: "Lint"}
	both := model.CombineWorkflowPlanner(push, pr)
	single := model.CombineWorkflowPlanner(pr)
	for _, tc := range []struct {
		planner model.WorkflowPlanner
		args    executeArgs
		event   string
		jobs    []string
	}{
		{both, executeArgs{runList: true}, "", []string{"build", "test", "lint"}},
		{both, executeArgs{runList: true, event: "push"}, "push", []string{"build"}},
		{both, executeArgs{runList: true, autodetectEvent: true}, "pull_request", []string{"test", "lint"}},
		{single, executeArgs{runList: true, event: "push", job: "test"}, "push", []string{"test"}},
		{model.CombineWorkflowPlanner(), executeArgs{runList: true, autodetectEvent: true}, "", nil},
		{single, executeArgs{}, "pull_request", []string{"test", "lint"}},
		{both, executeArgs{}, "push", []string{"build"}},
	} {
		plan, event, err := tc.args.plan(tc.planner)
		require.NoError(t, err)
		require.Equal(t, tc.event, event)
		var jobs []string
		for _, stage := range plan.Stages {
			for _, job := range stage.Runs {
				jobs = append(jobs, job.JobID)
			}
		}
		require.ElementsMatch(t, tc.jobs, jobs)
	}
}

func TestPrintListReportsDuplicateJobIDs(t *testing.T) {
	workflowA := workflowForList("A", "a.yml", "push", "build", "Build A")
	workflowB := workflowForList("B", "b.yml", "pull_request", "build", "Build B")
	plan := &model.Plan{Stages: []*model.Stage{{
		Runs: []*model.Run{
			{Workflow: workflowA, JobID: "build"},
			{Workflow: workflowB, JobID: "build"},
		},
	}}}

	var out bytes.Buffer
	require.NoError(t, printList(&out, plan))

	require.Contains(t, out.String(), "Workflow file")
	require.Contains(t, out.String(), "Build A")
	require.Contains(t, out.String(), "Build B")
	require.Contains(t, out.String(), "pull_request\n\nDetected multiple jobs with the same job ID")
	plan.Stages = append(plan.Stages, plan.Stages[0])
	require.Equal(t, []*model.Workflow{workflowA, workflowB}, planWorkflows(plan))
}

func TestLoadExecCmdDefinesExpectedFlags(t *testing.T) {
	cmd := loadExecCmd(t.Context())
	t.Setenv("DOCKER_HOST", "unix://socket")
	t.Chdir(t.TempDir())
	require.Equal(t, "-", defaultExecSocket("socket"))
	listener, err := net.Listen("unix", "socket")
	require.NoError(t, err)
	defer listener.Close()
	require.Equal(t, "socket", defaultExecSocket("socket"))
	for _, host := range []string{"tcp://daemon:2375", "unix:///another.sock"} {
		t.Setenv("DOCKER_HOST", host)
		require.Equal(t, "/daemon/socket", defaultExecSocket("/daemon/socket"))
	}

	for _, name := range []string{
		"list",
		"job",
		"event",
		"workflows",
		"directory",
		"env",
		"secret",
		"var",
		"dryrun",
		"image",
		"gitea-instance",
	} {
		if cmd.Flags().Lookup(name) == nil && cmd.PersistentFlags().Lookup(name) == nil {
			t.Fatalf("expected flag %q to be registered", name)
		}
	}

	require.Equal(t, "exec", cmd.Use)
	require.NoError(t, cmd.Args(cmd, strings.Split("a b c", " ")))
	require.Error(t, cmd.Args(cmd, strings.Fields(strings.Repeat("arg ", 21))))
}

func workflowForList(name, file, event, jobID, jobName string) *model.Workflow {
	return &model.Workflow{
		Name:  name,
		File:  file,
		RawOn: yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: event},
		Jobs: map[string]*model.Job{
			jobID: {Name: jobName},
		},
	}
}

func TestExecuteArgsLoadEnvsResultsOrigin(t *testing.T) {
	t.Setenv("ACTIONS_RESULTS_URL", "https://parent.invalid")
	envfile := filepath.Join(t.TempDir(), ".env")
	require.NoError(t, os.WriteFile(envfile, []byte("ACTIONS_RESULTS_URL=https://file.example\nACTIONS_RUNTIME_TOKEN=file-token\nGITHUB_RUN_ID=17\n"), 0o600))
	args := &executeArgs{envfile: envfile, envs: []string{"ACTIONS_RESULTS_URL=https://cli.example", "ACTIONS_RUNTIME_URL=https://runtime.example/"}}
	envs := args.LoadEnvs("http://cache")
	assert.Equal(t, "https://cli.example", envs["ACTIONS_RESULTS_URL"])
	assert.Equal(t, "https://runtime.example/", envs["ACTIONS_RUNTIME_URL"])
	assert.Equal(t, "file-token", envs["ACTIONS_RUNTIME_TOKEN"])
	assert.Equal(t, "17", envs["GITHUB_RUN_ID"])
	assert.Equal(t, "http://cache/", envs["ACTIONS_CACHE_URL"])
	assert.Equal(t, "true", envs[runner.CacheServiceV2Env])
}
