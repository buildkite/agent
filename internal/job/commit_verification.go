package job

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/roko"
	"github.com/buildkite/shellwords"
)

// ErrCommitVerificationFailed indicates that the requested revision cannot be
// resolved to a commit, or that git has definitively determined the commit is
// not on the specified branch. This is the security-relevant case.
var ErrCommitVerificationFailed = errors.New("commit verification failed")

// ErrCommitVerificationUnavailable indicates that git was unable to perform
// the ancestry check (e.g. due to repo corruption, misconfigured remotes, etc).
// It also covers checkout paths that bypass the check.
var ErrCommitVerificationUnavailable = errors.New("commit verification unavailable")

const (
	// GitCommitVerificationStrict checks branch ancestry and blocks a definitive mismatch.
	GitCommitVerificationStrict = "strict"
	// GitCommitVerificationFailClosed requires branch ancestry verification to succeed.
	GitCommitVerificationFailClosed = "fail-closed"
	// GitCommitVerificationOff skips branch ancestry verification entirely.
	GitCommitVerificationOff = "off"
)

// checkCommitOnBranch performs the actual git ancestry check, handling shallow
// clones by deepening or unshallowing as needed. It returns the pinned object
// ID, if any, even if a later check fails. The error is:
//   - nil if the commit is verified on the branch
//   - ErrCommitVerificationFailed if the revision cannot be resolved or the
//     commit is definitively not on the branch
//   - ErrCommitVerificationUnavailable if the check cannot be performed
func (e *Executor) checkCommitOnBranch(ctx context.Context) (string, error) {
	commit := e.Commit
	e.shell.Commentf("Verifying commit %q is on branch %q", commit, e.Branch)

	// Resolve the requested revision (a short hash, tag, branch or other name)
	// to a commit ID once, before the temporary branch-tip ref below exists, and
	// use that ID from here on. Otherwise a name that git also resolves to the
	// temporary ref would be verified against the branch tip, then resolve to
	// something else at checkout once the ref is deleted.
	resolved, resolveErr := gitResolveCommit(ctx, e.shell, "", commit)
	if resolveErr != nil {
		// git checkout falls back to origin's remote-tracking branch for a
		// branch name with no local branch, so resolve the name the same way.
		// The source fetch has usually just written that ref.
		if fromOrigin, err := gitResolveCommit(ctx, e.shell, "", "refs/remotes/origin/"+commit); err == nil {
			resolved, resolveErr = fromOrigin, nil
		}
	}
	var pinnedCommit string
	if resolveErr == nil {
		pinnedCommit = resolved
		commit = resolved
	} else if !looksLikeObjectID(commit) {
		// Checkout couldn't resolve this name either.
		return "", fmt.Errorf("%w: unable to resolve commit %q: %w", ErrCommitVerificationFailed, commit, resolveErr)
	}
	// Otherwise the revision looks like a commit hash that a shallow clone may
	// not have yet. A hash can't name the temporary ref, so it's safe to let the
	// deepening loop below fetch it and pin it once it's verified.

	// The build's branch usually isn't a local ref at this point: the checkout
	// fetches the commit directly (detached HEAD) and only the repository's
	// default branch gets a local ref from the clone. Fetch the branch tip into a
	// dedicated local ref so there's a resolvable ref to check the commit's
	// ancestry against. Without this, merge-base against the bare branch name fails
	// to resolve for any non-default branch and the check silently degrades to
	// "unavailable".
	//
	// Resolve the tip through that dedicated ref rather than FETCH_HEAD: with the
	// operator's fetch flags preserved (below), a configured --append or
	// --no-write-fetch-head leaves FETCH_HEAD pointing at an earlier fetch (e.g.
	// the build commit recorded by fetchSource), so rev-parse FETCH_HEAD could
	// resolve to the build commit itself. merge-base <commit> <commit> then
	// trivially succeeds and strict verification would accept an off-branch
	// commit. A refspec with an explicit destination writes the ref regardless of
	// those flags; the ref is deleted again on return.
	//
	// Qualify the source as refs/heads/<branch>: git resolves a bare name against
	// refs/tags/ before refs/heads/, so a tag sharing the branch's name would pin
	// the ref to the tag tip and verify the commit against the tag instead of the
	// branch, letting a commit reachable only from the tag pass.
	//
	// Build the fetch argument vector directly rather than going through gitFetch:
	// gitFetch runs shellwords.Split on every refspec, which mangles a branch name
	// containing shell metacharacters (quotes are legal in git refs). e.Branch is
	// externally controlled, so a split ref could target the wrong branch or fail
	// to parse, silently degrading verification to "unavailable" (warn, never
	// blocking) and defeating the qualification above.
	//
	// Preserve the operator's configured git-fetch flags: they are the supported
	// way to configure every fetch (e.g. --upload-pack for a server on a custom
	// path), and the checkout's own clone and source fetch already honour them. A
	// fetch here that dropped them could fail where those succeed, again degrading
	// to "unavailable" and letting strict pass. Split the flags (they are meant to
	// be word-split) but keep the refspec a single unsplit argument.
	//
	// Strip the fetch modes that would leave that ref unwritten, though: --dry-run
	// fetches nothing, --prefetch redirects refs under refs/prefetch/, and
	// --negotiate-only fetches no packfile. Any of them would make rev-parse of the
	// ref fail and degrade the check to "unavailable" (a pass under strict), so
	// drop them from every verification fetch.
	//
	// Drop the depth-limiting flags from every verification fetch too, not just
	// the deepening ones: git rejects --depth (and --shallow-since/--shallow-exclude)
	// alongside the --deepen and --unshallow the loop below adds, and a configured
	// --unshallow errors on a clone fetchSource has already completed ("--unshallow
	// on a complete repository does not make sense"). Either way the fetch exits
	// non-zero and a genuinely off-branch commit degrades to "unavailable" (a pass
	// under strict). Reshaping history is the deepening loop's job, so keep the
	// transport flags but strip the depth-limiting ones everywhere.
	const branchTipRef = "refs/buildkite-agent/commit-verification-branch-tip"
	branchRefspec := "+refs/heads/" + e.Branch + ":" + branchTipRef
	fetchFlags, err := shellwords.Split(e.GitFetchFlags)
	if err != nil {
		return pinnedCommit, fmt.Errorf("%w: unable to parse git-fetch-flags %q: %w", ErrCommitVerificationUnavailable, e.GitFetchFlags, err)
	}
	fetchFlags = stripShallowFetchFlags(stripRefSuppressingFetchFlags(fetchFlags))
	fetchBranch := func(extraFlags ...string) error {
		args := append([]string{"fetch"}, fetchFlags...)
		args = append(args, extraFlags...)
		args = append(args, "--", "origin", branchRefspec)
		return e.shell.Command("git", args...).Run(ctx)
	}
	// The ref is internal to verification; don't leave it behind in the repo.
	defer func() { _ = e.shell.Command("git", "update-ref", "-d", branchTipRef).Run(ctx) }()

	// Retry the branch-tip fetch a few times: it is the one network dependency the
	// check adds, and a transient failure would otherwise degrade the whole check
	// to "unavailable" (warn, never blocking) with no second chance, since
	// verifyCommit returns nil and the outer checkout retry loop won't re-run it.
	fetchErr := newGitOperationRetrier(3).DoWithContext(ctx, func(*roko.Retrier) error {
		return fetchBranch()
	})
	if fetchErr != nil {
		return pinnedCommit, fmt.Errorf("%w: unable to fetch branch %q: %w", ErrCommitVerificationUnavailable, e.Branch, fetchErr)
	}
	branchTip, err := e.shell.Command("git", "rev-parse", branchTipRef).RunAndCaptureStdout(ctx)
	if err != nil {
		return pinnedCommit, fmt.Errorf("%w: unable to resolve branch %q: %w", ErrCommitVerificationUnavailable, e.Branch, err)
	}
	branchTip = strings.TrimSpace(branchTip)

	// merge-base --is-ancestor walks back from the branch tip: exit 0 means the
	// commit is reachable from it (definitive, even on a shallow clone), exit 1
	// means it is not. On a shallow clone a "not an ancestor" result can be a
	// false negative when the connecting history lies beyond the shallow boundary,
	// so a negative (or otherwise inconclusive) result is only trusted once the
	// repository is no longer shallow; until then we deepen the branch and re-check.
	for _, fetchFlag := range []string{"", "--deepen=50", "--unshallow"} {
		if fetchFlag != "" {
			e.shell.Commentf("Deepening checkout to verify commit (%s)...", fetchFlag)
			if fetchErr := fetchBranch(fetchFlag); fetchErr != nil {
				return pinnedCommit, fmt.Errorf("%w: unable to verify commit %q on branch %q: %w", ErrCommitVerificationUnavailable, commit, e.Branch, fetchErr)
			}
		}

		mergeBaseErr := e.shell.Command("git", "merge-base", "--is-ancestor", commit, branchTip).Run(ctx)
		if mergeBaseErr == nil {
			if resolveErr != nil {
				resolved, err := gitResolveCommit(ctx, e.shell, "", commit)
				if err != nil {
					return "", fmt.Errorf("%w: unable to resolve verified commit %q: %w", ErrCommitVerificationUnavailable, commit, err)
				}
				pinnedCommit = resolved
			}
			return pinnedCommit, nil // commit is reachable from the branch tip: verified
		}
		// A non-exit error (e.g. git failed to spawn) tells us nothing about
		// ancestry, so treat it as unavailable rather than a definitive failure.
		if !shell.IsExitError(mergeBaseErr) {
			return pinnedCommit, fmt.Errorf("%w: unable to verify commit %q on branch %q: %w", ErrCommitVerificationUnavailable, commit, e.Branch, mergeBaseErr)
		}
		exitCode := shell.ExitCode(mergeBaseErr)

		shallow, shallowErr := e.shell.Command("git", "rev-parse", "--is-shallow-repository").RunAndCaptureStdout(ctx)
		if shallowErr != nil {
			return pinnedCommit, fmt.Errorf("%w: unable to verify commit %q on branch %q: %w", ErrCommitVerificationUnavailable, commit, e.Branch, shallowErr)
		}
		if strings.TrimSpace(shallow) != "true" {
			// Full history, so the result is now definitive.
			if exitCode == 1 {
				return pinnedCommit, fmt.Errorf("%w: commit %q is not on branch %q", ErrCommitVerificationFailed, commit, e.Branch)
			}
			return pinnedCommit, fmt.Errorf("%w: unable to verify commit %q on branch %q", ErrCommitVerificationUnavailable, commit, e.Branch)
		}
		// Still shallow, so deepen on the next iteration and re-check.
	}

	// All attempts exhausted, so verification is unavailable.
	return pinnedCommit, fmt.Errorf("%w: unable to verify commit %q on branch %q after exhausting fetch strategies", ErrCommitVerificationUnavailable, commit, e.Branch)
}

// looksLikeObjectID reports whether rev could be a full or abbreviated git
// object ID (SHA-1 or SHA-256), which git accepts with at least 4 hex digits.
func looksLikeObjectID(rev string) bool {
	return len(rev) >= 4 && len(rev) <= 64 && strings.Trim(rev, "0123456789abcdefABCDEF") == ""
}

// stripShallowFetchFlags removes depth-limiting options from a git-fetch flag
// list. git treats --depth, --deepen, --shallow-since and --shallow-exclude as
// mutually exclusive with the --deepen/--unshallow fetches checkCommitOnBranch
// issues, so those fetches must not inherit them from BUILDKITE_GIT_FETCH_FLAGS.
//
// Both the "--flag=value" and "--flag value" spellings are handled (the latter
// also drops the following value token), as are the unambiguous abbreviations
// git accepts (--dept for --depth, --deep for --deepen, --unsh for --unshallow):
// a token is dropped when one of the mode names begins with it. The exact-name
// check this replaced let --dept=1 slip through and re-break the deepen fetch.
func stripShallowFetchFlags(flags []string) []string {
	valueModes := []string{"depth", "deepen", "shallow-since", "shallow-exclude"}
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		name, isLong := strings.CutPrefix(flags[i], "--")
		name, _, hasValue := strings.Cut(name, "=")
		if !isLong || name == "" {
			out = append(out, flags[i])
			continue
		}
		if strings.HasPrefix("unshallow", name) {
			continue // boolean, no value token to drop
		}
		isValueMode := false
		for _, m := range valueModes {
			if strings.HasPrefix(m, name) {
				isValueMode = true
				break
			}
		}
		if isValueMode {
			if !hasValue {
				i++ // skip the separate value token in the "--flag value" form
			}
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

// stripRefSuppressingFetchFlags removes the git-fetch modes that would leave the
// branch-tip ref unwritten, so rev-parse fails and the check degrades to
// "unavailable" (a pass under strict). None of them belong in the verification
// probe.
func stripRefSuppressingFetchFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		if isRefSuppressingFetchFlag(f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// refSuppressingFetchFlags returns the flags isRefSuppressingFetchFlag matches,
// for callers that report the conflict rather than resolving it.
func refSuppressingFetchFlags(flags []string) []string {
	var out []string
	for _, f := range flags {
		if isRefSuppressingFetchFlag(f) {
			out = append(out, f)
		}
	}
	return out
}

// isRefSuppressingFetchFlag reports whether a git-fetch flag makes the fetch
// skip or redirect the remote-tracking ref update: --dry-run performs no fetch
// and writes no ref, --prefetch rewrites the destination under refs/prefetch/,
// and --negotiate-only fetches no packfile. git still exits zero for all three,
// so a fetch configured with any of them succeeds without the ref landing.
//
// Unambiguous prefixes match too: git accepts --dry for --dry-run and --prefe
// for --prefetch, so a token matches when one of the mode names begins with it.
// Matching tokens keeps callers version-safe, unlike appending the --no-* forms:
// --prefetch (git 2.29) and --negotiate-only (2.32) postdate the oldest git the
// agent runs on, so --no-prefetch/--no-negotiate-only would break fetches there.
// Legitimate flags like --prune and --negotiation-tip are not prefixes of these
// names, so they do not match.
func isRefSuppressingFetchFlag(flag string) bool {
	name, isLong := strings.CutPrefix(flag, "--")
	if !isLong {
		return false
	}
	name, _, _ = strings.Cut(name, "=")
	if name == "" {
		return false
	}
	for _, mode := range []string{"dry-run", "prefetch", "negotiate-only"} {
		if strings.HasPrefix(mode, name) {
			return true
		}
	}
	return false
}

// verifyCommit returns the pinned commit ID independently of whether its
// ancestry was verified. A skipped check returns an empty pin and false.
func (e *Executor) verifyCommit(ctx context.Context) (pinnedCommit string, verified bool, err error) {
	switch e.GitCommitVerification {
	case GitCommitVerificationOff:
		e.shell.Commentf("Skipping commit verification: mode is off")
		return "", false, nil
	case GitCommitVerificationStrict, GitCommitVerificationFailClosed, "":
		// The zero value is treated as strict for programmatic ExecutorConfig
		// consumers. The CLI rejects empty values, and only explicit off skips.
		// Continue below.
	default:
		return "", false, fmt.Errorf(
			"invalid git commit verification mode %q (must be %q, %q or %q)",
			e.GitCommitVerification,
			GitCommitVerificationStrict,
			GitCommitVerificationFailClosed,
			GitCommitVerificationOff,
		)
	}

	if reason := e.commitVerificationSkipReason(); reason != "" {
		if e.GitCommitVerification == GitCommitVerificationFailClosed {
			return "", false, fmt.Errorf("%w: %s (fail-closed mode)", ErrCommitVerificationUnavailable, reason)
		}
		e.shell.Commentf("Skipping commit verification: %s", reason)
		return "", false, nil
	}

	pinnedCommit, err = e.checkCommitOnBranch(ctx)
	if err == nil {
		return pinnedCommit, true, nil
	}

	if errors.Is(err, ErrCommitVerificationFailed) || e.GitCommitVerification == GitCommitVerificationFailClosed {
		return pinnedCommit, false, err
	}

	// Strict preserves the availability-first behavior for inconclusive checks.
	e.shell.Warningf("%s", err)
	return pinnedCommit, false, nil
}

func (e *Executor) commitVerificationSkipReason() string {
	switch {
	case e.Commit == "HEAD":
		return "commit is HEAD"
	case e.Branch == "":
		return "no branch specified"
	case e.Tag != "":
		return fmt.Sprintf("tag build (%s)", e.Tag)
	case e.PullRequest != "" && e.PullRequest != "false":
		return fmt.Sprintf("pull request build (#%s)", e.PullRequest)
	case e.RefSpec != "":
		return fmt.Sprintf("custom refspec is set (%s)", e.RefSpec)
	default:
		return ""
	}
}
