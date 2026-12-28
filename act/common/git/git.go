// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2022 The nektos/act Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.com/gitea/runner/act/common"
	"gitea.com/gitea/runner/act/common/logging"
	"gitea.com/gitea/runner/internal/pkg/lock"
	"gitea.com/gitea/runner/internal/pkg/process"
)

var (
	codeCommitHTTPRegex = regexp.MustCompile(`^https?://git-codecommit\.(.+)\.amazonaws.com/v1/repos/(.+)$`)
	codeCommitSSHRegex  = regexp.MustCompile(`ssh://git-codecommit\.(.+)\.amazonaws.com/v1/repos/(.+)$`)
	hexRefRegex         = regexp.MustCompile(`^[0-9a-fA-F]+$`)

	LocalEnvVars = []string{ // `git rev-parse --local-env-vars`, inherited ones point git at another repository
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_OBJECT_DIRECTORY",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE", "GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS",
		"GIT_REPLACE_REF_BASE", "GIT_PREFIX", "GIT_SHALLOW_FILE", "GIT_COMMON_DIR",
	}

	cloneLocks lock.Keyed[string] // key: clone target directory

	ErrShortRef = errors.New("short SHA references are not supported")
)

// AcquireCloneLock serializes access to dir across runner processes, or within this one where no lock file can be created. Readers of dir need at least AcquireCloneReadLock.
func AcquireCloneLock(ctx context.Context, dir string) (func(), error) {
	return acquireCloneLock(ctx, dir, lock.TryLock)
}

func AcquireCloneReadLock(ctx context.Context, dir string) (func(), error) {
	return acquireCloneLock(ctx, dir, lock.TryRLock)
}

func acquireCloneLock(ctx context.Context, dir string, tryLock func(string) (func() error, error)) (func(), error) {
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	for ctx.Err() == nil {
		release, err := tryLock(dir)
		if err == nil {
			return func() { _ = release() }, nil
		}
		if !errors.Is(err, lock.ErrLocked) {
			return cloneLocks.LockContext(ctx, dir)
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, ctx.Err()
}

type Error struct {
	err    error
	commit string
}

func (e *Error) Error() string  { return e.err.Error() }
func (e *Error) Unwrap() error  { return e.err }
func (e *Error) Commit() string { return e.commit }

// FindGitRevision get the current git revision
func FindGitRevision(ctx context.Context, file string) (string, error) {
	logger := common.Logger(ctx)
	sha, err := gitOutput(ctx, file, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		logger.WithError(err).Error("path", file, "not located inside a git repository")
		return "", err
	}
	if len(sha) < 7 {
		return "", errors.New("HEAD could not be resolved")
	}
	logger.Debugf("Found revision: %s", sha)
	return sha, nil
}

// FindGitRef get the current git ref
func FindGitRef(ctx context.Context, file string) (string, error) {
	logger := common.Logger(ctx)
	logger.Debugf("Loading revision from git directory")
	revision, err := FindGitRevision(ctx, file)
	if err != nil {
		return "", err
	}
	logger.Debugf("HEAD points to '%s'", revision)

	refs, err := gitOutput(ctx, file, "for-each-ref", "--points-at=HEAD", "--format=%(refname)", "refs/tags", "refs/heads")
	if err != nil {
		return "", err
	}
	var tag, branch string
	for ref := range strings.FieldsSeq(refs) {
		switch {
		case strings.HasPrefix(ref, "refs/tags/"):
			tag = ref
		case strings.HasPrefix(ref, "refs/heads/"):
			branch = ref
		}
	}
	if tag != "" {
		return tag, nil
	}
	if branch != "" {
		return branch, nil
	}
	return "", fmt.Errorf("failed to identify reference (tag/branch) for the checked-out revision '%s'", revision)
}

// FindGithubRepo get the repo
func FindGithubRepo(ctx context.Context, file string) (string, error) {
	url, err := findGitRemoteURL(ctx, file, false)
	if err != nil {
		return "", err
	}
	return findGitSlug(url)
}

func findGitRemoteURL(ctx context.Context, file string, scrub bool) (string, error) {
	urls, err := gitOutput(ctx, file, "config", "--get-all", "remote.origin.url") // `remote get-url` applies insteadOf
	if err != nil {
		return "", err
	}
	if urls == "" {
		return "", errors.New("remote 'origin' exists but has no URL")
	}
	first, others, _ := strings.Cut(urls, "\n")
	origin := NewGitCloneExecutorInput{URL: first}
	if scrub && strings.Contains(urls, "@") {
		if err := origin.stripUserinfo(); err != nil {
			return "", err
		}
		if origin.userinfo != nil || strings.Contains(others, "@") {
			_, _ = runGit(ctx, file, nil, "config", "--local", "--replace-all", "remote.origin.url", origin.URL)
		}
	}
	return origin.URL, nil
}

func findGitSlug(remoteURL string) (string, error) {
	if matches := codeCommitHTTPRegex.FindStringSubmatch(remoteURL); matches != nil {
		return matches[2], nil
	} else if matches := codeCommitSSHRegex.FindStringSubmatch(remoteURL); matches != nil {
		return matches[2], nil
	}
	if host, repoPath, ok := strings.Cut(remoteURL, ":"); ok && filepath.VolumeName(remoteURL) == "" && !strings.Contains(host, "/") && !strings.HasPrefix(repoPath, "//") {
		remoteURL = "ssh://" + host + "/" + repoPath // scp-like [user@]host:path
	}
	parsed, err := url.Parse(remoteURL)
	if err != nil {
		return "", errors.New("cannot parse the origin remote URL")
	}
	owner, repo := path.Split(strings.TrimSuffix(strings.Trim(parsed.Path, "/"), ".git"))
	owner = path.Base(owner)
	if parsed.Host == "" || repo == "" || owner == "." || owner == "/" {
		return "", errors.New("cannot determine owner and repository from the origin remote URL")
	}
	return owner + "/" + repo, nil
}

// NewGitCloneExecutorInput the input for the NewGitCloneExecutor
type NewGitCloneExecutorInput struct {
	URL         string
	Ref         string
	Dir         string
	Token       string
	OfflineMode bool
	VerifyRead  bool
	userinfo    *url.Userinfo

	// Depth limits the clone/fetch to the given number of commits from the tip of the requested ref.
	// 0 for full clone.
	Depth int

	// For Gitea
	InsecureSkipTLS               bool
	ClientCertFile, ClientKeyFile string            // PEM, absolute as git runs in other directories
	CAFile                        string            // PEM, absolute, replaces git's CA bundle
	Transport                     http.RoundTripper // for FetchAction's archive downloads, nil for http.DefaultTransport
}

func (input *NewGitCloneExecutorInput) stripUserinfo() error {
	if strings.Contains(input.URL, "://") {
		source, err := url.Parse(input.URL)
		if err != nil {
			return errors.New("invalid clone URL")
		}
		if _, hasPassword := source.User.Password(); hasPassword {
			input.userinfo, source.User = source.User, nil
			input.URL = source.String()
		}
	}
	return nil
}

// CloneIfRequired reports whether an existing local clone was reused.
func CloneIfRequired(ctx context.Context, input NewGitCloneExecutorInput, logger *logging.Logger) (bool, error) {
	if err := input.stripUserinfo(); err != nil {
		return false, err
	}
	var origin string
	gitDir := filepath.Join(input.Dir, ".git")
	_, err := os.Stat(gitDir) // without it git would discover a repository around Dir
	if err == nil && !input.OfflineMode {
		err = findStaleLock(gitDir)
	}
	if err == nil {
		origin, err = findGitRemoteURL(ctx, input.Dir, true)
	}
	if err == nil && origin == input.URL {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil { // a cancelled origin lookup must not discard a valid clone
		return false, ctxErr
	}
	if err == nil {
		logger.Debugf("Removing cached clone at %s because its origin URL changed", input.Dir)
	} else if _, statErr := os.Stat(input.Dir); statErr == nil {
		logger.Debugf("Removing cached clone at %s because it cannot be reused: %v", input.Dir, err)
	}
	if err := os.RemoveAll(input.Dir); err != nil {
		return false, fmt.Errorf("remove cached clone %s: %w", input.Dir, err)
	}
	if err := clone(ctx, input); err != nil {
		return false, err
	}
	if err := os.Chmod(input.Dir, 0o755); err != nil {
		return false, err
	}
	return false, nil
}

// findStaleLock fails on a lock file a killed git left behind, which would fail every later fetch or checkout.
func findStaleLock(gitDir string) error {
	for _, name := range []string{"HEAD.lock", "config.lock", "index.lock", "packed-refs.lock", "shallow.lock"} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
			return fmt.Errorf("stale lock %s", name)
		}
	}
	return filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, _entry fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".lock") {
			return fmt.Errorf("stale lock %s", path)
		}
		return nil
	})
}

// NewGitCloneExecutor creates an executor to clone git repos
func NewGitCloneExecutor(input NewGitCloneExecutorInput) common.Executor {
	if err := input.stripUserinfo(); err != nil {
		return common.NewErrorExecutor(err)
	}
	return func(ctx context.Context) error {
		logger := common.Logger(ctx)
		logger.Infof("git clone '%s' # ref=%s", input.URL, input.Ref)
		logger.Debugf("  cloning %s to %s", input.URL, input.Dir)
		unlock, err := AcquireCloneLock(ctx, input.Dir)
		if err != nil {
			return err
		}
		defer unlock()

		resolved, reused, err := resolveClone(ctx, input)
		if err != nil {
			return err
		}
		if _, err := runGit(ctx, input.Dir, nil, "checkout", "--force", "--detach", resolved); err != nil {
			return fmt.Errorf("checkout %s: %w", resolved, err)
		}
		reusedMsg := ""
		if input.OfflineMode && reused {
			reusedMsg = " (reused in offline mode)"
		}
		logger.Debugf("Cloned %s to %s%s", input.URL, input.Dir, reusedMsg)
		logger.Debugf("Checked out %s", input.Ref)
		return nil
	}
}

func resolveClone(ctx context.Context, input NewGitCloneExecutorInput) (string, bool, error) { // the caller holds input.Dir's lock
	logger := common.Logger(ctx)
	reused, err := CloneIfRequired(ctx, input, logger)
	if err != nil {
		return "", false, err
	}
	resolved, err := resolveRef(ctx, input.Dir, input.Ref)
	if _, invalidRef := errors.AsType[*Error](err); invalidRef || input.OfflineMode {
		return resolved, reused, err
	}
	if err != nil || (reused && !isFullObjectID(input.Ref)) {
		if err := fetch(ctx, input); err != nil {
			return "", false, err
		}
		resolved, err = resolveRef(ctx, input.Dir, input.Ref)
	} else if reused && input.VerifyRead {
		_, err = runGit(ctx, "", &input, "ls-remote", "--", input.URL, "HEAD")
	}
	if err != nil {
		logger.Errorf("Unable to resolve %s: %v", input.Ref, err)
	}
	return resolved, reused, err
}

func clone(ctx context.Context, input NewGitCloneExecutorInput) error {
	if input.Depth > 0 && isFullObjectID(input.Ref) {
		if err := shallowPinnedClone(ctx, input); err == nil {
			return nil
		} else if err := removePartialClone(input.Dir); err != nil {
			return err
		}
	}
	args := []string{"clone", "--no-checkout"}
	if input.Depth > 0 {
		args = append(args, "--no-local", "--depth", strconv.Itoa(input.Depth), "--no-tags")
		if input.Ref != "HEAD" && !strings.HasPrefix(input.Ref, "refs/") {
			args = append(args, "--branch", input.Ref)
		}
	}
	args = append(args, "--", input.URL, input.Dir)
	if _, err := runGit(ctx, "", &input, args...); err == nil {
		return nil
	} else if input.Depth == 0 {
		return err
	}
	if err := removePartialClone(input.Dir); err != nil {
		return err
	}
	_, err := runGit(ctx, "", &input, "clone", "--no-checkout", "--", input.URL, input.Dir)
	return err
}

func shallowPinnedClone(ctx context.Context, input NewGitCloneExecutorInput) error {
	if _, err := runGit(ctx, "", &input, "init", "--object-format="+ObjectFormat(input.Ref), "--", input.Dir); err != nil {
		return err
	}
	if _, err := runGit(ctx, input.Dir, &input, "remote", "add", "--", "origin", input.URL); err != nil {
		return err
	}
	_, err := runGit(ctx, input.Dir, &input, "fetch", "--depth", strconv.Itoa(input.Depth), "--no-tags", "--", "origin", "+"+input.Ref+":refs/pinned/"+input.Ref)
	return err
}

func fetch(ctx context.Context, input NewGitCloneExecutorInput) error {
	args := []string{"fetch", "--force", "--no-prune"}
	if _, err := os.Stat(filepath.Join(input.Dir, ".git", "shallow")); err == nil {
		args = append(args, "--depth", "1", "--no-tags")
	}
	_, err := runGit(ctx, input.Dir, &input, append(args, "--", "origin", "+"+input.Ref+":"+cachedRef(input.Ref))...) // git picks the remote ref, a tag before a branch
	return err
}

func cachedRef(ref string) string {
	return fmt.Sprintf("refs/runner/%x", sha256.Sum256([]byte(ref)))
}

func resolveRef(ctx context.Context, dir, ref string) (string, error) {
	if !isFullObjectID(ref) {
		revisions := []string{cachedRef(ref) + "^{commit}", "refs/tags/" + ref + "^{commit}", "refs/remotes/origin/" + ref + "^{commit}"}
		var output strings.Builder
		if strings.ContainsAny(ref, "\x00\n") {
			for _, revision := range revisions {
				if sha, err := gitOutput(ctx, dir, "rev-parse", "--verify", "--end-of-options", revision); err == nil {
					return sha, nil
				}
			}
		} else if err := writeGitOutput(ctx, dir, nil, strings.NewReader(strings.Join(revisions, "\n")+"\n"), &output, "cat-file", "--batch-check=%(objectname)"); err == nil {
			for sha := range strings.SplitSeq(output.String(), "\n") {
				if isFullObjectID(sha) {
					return sha, nil
				}
			}
		}
	}
	sha, err := gitOutput(ctx, dir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if err := verifyPin(ctx, dir, ref, sha); err != nil {
		return "", err
	}
	if len(sha) != len(ref) && hexRefRegex.MatchString(ref) {
		return "", &Error{err: ErrShortRef, commit: sha}
	}
	return sha, nil
}

func verifyPin(ctx context.Context, gitDir, ref, sha string) error {
	if strings.EqualFold(ref, sha) || !isFullObjectID(ref) {
		return nil
	}
	if gitDir != "" && len(ref) == len(sha) {
		objects, err := gitOutput(ctx, gitDir, "rev-parse", "--revs-only", "--end-of-options", ref+"^{tag}", ref+"^{commit}")
		if err == nil && strings.EqualFold(objects, ref+"\n"+sha) {
			return nil
		}
	}
	err := fmt.Errorf("action pinned to %s, got commit %s", ref, sha)
	if gitDir != "" && len(ref) < len(sha) && strings.EqualFold(ref, sha[:len(ref)]) {
		err = fmt.Errorf("%w: %w", err, ErrShortRef)
	}
	return &Error{err: err, commit: sha}
}

func isFullObjectID(ref string) bool {
	return ObjectFormat(ref) != ""
}

// ObjectFormat returns the object format of a full commit hash, empty for anything else.
func ObjectFormat(sha string) string {
	switch {
	case !hexRefRegex.MatchString(sha):
		return ""
	case len(sha) == 40:
		return "sha1"
	case len(sha) == 64:
		return "sha256"
	}
	return ""
}

func removePartialClone(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove partial clone %s: %w", dir, err)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := runGit(ctx, dir, nil, args...)
	return strings.TrimSpace(string(output)), err
}

func RemoteConfig(token string, insecureSkipTLS bool) []string {
	var config []string
	if insecureSkipTLS {
		config = append(config, "http.sslVerify=false")
	}
	if token != "" {
		config = append(config, "http.extraHeader=", "http.extraHeader=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("token:"+token)))
	}
	return config
}

// SSLConfig uses OpenSSL on Windows, as Schannel takes no PEM key and ignores sslCAInfo.
func SSLConfig(prefix, certFile, keyFile, caFile, executionOS string) []string {
	var config []string
	if certFile != "" {
		config = append(config, prefix+"sslCert="+certFile, prefix+"sslKey="+keyFile)
	}
	if caFile != "" {
		config = append(config, prefix+"sslCAInfo="+caFile)
	}
	if config != nil && strings.EqualFold(executionOS, "windows") {
		config = append(config, prefix+"sslBackend=openssl")
	}
	return config
}

// ConfigEnv applies `-c` style entries through the environment, keeping secrets out of argv.
func ConfigEnv(config ...string) map[string]string {
	env := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(len(config))}
	for i, entry := range config {
		key, value, _ := strings.Cut(entry, "=")
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = key
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = value
	}
	return env
}

func ListFiles(ctx context.Context, dir string) ([]string, error) {
	listed, err := runGit(ctx, dir, nil, "ls-files", "-z", "-t", "--stage", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var files, repos []string
	for entry := range strings.SplitSeq(string(listed), "\x00") {
		tag, file, ok := strings.Cut(entry, " ")
		if tag != "?" {
			var meta string
			meta, file, ok = strings.Cut(file, "\t")
			if strings.HasPrefix(meta, "160000 ") {
				file += "/"
			}
		}
		if repo, isRepo := strings.CutSuffix(file, "/"); isRepo {
			repos = append(repos, repo)
		} else if ok {
			files = append(files, file)
		}
	}
	slices.Sort(repos)
	for _, repo := range slices.Compact(repos) {
		files = append(files, repo)
		if _, err := os.Lstat(filepath.Join(dir, repo, ".git")); err != nil {
			continue // git lists an uninitialized submodule as "./" from inside it
		}
		nested, err := ListFiles(ctx, filepath.Join(dir, repo))
		if err != nil {
			return nil, err
		}
		for _, file := range nested {
			files = append(files, repo+"/"+file)
		}
	}
	return files, nil
}

func runGit(ctx context.Context, dir string, input *NewGitCloneExecutorInput, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	err := writeGitOutput(ctx, dir, input, nil, &stdout, args...)
	return stdout.Bytes(), err
}

func writeGitOutput(ctx context.Context, dir string, input *NewGitCloneExecutorInput, stdin io.Reader, stdout io.Writer, args ...string) error {
	config := []string{"core.autocrlf=false", "core.eol=lf"} // keep action files LF
	if input != nil {
		var token string
		if input.userinfo == nil {
			token = input.Token
		}
		config = append(config, RemoteConfig(token, input.InsecureSkipTLS)...)
		config = append(config, SSLConfig("http.", input.ClientCertFile, input.ClientKeyFile, input.CAFile, runtime.GOOS)...)
	}
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin = stdin
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(LocalEnvVars, name)
	})
	gitEnv := ConfigEnv(config...)
	if input != nil && input.userinfo != nil {
		source, _ := url.Parse(input.URL)
		if source.Scheme != "http" && source.Scheme != "https" {
			return errors.New("password in a non-HTTP clone URL")
		}
		index := strconv.Itoa(len(config))
		password, _ := input.userinfo.Password()
		gitEnv["GIT_CONFIG_KEY_"+index] = "http." + source.Scheme + "://" + source.Host + "/.extraHeader" // scoped, so a host that insteadOf rewrites to gets none
		gitEnv["GIT_CONFIG_VALUE_"+index] = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(input.userinfo.Username()+":"+password))
		gitEnv["GIT_CONFIG_COUNT"] = strconv.Itoa(len(config) + 1)
	}
	for key, value := range gitEnv {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
	var treeKill *process.TreeKill
	if runtime.GOOS == "windows" {
		treeKill = process.NewTreeKill(cmd) // a cancelled git leaves its remote helper holding the repository otherwise
	} else {
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) } // lets git remove its lock files
	}
	cmd.WaitDelay = time.Second
	var stderr strings.Builder
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	err := cmd.Start()
	if err == nil {
		if treeKill != nil {
			if killer, captureErr := treeKill.Capture(cmd.Process); captureErr == nil {
				defer killer.Close()
			}
		}
		err = cmd.Wait()
	}
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
