// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"testing"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/git"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/act/common/logging/logtest"

	"gitea.dev/actionslib/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestCompositeActionParity(t *testing.T) {
	t.Run("input defaults use the step identity and docker env keeps the GITEA aliases", func(t *testing.T) {
		for _, uses := range []string{"./action", "own/action@v2"} {
			t.Run(uses, func(t *testing.T) {
				rc := &RunContext{
					Config: &Config{PresetGitHubContext: &model.GithubContext{}, Secrets: map[string]string{"key": "secret"}, Vars: map[string]string{"key": "var"}},
					Run:    &model.Run{JobID: "job", Workflow: &model.Workflow{Jobs: map[string]*model.Job{"job": {}}}},
					Env:    map[string]string{"GITHUB_ACTION_REPOSITORY": "other/composite", "GITHUB_ACTION_REF": "v1"},
				}
				var currentStep step = &stepActionLocal{RunContext: rc, Step: &model.Step{Uses: uses}, env: map[string]string{}}
				want := "|"
				if uses == "own/action@v2" {
					currentStep = &stepActionRemote{RunContext: rc, Step: &model.Step{Uses: uses}, env: map[string]string{}, remoteAction: mustNewRemoteAction(t, uses)}
					want = "own/action|v2"
				}
				action := &model.Action{
					Inputs: map[string]model.Input{"identity": {Default: "${{ secrets.key || vars.key || env.GITHUB_JOB || github.action_repository }}|${{ gitea.action_ref }}"}},
					Runs:   model.ActionRuns{Env: map[string]string{"GITHUB_WORKFLOW_SHA": "${{ env.GITHUB_JOB || inputs.identity }}"}},
				}
				require.NoError(t, setupEnv(t.Context(), currentStep))
				inputs, err := rc.resolveActionInputs(t.Context(), currentStep, action)
				require.NoError(t, err)
				assert.Equal(t, want, inputs["identity"])
				_, err = evalDockerArgsAndEnv(t.Context(), currentStep, action, inputs)
				require.NoError(t, err)
				assert.Equal(t, want, (*currentStep.getEnv())["identity"])
				assert.Equal(t, want, (*currentStep.getEnv())["GITEA_WORKFLOW_SHA"])
			})
		}
	})

	t.Run("inherits contexts without leaking inputs", func(t *testing.T) {
		hook := logtest.NewWithLevel(logging.LevelWarn)
		ctx := common.WithLogger(t.Context(), logging.New(hook))
		hashCalls := 0
		strategy := &model.Strategy{MaxParallelString: "3", RawMatrix: yaml.Node{Kind: yaml.MappingNode}}
		parent := &RunContext{
			Config: &Config{PresetGitHubContext: &model.GithubContext{}},
			Matrix: map[string]any{"os": "linux"},
			Run:    &model.Run{JobID: "job", Workflow: &model.Workflow{Name: "workflow", Jobs: map[string]*model.Job{"job": {Strategy: strategy}}}},
			JobContainer: &hashFilesContainer{
				ExecutionsEnvironment: &jobContainerMock{},
				execute: func(_command []string, _env map[string]string, _user, _workdir string) common.Executor {
					hashCalls++
					return noopExecutor
				},
			},
			platformImage: "-self-hosted",
			jobIndex:      1,
			jobTotal:      4,
		}
		step := &stepActionLocal{
			Step:       &model.Step{Uses: "./action", With: map[string]string{"SHARED": "outer", "extra": "literal${{ github.job }}"}},
			RunContext: parent,
			action:     &model.Action{Inputs: map[string]model.Input{"shared": {}, "target region": {Default: "${{ hashFiles('region') || 'local' }}"}}, Runs: model.ActionRuns{Using: "composite"}},
			env:        map[string]string{"INPUT_TARGET_REGION": "inherited"},
		}
		require.NoError(t, runActionImpl(step)(ctx))
		assert.Equal(t, 1, hashCalls)
		require.Len(t, hook.AllRecords(), 1)
		assert.Equal(t, "##[warning]Unexpected input(s) 'extra', valid inputs are ['shared', 'target region']", hook.LastRecord().Message)
		composite := step.compositeRunContext

		assert.Same(t, strategy, composite.Run.Job().Strategy)
		assert.True(t, composite.IsHostEnv())
		interpolated, err := composite.NewExpressionEvaluator(ctx).Interpolate(ctx,
			"${{ matrix.os }}|${{ strategy.max-parallel }}|${{ strategy.job-index }}|${{ inputs.shared }}|${{ inputs.target_region }}|${{ inputs.extra }}")
		require.NoError(t, err)
		assert.Equal(t, "linux|3|1|outer|local|literal${{ github.job }}", interpolated)
		assert.NotContains(t, composite.Env, "INPUT_SHARED")
		assert.NotContains(t, composite.Env, "INPUT_EXTRA")
	})

	t.Run("preparation failure stops composites", func(t *testing.T) {
		setFetch(t, func(_ctx context.Context, _input git.NewGitCloneExecutorInput) (string, string, error) {
			return "", "", assert.AnError
		})
		rc := makeTestRC(t, "{}")
		rc.JobContainer = &hookContainer{}
		action := &model.Action{Runs: model.ActionRuns{Using: "composite", Steps: []model.Step{
			{Run: "build", Shell: "sh"}, {Uses: "org/action@v1"},
		}}}
		require.ErrorIs(t, rc.compositeExecutor(action).pre(t.Context()), assert.AnError)
		local := &stepActionLocal{RunContext: rc, Step: &model.Step{Uses: "./release"}, action: action}
		require.ErrorIs(t, execAsComposite(t.Context(), local, nil), assert.AnError)
		assert.Empty(t, local.compositeRunContext.StepResults)
	})

	t.Run("composite steps of every stage share masks with the job", func(t *testing.T) {
		parent := makeTestRC(t, "runs-on: ubuntu-latest")
		parent.JobContainer, parent.Masks = &jobContainerMock{}, make([]string, 0, 2)
		step := &stepActionRemote{Step: &model.Step{Uses: "own/action@v1"}, RunContext: parent, action: &model.Action{Runs: model.ActionRuns{Using: "composite"}}, remoteAction: mustNewRemoteAction(t, "own/action@v1")}
		composite := step.getCompositeRunContext(t.Context(), nil)
		require.NoError(t, composite.newCompositeCommandExecutor(func(ctx context.Context) error {
			composite.AddMask(ctx, "composite-pre")
			return nil
		})(t.Context()))
		parent.AddMask(t.Context(), "job-first")
		parent.AddMask(t.Context(), "job-later")
		require.NoError(t, composite.newCompositeCommandExecutor(func(ctx context.Context) error {
			assert.Contains(t, composite.Masks, "job-later")
			composite.AddMask(ctx, "composite-post")
			return nil
		})(t.Context()))
		assert.ElementsMatch(t, []string{"composite-pre", "job-first", "job-later", "composite-post"}, parent.Masks)
	})

	t.Run("post steps log under their own step ids", func(t *testing.T) {
		hook := logtest.NewWithLevel(logging.LevelDebug)
		rc := &RunContext{Config: &Config{}, JobContainer: &jobContainerMock{}}
		steps := rc.compositeExecutor(&model.Action{Runs: model.ActionRuns{Using: "composite", Steps: []model.Step{{ID: "first", Uses: "./first"}, {ID: "second", Uses: "./second"}}}})
		require.NoError(t, steps.post(common.WithLogger(t.Context(), logging.New(hook))))
		var stepIDs []any
		for _, record := range hook.AllRecords() {
			ids, _ := record.Attr("stepID")
			stepIDs = append(stepIDs, ids)
		}
		assert.Equal(t, []any{[]string{"second"}, []string{"first"}}, stepIDs)
	})

	t.Run("nesting limit", func(t *testing.T) {
		rc := makeTestRC(t, "{}")
		rc.JobContainer = &jobContainerMock{}
		for range 100 {
			rc = newTestCompositeRunContext(t, rc)
		}
		action := &model.Action{}
		tooDeep := newTestCompositeRunContext(t, rc).compositeExecutor(action)
		require.ErrorContains(t, tooDeep.pre(t.Context()), "maximum nesting depth of 100")
		require.ErrorContains(t, tooDeep.main(t.Context()), "maximum nesting depth of 100")
		sibling := &stepActionLocal{RunContext: rc.Parent, Step: &model.Step{Uses: "./sibling"}, action: action}
		allowed := sibling.getCompositeRunContext(t.Context(), nil)
		require.Same(t, allowed, sibling.getCompositeRunContext(t.Context(), nil))
		require.NoError(t, sibling.compositeSteps.pre(t.Context()))
		require.NoError(t, sibling.compositeSteps.main(t.Context()))
	})
}

func TestAppendUniqueMasks(t *testing.T) {
	tests := []struct {
		name string
		dst  []string
		src  []string
		want []string
	}{
		{
			name: "appends each new mask once",
			dst:  []string{"a"},
			src:  []string{"b", "c", "b", "a"},
			want: []string{"a", "b", "c"},
		},
		{
			name: "skips masks already present",
			dst:  []string{"a", "b"},
			src:  []string{"a", "b"},
			want: []string{"a", "b"},
		},
		{
			name: "empty src leaves dst unchanged",
			dst:  []string{"a"},
			src:  nil,
			want: []string{"a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, common.AppendUnique(tt.dst, tt.src))
		})
	}
}

func TestCompositeStepIfReadsJobStatusExceptInItsOwnMainSteps(t *testing.T) {
	failStep := func(rc *RunContext) {
		rc.StepResults["failed"] = &model.StepResult{Conclusion: model.StepStatusFailure}
	}
	tests := []struct {
		name   string
		setup  func(job, composite *RunContext)
		nested bool
		stage  stepStage
		want   map[string]bool
	}{
		{"post-if reads the failed job", func(job, _ *RunContext) { failStep(job) }, false, stepStagePost, map[string]bool{"success()": false, "failure()": true, "job.status == 'failure'": true}},
		{"main if ignores the failed job", func(job, _ *RunContext) { failStep(job) }, false, stepStageMain, map[string]bool{"success()": true, "failure()": false}},
		{"main if reads the composite's own failure", func(_, composite *RunContext) { failStep(composite) }, false, stepStageMain, map[string]bool{"success()": false, "failure()": true}},
		{"nested main if ignores the outer composite's failure", func(_, composite *RunContext) { failStep(composite) }, true, stepStageMain, map[string]bool{"success()": true}},
		{"main if sees the cancelled job", func(job, _ *RunContext) { job.markCancelled() }, false, stepStageMain, map[string]bool{"cancelled()": true, "success()": false}},
		{"post-if sees the cancelled job", func(job, _ *RunContext) { job.markCancelled() }, false, stepStagePost, map[string]bool{"cancelled()": true, "success()": false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := makeTestRC(t, "runs-on: ubuntu-latest")
			composite := newTestCompositeRunContext(t, job)
			rc := composite
			if tt.nested {
				rc = newTestCompositeRunContext(t, composite)
			}
			tt.setup(job, composite)
			step := &stepRun{RunContext: rc}
			for expr, want := range tt.want {
				enabled, err := isStepEnabled(t.Context(), expr, step, tt.stage)
				require.NoError(t, err)
				assert.Equal(t, want, enabled, expr)
			}
		})
	}
}

func newTestCompositeRunContext(t *testing.T, parent *RunContext) *RunContext {
	return newCompositeRunContext(t.Context(), parent, &stepActionRemote{
		Step:       &model.Step{},
		RunContext: parent,
		action:     &model.Action{},
		env:        map[string]string{},
	}, "/action", nil)
}
