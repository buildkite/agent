package job

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"go.opentelemetry.io/otel/attribute"
)

// refspecKind is the category of git refspec a fetch targets.
type refspecKind string

const (
	// RefSpec is set, overriding all other fetch behaviour
	refspecCustom refspecKind = "custom"

	// GitHub PR build using the speculative merge ref (refs/pull/N/merge)
	refspecGithubPRMerge refspecKind = "github-pr-merge"

	// GitHub PR build using the PR's head ref (refs/pull/N/head)
	refspecGithubPRHead refspecKind = "github-pr-head"

	// No specific commit is known (Commit == "HEAD"), so fetch the branch's remote HEAD
	refspecBranch refspecKind = "branch"

	// Default: a specific commit is known, so fetch and checkout it directly
	refspecCommit refspecKind = "commit"
)

// fetchPlan is what the main repository's checkout fetches, derived from the
// build's config. It omits the commit: the workspace fetches the configured
// commit, while the mirror is asked for the checkout commit, which commit
// verification may have pinned to a SHA. kind still follows the configured
// commit, so a pinned Commit=HEAD build plans a branch fetch; sites that care
// whether the commit is known check the commit they were given.
type fetchPlan struct {
	// kind classifies how to fetch the build's source.
	kind refspecKind

	// ref is the custom refspec for refspecCustom, or the GitHub pull request
	// ref for refspecGithubPRMerge and refspecGithubPRHead. It is empty for
	// the branch and commit kinds.
	ref string

	// headRefs are the refs naming the build's branch or tag, in fetch order
	// (see headBuildRefs). They are set only for the branch and commit kinds.
	headRefs []string
}

// planFetch derives what the main repository's checkout fetches.
func (a *gitCheckoutAttempt) planFetch() fetchPlan {
	plan := fetchPlan{kind: a.refspecKind()}
	switch plan.kind {
	case refspecCustom:
		plan.ref = a.RefSpec
	case refspecGithubPRMerge, refspecGithubPRHead:
		// The ref for a build classified as a GitHub PR.
		ref := "head"
		if plan.kind == refspecGithubPRMerge {
			ref = "merge"
		}
		plan.ref = fmt.Sprintf("refs/pull/%s/%s", a.PullRequest, ref)
	default:
		plan.headRefs = a.headBuildRefs()
	}
	return plan
}

// refspecKind classifies how to fetch the build's source, not which revision
// the workspace ultimately checks out. Only planFetch calls it.
func (a *gitCheckoutAttempt) refspecKind() refspecKind {
	switch {
	case a.RefSpec != "":
		return refspecCustom
	case a.PullRequest != "false" && strings.Contains(a.PipelineProvider, "github"):
		if a.PullRequestUsingMergeRefspec {
			return refspecGithubPRMerge
		}
		return refspecGithubPRHead
	case a.Commit == "HEAD":
		return refspecBranch
	default:
		return refspecCommit
	}
}

// revisionRefs selects the job revision in a freshly cloned mirror, which has
// no job-specific FETCH_HEAD. HEAD means the requested build ref, not the
// mirror's default branch. Existing mirrors use the fresh fetch result instead.
// The first of the returned refs that resolves names the revision.
func (p fetchPlan) revisionRefs(commit string) []string {
	if commit != "HEAD" {
		return []string{commit}
	}
	switch p.kind {
	case refspecCustom:
		// Only the source side names an object in a fresh mirror.
		ref, _, _ := strings.Cut(strings.TrimPrefix(p.ref, "+"), ":")
		return []string{ref}
	case refspecGithubPRMerge, refspecGithubPRHead:
		return []string{p.ref}
	default:
		// A fresh mirror has every remote ref, so resolving these in order
		// picks the ref the workspace fetch will.
		return p.headRefs
	}
}

// failureHint returns a suffix for fetch errors, explaining likely causes of
// a failed refs/pull/N/merge fetch.
func (p fetchPlan) failureHint() string {
	return prMergeRefspecHint(p.kind == refspecGithubPRMerge)
}

// fetchSource fetches the git source for the job. If GitSkipFetchExistingCommits is
// enabled and the commit already exists locally, the fetch is skipped entirely.
// When addBloblessFilter is true, --filter=blob:none is prepended to the fetch
// flags — the caller decides based on sparse-checkout state and user-supplied
// filters.
func (a *gitCheckoutAttempt) fetchSource(ctx context.Context, addBloblessFilter bool, speculative *speculativeAttempt) (retErr error) {
	// Start span here so attributes can be set on the in-scope span; covers the
	// whole fetch including retries (up to 10 attempts, ~2m), not per-attempt.
	span, ctx := a.traceOpSpan(ctx, "git.fetch")
	defer func() { tracetools.FinishWithError(span, retErr) }()

	plan := a.planFetch()
	span.SetAttributes(
		attribute.Bool("git.pull_request", a.PullRequest != "false"),
		attribute.String("git.refspec_kind", string(plan.kind)),
	)

	if err := a.repairInterruptedRemoteMirrorPromisors(ctx); err != nil {
		return &gitError{
			error: fmt.Errorf("repairing interrupted remote mirror promisor state: %w", err),
			Type:  gitErrorFetchRetryClean,
		}
	}

	// If configured, skip the fetch when the commit already exists locally.
	// This is useful when a pre-populated git mirror is used with --reference,
	// as the commit objects are already reachable and fetching is redundant.
	mirrorHit := speculative.hit()
	skipFetch := (a.GitSkipFetchExistingCommits || mirrorHit) && a.Commit != "HEAD" &&
		hasGitCommit(ctx, a.shell, ".git", a.Commit)

	baseBranchMode, err := parseGitFetchBaseBranchMode(a.GitFetchBaseBranch)
	if err != nil {
		return err
	}

	span.SetAttributes(
		attribute.Bool("git.skipped", skipFetch),
		attribute.String("git.fetch_base_branch", baseBranchMode),
	)

	gitFetchFlags := a.flags.fetch
	if addBloblessFilter {
		gitFetchFlags = slices.Concat([]string{"--filter=blob:none"}, gitFetchFlags)
	}

	// A job that asked for the base branch wants it whether or not its own commit
	// still needs fetching, so this precedes the skip below.
	if err := a.fetchBaseBranch(ctx, baseBranchMode, gitFetchFlags); err != nil {
		return err
	}

	if skipFetch {
		a.shell.Commentf("Commit %q already exists locally, skipping fetch", a.Commit)
		return nil
	}

	switch plan.kind {
	case refspecCustom:
		// If a refspec is provided then use it instead.
		// For example, `refs/not/a/head`
		a.shell.Commentf("Fetch and checkout custom refspec")
		if err := gitFetch(ctx, gitFetchArgs{
			Shell:         a.shell,
			GitFetchFlags: gitFetchFlags,
			Repository:    "origin",
			RefSpecs:      []string{plan.ref},
		}); err != nil {
			return fmt.Errorf("fetching refspec %q: %w", plan.ref, err)
		}

	case refspecGithubPRMerge, refspecGithubPRHead:
		if plan.kind == refspecGithubPRMerge {
			// Merge refspecs represents a speculative merge of the PR branch against the base branch.
			// Checking out this refspec enables testing the result of the merge before it happens.
			// If a merge conflict exists, this refspec won't be created and the fetch will fail. In this
			// case we want the job to fail earlier, rather than retrying the fetch (which adds ~2-3 mins job run time before failing)
			// Note: An outer retry loop will still retry the failed checkout 3 times before failing.
			a.shell.Commentf("Fetch and checkout pull request merge commit from GitHub")
		} else {
			// GitHub has a special ref which lets us fetch a pull request head, whether
			// or not it's a current head in this repository or a fork. See:
			// https://help.github.com/articles/checking-out-pull-requests-locally/#modifying-an-inactive-pull-request-locally
			a.shell.Commentf("Fetch and checkout pull request head from GitHub")
		}
		refspecs := []string{plan.ref}

		if a.Commit == "HEAD" {
			// If we don't know the commit, we don't want to fetch with a fallback (otherwise FETCH_HEAD
			// will resolve during a fallback to the alphabetically earliest branch/tag - rather than the
			// correct commit for this build)
			if err := gitFetch(ctx, gitFetchArgs{
				Shell:         a.shell,
				GitFetchFlags: gitFetchFlags,
				Repository:    "origin",
				// Retry:
				// GithubPRHead failures are retriable as they are usually transient network errors
				// GithubPRMmerge failures are not worth retrying as they are usually real merge conflicts
				Retry:    plan.kind == refspecGithubPRHead,
				RefSpecs: refspecs,
			}); err != nil {
				return fmt.Errorf("fetching PR refspec %q: %w%s", refspecs, err, plan.failureHint())
			}
			if plan.kind == refspecGithubPRMerge && a.PullRequestHeadCommit != "" {
				if err := a.validateGithubPRMergeHead(ctx); err != nil {
					return err
				}
			}
		} else {
			// The build is pinned to an immutable commit, and the canonical
			// refs/pull/* fetch exists only to obtain its objects, so a
			// mirror hit makes that fetch redundant. A miss falls through to
			// the canonical fetch below, unchanged.
			hit, err := a.tryExistingCheckoutRemoteMirror(ctx, speculative, gitFetchFlags)
			if err != nil {
				return err
			}
			if hit {
				return nil
			}

			// If we know the commit, also fetch it directly. The commit might not be in the history of `refspec` if there
			// have been force pushes to the pull request, so this ensures we have it.
			// Note: this is the typical case Commit != HEAD.
			refspecs = append(refspecs, a.Commit)
			// We aim to eliminate network round-trip as much as possible so we use a single git fetch here.
			var fetchErr error
			if plan.kind == refspecGithubPRHead && a.Commit != "" {
				fetchErr = gitFetchPRHead(ctx, a.Commit, gitFetchArgs{
					Shell:         a.shell,
					GitFetchFlags: gitFetchFlags,
					Repository:    "origin",
					RefSpecs:      refspecs,
				})
			} else {
				fetchErr = gitFetchWithFallback(ctx, a.shell, gitFetchFlags, refspecs...)
			}
			if fetchErr != nil {
				return fmt.Errorf("fetching PR refspec %q: %w%s", refspecs, fetchErr, plan.failureHint())
			}
		}

		gitFetchHead, _ := a.shell.Command("git", "rev-parse", "FETCH_HEAD").RunAndCaptureStdout(ctx)
		a.shell.Commentf("FETCH_HEAD is now `%s`", gitFetchHead)

	case refspecBranch:
		// If the commit is "HEAD" then we can't do a commit-specific fetch and will
		// need to fetch the remote head and checkout the fetched head explicitly.
		a.shell.Commentf("Fetch and checkout remote branch HEAD commit")
		if err := gitFetchHeadRef(ctx, plan.headRefs, gitFetchArgs{
			Shell:         a.shell,
			GitFetchFlags: gitFetchFlags,
			Repository:    "origin",
		}); err != nil {
			return fmt.Errorf("fetching branch %q: %w", a.Branch, err)
		}

	default: // refspecCommit
		hit, err := a.tryExistingCheckoutRemoteMirror(ctx, speculative, gitFetchFlags)
		if err != nil {
			return err
		}
		if hit {
			return nil
		}

		// Otherwise fetch and checkout the commit directly.
		a.shell.Commentf("Fetch and checkout commit")
		if err := gitFetchWithFallback(ctx, a.shell, gitFetchFlags, a.Commit); err != nil {
			return fmt.Errorf("fetching commit %q: %w", a.Commit, err)
		}
	}

	return nil
}

// gitFetchPRHead recovers a missing GitHub PR head ref by fetching the build's
// known commit. A missing ref aborts even a combined ref+commit fetch. Callers
// must have a non-empty commit other than HEAD; unknown-commit builds, merge
// refs and custom refspecs must use their ordinary fetch paths instead.
func gitFetchPRHead(ctx context.Context, commit string, args gitFetchArgs) error {
	retry := args.Retry
	// Try direct commit recovery before waiting for the asynchronous PR ref.
	args.Retry = false
	args.CLocale = true
	err := gitFetch(ctx, args)
	if gerr := new(gitError); ctx.Err() == nil && errors.As(err, &gerr) && gerr.Type == gitErrorFetchBadReference {
		args.Shell.Commentf("Pull request head fetch failed because a remote ref is missing, fetching commit %q directly", commit)
		commitArgs := args
		commitArgs.RefSpecs = nil
		commitArgs.LiteralRefSpecs = []string{commit}
		err = gitFetch(ctx, commitArgs)
		if ctx.Err() != nil || !errors.As(err, &gerr) {
			return err
		}
		switch {
		case !retry && (gerr.Type == gitErrorFetchBadReference || gerr.outputMatches[gitErrStrUnadvertisedObject]):
			// Short hashes and rejected unadvertised SHA requests may still
			// resolve through branch or tag history. Preserve "not our ref"
			// failures rather than treating all missing objects as recoverable.
			return gitFetchAllHeadsAndTags(ctx, args.Shell, args.GitFetchFlags)
		case retry && (gerr.Type == gitErrorFetchBadReference || gerr.Type == gitErrorFetchRefNotOnRemote):
			// Short hashes and unadvertised commits may not be fetchable
			// directly. Keep the caller's wait for GitHub to publish the PR
			// ref, but do not mask transport, authentication or corrupt-object
			// errors by retrying a different fetch.
			args.Shell.Commentf("Commit could not be fetched directly, retrying the pull request head fetch")
			args.Retry = true
			return gitFetch(ctx, args)
		}
	}
	return err
}

// headBuildRefs returns the refs naming the build's branch or tag, in fetch
// order. A Commit=HEAD build fetches them, and the mirror refreshes them for
// commit builds too.
// git resolves a bare name in refs/tags/ before refs/heads/, so a tag would
// shadow a same-named branch. BUILDKITE_TAG is set only for known tag builds.
// Otherwise try the branch, then the bare name, which API, trigger and
// scheduled builds rely on when BUILDKITE_BRANCH names a tag.
func (a *gitCheckoutAttempt) headBuildRefs() []string {
	switch {
	case a.Tag != "":
		return []string{"refs/tags/" + a.Tag}
	case a.Branch == "":
		// gitFetch drops an empty refspec, fetching the configured refspecs.
		return []string{""}
	default:
		return []string{"refs/heads/" + a.Branch, a.Branch}
	}
}

// gitFetchHeadRef fetches the first of the build refs the remote has into
// FETCH_HEAD. Refs are passed unsplit, as quotes are legal in ref names.
func gitFetchHeadRef(ctx context.Context, refs []string, args gitFetchArgs) error {
	first := args
	first.LiteralRefSpecs = refs[:1]
	// The fallback relies on matching git's "couldn't find remote ref".
	first.CLocale = len(refs) > 1
	err := gitFetch(ctx, first)
	if gerr := new(gitError); len(refs) > 1 && errors.As(err, &gerr) && gerr.Type == gitErrorFetchBadReference {
		args.Shell.Commentf("The remote has no %s, fetching %q instead", refs[0], refs[1])
		args.LiteralRefSpecs = refs[1:]
		err = gitFetch(ctx, args)
	}
	return err
}

func (a *gitCheckoutAttempt) validateGithubPRMergeHead(ctx context.Context) error {
	commit, err := a.shell.Command("git", "cat-file", "commit", "FETCH_HEAD").RunAndCaptureStdout(
		ctx,
		shell.ShowStderr(false),
	)
	if err != nil {
		return &gitError{
			error: fmt.Errorf("verifying fetched GitHub pull request merge commit has expected head %q: %w", a.PullRequestHeadCommit, err),
			Type:  gitErrorFetch,
		}
	}

	actualHead, ok := commitSecondParent(commit)
	if !ok {
		return &gitError{
			error: fmt.Errorf("verifying fetched GitHub pull request merge commit has expected head %q: fetched commit has fewer than two parents", a.PullRequestHeadCommit),
			Type:  gitErrorFetch,
		}
	}

	if actualHead != a.PullRequestHeadCommit {
		return &gitError{
			error: fmt.Errorf("fetched GitHub pull request merge commit does not match the build's pull request head: expected %q, got %q", a.PullRequestHeadCommit, actualHead),
			Type:  gitErrorFetch,
		}
	}

	return nil
}

func commitSecondParent(commit string) (string, bool) {
	parents := 0
	for _, line := range strings.Split(commit, "\n") {
		if line == "" {
			break
		}
		if parent, ok := strings.CutPrefix(line, "parent "); ok {
			parents++
			if parents == 2 {
				return parent, true
			}
		}
	}
	return "", false
}

// prMergeRefspecHint returns a clear suffix for refs/pull/N/merge fetch failures.
func prMergeRefspecHint(isMergeRefspec bool) string {
	if !isMergeRefspec {
		return ""
	}
	return "\nThis is possibly due to a merge conflict, or GitHub being unable to create the merge ref automatically"
}

// gitFetchWithFallback runs git fetch for refspecs; when it fails for a recoverable reason, it retries by fetching
// all heads and tags.
func gitFetchWithFallback(ctx context.Context, shell *shell.Shell, gitFetchFlags []string, refspecs ...string) error {
	if len(refspecs) == 0 {
		return fmt.Errorf("no refspecs provided for git fetch")
	}

	// Try to fetch all refspecs in a single call first
	err := gitFetch(ctx, gitFetchArgs{
		Shell:         shell,
		GitFetchFlags: gitFetchFlags,
		Repository:    "origin",
		RefSpecs:      refspecs,
	})
	if err == nil {
		return nil // all refspecs worked in single fetch
	}

	if gerr := new(gitError); errors.As(err, &gerr) {
		switch gerr.Type {
		case gitErrorFetchBadReference:
			// refspecs might contain a short SHA
			break
		default:
			// bail due to repository corruption or other unrecoverable issue
			return fmt.Errorf("fetching refspecs %v: %w", refspecs, err)
		}
	}

	if err := gitFetchAllHeadsAndTags(ctx, shell, gitFetchFlags); err != nil {
		return fmt.Errorf("fetching refspecs %v: %w", refspecs, err)
	}
	return nil
}

func gitFetchAllHeadsAndTags(ctx context.Context, shell *shell.Shell, gitFetchFlags []string) error {
	// The refspecs might be something that's not possible to fetch directly
	// (e.g. short commit hashes), so we fall back to fetching all heads and tags,
	// hoping that the refspecs are included.
	shell.Commentf("Some refspec fetches failed, trying to fetch all heads and tags")
	// By default `git fetch origin` will only fetch tags which are
	// reachable from a fetched branch. git 1.9.0+ changed `--tags` to
	// fetch all tags in addition to the default refspec, but pre 1.9.0 it
	// excludes the default refspec.
	gitFetchRefspec, err := shell.Command("git", "config", "remote.origin.fetch").RunAndCaptureStdout(ctx)
	if err != nil {
		return fmt.Errorf("getting remote.origin.fetch: %w", err)
	}

	return gitFetch(ctx, gitFetchArgs{
		Shell:         shell,
		GitFetchFlags: gitFetchFlags,
		Repository:    "origin",
		Retry:         true,
		RefSpecs:      []string{gitFetchRefspec, "+refs/tags/*:refs/tags/*"},
	})
}
