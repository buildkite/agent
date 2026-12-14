package job

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	remoteMirrorBranchComponentMax = 240
	remoteMirrorPromisorMarkerKey  = "buildkite.remote-mirror-promisor"
)

var (
	remoteMirrorProbeTimeout = 30 * time.Second
	remoteMirrorLowSpeedTime = 60
)

var fullSHA1ObjectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

type remoteMirrorSite int

const (
	remoteMirrorSiteNone remoteMirrorSite = iota
	remoteMirrorSiteOnHostMirror
	remoteMirrorSiteExistingCheckout
	remoteMirrorSiteFreshClone
)

func (s remoteMirrorSite) String() string {
	switch s {
	case remoteMirrorSiteOnHostMirror:
		return "on-host-mirror"
	case remoteMirrorSiteExistingCheckout:
		return "existing-checkout"
	case remoteMirrorSiteFreshClone:
		return "fresh-clone"
	default:
		return "none"
	}
}

type remoteMirrorOutcome int

const (
	// notReached must remain the zero value so early returns cannot report a
	// mirror hit before the selected site runs.
	remoteMirrorOutcomeNotReached remoteMirrorOutcome = iota
	remoteMirrorOutcomeHit
	remoteMirrorOutcomeMiss
	remoteMirrorOutcomeTimeout
	remoteMirrorOutcomeError
	remoteMirrorOutcomeSkipped
)

func (o remoteMirrorOutcome) String() string {
	switch o {
	case remoteMirrorOutcomeHit:
		return "hit"
	case remoteMirrorOutcomeMiss:
		return "miss"
	case remoteMirrorOutcomeTimeout:
		return "timeout"
	case remoteMirrorOutcomeError:
		return "error"
	case remoteMirrorOutcomeSkipped:
		return "skipped"
	default:
		return "notReached"
	}
}

// classifyRemoteMirrorCloneError reports the outcome of a failed speculative
// clone from the remote mirror.
func classifyRemoteMirrorCloneError(err error) remoteMirrorOutcome {
	var gitErr *gitError
	if errors.As(err, &gitErr) && gitErr.Type == gitErrorCloneTimeout {
		return remoteMirrorOutcomeTimeout
	}
	return remoteMirrorOutcomeError
}

type remoteMirrorSkipReason string

const (
	remoteMirrorSkipNone                remoteMirrorSkipReason = ""
	remoteMirrorSkipNoURL               remoteMirrorSkipReason = "no-url"
	remoteMirrorSkipNotHTTPS            remoteMirrorSkipReason = "not-https"
	remoteMirrorSkipCanonicalChanged    remoteMirrorSkipReason = "canonical-changed"
	remoteMirrorSkipNotFullObjectID     remoteMirrorSkipReason = "not-full-object-id"
	remoteMirrorSkipEmptyBranch         remoteMirrorSkipReason = "empty-branch"
	remoteMirrorSkipBranchTooLong       remoteMirrorSkipReason = "branch-too-long"
	remoteMirrorSkipCustomRefspec       remoteMirrorSkipReason = "custom-refspec"
	remoteMirrorSkipTagBuild            remoteMirrorSkipReason = "tag-build"
	remoteMirrorSkipPullRequestMergeRef remoteMirrorSkipReason = "pull-request-merge-ref"
	remoteMirrorSkipPullRequestRefmap   remoteMirrorSkipReason = "pull-request-refmap"
	remoteMirrorSkipNotFirstAttempt     remoteMirrorSkipReason = "not-first-attempt"
	remoteMirrorSkipRecursiveSubmodules remoteMirrorSkipReason = "recursive-submodules"
	remoteMirrorSkipSeparateGitDir      remoteMirrorSkipReason = "separate-git-dir"
	remoteMirrorSkipURLConfigConflict   remoteMirrorSkipReason = "url-config-conflict"
	remoteMirrorSkipCloneKit            remoteMirrorSkipReason = "origin-clonekit"

	// remoteMirrorSkipAcceleratorUnsupportedURL is a repository on a listed
	// accelerator host whose URL doesn't fit the accelerator's grammar.
	remoteMirrorSkipAcceleratorUnsupportedURL remoteMirrorSkipReason = "accelerator-unsupported-url"
)

// remoteMirrorCredentials is what the agent sent the Git accelerator.
type remoteMirrorCredentials string

const (
	remoteMirrorCredentialsSent    remoteMirrorCredentials = "sent"
	remoteMirrorCredentialsNone    remoteMirrorCredentials = "none"
	remoteMirrorCredentialsTimeout remoteMirrorCredentials = "timeout"
)

// remoteMirrorRefusal is how a remote mirror refused a request.
type remoteMirrorRefusal string

const (
	remoteMirrorRefusalAuth      remoteMirrorRefusal = "auth"
	remoteMirrorRefusalForbidden remoteMirrorRefusal = "forbidden"
)

// classifyRemoteMirrorRefusal reports whether a failed remote mirror command
// was refused for authentication or authorization.
func classifyRemoteMirrorRefusal(err error) remoteMirrorRefusal {
	var gitErr *gitError
	if !errors.As(err, &gitErr) {
		return ""
	}
	if gitErr.outputMatches[gitErrStrForbidden] {
		return remoteMirrorRefusalForbidden
	}
	if gitErr.outputMatches[gitErrStrTerminalPromptsDisabled] {
		return remoteMirrorRefusalAuth
	}
	for _, pattern := range gitAuthenticationErrorPatterns {
		if gitErr.outputMatches[pattern] {
			return remoteMirrorRefusalAuth
		}
	}
	return ""
}

// remoteMirrorSource is the remote mirror CheckoutPhase chose for the job:
// the permitted backend-provided mirror, the Git accelerator, or neither.
type remoteMirrorSource struct {
	url string
	// accelerator is set when url is the Git accelerator's.
	accelerator *gitAccelerator
	// skipReason explains a missing url when it is more specific than no-url.
	skipReason remoteMirrorSkipReason
}

// remoteMirrorResult records what the remote mirror site learned at run time.
// The speculative plan records which site and URL the attempt may use.
// skipReason is set only when a site skips the remote mirror at run time; the
// plan keeps the reason it was ineligible.
type remoteMirrorResult struct {
	outcome    remoteMirrorOutcome
	duration   time.Duration
	skipReason remoteMirrorSkipReason
	// credentials is set once a site asks Git for the accelerator's credential.
	credentials remoteMirrorCredentials
	// refusal is set when an error outcome was an authentication or
	// authorization failure.
	refusal remoteMirrorRefusal
	// seed is how the fresh clone used the accelerator's CloneKit seed.
	seed cloneKitSeedOutcome
}

// remoteMirrorEligibility chooses the site the remote mirror may serve, or
// returns a zero target and the reason it was skipped.
// checkoutExists is checkoutAlreadyExists, resolved once per attempt.
func (a *gitCheckoutAttempt) remoteMirrorEligibility(previousAttempts int, remoteMirrorURL string, checkoutExists bool) (remoteMirrorTarget, remoteMirrorSkipReason) {
	skip := func(reason remoteMirrorSkipReason) (remoteMirrorTarget, remoteMirrorSkipReason) {
		return remoteMirrorTarget{}, reason
	}

	if remoteMirrorURL == "" {
		return skip(remoteMirrorSkipNoURL)
	}
	mirrorURL, err := url.Parse(remoteMirrorURL)
	if err != nil || mirrorURL.Scheme != "https" || mirrorURL.Host == "" {
		return skip(remoteMirrorSkipNotHTTPS)
	}
	if a.Repository != a.canonicalRepository {
		return skip(remoteMirrorSkipCanonicalChanged)
	}
	if !fullSHA1ObjectID.MatchString(a.Commit) {
		return skip(remoteMirrorSkipNotFullObjectID)
	}
	if a.Branch == "" {
		return skip(remoteMirrorSkipEmptyBranch)
	}
	branchComponent := badCharsRE.ReplaceAllString(a.Branch, "-")
	if len(branchComponent) > remoteMirrorBranchComponentMax {
		return skip(remoteMirrorSkipBranchTooLong)
	}
	if a.RefSpec != "" {
		return skip(remoteMirrorSkipCustomRefspec)
	}
	if a.Tag != "" {
		return skip(remoteMirrorSkipTagBuild)
	}
	if a.PullRequestUsingMergeRefspec {
		// The merge ref is regenerated by the provider rather than pinned to
		// this build's commit, and a failed canonical fetch of it is how a
		// merge conflict fails fast, so merge-ref builds stay canonical.
		return skip(remoteMirrorSkipPullRequestMergeRef)
	}
	if a.PullRequest != "false" {
		// A PR head build is pinned to an immutable commit, which the mirror
		// can serve. The exception is --refmap, which makes the canonical
		// refs/pull/* fetch write durable local refs that a mirror hit would
		// leave stale.
		if hasRefmapFetchFlag(a.flags.fetch) {
			return skip(remoteMirrorSkipPullRequestRefmap)
		}
	}
	if previousAttempts != 0 {
		return skip(remoteMirrorSkipNotFirstAttempt)
	}

	target := remoteMirrorTarget{url: remoteMirrorURL}
	switch {
	case a.GitMirrorsPath != "" && a.Repository != "" && !a.GitMirrorsSkipUpdate:
		target.site = remoteMirrorSiteOnHostMirror
	case checkoutExists:
		target.site = remoteMirrorSiteExistingCheckout
	default:
		target.site = remoteMirrorSiteFreshClone
	}
	if target.site == remoteMirrorSiteExistingCheckout && a.checkoutUsesGitFile() {
		// External Git dirs survive worktree cleanup, so failures cannot be quarantined.
		return skip(remoteMirrorSkipSeparateGitDir)
	}
	if target.site == remoteMirrorSiteFreshClone {
		if hasRecursiveSubmoduleCloneFlags(a.flags.clone) {
			// Clone-time recursive submodules resolve URLs and worktrees while
			// origin still points at the mirror. Keep this rough edge outside
			// the initial remote-mirror support rather than reconstructing it.
			return skip(remoteMirrorSkipRecursiveSubmodules)
		}
		if hasSeparateGitDirCloneFlag(a.flags.clone) {
			// Failed mirror cleanup only owns the checkout directory. An
			// external Git directory would survive and block canonical fallback.
			return skip(remoteMirrorSkipSeparateGitDir)
		}
	}
	return target, remoteMirrorSkipNone
}

func (a *gitCheckoutAttempt) checkoutAlreadyExists() bool {
	return a.checkoutPath != "" && osutil.FileExists(filepath.Join(a.checkoutPath, ".git"))
}

func (a *gitCheckoutAttempt) checkoutUsesGitFile() bool {
	if a.checkoutPath == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(a.checkoutPath, ".git"))
	return err == nil && !info.IsDir()
}

func remoteMirrorGitFlags(ctx context.Context) []string {
	return []string{
		"-c", "credential.useHttpPath=true",
		"-c", "credential.helper=",
		"-c", "credential.helper=" + gitCredentialHelperCommand(ctx),
		"-c", "http.extraHeader=",
		"-c", "protocol.version=2",
	}
}

// gitFlags returns the Git flags and extra environment for one command that
// contacts the target. The Git accelerator asks for its credential here, so
// only call it just before that command.
func (t remoteMirrorTarget) gitFlags(ctx context.Context, sh *shell.Shell, result *remoteMirrorResult) ([]string, *env.Environment) {
	if t.accelerator != nil {
		return t.accelerator.gitFlags(ctx, sh, t.url, result)
	}
	return remoteMirrorGitFlags(ctx), nil
}

// bulkGitFlags is gitFlags for a clone, which also aborts a stalled transfer.
func (t remoteMirrorTarget) bulkGitFlags(ctx context.Context, sh *shell.Shell, result *remoteMirrorResult) ([]string, *env.Environment) {
	flags, extraEnv := t.gitFlags(ctx, sh, result)
	return append(flags,
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime="+strconv.Itoa(remoteMirrorLowSpeedTime),
	), extraEnv
}

// fetchCommitFromRemoteMirror performs one bounded, non-retrying exact-object
// fetch and owns both halves of hit confirmation: the command must succeed and
// the commit must be present locally. Expected mirror failures are represented
// in result.outcome so callers can fail open to canonical. A cancelled parent
// context is returned and must not trigger canonical fallback.
func fetchCommitFromRemoteMirror(
	ctx context.Context,
	sh *shell.Shell,
	commit string,
	target remoteMirrorTarget,
	result *remoteMirrorResult,
	gitDir string,
	gitFetchFlags []string,
	refspec string,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	started := time.Now()
	defer func() {
		result.duration = time.Since(started)
	}()
	mirrorCtx, cancel := context.WithTimeout(ctx, remoteMirrorProbeTimeout)
	defer cancel()

	var gitFlags []string
	switch {
	case target.site == remoteMirrorSiteOnHostMirror:
		// gitDir is the shared on-host mirror.
		gitFlags = mirrorGitFlags(gitDir)
	case gitDir != "":
		gitFlags = []string{"--git-dir", gitDir}
	}
	targetFlags, extraEnv := target.gitFlags(mirrorCtx, sh, result)
	gitFlags = append(gitFlags, targetFlags...)

	// A miss or error falls back to the canonical repository, whose fetch is
	// reported if it fails too, so the probe's failure is not reported.
	err := gitFetch(withoutGitErrorCapture(mirrorCtx), gitFetchArgs{
		Shell:         sh,
		GitFlags:      gitFlags,
		GitFetchFlags: gitFetchFlags,
		Repository:    target.url,
		RefSpecs:      []string{refspec},
		HidePrompt:    true,
		ExtraEnv:      extraEnv,
	})
	if parentErr := ctx.Err(); parentErr != nil {
		return false, parentErr
	}
	if errors.Is(mirrorCtx.Err(), context.DeadlineExceeded) {
		result.outcome = remoteMirrorOutcomeTimeout
		// The probe expired, not the checkout: retain the observation before fallback.
		captureError(ctx, sh, "buildkite.git_remote_mirror_timed_out", "The remote Git mirror probe timed out, so the checkout fell back to the repository. This didn't fail the job on its own.")
		return false, nil
	}
	if err != nil {
		var gitErr *gitError
		if errors.As(err, &gitErr) && gitErr.Type == gitErrorFetchRefNotOnRemote {
			result.outcome = remoteMirrorOutcomeMiss
		} else {
			result.outcome = remoteMirrorOutcomeError
			result.refusal = classifyRemoteMirrorRefusal(err)
		}
		return false, nil
	}
	hasCommit := hasGitCommit(mirrorCtx, sh, gitDir, commit)
	if parentErr := ctx.Err(); parentErr != nil {
		return false, parentErr
	}
	if errors.Is(mirrorCtx.Err(), context.DeadlineExceeded) {
		result.outcome = remoteMirrorOutcomeTimeout
		captureError(ctx, sh, "buildkite.git_remote_mirror_timed_out", "The remote Git mirror probe timed out, so the checkout fell back to the repository. This didn't fail the job on its own.")
		return false, nil
	}
	if !hasCommit {
		result.outcome = remoteMirrorOutcomeMiss
		return false, nil
	}

	result.outcome = remoteMirrorOutcomeHit
	return true, nil
}

// tryExistingCheckoutRemoteMirror probes the remote mirror for the build
// commit when the existing checkout path uses it; otherwise it is a no-op. On
// a hit the caller can skip its canonical fetch. FETCH_HEAD then records the
// non-secret mirror URL, which is fine because no mirror-eligible flow reads
// it.
func (a *gitCheckoutAttempt) tryExistingCheckoutRemoteMirror(
	ctx context.Context,
	speculative *speculativeAttempt,
	gitFetchFlags []string,
) (bool, error) {
	if speculative.source(speculativePathExistingCheckout) != speculativeSourceRemoteMirror {
		return false, nil
	}
	mirrorFetchFlags, err := a.prepareRemoteMirrorFetch(ctx, gitFetchFlags)
	if err != nil {
		return false, fmt.Errorf("preparing remote mirror fetch: %w", err)
	}
	return a.fetchExistingCheckoutFromRemoteMirror(ctx, speculative.plan.remoteMirror, &speculative.result, mirrorFetchFlags)
}

func (a *gitCheckoutAttempt) fetchExistingCheckoutFromRemoteMirror(
	ctx context.Context,
	target remoteMirrorTarget,
	result *remoteMirrorResult,
	gitFetchFlags []string,
) (bool, error) {
	hasURLConfig, err := a.hasRemoteMirrorURLConfig(ctx, target.url)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		result.outcome = remoteMirrorOutcomeError
		a.shell.Warningf("Could not inspect remote Git mirror state; falling back to canonical")
		return false, nil
	}
	if hasURLConfig {
		result.outcome = remoteMirrorOutcomeSkipped
		result.skipReason = remoteMirrorSkipURLConfigConflict
		a.shell.Commentf("Remote Git mirror URL already has user-owned config; falling back to canonical")
		return false, nil
	}

	if err := a.markRemoteMirrorPromisor(ctx, target.url); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		result.outcome = remoteMirrorOutcomeError
		a.shell.Warningf("Could not mark remote Git mirror state; falling back to canonical")
		return false, nil
	}

	a.shell.Commentf("Fetch commit from remote Git mirror")
	// Preserve the caller's effective fetch flags rather than silently changing
	// their meaning for one source. Explicit ref-mutating flags such as --tags
	// or --prune-tags may therefore import or remove tags from the mirror's
	// lagging view, while the build commit remains the backend-provided
	// immutable object ID.
	hit, fetchErr := fetchCommitFromRemoteMirror(
		ctx,
		a.shell,
		a.Commit,
		target,
		result,
		".git",
		gitFetchFlags,
		a.Commit,
	)
	// Cleanup is bounded but deliberately detached: cancellation can race with
	// any individual config command, and leaving the one-shot mirror as a
	// promisor is not a safe cancellation state.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	cleanupErr := a.finishRemoteMirrorPromisor(cleanupCtx, target.url)
	cancelCleanup()
	if cleanupErr != nil {
		return false, &gitError{
			error: fmt.Errorf(
				"cleaning up unsafe remote mirror promisor state: %w",
				errors.Join(fetchErr, cleanupErr),
			),
			Type: gitErrorFetchRetryClean,
		}
	}
	return hit, fetchErr
}

func remoteMirrorPromisorKey(mirrorURL, name string) string {
	return "remote." + mirrorURL + "." + name
}

func remoteMirrorPromisorMarker(mirrorURL string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorURL)))
}

func (a *gitCheckoutAttempt) hasRemoteMirrorURLConfig(ctx context.Context, mirrorURL string) (bool, error) {
	output, err := a.runSilentLocalGitConfigOutput(ctx, "--get-regexp", `^remote\..*\..*$`)
	if err != nil {
		if shell.IsExitError(err) && shell.ExitCode(err) == 1 {
			return false, nil
		}
		return false, err
	}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := strings.TrimPrefix(fields[0], "remote.")
		if variable := strings.LastIndexByte(key, '.'); variable > 0 && key[:variable] == mirrorURL {
			return true, nil
		}
	}
	return false, nil
}

func (a *gitCheckoutAttempt) markRemoteMirrorPromisor(ctx context.Context, mirrorURL string) error {
	return a.runSilentLocalGitConfig(
		ctx,
		remoteMirrorPromisorMarkerKey,
		remoteMirrorPromisorMarker(mirrorURL),
	)
}

func (a *gitCheckoutAttempt) clearRemoteMirrorPromisorMarker(ctx context.Context) error {
	_, marked, err := a.localGitConfigValue(ctx, remoteMirrorPromisorMarkerKey)
	if err != nil || !marked {
		return err
	}
	return a.runSilentLocalGitConfig(ctx, "--unset-all", remoteMirrorPromisorMarkerKey)
}

func (a *gitCheckoutAttempt) prepareRemoteMirrorFetch(
	ctx context.Context,
	gitFetchFlags []string,
) ([]string, error) {
	if hasPartialFilterFlags(gitFetchFlags) || hasNoPartialFilterFlag(gitFetchFlags) {
		return gitFetchFlags, nil
	}
	filter, hasFilter, err := a.localGitConfigValue(ctx, "remote.origin.partialclonefilter")
	if err != nil {
		return nil, err
	}
	if !hasFilter || filter == "" {
		return gitFetchFlags, nil
	}
	return slices.Concat(gitFetchFlags, []string{"--filter=" + filter}), nil
}

func (a *gitCheckoutAttempt) finishRemoteMirrorPromisor(
	ctx context.Context,
	mirrorURL string,
) error {
	marker, marked, err := a.localGitConfigValue(ctx, remoteMirrorPromisorMarkerKey)
	if err != nil {
		return fmt.Errorf("reading remote mirror promisor marker: %w", err)
	}
	if !marked || marker != remoteMirrorPromisorMarker(mirrorURL) {
		return nil
	}

	promisorKey := remoteMirrorPromisorKey(mirrorURL, "promisor")
	promisor, hasPromisor, err := a.localGitConfigValue(ctx, promisorKey)
	if err != nil {
		return fmt.Errorf("reading remote mirror promisor config: %w", err)
	}
	if !hasPromisor || promisor == "" {
		return a.clearRemoteMirrorPromisorMarker(ctx)
	}

	filterKey := remoteMirrorPromisorKey(mirrorURL, "partialclonefilter")
	filter, hasFilter, err := a.localGitConfigValue(ctx, filterKey)
	if err != nil {
		return fmt.Errorf("reading remote mirror partial-clone config: %w", err)
	}

	// A filtered fetch can write missing objects before it reports failure or
	// cancellation. Configure canonical ownership before removing mirror
	// ownership on every outcome so an interruption cannot strand those objects.
	if err := a.shell.Command(
		"git", "config", "--local", "remote.origin.promisor", "true",
	).Run(ctx, shell.AlwaysHidePrompt(), shell.ShowStderr(false)); err != nil {
		return fmt.Errorf("configuring origin promisor: %w", err)
	}
	if hasFilter {
		if err := a.shell.Command(
			"git", "config", "--local", "remote.origin.partialclonefilter", filter,
		).Run(ctx, shell.AlwaysHidePrompt(), shell.ShowStderr(false)); err != nil {
			return fmt.Errorf("configuring origin partial clone filter: %w", err)
		}
	}

	if err := a.runSilentLocalGitConfig(ctx, "--remove-section", "remote."+mirrorURL); err != nil {
		return fmt.Errorf("removing remote mirror promisor config: %w", err)
	}

	return a.clearRemoteMirrorPromisorMarker(ctx)
}

func (a *gitCheckoutAttempt) repairInterruptedRemoteMirrorPromisors(ctx context.Context) error {
	gitPath := filepath.Join(a.shell.Getwd(), ".git")
	gitInfo, err := os.Stat(gitPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if gitInfo.IsDir() {
		config, err := os.ReadFile(filepath.Join(gitPath, "config"))
		if err != nil {
			return err
		}
		// Avoid adding a Git invocation to checkouts the agent did not mark.
		if !strings.Contains(string(config), "remote-mirror-promisor") {
			return nil
		}
	}

	marker, marked, err := a.localGitConfigValue(ctx, remoteMirrorPromisorMarkerKey)
	if err != nil {
		return err
	}
	if !marked {
		return nil
	}

	output, err := a.runSilentLocalGitConfigOutput(ctx, "--get-regexp", `^remote\..*\.promisor$`)
	if err != nil {
		if shell.IsExitError(err) && shell.ExitCode(err) == 1 {
			return a.clearRemoteMirrorPromisorMarker(ctx)
		}
		return err
	}
	for line := range strings.SplitSeq(output, "\n") {
		key, _, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		remoteName := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".promisor")
		remoteURL, err := url.Parse(remoteName)
		if err != nil || (remoteURL.Scheme != "https" && remoteURL.Scheme != "http") || remoteURL.Host == "" {
			continue
		}
		if remoteMirrorPromisorMarker(remoteName) != marker {
			continue
		}
		if err := a.finishRemoteMirrorPromisor(ctx, remoteName); err != nil {
			return err
		}
		return nil
	}
	return a.clearRemoteMirrorPromisorMarker(ctx)
}

func (a *gitCheckoutAttempt) localGitConfigValue(ctx context.Context, key string) (string, bool, error) {
	value, err := a.runSilentLocalGitConfigOutput(ctx, "--get", key)
	if err != nil {
		if shell.IsExitError(err) && shell.ExitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSpace(value), true, nil
}

func (a *gitCheckoutAttempt) runSilentLocalGitConfig(ctx context.Context, args ...string) error {
	_, err := a.runSilentLocalGitConfigOutput(ctx, args...)
	return err
}

func (a *gitCheckoutAttempt) runSilentLocalGitConfigOutput(ctx context.Context, args ...string) (string, error) {
	commandArgs := append([]string{"config", "--local"}, args...)
	gitPath, err := a.shell.AbsolutePath("git")
	if err != nil {
		return "", errors.New("resolving git for silent config command")
	}
	cmd := exec.CommandContext(ctx, gitPath, commandArgs...)
	cmd.Dir = a.shell.Getwd()
	cmd.Env = a.shell.Env.ToSlice()
	output, err := cmd.Output()
	if err != nil {
		// Do not return argv or stderr: mirror-keyed config includes the URL.
		return "", fmt.Errorf("silent git config failed: %w", err)
	}
	return string(output), nil
}

func (a *gitCheckoutAttempt) emitRemoteMirrorTelemetry(span trace.Span, speculative *speculativeAttempt) {
	target := speculative.plan.remoteMirror
	result := speculative.result
	skipReason := speculative.skipReason()
	if result.seed == "" && speculative.plan.seed {
		// The plan allowed a seed, but no fresh clone used the accelerator.
		result.seed = cloneKitSeedSkipped
	}
	attributes := []attribute.KeyValue{
		attribute.String("git.remote_mirror.outcome", result.outcome.String()),
		attribute.String("git.remote_mirror.site", target.site.String()),
	}
	if skipReason != remoteMirrorSkipNone {
		attributes = append(attributes, attribute.String("git.remote_mirror.skip_reason", string(skipReason)))
	}
	if result.duration > 0 {
		attributes = append(attributes, attribute.Int64("git.remote_mirror.duration_ms", result.duration.Milliseconds()))
	}
	if target.accelerator != nil {
		attributes = append(attributes, attribute.String("git.remote_mirror.source", "git-accelerator"))
	}
	if result.credentials != "" {
		attributes = append(attributes, attribute.String("git.remote_mirror.credentials", string(result.credentials)))
	}
	if result.refusal != "" {
		attributes = append(attributes, attribute.String("git.remote_mirror.error", string(result.refusal)))
	}
	if result.seed != "" {
		attributes = append(attributes, attribute.String("git.remote_mirror.seed", string(result.seed)))
	}
	span.SetAttributes(attributes...)

	message := "Remote Git mirror: outcome=" + result.outcome.String() + " site=" + target.site.String()
	if target.accelerator != nil {
		message += " source=git-accelerator"
	}
	if skipReason != remoteMirrorSkipNone {
		message += " skip_reason=" + string(skipReason)
	}
	if result.credentials != "" {
		message += " credentials=" + string(result.credentials)
	}
	if result.refusal != "" {
		message += " error=" + string(result.refusal)
	}
	if result.seed != "" {
		message += " seed=" + string(result.seed)
	}
	if result.duration > 0 {
		message += " duration=" + result.duration.Round(time.Millisecond).String()
	}
	if target.url != "" {
		message += " url=" + redact.URLCredentials(target.url)
	}
	a.shell.Commentf("%s", strings.TrimSpace(message))
}
