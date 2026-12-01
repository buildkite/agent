package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/roko"
	"github.com/buildkite/shellwords"
	"go.opentelemetry.io/otel/attribute"
)

var errAppendFetchHead = errors.New("cannot use --append (-a) with BUILDKITE_COMMIT=HEAD: checkout uses FETCH_HEAD, which may resolve to a stale commit; remove append from BUILDKITE_GIT_FETCH_FLAGS or specify a commit SHA")

// CheckoutPhase creates the build directory and makes sure we're running the
// build at the right commit.
func (e *Executor) CheckoutPhase(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "checkout", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()
	defer e.outputSpan(ctx)()

	e.status.start("checkout", "Checking out the repository")
	defer func() { e.status.finish("checkout", retErr, "The checkout") }()

	// Git error capture redacts Git's output with the job's registered secrets
	// before keeping only its last lines.
	ctx = withGitErrorNeedles(ctx, e.redactors.Needles)

	if err := e.executeGlobalHook(ctx, "pre-checkout"); err != nil {
		return err
	}

	if err := e.executePluginHook(ctx, "pre-checkout", e.pluginCheckouts); err != nil {
		return err
	}

	if err := e.validateRepositoryAllowedForCheckout(e.Repository); err != nil {
		return err
	}
	remoteMirrorURL := e.GitRemoteMirrorURL
	if remoteMirrorURL != "" {
		if err := e.validateRepositoryAllowedForCheckout(remoteMirrorURL); err != nil {
			e.shell.Commentf("Remote Git mirror is not permitted by --allowed-repositories; using canonical repository: %s", redact.URLCredentials(remoteMirrorURL))
			remoteMirrorURL = ""
		}
	}

	// Environment and pre-checkout hooks can change BUILDKITE_REPO. Refresh the
	// provider-neutral rewrite and primary-repository keyscan decision using the
	// repository that the checkout will actually use.
	if e.useRepositoryProviderGitCredentials() {
		if err := e.configureRepositoryProviderGitCredentials(ctx, true); err != nil {
			return fmt.Errorf("refreshing repository credentials before checkout: %w", err)
		}
	}

	// Remove the checkout directory if BUILDKITE_CLEAN_CHECKOUT is present
	if e.CleanCheckout {
		e.shell.Headerf("Cleaning pipeline checkout")
		if err := e.removeCheckoutDir(); err != nil {
			return err
		}
	}

	e.shell.Headerf("Preparing working directory")

	// If we have a blank repository then use a temp dir for builds
	if e.Repository == "" {
		buildDir, err := os.MkdirTemp("", "buildkite-job-"+e.JobID)
		if err != nil {
			return err
		}
		e.shell.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", buildDir)

		// Track the directory so we can remove it at the end of the job
		e.cleanupDirs = append(e.cleanupDirs, buildDir)
	}

	// Make sure the build directory exists
	if err := e.createCheckoutDir(); err != nil {
		return err
	}

	if err := e.checkout(ctx, e.defaultCheckoutWithMirror(remoteMirrorURL)); err != nil {
		return err
	}

	if err := e.sendCommitToBuildkite(ctx); err != nil {
		e.shell.OptionalWarningf("git-commit-resolution-failed", "Couldn't send commit information to Buildkite: %v", err)
	}

	// Store the current value of BUILDKITE_BUILD_CHECKOUT_PATH, so we can detect if
	// one of the post-checkout hooks changed it.
	previousCheckoutPath, exists := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if !exists {
		e.shell.Printf("Could not determine previous checkout path from BUILDKITE_BUILD_CHECKOUT_PATH")
	}

	// Run post-checkout hooks
	if experiments.IsEnabled(ctx, experiments.LegacyPostHookOrder) {
		// Legacy order = same order as pre-checkout
		if err := e.executeHooksForward(ctx, "post-checkout"); err != nil {
			return err
		}
	} else {
		// Modern order = reverse, to make composition easier
		if err := e.executeHooksReverse(ctx, "post-checkout"); err != nil {
			return err
		}
	}

	// Capture the new checkout path so we can see if it's changed.
	newCheckoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")

	// If the working directory has been changed by a hook, log and switch to it
	if previousCheckoutPath != "" && previousCheckoutPath != newCheckoutPath {
		e.shell.Headerf("A post-checkout hook has changed the working directory to \"%s\"", newCheckoutPath)

		if err := e.shell.Chdir(newCheckoutPath); err != nil {
			return err
		}
	}

	return nil
}

func (e *Executor) validateRepositoryAllowedForCheckout(repository string) error {
	if RepositoryAllowed(e.AllowedRepositories, repository) {
		return nil
	}
	return fmt.Errorf("repository %q is not permitted by --allowed-repositories", redact.URLCredentials(repository))
}

// checkout runs checkout hook or default checkout logic
func (e *Executor) checkout(ctx context.Context, defaultCheckout func(context.Context, int) error) error {
	if e.GitCommitVerification == GitCommitVerificationFailClosed {
		reason := e.commitVerificationSkipReason()
		switch {
		case e.SkipCheckout:
			reason = "checkout is skipped"
		case e.hasPluginHook("checkout"), e.hasGlobalHook("checkout"):
			reason = "custom checkout hook is configured"
		case e.Repository == "":
			reason = "no repository specified"
		}
		if reason != "" {
			err := fmt.Errorf("%w: %s (fail-closed mode)", ErrCommitVerificationUnavailable, reason)
			captureCheckoutError(ctx, e.shell, err)
			return err
		}
	}

	if e.SkipCheckout {
		e.shell.Commentf("Skipping checkout, BUILDKITE_SKIP_CHECKOUT is set")
		return nil
	}

	// There can only be one checkout hook, either plugin or global, in that order
	switch {
	case e.hasPluginHook("checkout"):
		if err := e.executePluginHook(ctx, "checkout", e.pluginCheckouts); err != nil {
			return err
		}
	case e.hasGlobalHook("checkout"):
		if err := e.executeGlobalHook(ctx, "checkout"); err != nil {
			return err
		}
	default:
		if e.Repository == "" {
			e.shell.Commentf("Skipping checkout, BUILDKITE_REPO is empty")
			break
		}

		// Fail fast before any git work if git-lfs is required but missing.
		// This operation only handles default checkout behavior, so it's possible for a custom checkout hook to require git-lfs but not have this check. That's a bit unfortunate, but we can add it to custom hooks later if needed.
		//
		// We probe via `git lfs version` rather than looking up `git-lfs` on
		// PATH directly: git resolves subcommands via GIT_EXEC_PATH before
		// falling back to PATH, so on platforms where git-lfs is bundled
		// alongside git (notably Git for Windows) the binary is reachable to
		// `git lfs ...` even when a PATH lookup would miss it. This matches
		// the resolution path used by the actual LFS commands later.
		if e.GitLFSEnabled {
			// Leave stderr visible: when this probe fails it is almost always
			// a misconfigured agent environment, and git's specific message
			// (e.g. "'lfs' is not a git command") is the fastest diagnostic.
			if _, err := e.shell.Command("git", "lfs", "version").RunAndCaptureStdout(ctx, shell.ShowStderr(true)); err != nil {
				captureCheckoutError(ctx, e.shell, errors.Join(errGitLFSPreflight, err))
				return fmt.Errorf("BUILDKITE_GIT_LFS_ENABLED=true but `git lfs version` failed; git-lfs may not be installed or not resolvable by git: %w", err)
			}
		}

		// Also fail fast on an unusable sparse checkout mode, or base branch fetch
		// mode. fetchSource and resolveSparseCheckout reject either again during the
		// checkout, but they can arrive from job env, and retrying a typo for the
		// whole attempt budget only delays the failure.
		if _, err := ParseSparseCheckoutMode(e.GitSparseCheckoutMode); err != nil {
			captureCheckoutError(ctx, e.shell, errors.Join(errInvalidSparseCheckoutMode, err))
			return err
		}
		if _, err := parseGitFetchBaseBranchMode(e.GitFetchBaseBranch); err != nil {
			captureCheckoutError(ctx, e.shell, errors.Join(errInvalidFetchBaseBranchMode, err))
			return err
		}

		maxAttempts := e.CheckoutAttempts
		if maxAttempts <= 0 {
			maxAttempts = 6
		}

		if err := roko.NewRetrier(
			roko.WithMaxAttempts(maxAttempts),
			roko.WithStrategy(roko.Exponential(2*time.Second, 0)),
			roko.WithJitter(),
		).DoWithContext(ctx, func(r *roko.Retrier) error {
			err := e.runDefaultCheckoutAttempt(ctx, r.AttemptCount(), defaultCheckout)
			if err == nil {
				return nil
			}
			captureCheckoutError(ctx, e.shell, err)

			decision := classifyCheckoutAttemptError(ctx.Err(), err)
			switch {
			case decision.warning != "":
				e.shell.Warningf("%s", decision.warning)
			case decision.stopRetry:
				e.shell.Warningf("Checkout failed! %s", err)
			default:
				e.shell.Warningf("Checkout failed! %s (%s)", err, r)
			}
			if decision.stopRetry {
				r.Break()
			}

			if decision.cleanWorkdir {
				if err := e.removeCheckoutDir(); err != nil {
					e.shell.Warningf("Failed to remove checkout dir while cleaning up after a checkout error: %v", err)
				}

				// Both the next attempt and teardown hooks expect the directory to exist.
				if err := e.createCheckoutDir(); err != nil {
					return err
				}
			}
			if decision.overrideErr != nil {
				return decision.overrideErr
			}

			return err
		}); err != nil {
			return err
		}
	}

	// After everything, we need to refresh checkout root.
	// This is because checkout hook might re-create the checkout root folder entirely, deprecating e.checkoutRoot.
	if err := e.refreshCheckoutRoot(); err != nil {
		return err
	}

	return nil
}

type checkoutRetryDecision struct {
	stopRetry    bool
	cleanWorkdir bool
	overrideErr  error
	warning      string // Empty means use the standard checkout failure warning.
}

// classifyCheckoutAttemptError decides how to handle a failed checkout attempt.
func classifyCheckoutAttemptError(ctxErr, err error) checkoutRetryDecision {
	var lockTimeout ErrTimedOutAcquiringLock
	var gitErr *gitError

	switch {
	case errors.Is(err, ErrCommitVerificationFailed),
		errors.Is(err, errNoBaseBranchToFetch),
		errors.Is(err, errBaseBranchFetchWritesNoRef),
		errors.Is(err, errAppendFetchHead):
		// A definitive verification failure or invalid fetch configuration won't improve on retry.
		return checkoutRetryDecision{stopRetry: true}
	case errors.Is(err, errCheckoutAttemptTimedOut):
		// A timeout needs a fresh attempt even if Git was signal-killed or verification failed to finish.
		return checkoutRetryDecision{cleanWorkdir: true}
	case errors.Is(err, ErrCommitVerificationUnavailable):
		// Verification already retries branch-tip fetches.
		return checkoutRetryDecision{stopRetry: true}
	case shell.IsExitError(err) && shell.ExitCode(err) == -1:
		return checkoutRetryDecision{stopRetry: true, warning: "Checkout was interrupted by a signal"}
	case errors.As(err, &lockTimeout):
		return checkoutRetryDecision{
			stopRetry:   true,
			overrideErr: &shell.ExitError{Code: 94, Err: err},
			warning:     fmt.Sprintf("Checkout could not acquire the %s lock before timing out", lockTimeout.Name),
		}
	case errors.As(err, &gitErr) && gitErr.Type == gitErrorFetchRetryClean:
		// Cleanup failures can wrap cancellation; remove unsafe state first.
		return checkoutRetryDecision{stopRetry: gitErr.stopCheckoutRetry, cleanWorkdir: true}
	case errors.Is(err, context.Canceled):
		return checkoutRetryDecision{stopRetry: true, warning: "Checkout was cancelled"}
	case errors.Is(ctxErr, context.Canceled):
		return checkoutRetryDecision{stopRetry: true, warning: "Checkout was cancelled due to context cancellation"}
	}

	if gitErr == nil {
		// For unknown errors, start with a clean checkout just in case.
		return checkoutRetryDecision{cleanWorkdir: true}
	}

	decision := checkoutRetryDecision{stopRetry: gitErr.stopCheckoutRetry}
	switch gitErr.Type {
	case gitErrorClean, gitErrorCleanSubmodules, gitErrorClone, gitErrorCloneTimeout,
		gitErrorCheckoutRetryClean, gitErrorFetchBadObject, gitErrorFetchRefNotOnRemote:
		// A fresh clone can recover from broken local state.
		decision.cleanWorkdir = true
	}
	return decision
}

// errCheckoutAttemptTimedOut is a sentinel marker, joined into the error
// returned by runDefaultCheckoutAttempt when the per-attempt timeout fires.
// The retry loop matches it explicitly so a timeout-killed git process is
// retried instead of being treated like a user signal.
var errCheckoutAttemptTimedOut = errors.New("checkout attempt timed out")

// runDefaultCheckoutAttempt runs defaultCheckoutPhase, applying a per-attempt
// timeout if BUILDKITE_GIT_CHECKOUT_TIMEOUT is set. On timeout the returned
// error is joined with errCheckoutAttemptTimedOut so the retry loop can
// distinguish a timeout-kill from other signal-terminated processes.
func (e *Executor) runDefaultCheckoutAttempt(ctx context.Context, previousAttempts int, defaultCheckout func(context.Context, int) error) error {
	var reports gitErrorReports
	// Settle the result and cancel the attempt timer before delivering
	// observations under the parent job context. Reporting must not turn a
	// completed Git failure into a timeout or affect mirror fallback decisions.
	defer func() { reports.deliver(ctx, e.shell) }()
	attemptCtx := context.WithValue(ctx, gitErrorReportsKey{}, &reports)
	if e.GitCheckoutTimeout <= 0 {
		return defaultCheckout(attemptCtx, previousAttempts)
	}

	timeout := time.Duration(e.GitCheckoutTimeout) * time.Second
	attemptCtx, cancel := context.WithTimeout(attemptCtx, timeout)
	defer cancel()

	err := defaultCheckout(attemptCtx, previousAttempts)
	if err != nil && attemptCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return fmt.Errorf("%w after %s: %w", errCheckoutAttemptTimedOut, timeout, err)
	}
	return err
}

func (e *Executor) defaultCheckoutWithMirror(remoteMirrorURL string) func(context.Context, int) error {
	return func(ctx context.Context, previousAttempts int) error {
		return e.defaultCheckoutPhase(ctx, previousAttempts, remoteMirrorURL)
	}
}

// defaultCheckoutPhase runs one attempt for the configured repository when
// there is no checkout hook. It runs in the directory prepared by CheckoutPhase
// (or recreated by the retry loop). previousAttempts counts prior attempts.
func (e *Executor) defaultCheckoutPhase(ctx context.Context, previousAttempts int, remoteMirrorURL string) (retErr error) {
	span, spanCtx := tracetools.StartSpanFromContext(ctx, "repo-checkout", e.TracingBackend)
	span.SetAttributes(
		attribute.String("checkout.repo_name", redact.URLCredentials(e.Repository)),
		attribute.String("checkout.refspec", e.RefSpec),
		attribute.String("checkout.commit", e.Commit),
		attribute.Int("checkout.attempt", previousAttempts+1),
	)
	defer func() { tracetools.FinishWithError(span, retErr) }()

	attempt := e.resolveRemoteMirrorAttempt(previousAttempts, remoteMirrorURL)
	attempt.cloneKit = e.originCloneKitSource(ctx, previousAttempts, remoteMirrorURL)
	defer func() { e.emitRemoteMirrorTelemetry(span, attempt) }()

	// Adopt the repo-checkout child ctx so git.* spans nest under it.
	ctx = spanCtx

	// Reject append before any fetch (including the base branch or mirror) can
	// leave an earlier entry that a HEAD checkout would mistake for this build.
	gitFetchFlags, err := shellwords.Split(e.GitFetchFlags)
	if err != nil {
		return fmt.Errorf("splitting --git-fetch-flags %q: %w", e.GitFetchFlags, err)
	}
	if e.Commit == "HEAD" && hasAppendFetchFlags(gitFetchFlags) {
		return errAppendFetchHead
	}

	sshKeyPath, cleanupSSHKey, err := e.prepareGitSSHKey()
	if err != nil {
		return fmt.Errorf("preparing git ssh key: %w", err)
	}
	if cleanupSSHKey != nil {
		defer func() {
			if cleanupErr := cleanupSSHKey(); cleanupErr != nil {
				cleanupErr = fmt.Errorf("cleaning up git ssh key %q: %w", sshKeyPath, cleanupErr)
				retErr = errors.Join(retErr, cleanupErr)
			}
		}()
	}

	var mirrorDir string

	// If we can, get a mirror of the git repository to use for reference later
	if e.GitMirrorsPath != "" && e.Repository != "" {
		span.SetAttributes(attribute.Bool("checkout.is_using_git_mirrors", true))

		var err error

		mirrorSpan, mirrorCtx := e.traceOpSpan(ctx, "git.mirror.update")
		mirrorSpan.SetAttributes(attribute.String("git.repo", redact.URLCredentials(e.Repository)))

		mirrorDir, err = e.getOrUpdateMirrorDir(mirrorCtx, e.Repository, &attempt)

		tracetools.FinishWithError(mirrorSpan, err)

		if err != nil {
			return fmt.Errorf("getting/updating git mirror: %w", err)
		}
		e.shell.Env.Set("BUILDKITE_REPO_MIRROR", mirrorDir)
	}

	// Resolve the sparse checkout for this build (inactive means a full checkout).
	sparse, err := resolveSparseCheckout(ctx, e.shell, e.GitSparseCheckoutPaths, e.GitSparseCheckoutMode)
	if err != nil {
		return err
	}

	// Split the git clone flags into an array of strings, so we can append
	// additional flags if needed (e.g., --reference, --dissociate, --sparse, --filter=blob:none).
	gitCloneFlags, err := shellwords.Split(e.GitCloneFlags)
	if err != nil {
		return fmt.Errorf("splitting --git-clone-flags %q: %w", e.GitCloneFlags, err)
	}

	// Snapshot whether the user supplied their own --filter before we
	// potentially append one — the fetch-side decision depends on the
	// original user-supplied state, not on flags we auto-add here.
	userSuppliedCloneFilter := hasPartialFilterFlags(gitCloneFlags)

	if err := e.prepareCheckoutWorkdir(ctx, &attempt, sparse, mirrorDir, gitCloneFlags, userSuppliedCloneFilter); err != nil {
		return err
	}

	// Git clean prior to checkout, we do this even if submodules have been
	// disabled to ensure previous submodules are cleaned up
	if err := e.traceOp(ctx, "git.clean.pre", func(ctx context.Context) error {
		if hasGitSubmodules(e.shell) {
			if err := gitCleanSubmodules(ctx, e.shell, e.GitCleanFlags); err != nil {
				return fmt.Errorf("cleaning git submodules: %w", err)
			}
		}

		if err := gitClean(ctx, e.shell, e.GitCleanFlags); err != nil {
			return fmt.Errorf("cleaning git repository: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// Install LFS filter before fetch so the filter is registered before any
	// network operation, following the conventional git-lfs setup order.
	if e.GitLFSEnabled {
		e.shell.Commentf("Installing Git LFS filter")
		if err := e.traceOp(ctx, "git.lfs.install", func(ctx context.Context) error {
			return e.shell.Command("git", "lfs", "install", "--local").Run(ctx)
		}); err != nil {
			return fmt.Errorf("installing git lfs filter: %w", err)
		}
	}

	addBloblessFilter := sparse.active() &&
		e.shell.Env.GetString("BUILDKITE_KUBERNETES_EXEC", "") != "true" &&
		!e.usesOnHostReferenceMirror(mirrorDir) &&
		!userSuppliedCloneFilter &&
		!hasPartialFilterFlags(gitFetchFlags)
	if err := e.fetchSource(ctx, addBloblessFilter, &attempt); err != nil {
		return err
	}

	verifySpan, verifyCtx := e.traceOpSpan(ctx, "git.verify_commit")
	verified, err := e.verifyCommit(verifyCtx)
	tracetools.FinishWithError(verifySpan, err)
	if err != nil {
		return err
	}
	e.commitVerified = e.commitVerified || verified

	sparseSpan, sparseCtx := e.traceOpSpan(ctx, "git.sparse_checkout")
	sparseMode := "none"
	if sparse.active() {
		sparseMode = sparse.mode.String()
	}
	sparseSpan.SetAttributes(
		attribute.Int("git.path_count", len(sparse.paths)),
		attribute.String("git.sparse_mode", sparseMode),
	)

	sparseCheckoutActive, err := e.setupSparseCheckout(sparseCtx, sparse)

	tracetools.FinishWithError(sparseSpan, err)

	if err != nil {
		return err
	}

	gitCheckoutFlags := e.GitCheckoutFlags

	if err := e.traceOp(ctx, "git.checkout", func(ctx context.Context) error {
		if e.Commit == "HEAD" {
			if err := gitCheckout(ctx, e.shell, gitCheckoutFlags, "FETCH_HEAD"); err != nil {
				return fmt.Errorf("checking out FETCH_HEAD: %w", err)
			}
		} else {
			if err := gitCheckout(ctx, e.shell, gitCheckoutFlags, e.Commit); err != nil {
				return fmt.Errorf("checking out commit %q: %w", e.Commit, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	gitSubmodules := false
	if hasGitSubmodules(e.shell) {
		switch {
		case sparseCheckoutActive:
			e.shell.OptionalWarningf("submodules-init-skipped", "Submodule initialization skipped during sparse checkout")
		case e.GitSubmodules:
			e.shell.Commentf("Git submodules detected")
			gitSubmodules = true
		default:
			e.shell.OptionalWarningf("submodules-disabled", "This repository has submodules, but submodules are disabled")
		}
	}

	if gitSubmodules {
		if err := e.updateGitSubmodules(ctx); err != nil {
			return err
		}
	}

	// Git LFS vs sparse-checkout (SUP-6529). How far we can reuse the sparse
	// paths depends on the mode:
	//
	//	mode     | git lfs fetch                 | git lfs checkout
	//	---------|-------------------------------|----------------------------------
	//	(none)   | all objects                   | all objects
	//	cone     | --include=<sparse dirs>       | pathspecs = same dirs
	//	no-cone  | all objects                   | only non-skip-worktree LFS paths
	//
	// Cone paths are plain directories, so they work as both --include filters and
	// checkout pathspecs. Non-cone paths are gitignore-style patterns (globs,
	// "!/docs/"); --include has no negation, and pathspecs don't understand
	// those patterns, so lfsInclude returns nil and fetch stays unscoped.
	// Fetching everything is fine (objects just sit in .git/lfs), but an
	// unscoped `lfs checkout` walks every pointer in HEAD and recreates
	// sparse-excluded files that only have skip-worktree set — they then
	// survive the later git clean. In that case we call materializedLFSPaths
	// and pass the result as CheckoutPaths so checkout stays inside the sparse
	// working tree.
	if e.GitLFSEnabled {
		lfsArgs := gitLFSFetchCheckoutArgs{
			Shell:        e.shell,
			Retry:        true,
			FetchInclude: sparse.lfsInclude(), // cone dirs; nil when inactive or no-cone
		}
		if mirrorDir != "" && e.mirrorLFSCacheEnabled() {
			// Reuse LFS objects prefetched into the persistent mirror (see
			// checkout_mirror_lfs.go). Point at the mirror itself rather than
			// mirrorDir: snapshots and dissociated clones contain Git objects
			// only, while the LFS objects live in the persistent mirror.
			lfsArgs.ReferenceDir = filepath.Join(e.GitMirrorsPath, dirForRepository(e.Repository))
		}
		if sparse.noCone() {
			// FetchInclude is empty on purpose (see table above). Scope checkout
			// to LFS paths that are still in the sparse working tree.
			paths, err := e.materializedLFSPaths(ctx)
			if err != nil {
				return err
			}
			lfsArgs.CheckoutPaths = &paths
			e.shell.Commentf("Fetching all Git LFS objects; checking out %d path(s) present in the sparse working tree (%s mode)", len(paths), sparse.mode)
		}
		if err := e.traceOp(ctx, "git.lfs.fetch", func(ctx context.Context) error {
			return gitLFSFetchCheckout(ctx, lfsArgs)
		}); err != nil {
			return err
		}
	}

	// Git clean after checkout. We need to do this because submodules could have
	// changed in between the last checkout and this one. A double clean is the only
	// good solution to this problem that we've found
	e.shell.Commentf("Cleaning again to catch any post-checkout changes")

	if err := e.traceOp(ctx, "git.clean.post", func(ctx context.Context) error {
		if err := gitClean(ctx, e.shell, e.GitCleanFlags); err != nil {
			return fmt.Errorf("cleaning repository post-checkout: %w", err)
		}

		if gitSubmodules {
			if err := gitCleanSubmodules(ctx, e.shell, e.GitCleanFlags); err != nil {
				return fmt.Errorf("cleaning submodules post-checkout: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if _, hasToken := e.shell.Env.Get("BUILDKITE_AGENT_ACCESS_TOKEN"); !hasToken {
		e.shell.Warningf("Skipping sending Git information to Buildkite as $BUILDKITE_AGENT_ACCESS_TOKEN is missing")
		return nil
	}

	// resolve BUILDKITE_COMMIT based on the local git repo
	e.resolveCommit(ctx)

	return nil
}

func (e *Executor) getOrUpdateMirrorDir(ctx context.Context, repository string, attempt *remoteMirrorAttempt) (string, error) {
	store := mirrorStore{
		shell:          e.shell,
		path:           e.GitMirrorsPath,
		cloneFlags:     e.GitCloneMirrorFlags,
		lockTimeout:    time.Second * time.Duration(e.GitMirrorsLockTimeout),
		tracingBackend: e.TracingBackend,
		skipUpdate:     e.GitMirrorsSkipUpdate,
		debug:          e.Debug,
	}
	req := mirrorRequest{
		repository:  repository,
		mainRepo:    repository == e.Repository,
		commit:      e.Commit,
		accelerator: attempt,
		snapshot:    e.CleanCheckout && e.includePhase("command"),
	}
	if req.mainRepo {
		req.branch = e.Branch
		req.refKind = e.refspecKind()
		switch req.refKind {
		case refspecCustom:
			req.refspec = e.RefSpec
		case refspecGithubPRHead, refspecGithubPRMerge:
			req.refspec = e.githubPRRefspec()
		default:
			req.headRefs = e.headBuildRefs()
		}
		req.cacheLFS = e.mirrorLFSCacheEnabled()
		req.sparsePaths = e.GitSparseCheckoutPaths
		req.sparseMode = e.GitSparseCheckoutMode
	}
	ref, err := store.getOrUpdate(ctx, req)
	if ref.snapshotDir != "" {
		e.cleanupDirs = append(e.cleanupDirs, ref.snapshotDir)
	}
	return ref.dir, err
}

// updateGitSubmodules syncs, updates, and resets the repository's git
// submodules. When git mirrors are configured, each submodule is mirrored and
// updated with a reference to its mirror; otherwise submodules are updated
// with a plain clean update.
func (e *Executor) updateGitSubmodules(ctx context.Context) (retErr error) {
	submodulesSpan, ctx := e.traceOpSpan(ctx, "git.submodules")
	submodulesSpan.SetAttributes(attribute.Bool("git.mirrored", e.GitMirrorsPath != ""))
	defer func() { tracetools.FinishWithError(submodulesSpan, retErr) }()

	// `submodule sync` will ensure the .git/config
	// matches the .gitmodules file.  The command
	// is only available in git version 1.8.1, so
	// if the call fails, continue the job
	// script, and show an informative error.
	if err := e.shell.Command("git", "submodule", "sync", "--recursive").Run(ctx); err != nil {
		gitVersionOutput, _ := e.shell.Command("git", "--version").RunAndCaptureStdout(ctx)
		e.shell.Warningf("Failed to recursively sync git submodules. This is most likely because you have an older version of git installed (" + gitVersionOutput + ") and you need version 1.8.1 and above. If you're using submodules, it's highly recommended you upgrade if you can.")
	}

	args := []string{}
	for _, config := range e.GitSubmoduleCloneConfig {
		// -c foo=bar is valid, -c foo= is valid, -c foo is valid, but...
		// -c (nothing) is invalid.
		// This could happen because the env var was set to an empty value.
		if config == "" {
			continue
		}
		args = append(args, "-c", config)
	}

	// Checking for submodule repositories
	submoduleRepos, err := gitEnumerateSubmoduleURLs(ctx, e.shell)
	if err != nil {
		e.shell.Warningf("Failed to enumerate git submodules: %v", err)
		return nil
	}

	submodulesSpan.SetAttributes(attribute.Int("git.count", len(submoduleRepos)))

	mirrorSubmodules := e.GitMirrorsPath != ""
	if mirrorSubmodules {
		for _, repository := range submoduleRepos {
			isRelativeSubmodule := isRelativeSubmoduleURL(repository)
			mirrorRepository := repository
			if isRelativeSubmodule {
				resolvedRepository, err := resolveGitSubmoduleURL(e.Repository, repository)
				if err != nil {
					e.shell.Warningf("Failed to resolve relative submodule URL %q against %q for git mirror: %v", repository, redact.URLCredentials(e.Repository), err)
					mirrorRepository = ""
				} else {
					mirrorRepository = resolvedRepository
				}
			}

			var mirrorDir string
			if mirrorRepository != "" {
				// getOrUpdateMirrorDir is shared with the main repo's mirror update, so
				// this produces the same sub-tree of spans; git.repo distinguishes
				// submodules since the span names repeat.
				subMirrorSpan, subMirrorCtx := e.traceOpSpan(ctx, "git.mirror.update")
				subMirrorSpan.SetAttributes(attribute.String("git.repo", redact.URLCredentials(mirrorRepository)))
				if mirrorRepository != repository {
					subMirrorSpan.SetAttributes(attribute.String("git.raw_repo", redact.URLCredentials(repository)))
					e.shell.Commentf("Resolved relative submodule URL %q to %q for git mirror", repository, redact.URLCredentials(mirrorRepository))
				}

				var err error
				mirrorDir, err = e.getOrUpdateMirrorDir(subMirrorCtx, mirrorRepository, nil)

				tracetools.FinishWithError(subMirrorSpan, err)

				if err != nil {
					if !isRelativeSubmodule {
						return fmt.Errorf("getting/updating mirror dir for submodules: %w", err)
					}
					e.shell.Warningf("Failed to update git mirror for resolved relative submodule URL %q (%q): %v", repository, redact.URLCredentials(mirrorRepository), err)
					mirrorDir = ""
				}
			}

			submoduleArgs := slices.Clone(args)
			if mirrorDir != "" {
				submoduleArgs = append(submoduleArgs, "submodule", "update", "--init", "--recursive", "--force", "--reference", mirrorDir)
				if e.GitMirrorCheckoutMode == "dissociate" {
					submoduleArgs = append(submoduleArgs, "--dissociate")
				}
			} else {
				// Fall back to a clean update, rather than failing the checkout and therefore the build
				submoduleArgs = append(submoduleArgs, "submodule", "update", "--init", "--recursive", "--force")
			}

			if err := e.traceOp(ctx, "git.submodule.update", func(ctx context.Context) error {
				return e.shell.Command("git", submoduleArgs...).Run(ctx)
			}); err != nil {
				return fmt.Errorf("updating submodules: %w", err)
			}
		}
	} else { // no submodule mirrors
		args = append(args, "submodule", "update", "--init", "--recursive", "--force")
		if err := e.traceOp(ctx, "git.submodule.update", func(ctx context.Context) error {
			return e.shell.Command("git", args...).Run(ctx)
		}); err != nil {
			return fmt.Errorf("updating submodules: %w", err)
		}
	}

	cmd := e.shell.Command("git", "submodule", "foreach", "--recursive", "git reset --hard")
	if err := cmd.Run(ctx); err != nil {
		return fmt.Errorf("resetting submodules: %w", err)
	}

	return nil
}

// createCheckoutDir checks for the existence of a directory at
// $BUILDKITE_BUILD_CHECKOUT_PATH, and creates it if it does not exist.
// It opens the checkout directory as an [os.Root], saved to e.checkoutRoot.
// It then changes e.shell's working directory to the checkout directory.
func (e *Executor) createCheckoutDir() error {
	checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")

	if !osutil.FileExists(checkoutPath) {
		e.shell.Commentf("Creating %q", checkoutPath)
		// Actual file permissions will be reduced by umask, and won't be 0o777 unless the user has manually changed the umask to 000
		if err := os.MkdirAll(checkoutPath, 0o777); err != nil {
			return err
		}
	}

	if err := e.refreshCheckoutRoot(); err != nil {
		return err
	}

	if e.shell.Getwd() != checkoutPath {
		if err := e.shell.Chdir(checkoutPath); err != nil {
			return err
		}
	}

	return nil
}

// refreshCheckoutRoot refreshes e.checkoutRoot
func (e *Executor) refreshCheckoutRoot() error {
	checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if e.checkoutRoot != nil {
		if err := e.checkoutRoot.Close(); err != nil {
			// While it's unlikely, it's not a blocking error
			e.shell.Warningf("unable to close existing checkoutRoot during refreshCheckoutRoot: %w", err)
		}
	}
	root, err := os.OpenRoot(checkoutPath)
	if err != nil {
		return fmt.Errorf("opening checkout path as root: %w", err)
	}
	// This cleanup is largely ornamental, since the executor pointer only
	// becomes unreachable when the bootstrap exits.
	runtime.AddCleanup(e, func(r *os.Root) { _ = r.Close() }, root)
	e.checkoutRoot = root
	return nil
}

func (e *Executor) removeCheckoutDir() error {
	checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")

	if e.checkoutRoot != nil {
		_ = e.checkoutRoot.Close()
		e.checkoutRoot = nil
	}

	// on windows, sometimes removing large dirs can fail for various reasons
	// for instance having files open
	// see https://github.com/golang/go/issues/20841
	for range 10 {
		e.shell.Commentf("Removing %s", checkoutPath)
		if err := os.RemoveAll(checkoutPath); err != nil {
			e.shell.Errorf("Failed to remove \"%s\" (%s)", checkoutPath, err)
		} else {
			if _, err := os.Stat(checkoutPath); os.IsNotExist(err) {
				return nil
			} else {
				e.shell.Errorf("Failed to remove %s", checkoutPath)
			}
		}
		e.shell.Commentf("Waiting 10 seconds")
		<-time.After(time.Second * 10)
	}

	return fmt.Errorf("failed to remove %s", checkoutPath)
}
