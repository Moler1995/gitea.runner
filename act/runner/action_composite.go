// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2022 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gitea.com/gitea/runner/act/common"

	"gitea.dev/actionslib/pkg/exprparser"
	"gitea.dev/actionslib/pkg/model"
)

func (rc *RunContext) setCompositeActionEnv(ctx context.Context, stepEnv, inputs map[string]string) {
	isInput := func(key, _value string) bool { return strings.HasPrefix(key, "INPUT_") }
	env := maps.Clone(stepEnv)
	maps.DeleteFunc(env, isInput)
	for name, value := range inputs {
		env[inputEnvKey(name)] = value
	}
	rc.setActionEnv(env)
	maps.DeleteFunc(rc.Env, isInput)
	rc.ExprEval = rc.NewExpressionEvaluator(ctx)
}

func newCompositeRunContext(ctx context.Context, parent *RunContext, step actionStep, actionPath string, inputs map[string]string) *RunContext {
	// run with the global config but without secrets
	configCopy := *parent.Config
	configCopy.Secrets = nil

	// create a run context for the composite action to run in
	compositerc := &RunContext{
		Name:    parent.Name,
		JobName: parent.JobName,
		Matrix:  parent.Matrix,
		Run: &model.Run{
			JobID: parent.Run.JobID,
			Workflow: &model.Workflow{
				Name: parent.Run.Workflow.Name,
				Jobs: map[string]*model.Job{
					parent.Run.JobID: {Strategy: parent.Run.Job().Strategy},
				},
			},
		},
		Config:        &configCopy,
		StepResults:   map[string]*model.StepResult{},
		JobContainer:  parent.JobContainer,
		ActionPath:    actionPath,
		GlobalEnv:     parent.GlobalEnv,
		Masks:         slices.Clip(parent.Masks),
		ExtraPath:     parent.ExtraPath,
		Parent:        parent,
		EventJSON:     parent.EventJSON,
		platformImage: parent.platformImage,
		kubernetes:    parent.kubernetes,
		jobIndex:      parent.jobIndex,
		jobTotal:      parent.jobTotal,
		runtimeToken:  parent.runtimeToken,
	}
	compositerc.setCompositeActionEnv(ctx, *step.getEnv(), inputs)

	return compositerc
}

func execAsComposite(ctx context.Context, step actionStep, inputs map[string]string) error {
	compositeRC := step.getCompositeRunContext(ctx, inputs)
	ctx = WithCompositeLogger(ctx, &compositeRC.Masks)
	rc := step.getRunContext()
	steps := step.getCompositeSteps()
	if _, local := step.(*stepActionLocal); local {
		if err := steps.prepare(ctx); err != nil {
			return err
		}
	}
	err := steps.main(ctx)

	// Map outputs from composite RunContext to job RunContext
	eval := compositeRC.NewExpressionEvaluator(ctx)
	for outputName, output := range step.getActionModel().Outputs {
		value, outputErr := eval.Interpolate(ctx, output.Value)
		if outputErr != nil {
			err = errors.Join(err, fmt.Errorf("unable to interpolate output %s: %w", outputName, outputErr))
			continue
		}
		rc.setOutput(ctx, map[string]string{"name": outputName}, value)
	}

	rc.ExtraPath = compositeRC.ExtraPath
	// Propagate GlobalEnv only, so composite inputs and step-local values do not escape.
	mergeIntoMap := mergeIntoMapCaseSensitive
	if rc.JobContainer.IsEnvironmentCaseInsensitive() {
		mergeIntoMap = mergeIntoMapCaseInsensitive
	}
	if rc.GlobalEnv == nil {
		rc.GlobalEnv = map[string]string{}
	}
	mergeIntoMap(rc.GlobalEnv, compositeRC.GlobalEnv)
	mergeIntoMap(rc.Env, compositeRC.GlobalEnv)

	return err
}

type compositeSteps struct {
	actions []actionStep
	prepare common.Executor
	pre     common.Executor
	main    common.Executor
	post    common.Executor
}

func invalidCompositeSteps(err error) *compositeSteps {
	fail := common.NewErrorExecutor(err)
	return &compositeSteps{prepare: fail, pre: fail, main: fail}
}

func numberStep(step *model.Step, number int, ids []string) []string {
	step.Number = number
	if step.ID == "" {
		step.ID = strconv.Itoa(number)
		return ids
	}
	return append(ids, step.ID)
}

func checkStepIDs(ids []string) error {
	slices.SortFunc(ids, exprparser.OrdinalIgnoreCaseCompare)
	for i := 1; i < len(ids); i++ {
		if exprparser.OrdinalIgnoreCaseEqual(ids[i-1], ids[i]) {
			return fmt.Errorf("duplicate step ID %q", ids[i])
		}
	}
	return nil
}

// Executor returns a pipeline executor for all the steps in the job
func (rc *RunContext) compositeExecutor(action *model.Action) *compositeSteps {
	const maxCompositeDepth = 100
	for depth, parent := 1, rc.Parent; parent != nil; depth, parent = depth+1, parent.Parent {
		if depth > maxCompositeDepth {
			return invalidCompositeSteps(fmt.Errorf("composite action exceeds the maximum nesting depth of %d", maxCompositeDepth))
		}
	}

	var prepareSteps, preSteps, steps []common.Executor
	var actions []actionStep
	var postExecutor common.Executor

	sf := &stepFactoryImpl{}

	var ids []string
	for i, stepModel := range action.Runs.Steps {
		ids = numberStep(&stepModel, i, ids)
		step, err := sf.newStep(&stepModel, rc)
		if err != nil {
			return invalidCompositeSteps(err)
		}

		if child, ok := step.(actionStep); ok {
			actions = append(actions, child)
		}
		if preparer, ok := step.(actionPreparer); ok && !strings.Contains(stepModel.Uses, "${{") { // an interpolated uses may need composite inputs from earlier steps
			prepareSteps = append(prepareSteps, preparer.prepareActionExecutor())
		}
		stepID := step.getStepModel().ID
		preSteps = append(preSteps, newCompositeStepLogExecutor(rc.newCompositeCommandExecutor(step.pre()), stepID))

		steps = append(steps, newCompositeStepLogExecutor(rc.newCompositeCommandExecutor(step.main()), stepID))

		// run the post executor in reverse order
		stepPost := newCompositeStepLogExecutor(rc.newCompositeCommandExecutor(step.post()), stepID)
		if postExecutor != nil {
			stepPost = stepPost.Finally(postExecutor)
		}
		postExecutor = stepPost
	}

	if err := checkStepIDs(ids); err != nil {
		return invalidCompositeSteps(err)
	}
	steps = append(steps, common.JobError)
	preSteps = append(preSteps, common.JobError)
	return &compositeSteps{
		actions: actions,
		prepare: common.NewPipelineExecutor(prepareSteps...),
		pre: func(ctx context.Context) error {
			return common.NewPipelineExecutor(preSteps...)(common.WithJobErrorContainer(ctx))
		},
		main: func(ctx context.Context) error {
			return common.NewPipelineExecutor(steps...)(common.WithJobErrorContainer(ctx))
		},
		post: func(ctx context.Context) error {
			return common.NewPipelineExecutor(postExecutor, common.JobError)(common.WithJobErrorContainer(ctx))
		},
	}
}

func (rc *RunContext) newCompositeCommandExecutor(executor common.Executor) common.Executor {
	return func(ctx context.Context) error {
		if parent := rc.Parent; parent != nil { // a composite context outlives the stage it was made in, so sync masks around every step
			rc.Masks = common.AppendUnique(rc.Masks, parent.Masks)
			defer func() { parent.Masks = common.AppendUnique(parent.Masks, rc.Masks) }()
		}
		return rc.withCommandLogWriter(WithCompositeLogger(ctx, &rc.Masks), executor)
	}
}

func newCompositeStepLogExecutor(runStep common.Executor, stepID string) common.Executor {
	return func(ctx context.Context) error {
		ctx = WithCompositeStepLogger(ctx, stepID)
		logger := common.Logger(ctx)
		err := runStep(ctx)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			logger.Errorf("##[error]%s", EscapeCommandData(err.Error()))
			common.SetJobError(ctx, err)
		}
		return nil
	}
}
