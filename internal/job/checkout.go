package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/roko"
)

var (
	errAppendFetchHead         = errors.New("cannot use --append (-a) with BUILDKITE_COMMIT=HEAD: checkout uses FETCH_HEAD, which may resolve to a stale commit; remove append from BUILDKITE_GIT_FETCH_FLAGS or specify a commit SHA")
	errInvalidCheckoutGitFlags = errors.New("invalid Git flags")
)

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
	var remoteMirror remoteMirrorSource
	if e.GitSnapshots {
		// Git snapshots replace every kind of mirror for the job. The backend's
		// settings stay as they are for other jobs.
		if e.GitRemoteMirrorURL != "" || e.GitAcceleratorURL != "" {
			e.shell.Commentf("Git snapshots are enabled; not using the remote Git mirror or Git accelerator for this job")
		}
	} else {
		remoteMirror = remoteMirrorSource{url: e.GitRemoteMirrorURL}
		rejectedMirror := remoteMirror.url != "" && e.validateRepositoryAllowedForCheckout(remoteMirror.url) != nil
		if rejectedMirror {
			remoteMirror.url = ""
		}
		if remoteMirror.url == "" && e.GitAcceleratorURL != "" && experiments.IsEnabled(ctx, experiments.GitAcceleratorMirror) {
			remoteMirror = e.gitAcceleratorSource()
		}
		if rejectedMirror {
			fallback := "canonical repository"
			if remoteMirror.accelerator != nil {
				fallback = "Git accelerator"
			}
			e.shell.Commentf("Remote Git mirror is not permitted by --allowed-repositories; using %s: %s", fallback, redact.URLCredentials(e.GitRemoteMirrorURL))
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
		checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
		if err := e.checkoutDir.remove(e.shell, checkoutPath); err != nil {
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
	checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if err := e.checkoutDir.create(e.shell, checkoutPath); err != nil {
		return err
	}

	if err := e.restoreGitSnapshot(ctx, checkoutPath); err != nil {
		return err
	}

	if err := e.checkout(ctx, e.defaultCheckoutWithMirror(remoteMirror)); err != nil {
		return err
	}

	e.saveGitSnapshot(ctx)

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
				checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
				if err := e.checkoutDir.remove(e.shell, checkoutPath); err != nil {
					e.shell.Warningf("Failed to remove checkout dir while cleaning up after a checkout error: %v", err)
				}

				// Both the next attempt and teardown hooks expect the directory to exist.
				if err := e.checkoutDir.create(e.shell, checkoutPath); err != nil {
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

	// A checkout hook can replace the directory entirely, invalidating the old root.
	checkoutPath, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if err := e.checkoutDir.replaceRoot(e.shell, checkoutPath); err != nil {
		return fmt.Errorf("opening checkout path as root: %w", err)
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
		errors.Is(err, errAppendFetchHead),
		errors.Is(err, errInvalidCheckoutGitFlags):
		// A definitive verification failure or invalid configuration won't improve on retry.
		return checkoutRetryDecision{stopRetry: true}
	case errors.Is(err, errCheckoutAttemptTimedOut):
		// A timeout needs a fresh attempt even if Git was signal-killed or verification failed to finish.
		return checkoutRetryDecision{cleanWorkdir: true}
	case errors.Is(err, ErrCommitVerificationUnavailable) && !errors.As(err, &gitErr):
		// Verification retries its own fetches. For HEAD the branch-tip fetch
		// is the source fetch, so its gitError follows normal checkout recovery.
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

func (e *Executor) defaultCheckoutWithMirror(remoteMirror remoteMirrorSource) func(context.Context, int) error {
	return func(ctx context.Context, previousAttempts int) error {
		return e.defaultCheckoutPhase(ctx, previousAttempts, remoteMirror)
	}
}

func (e *Executor) defaultCheckoutPhase(ctx context.Context, previousAttempts int, remoteMirror remoteMirrorSource) error {
	attempt, err := e.newGitCheckoutAttempt()
	if err != nil {
		return err
	}
	err = attempt.run(ctx, previousAttempts, remoteMirror)
	// Apply partial results even on failure: retries must use the same pin,
	// job teardown owns snapshots from every attempt, and later phases and
	// hooks see the mirror the attempt used. Only a successful attempt
	// resolves a commit.
	if attempt.pinnedCommit != "" {
		e.Commit = attempt.pinnedCommit
	}
	e.commitVerified = e.commitVerified || attempt.verified
	e.cleanupDirs = append(e.cleanupDirs, attempt.snapshotDirs...)
	if attempt.mirrorUpdated {
		e.shell.Env.Set("BUILDKITE_REPO_MIRROR", attempt.mirrorDir)
	}
	if attempt.resolvedCommit != "" {
		e.shell.Env.Set("BUILDKITE_COMMIT", attempt.resolvedCommit)
	}
	return err
}

// newGitCheckoutAttempt fails if the Git flag settings can't be split.
func (e *Executor) newGitCheckoutAttempt() (*gitCheckoutAttempt, error) {
	flags, err := parseCheckoutGitFlags(&e.ExecutorConfig)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidCheckoutGitFlags, err)
	}
	return &gitCheckoutAttempt{
		ExecutorConfig:      e.ExecutorConfig,
		flags:               flags,
		shell:               e.shell,
		checkoutDir:         &e.checkoutDir,
		canonicalRepository: e.canonicalRepository,
		snapshotMirrors:     e.CleanCheckout && e.includePhase("command"),
		checkoutPath:        e.shell.Env.GetString("BUILDKITE_BUILD_CHECKOUT_PATH", ""),
	}, nil
}
