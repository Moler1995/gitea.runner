// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2022 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/git"

	"gitea.dev/actionslib/pkg/model"
)

type stepActionRemote struct {
	Step                *model.Step
	RunContext          *RunContext
	compositeRunContext *RunContext
	compositeSteps      *compositeSteps
	readAction          readAction
	runAction           runAction
	action              *model.Action
	env                 map[string]string
	remoteAction        *remoteAction
	actionDir           string // the repository at the resolved commit, shared by the job's actions in it
	resolvedSha         string // set on the first step preparing the repository
	preStepStarted      bool
}

type actionDownload struct {
	dir, sha string
	err      error
	fetched  chan struct{}
}

var stepActionRemoteFetch = git.FetchAction

func (sar *stepActionRemote) fetchAction(ctx context.Context, remote *remoteAction, token string) (string, string, error) {
	cloneURL := remote.CloneURL(sar.RunContext.Config.DefaultActionURL())
	return stepActionRemoteFetch(ctx, sar.RunContext.Config.withInstanceAuth(git.NewGitCloneExecutorInput{
		URL: cloneURL,
		Ref: remote.Ref,
		Dir: filepath.Join(sar.RunContext.ActionCacheDir(), model.UsesHash(remote.downloadKey(sar.RunContext.Config.DefaultActionURL()))),
	}, token))
}

func (sar *stepActionRemote) skipsLocalCheckout(remote *remoteAction, github *model.GithubContext) bool {
	if !remote.checkout || sar.RunContext.Config.NoSkipCheckout {
		return false
	}
	repository, hasRepository := sar.Step.With["repository"]
	ref, hasRef := sar.Step.With["ref"]
	return (!hasRepository || repository == github.Repository) && (!hasRef || ref == github.Ref)
}

func (sar *stepActionRemote) prepareActionExecutor() common.Executor {
	return func(ctx context.Context) error {
		if sar.remoteAction != nil && sar.action != nil {
			// we are already good to run
			return nil
		}

		rc := sar.RunContext
		job := rc.topLevelRunContext()
		github := getStepGithubContext(ctx, sar)
		if sar.remoteAction == nil {
			source := rc.parentAction
			if source != nil {
				github.ActionRepository, github.ActionRef = source.Org+"/"+source.Repo, source.Ref
			}
			uses, err := rc.newExpressionEvaluator(ctx, rc.GetEnv(), rc.getJobContext(), github, "job").Interpolate(ctx, sar.Step.Uses)
			if err != nil {
				return fmt.Errorf("unable to interpolate uses: %w", err)
			}
			if call := job.caller; source == nil && call != nil && call.checkout.URL != "" && strings.HasPrefix(uses, "$/") {
				ownerURL, repo, _ := strings.CutLast(call.checkout.URL, "/")
				base, owner, _ := strings.CutLast(ownerURL, "/")
				source = &remoteAction{URL: base, Org: owner, Repo: repo, Ref: call.checkout.Ref}
			}
			if sar.remoteAction, err = newRemoteAction(uses, github, rc.Config.GitHubInstance, source); err != nil {
				return err
			}
		}

		if sar.skipsLocalCheckout(sar.remoteAction, github) {
			common.Logger(ctx).Debugf("Skipping local actions/checkout because workdir was already copied")
			return nil
		}
		key := sar.remoteAction.downloadKey(rc.Config.DefaultActionURL())
		download := job.actionDownloads[key]
		if download == nil {
			download = &actionDownload{}
			// For Gitea
			// github.Token, unlike Config.GetToken, survives the composite config copy, which nils Config.Secrets.
			download.dir, download.sha, download.err = sar.fetchAction(ctx, sar.remoteAction, github.Token)
			if job.actionDownloads == nil {
				job.actionDownloads = map[string]*actionDownload{}
			}
			job.actionDownloads[key] = download
		} else if download.fetched != nil {
			select {
			case <-download.fetched:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		sar.resolvedSha, download.sha = download.sha, ""
		var refErr *git.Error
		switch {
		case errors.As(download.err, &refErr) && errors.Is(download.err, git.ErrShortRef):
			return fmt.Errorf("unable to resolve action `%s`, the provided ref `%s` is the shortened version of a commit SHA, which is not supported. Please use the full commit SHA `%s` instead",
				sar.Step.Uses, sar.remoteAction.Ref, refErr.Commit())
		case download.err != nil:
			return download.err
		}
		sar.actionDir = download.dir

		unlock, err := git.AcquireCloneLock(ctx, sar.actionDir)
		if err != nil {
			return err
		}
		defer unlock()

		remoteReader := func(filename string) (io.Reader, io.Closer, error) {
			f, err := os.OpenInRoot(sar.actionDir, filepath.Join(sar.remoteAction.Path, filename))
			return f, f, err
		}

		sar.action, err = sar.readAction(ctx, sar.Step, sar.actionDir, sar.remoteAction.Path, remoteReader)
		return err
	}
}

func (sar *stepActionRemote) actionDownloadInfo() (reference, sha string) { // once per job, as actions/runner reports
	if sar.resolvedSha == "" {
		return "", ""
	}
	return fmt.Sprintf("%s/%s@%s", sar.remoteAction.Org, sar.remoteAction.Repo, sar.remoteAction.Ref), sar.resolvedSha
}

func (sar *stepActionRemote) pre() common.Executor {
	sar.env = map[string]string{}

	return common.NewPipelineExecutor(
		sar.prepareActionExecutor(),
		runStepExecutor(sar, stepStagePre, func(ctx context.Context) error {
			sar.preStepStarted = true
			return runActionHook(sar, stepStagePre)(ctx)
		}).If(hasPreStep(sar)).If(shouldRunPreStep(sar)))
}

func (sar *stepActionRemote) main() common.Executor {
	return common.NewPipelineExecutor(
		sar.prepareActionExecutor(),
		runStepExecutor(sar, stepStageMain, func(ctx context.Context) error {
			github := getStepGithubContext(ctx, sar)
			if sar.skipsLocalCheckout(sar.remoteAction, github) {
				printRunActionHeader(ctx, sar.Step, nil, sar.env, sar.RunContext)
				if sar.RunContext.Config.BindWorkdir {
					common.Logger(ctx).Debugf("Skipping local actions/checkout because you bound your workspace")
					return nil
				}
				copyToPath := path.Join(sar.RunContext.JobContainer.ToContainerPath(sar.RunContext.Config.Workdir), sar.Step.With["path"])
				return sar.RunContext.JobContainer.CopyDir(copyToPath, sar.RunContext.Config.Workdir+string(filepath.Separator)+".", sar.RunContext.Config.UseGitIgnore, false)(ctx)
			}

			return sar.runAction(sar)(ctx)
		}),
	)
}

func (sar *stepActionRemote) post() common.Executor {
	return runStepExecutor(sar, stepStagePost, runActionHook(sar, stepStagePost)).If(hasPostStep(sar)).If(shouldRunPostStep(sar))
}

func (sar *stepActionRemote) containerKey() string {
	return model.UsesHash(sar.remoteAction.URL + "/" + sar.remoteAction.Reference())
}

func (sar *stepActionRemote) getRunContext() *RunContext {
	return sar.RunContext
}

func (sar *stepActionRemote) actionIdentity() (string, string) {
	if sar.remoteAction == nil {
		return "", ""
	}
	return sar.remoteAction.Org + "/" + sar.remoteAction.Repo, sar.remoteAction.Ref
}

func (sar *stepActionRemote) getStepModel() *model.Step {
	return sar.Step
}

func (sar *stepActionRemote) getEnv() *map[string]string {
	return &sar.env
}

func (sar *stepActionRemote) getIfExpression(ctx context.Context, stage stepStage) string {
	switch stage {
	case stepStagePre:
		github := getStepGithubContext(ctx, sar)
		if sar.skipsLocalCheckout(sar.remoteAction, github) {
			// skip local checkout pre step
			return "false"
		}
		return sar.action.Runs.PreIf
	case stepStageMain:
		return sar.Step.If.Value
	case stepStagePost:
		return sar.action.Runs.PostIf
	}
	return ""
}

func (sar *stepActionRemote) getActionModel() *model.Action {
	return sar.action
}

func (sar *stepActionRemote) getCompositeRunContext(ctx context.Context, inputs map[string]string) *RunContext {
	if sar.compositeRunContext == nil {
		_, containerActionDir := getContainerActionPaths(sar)
		sar.compositeRunContext = newCompositeRunContext(ctx, sar.RunContext, sar, containerActionDir, inputs)
		sar.compositeRunContext.parentAction = sar.remoteAction
		sar.compositeSteps = sar.compositeRunContext.compositeExecutor(sar.action)
	} else {
		// Re-evaluate environment here. For remote actions the environment
		// need to be re-created for every stage (pre, main, post) as there
		// might be required context changes (inputs/outputs) while the action
		// stages are executed. (e.g. the output of another action is the
		// input for this action during the main stage, but the env
		// was already created during the pre stage)
		sar.compositeRunContext.setCompositeActionEnv(sar.env, inputs)
		sar.compositeRunContext.ExtraPath = sar.RunContext.ExtraPath
	}
	return sar.compositeRunContext
}

func (sar *stepActionRemote) getCompositeSteps() *compositeSteps {
	return sar.compositeSteps
}

type remoteAction struct {
	URL      string
	Org      string
	Repo     string
	Path     string
	Ref      string
	checkout bool
}

func (ra *remoteAction) downloadKey(defaultURL string) string {
	return ra.CloneURL(defaultURL) + "@" + ra.Ref
}

func (ra *remoteAction) CloneURL(u string) string {
	if ra.URL == "" {
		// keep an absolute local path as-is (used by tests to resolve actions from a local
		// repo); only bare host names get the https:// scheme prepended
		if !filepath.IsAbs(u) {
			u = withHTTPS(u)
		}
	} else {
		u = ra.URL
	}

	return fmt.Sprintf("%s/%s/%s", u, ra.Org, ra.Repo)
}

// Reference renders the action as {org}/{repo}[/path]@{ref}, omitting the download source, which
// can be interpolated from a secret.
func (ra *remoteAction) Reference() string {
	repo := fmt.Sprintf("%s/%s", ra.Org, ra.Repo)
	if ra.Path != "" {
		repo = fmt.Sprintf("%s/%s", repo, ra.Path)
	}
	return fmt.Sprintf("%s@%s", repo, ra.Ref)
}

// newRemoteAction resolves `self:` on instanceURL and `$/` in the enclosing composite action, else the workflow's repo and commit.
func newRemoteAction(action string, github *model.GithubContext, instanceURL string, parent *remoteAction) (*remoteAction, error) {
	uses, err := model.ParseActionUses(action)
	if err != nil {
		return nil, err
	}
	uses.Path = strings.TrimLeft(uses.Path, "/") // an empty segment is valid, as in owner/repo//path@ref
	if uses.Path != "" && !filepath.IsLocal(uses.Path) {
		return nil, fmt.Errorf("action path %q is outside the repository", uses.Path)
	}
	ra := &remoteAction{URL: uses.URL, Org: uses.Owner, Repo: uses.Repo, Path: uses.Path, Ref: uses.Ref}
	ra.checkout = uses.Owner == "actions" && uses.Repo == "checkout" && (&model.Step{Uses: ra.Reference()}).Type() == model.StepTypeUsesActionRemote
	switch uses.Kind {
	case model.ActionUsesInstance:
		if instanceURL == "" {
			return nil, fmt.Errorf("unable to resolve %q without a Gitea instance", action)
		}
		ra.URL = instanceURL
		if !strings.Contains(instanceURL, "://") {
			ra.URL = "https://" + instanceURL
		}
	case model.ActionUsesSelfRepo:
		if parent != nil {
			ra.URL, ra.Org, ra.Repo, ra.Ref = parent.URL, parent.Org, parent.Repo, parent.Ref
			break
		}
		ra.Org, ra.Repo, _ = strings.Cut(github.Repository, "/")
		ra.URL, ra.Ref = github.ServerURL, github.Sha
		if ra.URL == "" {
			return nil, fmt.Errorf("unable to resolve %q without a Gitea instance", action)
		}
		if ra.Org == "" || ra.Repo == "" || ra.Ref == "" {
			return nil, fmt.Errorf("unable to resolve %q without a repository and commit", action)
		}
	}
	return ra, nil
}

func safeFilename(s string) string {
	return strings.NewReplacer(
		`<`, "-",
		`>`, "-",
		`:`, "-",
		`"`, "-",
		`/`, "-",
		`\`, "-",
		`|`, "-",
		`?`, "-",
		`*`, "-",
	).Replace(s)
}
