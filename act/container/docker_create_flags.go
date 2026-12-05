// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build !(WITHOUT_DOCKER || !(linux || darwin || windows || netbsd || freebsd))

package container

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"gitea.com/gitea/runner/act/common/logging"

	"github.com/docker/cli/opts"
	"github.com/kballard/go-shellquote"
	"github.com/spf13/pflag"
)

const (
	pullPolicyAlways  = "always"
	pullPolicyMissing = "missing"
	pullPolicyNever   = "never"
)

var (
	errInvalidRunnerOptions = errors.New("invalid runner container options")
	pullPolicies            = []string{pullPolicyAlways, pullPolicyMissing, pullPolicyNever}
)

// createFlags are the flags docker/cli registers on the `create` and `run` commands
// instead of in addFlags, so they are not part of containerOptions.
type createFlags struct {
	platform     string
	pull         string
	name         string
	useAPISocket bool
}

func registerCreateFlags(flags *pflag.FlagSet) *createFlags {
	cf := new(createFlags)
	flags.StringVar(&cf.platform, "platform", "", "Set platform if server is multi-platform capable")
	flags.StringVar(&cf.pull, "pull", pullPolicyMissing, `Pull image before creating ("always", "missing", "never")`)
	flags.StringVar(&cf.name, "name", "", "Assign a name to the container")
	flags.BoolVar(&cf.useAPISocket, "use-api-socket", false, "Bind mount Docker API socket and required auth")
	// Accepted without effect: pull progress is only logged at debug level, and docker
	// no longer implements content trust.
	flags.BoolP("quiet", "q", false, "Suppress the pull output")
	flags.Bool("disable-content-trust", true, "Skip image verification (deprecated)")
	return cf
}

// parseContainerOptions parses a container options string. The flags are returned even
// on error, holding whatever was read before the failure.
func parseContainerOptions(options string) (*pflag.FlagSet, *containerOptions, *createFlags, error) {
	flags := pflag.NewFlagSet("container_flags", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	copts := addFlags(flags)
	copts.env = opts.NewListOpts(validateEnv) // addFlags registered this field's address, so the swap takes effect
	cf := registerCreateFlags(flags)

	args, err := shellquote.Split(options)
	if err == nil {
		err = flags.Parse(args)
	}
	return flags, copts, cf, err
}

// createFlagsFromOptions reads the create-level flags that have to be known before the
// container is created. Malformed options keep the defaults here and are reported by
// mergeContainerConfigs at create time.
func createFlagsFromOptions(options string) *createFlags {
	_, _, cf, _ := parseContainerOptions(options)
	return cf
}

// validateEnv is opts.ValidateEnv without its lookup of a bare name in the runner's environment.
func validateEnv(val string) (string, error) {
	if name, _, _ := strings.Cut(val, "="); name == "" {
		return "", errors.New("invalid environment variable: " + val)
	}
	return val, nil
}

func applyWorkflowOptions(flags *pflag.FlagSet, runner *containerOptions, options string, privileged bool, logger *logging.Logger) error {
	if flags.ArgsLenAtDash() >= 0 {
		return nil
	}
	args, err := shellquote.Split(options)
	if err != nil {
		return err
	}
	cpuCeiling := runner.cpus > 0 || runner.cpuQuota > 0
	fixed := map[string]bool{
		"user":       flags.Changed("user"),
		"read-only":  runner.readonlyRootfs,
		"cpus":       runner.cpuQuota > 0, // docker refuses it next to a quota
		"cpu-quota":  cpuCeiling,
		"cpu-period": cpuCeiling,
	}
	return flags.ParseAll(args, func(flag *pflag.Flag, value string) error {
		if fixed[flag.Name] {
			return nil
		}
		switch flag.Name {
		case "env-file", "label-file":
			return fmt.Errorf("container option --%s reads files from the runner and is not allowed in a workflow", flag.Name)
		case "security-opt":
			key, profile, _ := strings.Cut(strings.Replace(value, ":", "=", 1), "=")
			if !privileged && key == "seccomp" && profile != "" && profile != seccompProfileDefault && profile != seccompProfileUnconfined {
				logger.Warnf("container option %q in the workflow is not allowed when privileged mode is disabled and will be ignored", "--security-opt")
				return nil
			}
		}
		return flags.Set(flag.Name, value)
	})
}

func cappedLimit[T ~int64](requested, ceiling T) T {
	if ceiling > 0 && (requested <= 0 || requested > ceiling) {
		return ceiling
	}
	return requested
}

func invalidRunnerOptions(err error) error {
	logging.Errorf("%v: %v", errInvalidRunnerOptions, err)
	return errInvalidRunnerOptions
}

func (cf *createFlags) validate() error {
	if !slices.Contains(pullPolicies, cf.pull) {
		return fmt.Errorf("invalid --pull option %q: must be one of %q", cf.pull, pullPolicies)
	}

	if cf.useAPISocket {
		return errors.New("--use-api-socket is not supported, use the runner's container.docker_host setting to expose a docker socket")
	}

	return nil
}
