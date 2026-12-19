// Copyright 2023 The Gitea Authors. All rights reserved.
// Copyright 2019 nektos
// SPDX-License-Identifier: MIT

package cmd

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"gitea.com/gitea/runner/act/artifactcache"
	"gitea.com/gitea/runner/act/artifacts"
	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/git"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/act/runner"
	"gitea.com/gitea/runner/internal/app/run"
	"gitea.com/gitea/runner/internal/pkg/config"

	"gitea.dev/actionslib/pkg/model"
	"github.com/joho/godotenv"
	"github.com/moby/moby/api/types/container"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type executeArgs struct {
	runList               bool
	job                   string
	event                 string
	eventpath             string
	workdir               string
	workflowsPath         string
	noWorkflowRecurse     bool
	autodetectEvent       bool
	forcePull             bool
	forceRebuild          bool
	jsonLogger            bool
	inputs                []string
	inputfile             string
	envs                  []string
	envfile               string
	secrets               []string
	vars                  []string
	defaultActionsURL     string
	insecureSecrets       bool
	privileged            bool
	usernsMode            string
	containerArchitecture string
	containerDaemonSocket string
	useGitIgnore          bool
	containerCapAdd       []string
	containerCapDrop      []string
	containerOptions      string
	artifactServerPath    string
	artifactServerAddr    string
	artifactServerPort    string
	noSkipCheckout        bool
	noNodeDownload        bool
	debug                 bool
	dryrun                bool
	image                 string
	network               string
	githubInstance        string
	toolCacheMode         string
}

// sharedToolCache reports whether mode mounts one tool cache for every job.
func sharedToolCache(mode string) (bool, error) {
	if !slices.Contains(config.ToolCacheModes, mode) {
		return false, fmt.Errorf("invalid --tool-cache-mode %q: must be one of %q", mode, config.ToolCacheModes)
	}
	return mode == config.ToolCacheModeShared, nil
}

// WorkflowsPath returns path to workflow file(s)
func (i *executeArgs) WorkflowsPath() string {
	return i.resolve(i.workflowsPath)
}

// Envfile returns path to .env
func (i *executeArgs) Envfile() string {
	return i.resolve(i.envfile)
}

// Inputfile returns path to .env-format inputfile
func (i *executeArgs) Inputfile() string {
	return i.resolve(i.inputfile)
}

func (i *executeArgs) LoadSecrets() map[string]string {
	s := make(map[string]string)
	for _, secretPair := range i.secrets {
		secretPairParts := strings.SplitN(secretPair, "=", 2)
		secretPairParts[0] = strings.ToUpper(secretPairParts[0])
		if strings.EqualFold(s[secretPairParts[0]], secretPairParts[0]) {
			logging.Errorf("Secret %s is already defined (secrets are case insensitive)", secretPairParts[0])
		}
		if len(secretPairParts) == 2 {
			s[secretPairParts[0]] = secretPairParts[1]
		} else if env, ok := os.LookupEnv(secretPairParts[0]); ok && env != "" {
			s[secretPairParts[0]] = env
		} else {
			fmt.Printf("Provide value for '%s': ", secretPairParts[0])
			val, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Println()
			if err != nil {
				logging.Errorf("failed to read input: %v", err)
				os.Exit(1)
			}
			s[secretPairParts[0]] = string(val)
		}
	}
	return s
}

func readEnvs(path string, envs map[string]string) bool {
	if _, err := os.Stat(path); err == nil {
		env, err := godotenv.Read(path)
		if err != nil {
			logging.Errorf("Error loading from %s: %v", path, err)
			os.Exit(1)
		}
		maps.Copy(envs, env)
		return true
	}
	return false
}

func (i *executeArgs) LoadVars() map[string]string {
	return parseKVAndFile(i.vars, "")
}

func (i *executeArgs) LoadInputs() map[string]string {
	return parseKVAndFile(i.inputs, i.Inputfile())
}

// eventJSON assembles the payload the run is triggered with, the `--input` values overriding
// the inputs the `--eventpath` file carries.
func (i *executeArgs) eventJSON() (string, error) {
	payload := []byte("{}")
	if path := i.resolve(i.eventpath); path != "" {
		var err error
		if payload, err = os.ReadFile(path); err != nil {
			return "", fmt.Errorf("failed to read %s: %w", path, err)
		}
	}

	cliInputs := i.LoadInputs()
	if len(cliInputs) == 0 {
		return string(payload), nil
	}

	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return "", fmt.Errorf("failed to parse event payload: %w", err)
	}
	if event == nil { // a JSON `null` payload unmarshals into a nil map
		event = make(map[string]any)
	}
	inputs, ok := event["inputs"].(map[string]any)
	if !ok {
		inputs = make(map[string]any)
	}
	for name, value := range cliInputs {
		inputs[name] = value
	}
	event["inputs"] = inputs

	merged, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("failed to marshal event payload: %w", err)
	}
	return string(merged), nil
}

func (i *executeArgs) LoadEnvs(cacheURL string) map[string]string {
	envs := parseKVAndFile(i.envs, i.Envfile())
	envs["ACTIONS_CACHE_URL"] = cacheURL + "/"
	// The same server answers cache v2, which docker buildx reads from the results origin alone.
	envs["ACTIONS_RESULTS_URL"] = cmp.Or(envs["ACTIONS_RESULTS_URL"], cacheURL)
	envs[runner.CacheServiceV2Env] = "true"
	return envs
}

func parseKVAndFile(rawKVs []string, filePath string) map[string]string {
	result := make(map[string]string)
	_ = readEnvs(filePath, result)

	for _, raw := range rawKVs {
		key, value, _ := strings.Cut(raw, "=")
		result[key] = value
	}
	return result
}

// Workdir returns path to workdir
func (i *executeArgs) Workdir() string {
	return i.resolve(".")
}

func (i *executeArgs) resolve(path string) string {
	basedir, err := filepath.Abs(i.workdir)
	if err != nil {
		logging.Error(err)
		os.Exit(1)
	}
	if path == "" {
		return path
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(basedir, path)
	}
	return path
}

func printList(out io.Writer, plan *model.Plan) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "Stage\tJob ID\tJob name\tWorkflow name\tWorkflow file\tEvents")
	jobs := map[string]bool{}
	duplicateJobIDs := false
	for i, stage := range plan.Stages {
		for _, job := range stage.Runs {
			duplicateJobIDs = duplicateJobIDs || jobs[job.JobID]
			jobs[job.JobID] = true
			fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\n", i, job.JobID, job.String(),
				job.Workflow.Name, job.Workflow.File, strings.Join(job.Workflow.On(), ","))
		}
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if duplicateJobIDs {
		_, err := fmt.Fprintln(out, "\nDetected multiple jobs with the same job ID, use `-W` to specify the workflow file.")
		return err
	}
	return nil
}

func (i *executeArgs) plan(planner model.WorkflowPlanner) (*model.Plan, string, error) {
	event := i.event
	if event == "" && (!i.runList || i.autodetectEvent) {
		events := planner.GetEvents()
		if len(events) == 1 || i.autodetectEvent && len(events) > 0 {
			event = events[0]
		}
		if !i.runList && event == "" {
			event = "push"
		}
	}

	var plan *model.Plan
	var err error
	switch {
	case i.job != "":
		logging.Infof("Planning job: %s", i.job)
		plan, err = planner.PlanJob(i.job)
	case event != "":
		logging.Infof("Planning jobs for event: %s", event)
		plan, err = planner.PlanEvent(event)
	default:
		logging.Info("Planning all jobs")
		plan, err = planner.PlanAll()
	}
	return plan, event, err
}

func execCacheRepo(ctx context.Context, workdir string) string {
	gitValue := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workdir
		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.Contains(git.LocalEnvVars, strings.ToUpper(name))
		})
		value, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(value))
	}
	origin := gitValue("remote", "get-url", "origin")
	if origin == "" {
		return cmp.Or(gitValue("rev-parse", "--path-format=absolute", "--git-common-dir"), workdir)
	}
	if parsed, err := url.Parse(origin); err == nil && parsed.IsAbs() && parsed.Host != "" {
		parsed.User = nil
		origin = parsed.String()
	} else if !filepath.IsAbs(origin) {
		if host, _, scp := strings.Cut(origin, ":"); !scp || strings.ContainsAny(host, `/\`) {
			origin = filepath.Join(gitValue("rev-parse", "--show-toplevel"), origin)
		} else if strings.Contains(host, "@") {
			_, origin, _ = strings.Cut(origin, "@")
		}
	}
	return fmt.Sprintf("git:%x", sha256.Sum256([]byte(origin)))
}

func planWorkflows(plan *model.Plan) []*model.Workflow {
	var workflows []*model.Workflow
	seen := map[*model.Workflow]bool{}
	for _, stage := range plan.Stages {
		for _, job := range stage.Runs {
			if !seen[job.Workflow] {
				seen[job.Workflow] = true
				workflows = append(workflows, job.Workflow)
			}
		}
	}
	return workflows
}

var execProxyPassword = regexp.MustCompile(`(?i)^https?_proxy=(?:[^:/?#]+://)?[^:/?#]*:([^/?#]+)@`)

func execProxyMasks(env map[string]string) []string {
	entries := os.Environ()
	for name, value := range env {
		entries = append(entries, name+"="+value)
	}
	var masks []string
	for _, entry := range entries {
		if match := execProxyPassword.FindStringSubmatch(entry); match != nil {
			decoded, _ := url.PathUnescape(match[1])
			masks = common.AppendUnique(masks, []string{match[1], cmp.Or(decoded, match[1])})
		}
	}
	return masks
}

func (i *executeArgs) runnerConfig(eventName string, env, proxyEnv map[string]string, maxLifetime time.Duration, sharedToolCache bool) (*runner.Config, error) {
	eventJSON, err := i.eventJSON()
	if err != nil {
		return nil, err
	}

	return &runner.Config{
		Workdir:                           i.Workdir(),
		BindWorkdir:                       false,
		ForcePull:                         i.forcePull,
		ForceRebuild:                      i.forceRebuild,
		JSONLogger:                        i.jsonLogger,
		Env:                               env,
		ProxyEnv:                          proxyEnv,
		Vars:                              i.LoadVars(),
		Secrets:                           i.LoadSecrets(),
		ExtraMasks:                        execProxyMasks(env),
		InsecureSecrets:                   i.insecureSecrets,
		Privileged:                        i.privileged,
		UsernsMode:                        i.usernsMode,
		ContainerArchitecture:             i.containerArchitecture,
		ContainerDaemonSocket:             i.containerDaemonSocket,
		UseGitIgnore:                      i.useGitIgnore,
		GitHubInstance:                    i.githubInstance,
		ContainerCapAdd:                   i.containerCapAdd,
		ContainerCapDrop:                  i.containerCapDrop,
		ContainerOptions:                  i.containerOptions,
		NoSkipCheckout:                    i.noSkipCheckout,
		NoNodeDownload:                    i.noNodeDownload,
		EventName:                         eventName,
		EventJSON:                         eventJSON,
		ContainerNamePrefix:               "GITEA-ACTIONS-TASK-" + eventName,
		ContainerMaxLifetime:              maxLifetime,
		ContainerNetworkMode:              container.NetworkMode(i.network),
		DefaultActionInstance:             i.defaultActionsURL,
		DefaultActionInstanceIsSelfHosted: i.defaultActionsURL != "" && i.defaultActionsURL != "https://github.com",
		PlatformPicker: func(_ []string) string {
			return i.image
		},
		ValidVolumes:    []string{"**"}, // All volumes are allowed for `exec` command
		SharedToolCache: sharedToolCache,
	}, nil
}

func runExec(ctx context.Context, execArgs *executeArgs) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		planner, err := model.NewWorkflowPlanner(execArgs.WorkflowsPath(), execArgs.noWorkflowRecurse)
		if err != nil {
			return err
		}

		plan, eventName, err := execArgs.plan(planner)
		if err != nil {
			return err
		}
		if execArgs.runList {
			return printList(cmd.OutOrStdout(), plan)
		}

		maxLifetime := 3 * time.Hour
		if deadline, ok := ctx.Deadline(); ok {
			maxLifetime = time.Until(deadline)
		}

		addr := execArgs.artifactServerAddr
		if addr == "" {
			ip := common.GetOutboundIP()
			if ip == nil {
				return errors.New("unable to determine outbound IP address")
			}
			addr = ip.String()
		}
		// init a cache server
		handler, err := artifactcache.StartHandler(artifactcache.Options{
			Policy: run.CachePolicy(&config.Config{Cache: config.DefaultCache()}),
			Logger: logging.Default().With("module", "cache_request"),
		})
		if err != nil {
			return err
		}
		defer handler.Close()
		cacheURL := handler.ExternalURL()
		logging.Infof("cache handler listens on: %v", cacheURL)

		artifactPath := execArgs.artifactServerPath
		if artifactPath == "" {
			artifactPath, err = os.MkdirTemp("", "gitea-act-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(artifactPath)
		}

		env := execArgs.LoadEnvs(cacheURL)

		// no service aliases: exec builds one config for the whole plan
		run.BypassProxyForDockerHost(os.Getenv("DOCKER_HOST"))
		proxyEnv := run.JobProxyEnv(env, env["ACTIONS_CACHE_URL"], nil)
		maps.Copy(env, proxyEnv)

		shared, err := sharedToolCache(execArgs.toolCacheMode)
		if err != nil {
			return err
		}

		// run the plan
		config, err := execArgs.runnerConfig(eventName, env, proxyEnv, maxLifetime, shared)
		if err != nil {
			return err
		}

		config.Env["ACT_EXEC"] = "true"
		config.Token = cmp.Or(config.Secrets["GITEA_TOKEN"], config.Secrets["GITHUB_TOKEN"])

		if !execArgs.debug {
			logLevel := logging.LevelInfo
			config.JobLoggerLevel = &logLevel
		}

		scope := artifactcache.JobCredential{Repo: execCacheRepo(ctx, config.Workdir)}
		return artifacts.Serve(ctx, artifactPath, addr, execArgs.artifactServerPort, func(server *artifacts.Server) error {
			scope.Results = "http://" + net.JoinHostPort(addr, server.Port)
			workflows := planWorkflows(plan)
			providedToken := env["ACTIONS_RUNTIME_TOKEN"]
			if providedToken != "" && len(workflows) > 1 {
				return errors.New("ACTIONS_RUNTIME_TOKEN requires a single workflow, select one with --workflows")
			}
			env["ACTIONS_RUNTIME_URL"] = cmp.Or(env["ACTIONS_RUNTIME_URL"], scope.Results+"/")
			runID := cmp.Or(env["GITHUB_RUN_ID"], "1")
			env["GITHUB_RUN_ID"] = runID
			config.RuntimeTokens = make(map[*model.Workflow]string, len(workflows))
			sameFile := map[string]int{}
			var nextRun func(string) error
			nextRun = func(token string) error {
				if token != "" {
					defer handler.RegisterJob(token, scope)()
					config.RuntimeTokens[workflows[0]] = token
					config.ExtraMasks = append(config.ExtraMasks, token)
					workflows = workflows[1:]
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if len(workflows) > 0 {
					file := workflows[0].File
					sameFile[file]++
					return server.WithRun(runID, fmt.Sprintf("%s/%s/%d", runID, file, sameFile[file]), providedToken, maxLifetime, nextRun)
				}
				r, err := runner.New(config)
				if err != nil {
					return err
				}
				return r.NewPlanExecutor(plan)(common.WithDryrun(ctx, execArgs.dryrun))
			}
			return nextRun("")
		})
	}
}

func defaultExecSocket(path string) string {
	if host := os.Getenv("DOCKER_HOST"); host == "unix://"+path || host == "" && runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
			return "-"
		}
	}
	return path
}

func loadExecCmd(ctx context.Context) *cobra.Command {
	execArg := executeArgs{}

	execCmd := &cobra.Command{
		Use:   "exec",
		Short: "Run workflow locally.",
		Args:  cobra.MaximumNArgs(20),
		RunE:  runExec(ctx, &execArg),
	}

	execCmd.Flags().BoolVarP(&execArg.runList, "list", "l", false, "list workflows")
	execCmd.Flags().StringVarP(&execArg.job, "job", "j", "", "run a specific job ID; when several workflow files define that job, also pass --workflows/-W to select the file")
	execCmd.Flags().StringVarP(&execArg.event, "event", "E", "", "run a event name")
	execCmd.Flags().StringVarP(&execArg.eventpath, "eventpath", "e", "", "path to a JSON event payload file exposed as the event that triggered the workflow")
	execCmd.PersistentFlags().StringVarP(&execArg.workflowsPath, "workflows", "W", "./.gitea/workflows/", "path to workflow file(s)")
	execCmd.PersistentFlags().StringVarP(&execArg.workdir, "directory", "C", ".", "working directory")
	execCmd.PersistentFlags().BoolVarP(&execArg.noWorkflowRecurse, "no-recurse", "", false, "Flag to disable running workflows from subdirectories of specified path in '--workflows'/'-W' flag")
	execCmd.Flags().BoolVarP(&execArg.autodetectEvent, "detect-event", "", false, "Use first event type from workflow as event that triggered the workflow")
	execCmd.Flags().BoolVarP(&execArg.forcePull, "pull", "p", false, "pull docker image(s) even if already present")
	execCmd.Flags().BoolVarP(&execArg.forceRebuild, "rebuild", "", false, "rebuild local action docker image(s) even if already present")
	execCmd.PersistentFlags().BoolVar(&execArg.jsonLogger, "json", false, "Output logs in json format")
	execCmd.Flags().StringArrayVarP(&execArg.inputs, "input", "", []string{}, "set an input the workflow declares under its workflow_dispatch or workflow_call trigger, others stay invisible to the inputs context (e.g. --input name=bar; can be specified multiple times with highest precedence)")
	execCmd.Flags().StringVarP(&execArg.inputfile, "input-file", "", "", "path to an .env-format file containing key=value pairs as baseline workflow inputs (override event inputs)")
	execCmd.Flags().StringArrayVarP(&execArg.envs, "env", "", []string{}, "env to make available to actions with optional value (e.g. --env myenv=foo or --env myenv; override env-file)")
	execCmd.PersistentFlags().StringVarP(&execArg.envfile, "env-file", "", ".env", "environment file to read and use as env in the containers")
	execCmd.Flags().StringArrayVarP(&execArg.secrets, "secret", "s", []string{}, "secret to make available to actions with optional value (e.g. -s mysecret=foo or -s mysecret)")
	execCmd.Flags().StringArrayVarP(&execArg.vars, "var", "", []string{}, "variable to make available to actions with optional value (e.g. --var myvar=foo or --var myvar)")
	execCmd.PersistentFlags().BoolVarP(&execArg.insecureSecrets, "insecure-secrets", "", false, "NOT RECOMMENDED! Doesn't hide secrets while printing logs.")
	execCmd.Flags().BoolVar(&execArg.privileged, "privileged", false, "use privileged mode")
	execCmd.Flags().StringVar(&execArg.usernsMode, "userns", "", "user namespace to use")
	execCmd.PersistentFlags().StringVarP(&execArg.containerArchitecture, "container-architecture", "", "", "Architecture which should be used to run containers, e.g.: linux/amd64. If not specified, will use host default architecture. Requires Docker server API Version 1.41+. Ignored on earlier Docker server platforms.")
	execCmd.PersistentFlags().StringVarP(&execArg.containerDaemonSocket, "container-daemon-socket", "", defaultExecSocket("/var/run/docker.sock"), "Docker daemon socket to mount in containers (defaults to /var/run/docker.sock when available locally or using another Docker host, - disables the mount)")
	execCmd.Flags().BoolVar(&execArg.useGitIgnore, "use-gitignore", true, "Controls whether paths specified in .gitignore should be copied into container")
	execCmd.Flags().StringArrayVarP(&execArg.containerCapAdd, "container-cap-add", "", []string{}, "kernel capabilities to add to the workflow containers (e.g. --container-cap-add SYS_PTRACE)")
	execCmd.Flags().StringArrayVarP(&execArg.containerCapDrop, "container-cap-drop", "", []string{}, "kernel capabilities to remove from the workflow containers (e.g. --container-cap-drop SYS_PTRACE)")
	execCmd.Flags().StringVarP(&execArg.containerOptions, "container-opts", "", "", "container options")
	execCmd.PersistentFlags().StringVarP(&execArg.artifactServerPath, "artifact-server-path", "", "", "Defines the path where the artifact server stores uploads and retrieves downloads from, outside the workspace that jobs copy. Defaults to a temporary directory removed on exit.")
	execCmd.PersistentFlags().StringVarP(&execArg.artifactServerAddr, "artifact-server-addr", "", "", "Defines the address where the artifact server listens")
	execCmd.PersistentFlags().StringVarP(&execArg.artifactServerPort, "artifact-server-port", "", "34567", "Defines the port where the artifact server listens")
	execCmd.PersistentFlags().StringVarP(&execArg.defaultActionsURL, "default-actions-url", "", "https://github.com", "Defines the default url of action instance.")
	execCmd.PersistentFlags().BoolVarP(&execArg.noSkipCheckout, "no-skip-checkout", "", false, "Do not skip actions/checkout")
	execCmd.PersistentFlags().BoolVarP(&execArg.noNodeDownload, "no-node-download", "", false, "Run JavaScript actions and hashFiles() with the node on PATH instead of a downloaded Node.js")
	execCmd.PersistentFlags().BoolVarP(&execArg.debug, "debug", "d", false, "enable debug log")
	execCmd.PersistentFlags().BoolVarP(&execArg.dryrun, "dryrun", "n", false, "dryrun mode")
	execCmd.PersistentFlags().StringVarP(&execArg.image, "image", "i", config.DefaultImage, "Docker image to use. Use \"kubernetes://<image>\" to run it as a pod, \"-self-hosted\" to run directly on the host.")
	execCmd.PersistentFlags().StringVarP(&execArg.toolCacheMode, "tool-cache-mode", "", config.ToolCacheModeNone, "What to mount at RUNNER_TOOL_CACHE: none, or shared to reuse one tool cache across runs")
	execCmd.PersistentFlags().StringVarP(&execArg.network, "network", "", "", "Specify the network to which the container will connect")
	execCmd.PersistentFlags().StringVarP(&execArg.githubInstance, "gitea-instance", "", "", "Gitea instance to use.")

	return execCmd
}
