// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2022 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/git"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/act/container"

	"gitea.dev/actionslib/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func setFetch(t *testing.T, fetch func(context.Context, git.NewGitCloneExecutorInput) (string, string, error)) {
	original := stepActionRemoteFetch
	stepActionRemoteFetch = fetch
	t.Cleanup(func() { stepActionRemoteFetch = original })
}

func TestShortSHAActionRejected(t *testing.T) {
	actionRoot := t.TempDir()
	repo := filepath.Join(actionRoot, "actions", "hello-world-docker-action")
	gitMust(t, "", "init", "--template=", "--initial-branch=main", repo)
	gitMust(t, repo, "commit", "--allow-empty", "-m", "initial")
	output, err := exec.Command("git", "-C", repo, "rev-parse", "--short=7", "HEAD").Output()
	require.NoError(t, err)

	workflowDir := t.TempDir()
	workflow := fmt.Sprintf("on: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/hello-world-docker-action@%s\n", strings.TrimSpace(string(output)))
	require.NoError(t, os.WriteFile(filepath.Join(workflowDir, "push.yml"), []byte(workflow), 0o644))

	runner, err := New(&Config{
		Env:                   testCheckoutEnv(),
		Workdir:               workflowDir,
		EventName:             "push",
		GitHubInstance:        "github.com",
		DefaultActionInstance: actionRoot,
		ActionCacheDir:        t.TempDir(),
		ContainerMaxLifetime:  time.Hour,
		PlatformPicker:        func([]string) string { return baseImage },
	})
	require.NoError(t, err)
	planner, err := model.NewWorkflowPlanner(workflowDir, true)
	require.NoError(t, err)
	plan, err := planner.PlanEvent("push")
	require.NoError(t, err)

	err = runner.NewPlanExecutor(plan)(common.WithDryrun(t.Context(), true))
	require.ErrorContains(t, err, "shortened version of a commit SHA")
}

func TestStepActionRemote(t *testing.T) {
	for _, tt := range []struct {
		name, condition string
		status          model.StepStatus
		runError        error
	}{
		{name: "run-successful", condition: "github.action_repository == 'other/composite' && github.action_ref == 'v2'", status: model.StepStatusSuccess},
		{name: "run-skipped", condition: "false", status: model.StepStatusSkipped},
		{name: "run-error", status: model.StepStatusFailure, runError: assert.AnError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			cm := &containerMock{}
			sarm := &stepActionMocks{}

			clonedAction := false
			actionDir := t.TempDir()
			setFetch(t, func(_ctx context.Context, _input git.NewGitCloneExecutorInput) (string, string, error) {
				clonedAction = true
				return actionDir, "", nil
			})

			sar := &stepActionRemote{
				RunContext: &RunContext{
					Config: &Config{
						GitHubInstance:      "github.com",
						ActionCacheDir:      t.TempDir(),
						PresetGitHubContext: &model.GithubContext{},
					},
					Run: &model.Run{
						JobID: "1",
						Workflow: &model.Workflow{
							Jobs: map[string]*model.Job{
								"1": {},
							},
						},
					},
					StepResults:  map[string]*model.StepResult{},
					JobContainer: cm,
					Env:          map[string]string{"GITHUB_ACTION_REPOSITORY": "other/composite", "GITHUB_ACTION_REF": "v2"},
				},
				Step:       &model.Step{ID: "step", Uses: "remote/action@v1", If: yaml.Node{Value: tt.condition}},
				readAction: sarm.readAction,
				runAction:  sarm.runAction,
			}
			sar.RunContext.ExprEval = sar.RunContext.NewExpressionEvaluator(ctx)

			sarm.On("readAction", sar.Step, actionDir, "", mock.Anything).Return(&model.Action{}, nil)
			if tt.status != model.StepStatusSkipped {
				sarm.On("runAction", sar).Return(func(_ctx context.Context) error { return tt.runError })

				expectStepFileCommands(t, cm)
			}

			require.NoError(t, sar.pre()(ctx))
			assert.Equal(t, tt.runError, sar.main()(ctx))
			assert.True(t, clonedAction)
			assert.Equal(t, "remote/action", sar.env["GITHUB_ACTION_REPOSITORY"])
			assert.Equal(t, "v1", sar.env["GITHUB_ACTION_REF"])
			assert.Equal(t, &model.StepResult{Conclusion: tt.status, Outcome: tt.status, Outputs: map[string]string{}}, sar.RunContext.StepResults["step"])

			sarm.AssertExpectations(t)
			cm.AssertExpectations(t)
		})
	}

	t.Run("refreshes composite inputs between pre and main", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "action.yml"), []byte("inputs: {value: {}}\nruns: {using: node24, pre: pre.js, main: main.js}"), 0o600))
		setFetch(t, func(_ctx context.Context, _input git.NewGitCloneExecutorInput) (string, string, error) {
			return dir, "", nil
		})
		copies := &containerMock{}
		copies.On("CopyDir", mock.Anything, dir+"/", false, true).Return(noopExecutor)
		child := &hookContainer{}
		child.ExecutionsEnvironment = copies
		job := makeTestRC(t, "{}")
		job.JobContainer = child
		job.Env["INPUT_SHARED"], job.Env["INPUT_UNDECLARED"] = "stale", "stale"
		step := &stepActionRemote{
			Step:         &model.Step{Uses: "org/composite@v1"},
			RunContext:   job,
			action:       &model.Action{Inputs: map[string]model.Input{"shared": {}}, Runs: model.ActionRuns{Using: "composite", Steps: []model.Step{{Uses: "org/child@v1"}}}},
			actionDir:    dir,
			runAction:    runActionImpl,
			remoteAction: mustNewRemoteAction(t, "org/composite@v1"),
		}
		require.NoError(t, step.action.Runs.Steps[0].RawWith.Encode(map[string]string{"value": "${{ inputs.shared }}"}))
		check := func(run common.Executor, value string) {
			t.Helper()
			step.Step.With = map[string]string{"SHARED": value}
			require.NoError(t, run(t.Context()))
			require.Equal(t, value, child.env["INPUT_VALUE"])
			assert.Equal(t, map[string]any{"shared": value}, step.compositeRunContext.actionInputs)
			assert.NotContains(t, step.compositeRunContext.Env, "INPUT_SHARED")
		}
		check(step.pre(), "first")
		check(step.main(), "second")
	})
}

func TestStepActionRemotePrepare(t *testing.T) {
	writeNodeAction := func(dir string) {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "action.yml"), []byte("runs: {using: node24, main: index.js}"), 0o600))
	}
	var fetched, read []string
	setFetch(t, func(_ctx context.Context, input git.NewGitCloneExecutorInput) (string, string, error) {
		fetched = append(fetched, input.URL+"@"+input.Ref)
		wantToken := ""
		if input.URL == "https://gitea.example/owner/workflow" {
			wantToken = "job-token"
		}
		assert.Equal(t, wantToken, input.Token)
		if input.Ref == "missing" {
			return "", "", assert.AnError
		}
		dir := filepath.Join(input.Dir, "commit")
		if input.Ref == "v2" {
			writeNodeAction(dir)
		}
		return dir, "sha-" + input.Ref, nil
	})
	newJob := func(instance string) *RunContext {
		rc := makeTestRC(t, "{}")
		rc.Config.GitHubInstance, rc.Config.ActionCacheDir = instance, t.TempDir()
		return rc
	}
	prepare := func(rc *RunContext, uses string) (*stepActionRemote, error) {
		sar := &stepActionRemote{Step: &model.Step{Uses: uses}, RunContext: rc, readAction: func(_ctx context.Context, _step *model.Step, _actionDir, actionPath string, _readFile actionYamlReader) (*model.Action, error) {
			read = append(read, actionPath)
			return &model.Action{}, nil
		}}
		return sar, sar.prepareActionExecutor()(t.Context())
	}

	job := newJob("https://gitea.example")
	job.Config.DefaultActionInstance = "github.com"
	job.Config.PresetGitHubContext = &model.GithubContext{Repository: "owner/workflow", Sha: "workflow-sha", Token: "job-token"}
	job.Config.Secrets = map[string]string{"checkout": "https://github.com/actions/checkout@v1"}
	job.Config.Workdir = t.TempDir()
	workspace := t.TempDir()
	job.JobContainer = &container.HostEnvironment{ActPath: t.TempDir(), Workdir: job.Config.Workdir, Path: workspace}
	job.Env["GITHUB_ACTION_REPOSITORY"], job.Env["GITHUB_ACTION_REF"] = "other/repo", "other-ref"
	workflow := newRemotePreparers(job, "$/build")
	require.NoError(t, printPrepareActions(job, workflow)(t.Context()))

	const checkoutUses = "${{ github.action_repository || secrets.checkout }}"
	checkout, err := prepare(job, checkoutUses)
	require.NoError(t, err)
	restore, err := prepare(job, "org/repo/restore@v1")
	require.NoError(t, err)
	root, err := prepare(job, "org/repo@v1")
	require.NoError(t, err)
	root.runAction = runActionImpl
	root.action.Inputs = map[string]model.Input{"target": {}}
	root.action.Runs = model.ActionRuns{Using: "composite", Steps: []model.Step{
		{Uses: "org/repo/save@v1", If: yaml.Node{Value: "false"}},
		{Uses: "${{ github.action_repository }}/save@${{ github.action_ref }}", If: yaml.Node{Value: "false"}},
	}}
	require.NoError(t, root.Step.RawWith.Encode(map[string]string{"target": "${{ fromJSON(steps.plan.outputs.spec).target }}"}))
	require.NoError(t, os.MkdirAll(filepath.Join(root.actionDir, "save"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root.actionDir, "save", "action.yml"), []byte(`runs:
  using: composite
  steps:
    - uses: $/restore
    - uses: self:owner/workflow/build@workflow-sha
    - uses: org/repo@v2
`), 0o600))
	writeNodeAction(filepath.Join(root.actionDir, "restore"))
	writeNodeAction(filepath.Join(workflow[0].(*stepActionRemote).actionDir, "build"))
	require.NoError(t, root.prepareActionExecutor()(t.Context()))
	assert.Contains(t, fetched, "https://github.com/org/repo@v2")
	interpolated := root.compositeSteps.actions[1].(*stepActionRemote)
	assert.Nil(t, interpolated.action)
	require.NoError(t, root.pre()(t.Context()))
	job.StepResults["plan"] = &model.StepResult{Outputs: map[string]string{"spec": `{"target":"web"}`}}
	require.NoError(t, root.main()(t.Context()))
	assert.Equal(t, "save@v1", interpolated.remoteAction.Path+"@"+interpolated.remoteAction.Ref)
	assert.Equal(t, "web", root.compositeRunContext.ExprEval.InterpolateName(t.Context(), "${{ inputs.target }}"))
	local := &stepActionLocal{Step: &model.Step{Uses: "./local"}, RunContext: root.compositeRunContext, action: &model.Action{Runs: model.ActionRuns{Steps: []model.Step{{Uses: "$/build"}}}}}
	local.getCompositeRunContext(t.Context(), nil)
	require.NoError(t, local.compositeSteps.prepare(t.Context()))
	delete(job.Config.Secrets, "checkout")
	require.NoError(t, os.WriteFile(filepath.Join(job.Config.Workdir, "source"), nil, 0o600))
	var log strings.Builder
	ctx := common.WithLogger(t.Context(), logging.New(newJobLogHandler(&log, cyan)).With("job", "test"))
	require.NoError(t, checkout.pre()(ctx))
	require.NoError(t, checkout.main()(ctx))
	assert.FileExists(t, filepath.Join(workspace, "source"))
	assert.Contains(t, log.String(), "::group::Run "+checkoutUses)
	other, err := prepare(job, "org/repo@v2")
	require.NoError(t, err)
	_, err = prepare(newJob("gitea.example"), "org/repo@v1")
	require.NoError(t, err)
	for range 2 {
		_, err = prepare(job, "org/repo@missing")
		require.ErrorIs(t, err, assert.AnError)
	}

	assert.Equal(t, []string{"https://gitea.example/owner/workflow@workflow-sha", "https://github.com/org/repo@v1", "https://github.com/org/repo@v2", "https://gitea.example/org/repo@v1", "https://github.com/org/repo@missing"}, fetched)
	assert.Equal(t, []string{"restore", "", "", ""}, read)
	assert.Equal(t, root.actionDir, restore.actionDir)
	assert.NotEqual(t, root.actionDir, other.actionDir)

	reference, sha := restore.actionDownloadInfo()
	assert.Equal(t, []string{"org/repo@v1", "sha-v1"}, []string{reference, sha})
	_, sha = root.actionDownloadInfo()
	assert.Empty(t, sha)
	_, sha = other.actionDownloadInfo()
	assert.Equal(t, "sha-v2", sha)

	_, rootContainerDir := getContainerActionPaths(root)
	_, restoreContainerDir := getContainerActionPaths(restore)
	assert.NotEqual(t, path.Dir(rootContainerDir), path.Dir(restoreContainerDir))
	assert.Equal(t, "restore", path.Base(restoreContainerDir))

	require.NoError(t, os.Symlink(filepath.Join(job.Config.ActionCacheDir, "action.yml"), filepath.Join(root.actionDir, "action.yml")))
	root.action, root.readAction = nil, readActionImpl
	require.ErrorContains(t, root.prepareActionExecutor()(t.Context()), "path escapes")

	callee := git.NewGitCloneExecutorInput{URL: "https://workflow.example/base/other/callee", Ref: "callee-sha"}
	called := &RunContext{Run: job.Run, Config: job.Config, caller: &caller{checkout: callee}}
	setFetch(t, func(_ctx context.Context, input git.NewGitCloneExecutorInput) (string, string, error) {
		assert.Equal(t, callee.URL, input.URL)
		assert.Equal(t, callee.Ref, input.Ref)
		assert.Empty(t, input.Token)
		return "", "", assert.AnError
	})
	require.ErrorIs(t, printPrepareActions(called, newRemotePreparers(called, "$/build"))(t.Context()), assert.AnError)
}

func TestStepActionRemotePreCleanup(t *testing.T) {
	for _, test := range []struct {
		name     string
		preIf    string
		preError error
	}{
		{name: "pre ran and main skipped", preIf: "always()"},
		{name: "pre failed before main", preIf: "always()", preError: assert.AnError},
		{name: "pre skipped and main skipped", preIf: "false"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cm := &containerMock{}
			sar := &stepActionRemote{
				Step: &model.Step{ID: "step", Uses: "remote/action@v1", If: yaml.Node{Value: "false"}},
				RunContext: &RunContext{
					Config:       &Config{PresetGitHubContext: &model.GithubContext{}},
					Run:          &model.Run{JobID: "job", Workflow: &model.Workflow{Jobs: map[string]*model.Job{"job": {}}}},
					StepResults:  map[string]*model.StepResult{},
					JobContainer: cm,
				},
				action: &model.Action{Runs: model.ActionRuns{
					Using: "node24", Pre: "pre.js", PreIf: test.preIf, Post: "post.js", PostIf: "always()",
				}},
				remoteAction: mustNewRemoteAction(t, "remote/action@v1"),
				actionDir:    t.TempDir(),
			}
			sar.RunContext.ExprEval = sar.RunContext.NewExpressionEvaluator(t.Context())
			if test.preIf != "false" {
				_, actionDir := getContainerActionPaths(sar)
				expectStepFileCommands(t, cm)
				cm.On("CopyDir", actionDir+"/", sar.actionDir+"/", false, true).Return(noopExecutor)
				cm.On("Exec", nodeActionCommand("node", path.Join(actionDir, "pre.js")), mock.Anything, "", "").Return(func(_ctx context.Context) error { return test.preError }).Once()
				cm.On("Exec", nodeActionCommand("node", path.Join(actionDir, "post.js")), mock.Anything, "", "").Return(noopExecutor).Once()
			}

			assert.Equal(t, test.preError, sar.pre()(t.Context()))
			if test.preError == nil {
				require.NoError(t, sar.main()(t.Context()))
				assert.Equal(t, model.StepStatusSkipped, sar.RunContext.StepResults["step"].Conclusion)
			}
			require.NoError(t, sar.post()(t.Context()))
			cm.AssertExpectations(t)
		})
	}
}

func Test_newRemoteAction(t *testing.T) {
	check := func(action string, want *remoteAction, wantCloneURL string) {
		t.Run(action, func(t *testing.T) {
			got, _ := newRemoteAction(action, nil, "gitea.example.com", nil)
			assert.Equalf(t, want, got, "newRemoteAction(%v)", action)
			cloneURL := ""
			if got != nil {
				cloneURL = got.CloneURL("github.com")
			}
			assert.Equalf(t, wantCloneURL, cloneURL, "newRemoteAction(%v).CloneURL()", action)
		})
	}
	for _, instance := range []string{"", "https://gitea.com", "http://gitea.com", "ssh://git@gitea.com"} {
		for _, repository := range []struct{ name, path string }{{"heroku", ""}, {"aws", "ec2"}} {
			action := path.Join("actions", repository.name, repository.path) + "@main"
			if instance != "" {
				action = instance + "/" + action
			}
			check(action, &remoteAction{URL: instance, Org: "actions", Repo: repository.name, Path: repository.path, Ref: "main"},
				cmp.Or(instance, "https://github.com")+"/actions/"+repository.name)
		}
	}
	for _, action := range []string{"./.github/actions/my-action", "docker://alpine:3.8", "ssh://gitea.com/onlyonesegment@main", "org/repo/../build@v1"} {
		check(action, nil, "")
	}
	check("self:owner/repo//sub@v1", &remoteAction{URL: "https://gitea.example.com", Org: "owner", Repo: "repo", Path: "sub", Ref: "v1"},
		"https://gitea.example.com/owner/repo")
	_, err := newRemoteAction("self:owner/repo@v1", nil, "", nil)
	require.ErrorContains(t, err, "without a Gitea instance")
}

func mustNewRemoteAction(t *testing.T, uses string) *remoteAction {
	t.Helper()
	action, err := newRemoteAction(uses, nil, "", nil)
	require.NoError(t, err)
	return action
}

func Test_newRemoteActionSelfRepo(t *testing.T) {
	workflow := &model.GithubContext{
		ServerURL:        "https://gitea.example.com",
		Repository:       "owner/workflow-repo",
		Sha:              "abc123",
		ActionRepository: "other/action-repo",
		ActionRef:        "v1",
	}
	tests := []struct {
		name   string
		action string
		github *model.GithubContext
		want   *remoteAction
	}{
		{
			name:   "top level resolves to the workflow repo at its commit",
			action: "$/.gitea/actions/build",
			github: workflow,
			want: &remoteAction{
				URL:  "https://gitea.example.com",
				Org:  "owner",
				Repo: "workflow-repo",
				Path: ".gitea/actions/build",
				Ref:  "abc123",
			},
		},
		{name: "unknown instance", action: "$/.gitea/actions/build", github: &model.GithubContext{Repository: "owner/workflow-repo", Sha: "abc123"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := newRemoteAction(tt.action, tt.github, "", nil)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_stepActionRemoteSelfRepoContainerKeyDiffersPerRepo(t *testing.T) {
	keyFor := func(repo string) string {
		sar := &stepActionRemote{
			Step:         &model.Step{Uses: "$/.gitea/actions/build"},
			remoteAction: &remoteAction{Org: "owner", Repo: repo, Ref: "v1"},
		}
		return sar.containerKey()
	}
	assert.NotEqual(t, keyFor("one"), keyFor("two"))
}

func Test_remoteActionReference(t *testing.T) {
	tests := []struct {
		uses string
		want string
	}{
		{uses: "actions/checkout@v7", want: "actions/checkout@v7"},
		{uses: "actions/aws/ec2@main", want: "actions/aws/ec2@main"},
		{uses: "https://gitea.example.com/actions/checkout@v7", want: "actions/checkout@v7"},
	}
	for _, tt := range tests {
		t.Run(tt.uses, func(t *testing.T) {
			assert.Equal(t, tt.want, mustNewRemoteAction(t, tt.uses).Reference())
		})
	}
}

func TestStepActionRemotePreResolvesDownloadedCommit(t *testing.T) {
	instance := t.TempDir()
	actionDir := filepath.Join(instance, "actions", "setup-go")
	require.NoError(t, os.MkdirAll(actionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(actionDir, "action.yml"),
		[]byte("name: setup-go\nruns:\n  using: node20\n  main: index.js\n"), 0o600))

	for _, args := range [][]string{
		{"init", "--template=", "--initial-branch=main", actionDir},
		{"-C", actionDir, "add", "action.yml"},
		{"-C", actionDir, "-c", "user.name=runner", "-c", "user.email=runner@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "action"},
	} {
		cmd := exec.Command("git", args...)
		require.NoError(t, cmd.Run(), "git %v", args)
	}
	out, err := exec.Command("git", "-C", actionDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	wantSha := strings.TrimSpace(string(out))

	sar := &stepActionRemote{
		Step: &model.Step{Uses: "actions/setup-go@main"},
		RunContext: &RunContext{
			Config: &Config{
				Env:                   testCheckoutEnv(),
				GitHubInstance:        "https://gitea.example.com",
				DefaultActionInstance: instance,
				ActionCacheDir:        t.TempDir(),
			},
			Run: &model.Run{
				JobID:    "1",
				Workflow: &model.Workflow{Jobs: map[string]*model.Job{"1": {}}},
			},
		},
		readAction: readActionImpl,
	}

	require.NoError(t, printPrepareActions(sar.RunContext, []actionPreparer{sar})(t.Context()))
	require.NoError(t, sar.prepareActionExecutor()(t.Context()))

	reference, sha := sar.actionDownloadInfo()
	assert.Equal(t, "actions/setup-go@main", reference)
	assert.Equal(t, wantSha, sha)
}

func TestStepActionRemoteCloneTokenSurvivesNilSecrets(t *testing.T) {
	const wantToken = "job-token"

	table := []struct {
		name                  string
		gitHubInstance        string
		defaultActionInstance string
		wantCloneToken        string
	}{
		{
			name:           "same host forwards token despite nil secrets",
			gitHubInstance: "gitea.example.com",
			wantCloneToken: wantToken,
		},
		{
			name:                  "foreign host is not given the token",
			gitHubInstance:        "gitea.example.com",
			defaultActionInstance: "github.com",
			wantCloneToken:        "",
		},
	}

	for _, tt := range table {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			var capturedToken string
			actionDir := t.TempDir()
			setFetch(t, func(_ctx context.Context, input git.NewGitCloneExecutorInput) (string, string, error) {
				capturedToken = input.Token
				return actionDir, "", nil
			})

			sarm := &stepActionMocks{}
			sar := &stepActionRemote{
				Step: &model.Step{Uses: "org/repo@v1"},
				RunContext: &RunContext{
					Config: &Config{
						Env:                   testCheckoutEnv(),
						GitHubInstance:        tt.gitHubInstance,
						DefaultActionInstance: tt.defaultActionInstance,
						ActionCacheDir:        t.TempDir(),
						Secrets:               nil,
						Token:                 wantToken,
					},
					Run: &model.Run{
						JobID: "1",
						Workflow: &model.Workflow{
							Jobs: map[string]*model.Job{"1": {}},
						},
					},
					StepResults: map[string]*model.StepResult{},
				},
				readAction: sarm.readAction,
			}
			sar.RunContext.ExprEval = sar.RunContext.NewExpressionEvaluator(ctx)

			sarm.On("readAction", sar.Step, actionDir, "", mock.Anything).Return(&model.Action{}, nil)

			err := printPrepareActions(sar.RunContext, []actionPreparer{sar})(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.wantCloneToken, capturedToken)

			sarm.AssertExpectations(t)
		})
	}
}
