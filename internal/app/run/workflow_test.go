// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"testing"

	"gitea.dev/actionslib/pkg/exprparser"
	"gitea.dev/actionslib/pkg/model"
	runnerv1 "gitea.dev/actionslib/runner/v1"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestPlanTask(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		needs   map[string]*runnerv1.TaskNeed
		assert  func(t *testing.T, run *model.Run)
		jobID   string
		wantErr string
	}{
		{
			name: "has needs",
			payload: `
name: Build and deploy
on: push

jobs:
  job9:
    needs: build
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v3
      - run: ./deploy --build ${{ needs.job1.outputs.output1 }}
      - run: ./deploy --build ${{ needs.job2.outputs.output2 }}
`,
			needs: map[string]*runnerv1.TaskNeed{
				"job1": {
					Outputs: map[string]string{
						"output1": "output1 value",
					},
					Result: runnerv1.Result_RESULT_SUCCESS,
				},
				"job2": {
					Outputs: map[string]string{
						"output2": "output2 value",
					},
					Result: runnerv1.Result_RESULT_SUCCESS,
				},
			},
			assert: func(t *testing.T, run *model.Run) {
				require.Equal(t, []string{"job1", "job2"}, run.Job().Needs())
			},
			jobID: "job9",
		},
		{
			name: "no needs",
			payload: `
name: Simple workflow
on: push

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v3
      - run: echo "hello"
`,
			assert: func(t *testing.T, run *model.Run) {
				job := run.Job()
				require.Equal(t, []string{}, job.Needs())
				require.Len(t, job.Steps, 2)
			},
			jobID: "test",
		},
		{
			name: "needs list",
			payload: `
name: Workflow with list needs
on: push

jobs:
  deploy:
    needs: [build, test, lint]
    runs-on: ubuntu-latest
    steps:
      - run: echo "deploying"
`,
			needs: map[string]*runnerv1.TaskNeed{
				"build": {
					Outputs: map[string]string{},
					Result:  runnerv1.Result_RESULT_SUCCESS,
				},
				"test": {
					Outputs: map[string]string{
						"coverage": "80%",
					},
					Result: runnerv1.Result_RESULT_SUCCESS,
				},
				"lint": {
					Outputs: map[string]string{},
					Result:  runnerv1.Result_RESULT_FAILURE,
				},
			},
			assert: func(t *testing.T, run *model.Run) {
				require.Equal(t, []string{"build", "lint", "test"}, run.Job().Needs())
				needs := exprparser.NeedsContext(run)
				require.Equal(t, "80%", needs["test"].Outputs["coverage"])
				require.Equal(t, "failure", needs["lint"].Result)
			},
			jobID: "deploy",
		},
		{
			name: "workflow env and defaults",
			payload: `
name: Complex workflow
on:
  push:
    branches: [main, develop]
  pull_request:
    types: [opened, synchronize]

env:
  NODE_ENV: production
  CI: "true"

jobs:
  build:
    runs-on: ubuntu-latest
    env:
      BUILD_TYPE: release
    steps:
      - uses: actions/checkout@v3
      - uses: actions/setup-node@v3
        with:
          node-version: "18"
      - run: npm ci
      - run: npm run build
`,
			assert: func(t *testing.T, run *model.Run) {
				require.Equal(t, "Complex workflow", run.Workflow.Name)
				require.Equal(t, "production", run.Workflow.Env["NODE_ENV"])
				require.Equal(t, "true", run.Workflow.Env["CI"])
				require.Len(t, run.Job().Steps, 4)
			},
			jobID: "build",
		},
		{
			name: "job with container and services",
			payload: `
name: Integration tests
on: push

jobs:
  integration:
    runs-on: ubuntu-latest
    container:
      image: node:18
    services:
      postgres:
        image: postgres:15
    steps:
      - uses: actions/checkout@v3
      - run: npm test
`,
			assert: func(t *testing.T, run *model.Run) {
				job := run.Job()
				require.Equal(t, "node:18", job.Container().Image)
				require.Equal(t, "postgres:15", job.Services["postgres"].Image)
			},
			jobID: "integration",
		},
		{
			name: "job with matrix strategy",
			payload: `
name: Matrix build
on: push

jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        go-version: ["1.21", "1.22"]
    steps:
      - uses: actions/checkout@v3
      - run: go test ./...
`,
			assert: func(t *testing.T, run *model.Run) {
				matrixes, err := run.Job().GetMatrixes()
				require.NoError(t, err)
				require.Len(t, matrixes, 2)
			},
			jobID: "test",
		},
		{
			name:    "special yaml characters in values",
			payload: "name: \"Special: characters & test\"\non: push\n\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: 'echo \"hello: world\"'\n      - run: 'echo \"quotes & ampersands\"'\n      - run: |\n          echo \"multiline\"\n          echo \"script\"\n",
			assert: func(t *testing.T, run *model.Run) {
				require.Equal(t, "Special: characters & test", run.Workflow.Name)
				require.Len(t, run.Job().Steps, 3)
			},
			jobID: "test",
		},
		{
			name:    "self dependency",
			payload: "jobs: {test: {runs-on: ubuntu-latest}}",
			needs:   map[string]*runnerv1.TaskNeed{"test": {}},
			wantErr: "unable to build dependency graph",
		},
		{
			name:    "empty job",
			payload: "jobs:\n  test:\n",
			wantErr: `job "test" has no body`,
		},
		{
			name: "invalid yaml",
			payload: `
name: Bad workflow
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
    - run: echo "ok"
     bad-indent: true
`,
			wantErr: "yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := planTask(&runnerv1.Task{WorkflowPayload: []byte(tt.payload), Needs: tt.needs})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, plan.Stages, 1)
			require.Len(t, plan.Stages[0].Runs, 1)
			run := plan.Stages[0].Runs[0]
			require.Equal(t, tt.jobID, run.JobID)
			tt.assert(t, run)
		})
	}
}

func Test_yamlV4NodeRoundTrip(t *testing.T) {
	t.Run("marshal sequence node", func(t *testing.T) {
		node := yaml.Node{
			Kind: yaml.SequenceNode,
			Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Value: "a"},
				{Kind: yaml.ScalarNode, Value: "b"},
				{Kind: yaml.ScalarNode, Value: "c"},
			},
		}

		out, err := yaml.Marshal(&node)
		require.NoError(t, err)
		require.Equal(t, "- a\n- b\n- c\n", string(out))
	})

	t.Run("unmarshal and re-marshal workflow", func(t *testing.T) {
		input := []byte("name: test\non: push\njobs:\n    build:\n        runs-on: ubuntu-latest\n        steps:\n            - run: echo hello\n")

		var wf map[string]any
		err := yaml.Unmarshal(input, &wf)
		require.NoError(t, err)
		require.Equal(t, "test", wf["name"])

		out, err := yaml.Marshal(wf)
		require.NoError(t, err)

		var wf2 map[string]any
		err = yaml.Unmarshal(out, &wf2)
		require.NoError(t, err)
		require.Equal(t, "test", wf2["name"])
	})

	t.Run("node kind constants", func(t *testing.T) {
		require.NotEqual(t, yaml.ScalarNode, yaml.SequenceNode)
		require.NotEqual(t, yaml.SequenceNode, yaml.MappingNode)
	})
}
