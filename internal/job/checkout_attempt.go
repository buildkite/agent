package job

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/shellwords"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// gitCheckoutAttempt performs the Git work for one default checkout. It uses
// the prepared shell and does not own hooks, retries, or job teardown.
type gitCheckoutAttempt struct {
	shell               *shell.Shell
	checkoutDir         *checkoutDirectory
	canonicalRepository string
	snapshotMirrors     bool
	snapshotDirs        []string

	Debug                        bool
	Repository                   string
	Commit                       string
	Branch                       string
	Tag                          string
	RefSpec                      string
	PullRequest                  string
	PullRequestHeadCommit        string
	PullRequestUsingMergeRefspec bool
	PipelineProvider             string
	PipelineSlug                 string
	GitCheckoutFlags             string
	GitCloneFlags                string
	GitFetchFlags                string
	GitCleanFlags                string
	GitSSHKey                    string
	GitCommitVerification        string
	GitSkipFetchExistingCommits  bool
	GitFetchBaseBranch           string
	GitSparseCheckoutPaths       []string
	GitSparseCheckoutMode        string
	GitSubmodules                bool
	GitSubmoduleCloneConfig      []string
	GitLFSEnabled                bool
	GitMirrorsPath               string
	GitMirrorsLockTimeout        int
	GitMirrorsSkipUpdate         bool
	GitMirrorsLFSCache           bool
	GitCloneMirrorFlags          string
	GitMirrorCheckoutMode        string
	TracingBackend               string
}

type checkoutAttemptResult struct {
	pinnedCommit string
	verified     bool
	snapshotDirs []string
}

func (a *gitCheckoutAttempt) traceOpSpan(ctx context.Context, name string) (trace.Span, context.Context) {
	return tracetools.StartSpanFromContext(ctx, name, a.TracingBackend)
}

func (a *gitCheckoutAttempt) traceOp(ctx context.Context, name string, fn func(context.Context) error) error {
	return traceOp(ctx, a.TracingBackend, name, fn)
}

// run operates in the shell's prepared working directory. It returns any
// results produced before an error so the caller can retry or tear down.
func (a *gitCheckoutAttempt) run(ctx context.Context, previousAttempts int, remoteMirrorURL string) (result checkoutAttemptResult, retErr error) {
	defer func() { result.snapshotDirs = a.snapshotDirs }()

	span, spanCtx := tracetools.StartSpanFromContext(ctx, "repo-checkout", a.TracingBackend)
	span.SetAttributes(
		attribute.String("checkout.repo_name", redact.URLCredentials(a.Repository)),
		attribute.String("checkout.refspec", a.RefSpec),
		attribute.String("checkout.commit", a.Commit),
		attribute.Int("checkout.attempt", previousAttempts+1),
	)
	defer func() { tracetools.FinishWithError(span, retErr) }()

	attempt := a.resolveRemoteMirrorAttempt(previousAttempts, remoteMirrorURL)
	attempt.cloneKit = a.originCloneKitSource(ctx, previousAttempts, remoteMirrorURL)
	defer func() { a.emitRemoteMirrorTelemetry(span, attempt) }()

	// Adopt the repo-checkout child ctx so git.* spans nest under it.
	ctx = spanCtx

	// Reject append before any fetch (including the base branch or mirror) can
	// leave an earlier entry that a HEAD checkout would mistake for this build.
	gitFetchFlags, err := shellwords.Split(a.GitFetchFlags)
	if err != nil {
		return result, fmt.Errorf("splitting --git-fetch-flags %q: %w", a.GitFetchFlags, err)
	}
	if a.Commit == "HEAD" && hasAppendFetchFlags(gitFetchFlags) {
		return result, errAppendFetchHead
	}

	sshKeyPath, cleanupSSHKey, err := a.prepareGitSSHKey()
	if err != nil {
		return result, fmt.Errorf("preparing git ssh key: %w", err)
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
	if a.GitMirrorsPath != "" && a.Repository != "" {
		span.SetAttributes(attribute.Bool("checkout.is_using_git_mirrors", true))

		var err error

		mirrorSpan, mirrorCtx := a.traceOpSpan(ctx, "git.mirror.update")
		mirrorSpan.SetAttributes(attribute.String("git.repo", redact.URLCredentials(a.Repository)))

		mirrorDir, err = a.getOrUpdateMirrorDir(mirrorCtx, a.Repository, &attempt)

		tracetools.FinishWithError(mirrorSpan, err)

		if err != nil {
			return result, fmt.Errorf("getting/updating git mirror: %w", err)
		}
		a.shell.Env.Set("BUILDKITE_REPO_MIRROR", mirrorDir)
	}

	// Resolve the sparse checkout for this build (inactive means a full checkout).
	sparse, err := resolveSparseCheckout(ctx, a.shell, a.GitSparseCheckoutPaths, a.GitSparseCheckoutMode)
	if err != nil {
		return result, err
	}

	// Split the git clone flags into an array of strings, so we can append
	// additional flags if needed (e.g., --reference, --dissociate, --sparse, --filter=blob:none).
	gitCloneFlags, err := shellwords.Split(a.GitCloneFlags)
	if err != nil {
		return result, fmt.Errorf("splitting --git-clone-flags %q: %w", a.GitCloneFlags, err)
	}

	// Snapshot whether the user supplied their own --filter before we
	// potentially append one — the fetch-side decision depends on the
	// original user-supplied state, not on flags we auto-add here.
	userSuppliedCloneFilter := hasPartialFilterFlags(gitCloneFlags)

	checkoutPath, _ := a.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	workdir := checkoutWorkdir{
		shell:          a.shell,
		directory:      a.checkoutDir,
		checkoutPath:   checkoutPath,
		repository:     a.Repository,
		commit:         a.Commit,
		mirrorsEnabled: a.GitMirrorsPath != "",
		mirrorMode:     a.GitMirrorCheckoutMode,
		tracingBackend: a.TracingBackend,
	}
	if err := workdir.prepare(ctx, &attempt, sparse, mirrorDir, gitCloneFlags, userSuppliedCloneFilter); err != nil {
		return result, err
	}

	// Git clean prior to checkout, we do this even if submodules have been
	// disabled to ensure previous submodules are cleaned up
	if err := a.traceOp(ctx, "git.clean.pre", func(ctx context.Context) error {
		if hasGitSubmodules(a.shell) {
			if err := gitCleanSubmodules(ctx, a.shell, a.GitCleanFlags); err != nil {
				return fmt.Errorf("cleaning git submodules: %w", err)
			}
		}

		if err := gitClean(ctx, a.shell, a.GitCleanFlags); err != nil {
			return fmt.Errorf("cleaning git repository: %w", err)
		}
		return nil
	}); err != nil {
		return result, err
	}

	// Install LFS filter before fetch so the filter is registered before any
	// network operation, following the conventional git-lfs setup order.
	if a.GitLFSEnabled {
		a.shell.Commentf("Installing Git LFS filter")
		if err := a.traceOp(ctx, "git.lfs.install", func(ctx context.Context) error {
			return a.shell.Command("git", "lfs", "install", "--local").Run(ctx)
		}); err != nil {
			return result, fmt.Errorf("installing git lfs filter: %w", err)
		}
	}

	addBloblessFilter := sparse.active() &&
		a.shell.Env.GetString("BUILDKITE_KUBERNETES_EXEC", "") != "true" &&
		!usesOnHostReferenceMirror(mirrorDir, a.GitMirrorCheckoutMode) &&
		!userSuppliedCloneFilter &&
		!hasPartialFilterFlags(gitFetchFlags)
	if err := a.fetchSource(ctx, addBloblessFilter, &attempt); err != nil {
		return result, err
	}

	verifySpan, verifyCtx := a.traceOpSpan(ctx, "git.verify_commit")
	pinnedCommit, verified, err := a.verifyCommit(verifyCtx)
	tracetools.FinishWithError(verifySpan, err)
	result.pinnedCommit = pinnedCommit
	if pinnedCommit != "" {
		a.Commit = pinnedCommit
	}
	if err != nil {
		return result, err
	}
	result.verified = verified

	sparseSpan, sparseCtx := a.traceOpSpan(ctx, "git.sparse_checkout")
	sparseMode := "none"
	if sparse.active() {
		sparseMode = sparse.mode.String()
	}
	sparseSpan.SetAttributes(
		attribute.Int("git.path_count", len(sparse.paths)),
		attribute.String("git.sparse_mode", sparseMode),
	)

	sparseCheckoutActive, err := a.setupSparseCheckout(sparseCtx, sparse)

	tracetools.FinishWithError(sparseSpan, err)

	if err != nil {
		return result, err
	}

	gitCheckoutFlags := a.GitCheckoutFlags

	if err := a.traceOp(ctx, "git.checkout", func(ctx context.Context) error {
		if a.Commit == "HEAD" {
			if err := gitCheckout(ctx, a.shell, gitCheckoutFlags, "FETCH_HEAD"); err != nil {
				return fmt.Errorf("checking out FETCH_HEAD: %w", err)
			}
		} else {
			if err := gitCheckout(ctx, a.shell, gitCheckoutFlags, a.Commit); err != nil {
				return fmt.Errorf("checking out commit %q: %w", a.Commit, err)
			}
		}
		return nil
	}); err != nil {
		return result, err
	}

	gitSubmodules := false
	if hasGitSubmodules(a.shell) {
		switch {
		case sparseCheckoutActive:
			a.shell.OptionalWarningf("submodules-init-skipped", "Submodule initialization skipped during sparse checkout")
		case a.GitSubmodules:
			a.shell.Commentf("Git submodules detected")
			gitSubmodules = true
		default:
			a.shell.OptionalWarningf("submodules-disabled", "This repository has submodules, but submodules are disabled")
		}
	}

	if gitSubmodules {
		if err := a.updateGitSubmodules(ctx); err != nil {
			return result, err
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
	if a.GitLFSEnabled {
		lfsArgs := gitLFSFetchCheckoutArgs{
			Shell:        a.shell,
			Retry:        true,
			FetchInclude: sparse.lfsInclude(), // cone dirs; nil when inactive or no-cone
		}
		if mirrorDir != "" && a.mirrorLFSCacheEnabled() {
			// Reuse LFS objects prefetched into the persistent mirror (see
			// checkout_mirror_lfs.go). Point at the mirror itself rather than
			// mirrorDir: snapshots and dissociated clones contain Git objects
			// only, while the LFS objects live in the persistent mirror.
			lfsArgs.ReferenceDir = filepath.Join(a.GitMirrorsPath, dirForRepository(a.Repository))
		}
		if sparse.noCone() {
			// FetchInclude is empty on purpose (see table above). Scope checkout
			// to LFS paths that are still in the sparse working tree.
			paths, err := a.materializedLFSPaths(ctx)
			if err != nil {
				return result, err
			}
			lfsArgs.CheckoutPaths = &paths
			a.shell.Commentf("Fetching all Git LFS objects; checking out %d path(s) present in the sparse working tree (%s mode)", len(paths), sparse.mode)
		}
		if err := a.traceOp(ctx, "git.lfs.fetch", func(ctx context.Context) error {
			return gitLFSFetchCheckout(ctx, lfsArgs)
		}); err != nil {
			return result, err
		}
	}

	// Git clean after checkout. We need to do this because submodules could have
	// changed in between the last checkout and this one. A double clean is the only
	// good solution to this problem that we've found
	a.shell.Commentf("Cleaning again to catch any post-checkout changes")

	if err := a.traceOp(ctx, "git.clean.post", func(ctx context.Context) error {
		if err := gitClean(ctx, a.shell, a.GitCleanFlags); err != nil {
			return fmt.Errorf("cleaning repository post-checkout: %w", err)
		}

		if gitSubmodules {
			if err := gitCleanSubmodules(ctx, a.shell, a.GitCleanFlags); err != nil {
				return fmt.Errorf("cleaning submodules post-checkout: %w", err)
			}
		}
		return nil
	}); err != nil {
		return result, err
	}

	if _, hasToken := a.shell.Env.Get("BUILDKITE_AGENT_ACCESS_TOKEN"); !hasToken {
		a.shell.Warningf("Skipping sending Git information to Buildkite as $BUILDKITE_AGENT_ACCESS_TOKEN is missing")
		return result, nil
	}

	// resolve BUILDKITE_COMMIT based on the local git repo
	a.resolveCommit(ctx)

	return result, nil
}

func (a *gitCheckoutAttempt) getOrUpdateMirrorDir(ctx context.Context, repository string, attempt *remoteMirrorAttempt) (string, error) {
	store := mirrorStore{
		shell:          a.shell,
		path:           a.GitMirrorsPath,
		cloneFlags:     a.GitCloneMirrorFlags,
		lockTimeout:    time.Second * time.Duration(a.GitMirrorsLockTimeout),
		tracingBackend: a.TracingBackend,
		skipUpdate:     a.GitMirrorsSkipUpdate,
		debug:          a.Debug,
	}
	req := mirrorRequest{
		repository:  repository,
		mainRepo:    repository == a.Repository,
		commit:      a.Commit,
		accelerator: attempt,
		snapshot:    a.snapshotMirrors,
	}
	if req.mainRepo {
		req.branch = a.Branch
		req.refKind = a.refspecKind()
		switch req.refKind {
		case refspecCustom:
			req.refspec = a.RefSpec
		case refspecGithubPRHead, refspecGithubPRMerge:
			req.refspec = a.githubPRRefspec()
		default:
			req.headRefs = a.headBuildRefs()
		}
		req.cacheLFS = a.mirrorLFSCacheEnabled()
		req.sparsePaths = a.GitSparseCheckoutPaths
		req.sparseMode = a.GitSparseCheckoutMode
	}
	ref, err := store.getOrUpdate(ctx, req)
	if ref.snapshotDir != "" {
		a.snapshotDirs = append(a.snapshotDirs, ref.snapshotDir)
	}
	return ref.dir, err
}

// updateGitSubmodules syncs, updates, and resets the repository's git
// submodules. When git mirrors are configured, each submodule is mirrored and
// updated with a reference to its mirror; otherwise submodules are updated
// with a plain clean update.
func (a *gitCheckoutAttempt) updateGitSubmodules(ctx context.Context) (retErr error) {
	submodulesSpan, ctx := a.traceOpSpan(ctx, "git.submodules")
	submodulesSpan.SetAttributes(attribute.Bool("git.mirrored", a.GitMirrorsPath != ""))
	defer func() { tracetools.FinishWithError(submodulesSpan, retErr) }()

	// `submodule sync` will ensure the .git/config
	// matches the .gitmodules file.  The command
	// is only available in git version 1.8.1, so
	// if the call fails, continue the job
	// script, and show an informative error.
	if err := a.shell.Command("git", "submodule", "sync", "--recursive").Run(ctx); err != nil {
		gitVersionOutput, _ := a.shell.Command("git", "--version").RunAndCaptureStdout(ctx)
		a.shell.Warningf("Failed to recursively sync git submodules. This is most likely because you have an older version of git installed (" + gitVersionOutput + ") and you need version 1.8.1 and above. If you're using submodules, it's highly recommended you upgrade if you can.")
	}

	args := []string{}
	for _, config := range a.GitSubmoduleCloneConfig {
		// -c foo=bar is valid, -c foo= is valid, -c foo is valid, but...
		// -c (nothing) is invalid.
		// This could happen because the env var was set to an empty value.
		if config == "" {
			continue
		}
		args = append(args, "-c", config)
	}

	// Checking for submodule repositories
	submoduleRepos, err := gitEnumerateSubmoduleURLs(ctx, a.shell)
	if err != nil {
		a.shell.Warningf("Failed to enumerate git submodules: %v", err)
		return nil
	}

	submodulesSpan.SetAttributes(attribute.Int("git.count", len(submoduleRepos)))

	mirrorSubmodules := a.GitMirrorsPath != ""
	if mirrorSubmodules {
		for _, repository := range submoduleRepos {
			isRelativeSubmodule := isRelativeSubmoduleURL(repository)
			mirrorRepository := repository
			if isRelativeSubmodule {
				resolvedRepository, err := resolveGitSubmoduleURL(a.Repository, repository)
				if err != nil {
					a.shell.Warningf("Failed to resolve relative submodule URL %q against %q for git mirror: %v", repository, redact.URLCredentials(a.Repository), err)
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
				subMirrorSpan, subMirrorCtx := a.traceOpSpan(ctx, "git.mirror.update")
				subMirrorSpan.SetAttributes(attribute.String("git.repo", redact.URLCredentials(mirrorRepository)))
				if mirrorRepository != repository {
					subMirrorSpan.SetAttributes(attribute.String("git.raw_repo", redact.URLCredentials(repository)))
					a.shell.Commentf("Resolved relative submodule URL %q to %q for git mirror", repository, redact.URLCredentials(mirrorRepository))
				}

				var err error
				mirrorDir, err = a.getOrUpdateMirrorDir(subMirrorCtx, mirrorRepository, nil)

				tracetools.FinishWithError(subMirrorSpan, err)

				if err != nil {
					if !isRelativeSubmodule {
						return fmt.Errorf("getting/updating mirror dir for submodules: %w", err)
					}
					a.shell.Warningf("Failed to update git mirror for resolved relative submodule URL %q (%q): %v", repository, redact.URLCredentials(mirrorRepository), err)
					mirrorDir = ""
				}
			}

			submoduleArgs := slices.Clone(args)
			if mirrorDir != "" {
				submoduleArgs = append(submoduleArgs, "submodule", "update", "--init", "--recursive", "--force", "--reference", mirrorDir)
				if a.GitMirrorCheckoutMode == "dissociate" {
					submoduleArgs = append(submoduleArgs, "--dissociate")
				}
			} else {
				// Fall back to a clean update, rather than failing the checkout and therefore the build
				submoduleArgs = append(submoduleArgs, "submodule", "update", "--init", "--recursive", "--force")
			}

			if err := a.traceOp(ctx, "git.submodule.update", func(ctx context.Context) error {
				return a.shell.Command("git", submoduleArgs...).Run(ctx)
			}); err != nil {
				return fmt.Errorf("updating submodules: %w", err)
			}
		}
	} else { // no submodule mirrors
		args = append(args, "submodule", "update", "--init", "--recursive", "--force")
		if err := a.traceOp(ctx, "git.submodule.update", func(ctx context.Context) error {
			return a.shell.Command("git", args...).Run(ctx)
		}); err != nil {
			return fmt.Errorf("updating submodules: %w", err)
		}
	}

	cmd := a.shell.Command("git", "submodule", "foreach", "--recursive", "git reset --hard")
	if err := cmd.Run(ctx); err != nil {
		return fmt.Errorf("resetting submodules: %w", err)
	}

	return nil
}
