package job

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/roko"
	"github.com/buildkite/shellwords"
)

const (
	gitErrorCheckout = iota
	gitErrorCheckoutReferenceIsNotATree
	gitErrorCheckoutRetryClean
	gitErrorClone
	gitErrorCloneTimeout
	gitErrorFetch
	// exit code 128: broad error, most likely not recoverable.
	gitErrorFetchRetryClean
	// local repo corruption, unrecoverable.
	gitErrorFetchBadObject
	// can happen when just the short commit hash is given.
	gitErrorFetchBadReference
	// the remote does not have, or will not advertise, the requested object.
	gitErrorFetchRefNotOnRemote
	gitErrorClean
	gitErrorCleanSubmodules
	gitErrorRepack
	// LFS fetch or checkout failure; distinct from gitErrorFetch because the
	// gitFetch retry-clean/bad-object recovery paths don't apply to LFS.
	gitErrorLFS
)

const (
	gitErrStrBadObject             = "fatal: bad object"
	gitErrStrBadReference          = "fatal: couldn't find remote ref"
	gitErrStrBadReferencePreGit221 = "fatal: Couldn't find remote ref"
	gitErrStrNotOurRef             = "not our ref"
	gitErrStrOperationTooSlow      = "Operation too slow"
	gitErrStrUnadvertisedObject    = "Server does not allow request for unadvertised object"

	// Remote mirror refusals: Git asked for a credential with prompts
	// disabled after a 401, or the server returned 403.
	gitErrStrTerminalPromptsDisabled = "terminal prompts disabled"
	gitErrStrForbidden               = "The requested URL returned error: 403"
)

var (
	errNoHostname = errors.New("no hostname found")
	errInvalidRef = errors.New("is not a valid git ref format")
)

type gitError struct {
	error
	Type              int
	stopCheckoutRetry bool // The checkout loop should not retry this failure.
	captured          bool
	// Retained for reporting and distinguishing rejected unadvertised SHA requests.
	outputMatches map[string]bool
}

func (e *gitError) Unwrap() error {
	return e.error
}

func hasGitSubmodules(sh *shell.Shell) bool {
	return osutil.FileExists(filepath.Join(sh.Getwd(), ".gitmodules"))
}

// gitResolveCommit resolves rev to the ID of the commit it names, peeling tags,
// and returns it trimmed. --end-of-options stops a rev starting with "-" from
// being read as an option. gitDir selects the repository; empty means the
// shell's working directory. Git's stderr is hidden unless opts show it.
func gitResolveCommit(ctx context.Context, sh *shell.Shell, gitDir, rev string, opts ...shell.RunCommandOpt) (string, error) {
	var args []string
	if gitDir != "" {
		args = append(args, "--git-dir", gitDir)
	}
	args = append(args, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	out, err := sh.Command("git", args...).RunAndCaptureStdout(ctx, append([]shell.RunCommandOpt{shell.ShowStderr(false)}, opts...)...)
	return strings.TrimSpace(out), err
}

func hasGitCommit(ctx context.Context, sh *shell.Shell, gitDir, commit string) bool {
	// --missing=print disables lazy fetching without the expensive promisor
	// object scan that GIT_NO_LAZY_FETCH can trigger on older Git versions.
	// --no-walk checks only this commit, and the peel rejects missing objects
	// even on Git versions where an unpeeled missing SHA exits successfully.
	output, err := sh.Command("git", "--git-dir", gitDir, "rev-list", "--missing=print", "--no-walk", commit+"^{commit}").RunAndCaptureStdout(
		ctx,
		shell.ShowStderr(false),
	)
	if err != nil {
		return false
	}

	// Filter out commitish things like HEAD et al
	if strings.TrimSpace(output) != commit {
		return false
	}

	// Otherwise it's a commit in the repo
	return true
}

// maxDefaultGitCheckoutWorkers caps the agent's default checkout.workers value
// so parallel checkouts don't oversubscribe CPU, IOPS, or memory on high-core
// hosts or multi-agent machines.
const maxDefaultGitCheckoutWorkers = 8

// defaultGitCheckoutWorkers returns the capped worker count for parallel
// checkouts. runtime.GOMAXPROCS(0) is container-aware on Go 1.25+, avoiding
// Git's checkout.workers=0 oversubscription under cgroup CPU limits.
func defaultGitCheckoutWorkers() int {
	return min(runtime.GOMAXPROCS(0), maxDefaultGitCheckoutWorkers)
}

// gitCheckoutWorkersEnv returns extra Git config environment variables setting
// checkout.workers to the capped default when parallel checkout can help and
// checkout.workers is not already configured in Git.
//
// When includeLocal is false (before a fresh clone), local repository discovery
// is bounded with GIT_CEILING_DIRECTORIES so a parent directory's .git/config
// is not mistaken for this checkout's config.
func gitCheckoutWorkersEnv(ctx context.Context, sh *shell.Shell, includeLocal bool) *env.Environment {
	workers := defaultGitCheckoutWorkers()
	if workers <= 1 {
		return nil
	}
	if gitCheckoutWorkersConfigured(ctx, sh, includeLocal) {
		return nil
	}
	return gitConfigEnvWithCheckoutWorkers(sh.Env, workers)
}

const gitCheckoutWorkersPreCloneRegexp = `^(checkout\.workers$|includeif\.)`

func gitCheckoutWorkersConfigured(ctx context.Context, sh *shell.Shell, includeLocal bool) bool {
	// GIT_CONFIG makes `git config` read only that file, ignoring system,
	// global, local, and GIT_CONFIG_* scopes that checkout commands still read.
	if sh.Env != nil && sh.Env.Exists("GIT_CONFIG") {
		return true
	}
	opts := []shell.RunCommandOpt{shell.ShowStderr(false)}
	args := []string{"config", "--get", "checkout.workers"}
	if !includeLocal {
		// Before `git clone` creates `.git`, Git cannot evaluate conditional
		// includes such as `[includeIf "gitdir:..."]`. Fail safe if any
		// includeIf is configured; buildWorktree will probe again once `.git`
		// exists and inject the default if checkout.workers is still unset.
		args = []string{"config", "--get-regexp", gitCheckoutWorkersPreCloneRegexp}
		if ceiling := gitCeilingDirectories(sh.Env, sh.Getwd()); ceiling != "" {
			opts = append(opts, shell.WithExtraEnv(env.FromMap(map[string]string{
				"GIT_CEILING_DIRECTORIES": ceiling,
			})))
		}
	}
	_, err := sh.Command("git", args...).RunAndCaptureStdout(ctx, opts...)
	if err == nil {
		return true
	}
	// Exit code 1 means no matching key exists in any active Git config scope.
	// Fail safe on any other error (such as broken config or a cancelled
	// context) so we leave Git's own config handling untouched.
	return !shell.IsExitError(err) || shell.ExitCode(err) != 1
}

// gitCeilingDirectories returns a GIT_CEILING_DIRECTORIES value that prevents
// Git from discovering a repository above wd while preserving any existing
// ceiling directories.
func gitCeilingDirectories(environ *env.Environment, wd string) string {
	if wd == "" {
		return ""
	}
	cleanWD := filepath.Clean(wd)
	var dirs []string
	appendUnique := func(dir string) {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if environ != nil {
		if existing, ok := environ.Get("GIT_CEILING_DIRECTORIES"); ok && existing != "" {
			dirs = append(dirs, existing)
		}
	}
	if parent := filepath.Dir(cleanWD); parent != cleanWD {
		appendUnique(parent)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			appendUnique(resolved)
		}
	}
	// Also resolve symlinks on wd itself so a symlinked checkout directory
	// pointing inside an ancestor Git repo is bounded after Git calls getcwd().
	if resolvedWD, err := filepath.EvalSymlinks(cleanWD); err == nil {
		if resolvedParent := filepath.Dir(resolvedWD); resolvedParent != resolvedWD {
			appendUnique(resolvedParent)
		}
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// gitConfigEnvWithCheckoutWorkers returns extra environment variables that
// append checkout.workers=<workers> via GIT_CONFIG_COUNT while preserving any
// existing GIT_CONFIG_COUNT entries in base.
func gitConfigEnvWithCheckoutWorkers(base *env.Environment, workers int) *env.Environment {
	if workers <= 1 {
		return nil
	}
	count := 0
	if base != nil {
		if raw, ok := base.Get("GIT_CONFIG_COUNT"); ok && raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 0 {
				return nil
			}
			count = parsed
		}
	}
	extra := env.New()
	extra.Set("GIT_CONFIG_COUNT", strconv.Itoa(count+1))
	extra.Set(fmt.Sprintf("GIT_CONFIG_KEY_%d", count), "checkout.workers")
	extra.Set(fmt.Sprintf("GIT_CONFIG_VALUE_%d", count), strconv.Itoa(workers))
	return extra
}

func gitCheckout(ctx context.Context, sh *shell.Shell, gitCheckoutFlags []string, reference string, runOpts ...shell.RunCommandOpt) (retErr error) {
	var output gitErrorOutput
	defer func() { captureGitError(ctx, sh, retErr, output.String()) }()

	if !gitCheckRefFormat(reference) {
		return fmt.Errorf("%q %w", reference, errInvalidRef)
	}

	commandArgs := []string{"-c", "advice.detachedHead=false", "checkout"}
	commandArgs = append(commandArgs, gitCheckoutFlags...)
	commandArgs = append(commandArgs, reference)

	const badReference = "fatal: reference is not a tree"
	smelt := map[string]bool{badReference: false}

	runOpts = append(slices.Clip(runOpts), shell.WithStringSearch(smelt), output.tee(sh))
	if err := sh.Command("git", commandArgs...).Run(ctx, runOpts...); err != nil {
		if smelt[badReference] {
			return &gitError{error: err, Type: gitErrorCheckoutReferenceIsNotATree}
		}

		// Exit 128 is broad and does not establish a cause. Preserve the
		// existing clean-checkout recovery policy for unclassified failures.
		if exitErr := new(exec.ExitError); errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			return &gitError{error: err, Type: gitErrorCheckoutRetryClean}
		}

		return &gitError{error: err, Type: gitErrorCheckout}
	}

	return nil
}

func gitClone(
	ctx context.Context,
	sh *shell.Shell,
	gitFlags, gitCloneFlags []string,
	repository, dir string,
	runOpts ...shell.RunCommandOpt,
) (retErr error) {
	var output gitErrorOutput
	defer func() { captureGitError(ctx, sh, retErr, output.String()) }()

	commandArgs := append([]string{}, gitFlags...)
	commandArgs = append(commandArgs, "clone")
	commandArgs = append(commandArgs, gitCloneFlags...)
	commandArgs = append(commandArgs, "--", repository, dir)

	smelt := map[string]bool{gitErrStrOperationTooSlow: false}
	addGitRemoteErrorPatterns(smelt)
	runOpts = append(slices.Clip(runOpts), shell.WithStringSearch(smelt), output.tee(sh))
	if err := sh.Command("git", commandArgs...).Run(ctx, runOpts...); err != nil {
		if smelt[gitErrStrOperationTooSlow] {
			return &gitError{error: err, Type: gitErrorCloneTimeout, outputMatches: smelt}
		}
		return &gitError{error: err, Type: gitErrorClone, outputMatches: smelt}
	}

	return nil
}

func gitClean(ctx context.Context, sh *shell.Shell, gitCleanFlags []string) (retErr error) {
	var output gitErrorOutput
	defer func() { captureGitError(ctx, sh, retErr, output.String()) }()

	commandArgs := []string{"clean"}
	commandArgs = append(commandArgs, gitCleanFlags...)

	if err := sh.Command("git", commandArgs...).Run(ctx, output.tee(sh)); err != nil {
		return &gitError{error: err, Type: gitErrorClean}
	}

	return nil
}

func gitCleanSubmodules(ctx context.Context, sh *shell.Shell, gitCleanFlags []string) (retErr error) {
	var output gitErrorOutput
	defer func() { captureGitError(ctx, sh, retErr, output.String()) }()

	gitCleanCommand := strings.Join(append([]string{"git", "clean"}, gitCleanFlags...), " ")
	commandArgs := append([]string{"submodule", "foreach", "--recursive"}, gitCleanCommand)

	if err := sh.Command("git", commandArgs...).Run(ctx, output.tee(sh)); err != nil {
		return &gitError{error: err, Type: gitErrorCleanSubmodules}
	}

	return nil
}

func gitRepack(ctx context.Context, sh *shell.Shell, args ...string) (retErr error) {
	var output gitErrorOutput
	defer func() { captureGitError(ctx, sh, retErr, output.String()) }()

	commandArgs := []string{"repack"}
	commandArgs = append(commandArgs, args...)

	if err := sh.Command("git", commandArgs...).Run(ctx, output.tee(sh)); err != nil {
		return &gitError{error: err, Type: gitErrorRepack}
	}
	return nil
}

type gitFetchArgs struct {
	Shell         *shell.Shell // The shell to run the command in
	GitFlags      []string     // Global git flags to pass to the command
	GitFetchFlags []string     // Flags to pass to the fetch command
	Repository    string       // The remote to fetch from
	Retry         bool         // Whether to retry the fetch on certain errors
	RefSpecs      []string     // Refspecs to fetch, word-split like a shell would
	HidePrompt    bool         // Never log argv, including in shell debug mode
	CLocale       bool         // Run git with LC_ALL=C, so errors match its English text

	// LiteralRefSpecs are refspecs passed to git exactly as given, one argument
	// each. RefSpecs is word-split because it carries operator-supplied strings
	// that may hold several refspecs, but a refspec the agent builds from a ref
	// name must not be: quotes are legal in a git ref name, and splitting a
	// branch called release'candidate yields a refspec for releasecandidate
	// instead. Quoting the refspec first is not a fix — shellwords.QuoteBatch
	// escapes neither quote character, so the round trip loses them on Windows.
	LiteralRefSpecs []string

	// ExtraEnv is extra environment for this command only, such as a remote
	// mirror's credential header.
	ExtraEnv *env.Environment
}

// newGitOperationRetrier sets the backoff for a single Git operation, not for
// replaying the whole checkout. The caller supplies the operation's budget.
func newGitOperationRetrier(attempts int) *roko.Retrier {
	if attempts == 1 {
		return roko.NewRetrier(roko.WithMaxAttempts(1), roko.WithStrategy(roko.Constant(0)))
	}
	return roko.NewRetrier(
		roko.WithMaxAttempts(attempts),
		roko.WithStrategy(roko.ExponentialSubsecond(time.Second)),
		roko.WithJitter(),
	)
}

func gitFetch(ctx context.Context, args gitFetchArgs) error {
	// Build the command: git [global gitFlags] fetch [fetchFlags] -- [repository] [refspecs...]
	commandArgs := []string{}

	commandArgs = append(commandArgs, args.GitFlags...)

	commandArgs = append(commandArgs, "fetch")

	commandArgs = append(commandArgs, args.GitFetchFlags...)

	commandArgs = append(commandArgs, "--", args.Repository)

	// Parse and append all refspecs
	for _, r := range args.RefSpecs {
		individualRefSpecs, err := shellwords.Split(r)
		if err != nil {
			return err
		}
		commandArgs = append(commandArgs, individualRefSpecs...)
	}

	for _, r := range args.LiteralRefSpecs {
		// Skip empty entries, as splitting does for RefSpecs: an empty refspec
		// argument fetches the remote's HEAD rather than its configured refspecs.
		if r != "" {
			commandArgs = append(commandArgs, r)
		}
	}

	// The retry logic is used to handle rare cases where a commit ref is not yet available
	// remotely (e.g. async ref creation), and retrying `git fetch` can resolve it.
	// This is *not* always desirable—some call sites have their own retry mechanisms,
	// so the retry must be opt-in to avoid nested retries and increased test flakiness.
	attempts := 1
	if args.Retry {
		attempts = 10 // 10 attempts will take ~2 minutes 17s
	}

	return newGitOperationRetrier(attempts).DoWithContext(ctx, func(retrier *roko.Retrier) (retErr error) {
		var output gitErrorOutput
		defer func() { captureGitError(ctx, args.Shell, retErr, output.String()) }()

		// Both reporting and retry decisions must describe this attempt only.
		smelt := map[string]bool{
			gitErrStrBadObject:             false,
			gitErrStrBadReference:          false,
			gitErrStrBadReferencePreGit221: false,
			gitErrStrNotOurRef:             false,
			gitErrStrUnadvertisedObject:    false,
		}
		addGitRemoteErrorPatterns(smelt)
		runOpts := []shell.RunCommandOpt{shell.WithStringSearch(smelt), output.tee(args.Shell)}
		if args.HidePrompt {
			runOpts = append(runOpts, shell.AlwaysHidePrompt())
		}
		extraEnv := args.ExtraEnv
		if args.CLocale {
			extraEnv = env.FromSlice([]string{"LC_ALL=C"})
			if args.ExtraEnv != nil {
				extraEnv.Merge(args.ExtraEnv)
			}
		}
		if extraEnv != nil {
			runOpts = append(runOpts, shell.WithExtraEnv(extraEnv))
		}
		if err := args.Shell.Command("git", commandArgs...).Run(ctx, runOpts...); err != nil {
			// "fatal: [Cc]ouldn't find remote ref" happens when the remote ref does not exist (e.g. a branch that was deleted)
			// Sometimes we want to wait for the remote ref to be created (eg in the case of the PR HEAD ref `refs/pulls/123/head
			// that github creates asynchronously), so this case gets retried -- we don't call r.Break()
			if smelt[gitErrStrBadReference] || smelt[gitErrStrBadReferencePreGit221] {
				args.Shell.Commentf("%s", retrier)
				return &gitError{error: err, Type: gitErrorFetchBadReference, stopCheckoutRetry: args.Retry, outputMatches: smelt}
			}

			if smelt[gitErrStrNotOurRef] || smelt[gitErrStrUnadvertisedObject] {
				retrier.Break()
				return &gitError{error: err, Type: gitErrorFetchRefNotOnRemote, outputMatches: smelt}
			}

			// "fatal: bad object" can happen when the local repo in the checkout
			// directory is corrupted, not just the remote or the mirror.
			// When using git mirrors, the existing checkout directory might have a
			// reference to an object that it expects in the mirror, but the mirror
			// no longer contains it (for whatever reason).
			// See the NOTE under --shared at https://git-scm.com/docs/git-clone.
			if smelt[gitErrStrBadObject] {
				retrier.Break()
				return &gitError{error: err, Type: gitErrorFetchBadObject, outputMatches: smelt}
			}

			// Exit 128 also covers authentication and network failures. Preserve
			// the existing recovery policy independently of the reported cause.
			if exitErr := new(exec.ExitError); errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
				retrier.Break()
				return &gitError{error: err, Type: gitErrorFetchRetryClean, outputMatches: smelt}
			}

			return &gitError{error: err, Type: gitErrorFetch, stopCheckoutRetry: args.Retry, outputMatches: smelt}
		}
		return nil
	})
}

func gitEnumerateSubmoduleURLs(ctx context.Context, sh *shell.Shell) ([]string, error) {
	urls := []string{}

	// The output of this command looks like:
	// submodule.bitbucket-git-docker-example.url\ngit@bitbucket.org:lox24/docker-example.git\0
	// submodule.bitbucket-https-docker-example.url\nhttps://lox24@bitbucket.org/lox24/docker-example.git\0
	// submodule.github-git-docker-example.url\ngit@github.com:buildkite/docker-example.git\0
	// submodule.github-https-docker-example.url\nhttps://github.com/buildkite/docker-example.git\0
	output, err := sh.Command("git", "config", "--file", ".gitmodules", "--null", "--get-regexp", `submodule\..+\.url`).RunAndCaptureStdout(ctx)
	if err != nil {
		return nil, err
	}

	// splits lines on null-bytes to gracefully handle line endings and repositories with newlines
	lines := strings.SplitSeq(strings.TrimRight(output, "\x00"), "\x00")

	// process each line
	for line := range lines {
		tokens := strings.SplitN(line, "\n", 2)
		if len(tokens) != 2 {
			return nil, fmt.Errorf("failed to parse .gitmodules line %q", line)
		}
		urls = append(urls, tokens[1])
	}

	return urls, nil
}

func resolveGitSubmoduleURL(superprojectURL, submoduleURL string) (string, error) {
	if !isRelativeSubmoduleURL(submoduleURL) {
		return submoduleURL, nil
	}

	return gitRelativeURL(superprojectURL, submoduleURL, "")
}

// gitRelativeURL follows Git's relative_url() resolver in remote.c.
func gitRelativeURL(remoteURL, relativeURL, upPath string) (string, error) {
	if !gitURLIsLocalNotSSH(relativeURL) || gitIsAbsolutePath(relativeURL) {
		return relativeURL, nil
	}
	if remoteURL == "" {
		return "", errors.New("invalid empty remote URL")
	}

	remoteURL = strings.TrimSuffix(remoteURL, "/")

	isRelative := gitURLIsLocalNotSSH(remoteURL) && !gitIsAbsolutePath(remoteURL)
	if isRelative && !strings.HasPrefix(remoteURL, "./") && !strings.HasPrefix(remoteURL, "../") {
		remoteURL = "./" + remoteURL
	}

	colonSep := false
	for {
		switch {
		case strings.HasPrefix(relativeURL, "../"):
			relativeURL = strings.TrimPrefix(relativeURL, "../")
			var choppedColonSep bool
			var err error
			remoteURL, choppedColonSep, err = gitChopLastDir(remoteURL, isRelative)
			if err != nil {
				return "", err
			}
			colonSep = colonSep || choppedColonSep
		case strings.HasPrefix(relativeURL, "./"):
			relativeURL = strings.TrimPrefix(relativeURL, "./")
		default:
			separator := "/"
			if colonSep {
				separator = ":"
			}
			out := remoteURL + separator + relativeURL
			if strings.HasSuffix(relativeURL, "/") {
				out = strings.TrimSuffix(out, "/")
			}
			out = strings.TrimPrefix(out, "./")

			if upPath == "" || !isRelative {
				return out, nil
			}
			return upPath + out, nil
		}
	}
}

func isRelativeSubmoduleURL(repository string) bool {
	return strings.HasPrefix(repository, "./") || strings.HasPrefix(repository, "../")
}

func gitChopLastDir(remoteURL string, isRelative bool) (string, bool, error) {
	if i := strings.LastIndex(remoteURL, "/"); i >= 0 {
		return remoteURL[:i], false, nil
	}
	if i := strings.LastIndex(remoteURL, ":"); i >= 0 {
		return remoteURL[:i], true, nil
	}
	if isRelative || remoteURL == "." {
		return "", false, fmt.Errorf("cannot strip one component off url %q", remoteURL)
	}
	return ".", false, nil
}

func gitURLIsLocalNotSSH(gitURL string) bool {
	colon := strings.Index(gitURL, ":")
	slash := strings.Index(gitURL, "/")

	return colon < 0 || (slash >= 0 && slash < colon) || hasDOSDrivePrefix(gitURL)
}

func gitIsAbsolutePath(gitPath string) bool {
	return strings.HasPrefix(gitPath, "/") || hasDOSDrivePrefix(gitPath)
}

func hasDOSDrivePrefix(gitPath string) bool {
	if len(gitPath) < 2 || gitPath[1] != ':' {
		return false
	}
	return ('A' <= gitPath[0] && gitPath[0] <= 'Z') || ('a' <= gitPath[0] && gitPath[0] <= 'z')
}

var (
	hasSchemePattern = regexp.MustCompile("^[^:]+://")
	// Require at least two non-colon characters before ":" so Windows drive
	// paths like C:\repo are handled as local filesystem paths, not scp-like URLs.
	scpLikeURLPattern = regexp.MustCompile("^([^@]+@)?([^:]{2,}):(.+)$")
)

// parseGittableURL parses and converts a git repository url into a url.URL
func parseGittableURL(ref string) (*url.URL, error) {
	if !hasSchemePattern.MatchString(ref) {
		if scpLikeURLPattern.MatchString(ref) {
			matched := scpLikeURLPattern.FindStringSubmatch(ref)
			user := matched[1]
			host := matched[2]
			repoPath := matched[3]
			if strings.HasPrefix(repoPath, "/") {
				ref = fmt.Sprintf("ssh://%s%s%s", user, host, repoPath)
			} else {
				ref = fmt.Sprintf("ssh://%s%s/%s", user, host, repoPath)
			}
		} else {
			normalizedRef := strings.ReplaceAll(ref, "\\", "/")
			ref = fmt.Sprintf("file:///%s", strings.TrimPrefix(normalizedRef, "/"))
		}
	}
	return url.Parse(ref)
}

// Clean up the SSH host and remove any key identifiers. See:
// git@github.com-custom-identifier:foo/bar.git
// https://buildkite.com/docs/agent/ssh-keys#creating-multiple-ssh-keys
var gitHostAliasRegexp = regexp.MustCompile(`-[a-z0-9\-]+$`)

func resolveGitHost(ctx context.Context, sh *shell.Shell, host string) string {
	// ask SSH to print its configuration for this host, honouring .ssh/config
	output, err := sh.Command("ssh", "-G", host).RunAndCaptureStdout(ctx)
	if err != nil {
		// fall back to the old behaviour of just replacing strings
		return gitHostAliasRegexp.ReplaceAllString(host, "")
	}

	// if we got no error, let's process the output
	h, err := hostFromSSHG(output)
	if err != nil {
		// so we fall back to the old behaviour of just replacing strings
		return gitHostAliasRegexp.ReplaceAllString(host, "")
	}
	return h
}

func hostFromSSHG(sshconf string) (string, error) {
	var hostname, port string

	// split up the ssh -G output by lines
	scanner := bufio.NewScanner(strings.NewReader(sshconf))
	for scanner.Scan() {
		line := scanner.Text()

		// search the ssh -G output for "hostname" and "port" lines
		tokens := strings.SplitN(line, " ", 2)

		// skip any line which isn't a key-value pair
		if len(tokens) != 2 {
			continue
		}

		// grab the values we care about
		switch tokens[0] {
		case "hostname":
			hostname = tokens[1]
		case "port":
			port = tokens[1]
		}

		// if we have both values, we're done here!
		if hostname != "" && port != "" {
			break
		}
	}

	if hostname == "" {
		// if we got here, either the `-G` flag was unsupported, or ssh -G
		// didn't return a value for hostname (weird!)
		return "", errNoHostname
	}

	// if we got out of that with a hostname, things worked
	// if the port is the default, we can leave it off
	if port == "" || port == "22" {
		return hostname, nil
	}

	// otherwise, output it in hostname:port form
	return net.JoinHostPort(hostname, port), nil
}

// gitCheckRefFormatDenyRegexp is a pattern used by gitCheckRefFormat().
// Numbered rules are from git 2.28.0's `git help check-ref-format`.
// Not covered by this implementation:
//  1. They can include slash / for hierarchical (directory) grouping, but
//     no slash-separated component can begin with a dot .  or end with the
//     sequence .lock
//  2. They must contain at least one /. This enforces the presence of a
//     category like heads/, tags/, and so on, but the actual names are not
//     restricted. If the --allow-onelevel option is used, this rule is waived
//  5. They cannot have question-mark ?, asterisk *, or open bracket [
//     anywhere. See the --refspec-pattern option below for an exception to
//     this rule
//  6. They cannot begin or end with a slash / or contain multiple
//     consecutive slashes (see the --normalize option below for an exception
//     to this rule)
//  8. They cannot contain a sequence @{.
var gitCheckRefFormatDenyRegexp = regexp.MustCompile(strings.Join([]string{
	`\.\.`,        //  3. cannot have two consecutive dots .. anywhere
	`[[:cntrl:]]`, //  4. cannot have ASCII control characters (In other words, bytes whose values are lower than \040, or \177 DEL) ...
	`[ ~^:]`,      //  4. cannot have ... space, tilde ~, caret ^, or colon : anywhere
	`\.$`,         //  7. cannot end with a dot .
	`^@$`,         //  9. cannot be the single character @.
	`\\`,          // 10. cannot contain a \
	`^-`,          // bonus: disallow refs that would be interpreted as command options/flags
}, "|"))

// gitCheckRefFormat is a simplified version of `git check-ref-format`.
// It mostly assumes --allow-onelevel. In other words, no need for refs/heads/… prefix.
// It is more permissive than the canonical implementation.
// https://git-scm.com/docs/git-check-ref-format
func gitCheckRefFormat(ref string) bool {
	return !gitCheckRefFormatDenyRegexp.MatchString(ref)
}
