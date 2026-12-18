// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package run

import (
	"bytes"
	"fmt"
	"maps"
	"slices"

	"gitea.dev/actionslib/pkg/model"
	runnerv1 "gitea.dev/actionslib/runner/v1"
	"go.yaml.in/yaml/v4"
)

func planTask(task *runnerv1.Task) (*model.Plan, error) {
	workflow, err := model.ReadWorkflowPayload(bytes.NewReader(task.WorkflowPayload))
	if err != nil {
		return nil, err
	}

	jobIDs := workflow.GetJobIDs()
	if len(jobIDs) != 1 {
		return nil, fmt.Errorf("multiple jobs found: %v", jobIDs)
	}
	run := &model.Run{Workflow: workflow, JobID: jobIDs[0]}
	job := run.Job()
	if job == nil {
		return nil, fmt.Errorf("job %q has no body", run.JobID)
	}

	job.RawNeeds = yaml.Node{Kind: yaml.SequenceNode}
	for _, id := range slices.Sorted(maps.Keys(task.Needs)) {
		if id == run.JobID {
			return nil, fmt.Errorf("unable to build dependency graph for %s (%s)", workflow.Name, workflow.File)
		}
		need := task.Needs[id]
		workflow.Jobs[id] = &model.Job{
			Outputs: need.Outputs,
			Result:  need.Result.Conclusion(),
		}
		job.RawNeeds.Content = append(job.RawNeeds.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: id})
	}

	return &model.Plan{Stages: []*model.Stage{{Runs: []*model.Run{run}}}}, nil
}
