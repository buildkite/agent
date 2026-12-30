package job

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/shellwords"
	"go.opentelemetry.io/otel/attribute"
)

// mirrorStore manages shared bare mirrors, not the worktrees that use them.
type mirrorStore struct {
	shell          *shell.Shell
	path           string
	cloneFlags     string
	lockTimeout    time.Duration
	tracingBackend string
	skipUpdate     bool
	debug          bool
}

type mirrorRequest struct {
	repository string
	mainRepo   bool
	commit     string
	branch     string
	// fetch is what to fetch into the mirror; set only for the main repo.
	fetch fetchPlan
	// speculative is nil for submodule mirrors, which never speculate.
	speculative *speculativeAttempt
	snapshot    bool
	cacheLFS    bool
	sparsePaths []string
	sparseMode  string
}

type mirrorReference struct {
	dir         string
	snapshotDir string // register for job teardown even if the update returns an error
}

func remoteMirrorOnHostRefspec(commit, branch string) string {
	branchComponent := badCharsRE.ReplaceAllString(branch, "-")
	return "+" + commit + ":refs/buildkite-agent/remote-mirror/" + branchComponent
}

func remoteMirrorStagingDir(mirrorDir string) string {
	sum := sha256.Sum256([]byte(mirrorDir))
	return filepath.Join(filepath.Dir(mirrorDir), fmt.Sprintf(".remote-mirror-%x", sum[:8]))
}

// mirrorGitFlags returns git flags for updating refs in the shared mirror.
func mirrorGitFlags(mirrorDir string) []string {
	return []string{
		// Stop hooks from running on the mirror to prevent arbitrary code execution
		"-c", "core.hooksPath=/dev/null",
		"--git-dir", mirrorDir,
	}
}

func (m mirrorStore) getOrUpdate(ctx context.Context, req mirrorRequest) (mirrorReference, error) {
	// Skip updating the Git mirror before using it?
	if m.skipUpdate {
		mirrorDir := filepath.Join(m.path, dirForRepository(req.repository))
		m.shell.Commentf("Skipping update and using existing mirror for repository %s at %s.", req.repository, mirrorDir)

		// Check if specified mirrorDir exists, otherwise the clone will fail.
		if !osutil.FileExists(mirrorDir) {
			// Fall back to a clean clone, rather than failing the clone and therefore the build
			m.shell.Commentf("No existing mirror found for repository %s at %s.", req.repository, mirrorDir)
			mirrorDir = ""
		}

		// If git mirror updates are skipped, we assume there's no change
		// to the mirror objects, so no need for snapshotting.
		return mirrorReference{dir: mirrorDir}, nil
	}

	ref, err := m.update(ctx, req)
	var lockErr ErrTimedOutAcquiringLock
	if req.speculative.lockTimeoutFailsOpen() && errors.As(err, &lockErr) {
		// The remote mirror is optional. A speculative clone/update holding the
		// shared lock must not make another job fail when canonical checkout can
		// proceed without an on-host reference.
		req.speculative.result.outcome = remoteMirrorOutcomeTimeout
		m.shell.Commentf("Timed out waiting for on-host Git mirror; using canonical repository without it")
		return mirrorReference{}, nil
	}
	return ref, err
}

// update clones a new bare mirror or updates an existing one, then optionally
// takes a snapshot. It leaves the checkout shell's working directory unchanged.
//
// For efficiency reasons, updating an existing mirror is done by fetching
// specific refspecs rather than using `git remote update` to fetch everything
// (see https://github.com/buildkite/agent/pull/1112).
func (m mirrorStore) update(ctx context.Context, req mirrorRequest) (_ mirrorReference, finalErr error) {
	// Create a unique directory for the repository mirror
	mirrorDir := filepath.Join(m.path, dirForRepository(req.repository))

	// Create the mirrors path if it doesn't exist
	if baseDir := filepath.Dir(mirrorDir); !osutil.FileExists(baseDir) {
		m.shell.Commentf("Creating \"%s\"", baseDir)
		// Actual file permissions will be reduced by umask, and won't be 0o777 unless the user has manually changed the umask to 000
		if err := os.MkdirAll(baseDir, 0o777); err != nil {
			return mirrorReference{}, err
		}
	}

	// Keep Git's working directory (including resolution of relative clone
	// sources) independent of the checkout and its hooks.
	sh, err := m.shell.InDir(m.path)
	if err != nil {
		return mirrorReference{}, fmt.Errorf("opening Git mirrors directory %q: %w", m.path, err)
	}

	if m.debug {
		m.shell.Commentf("Acquiring mirror repository clone lock")
	}

	// Lock the mirror dir to prevent concurrent clones
	cloneCtx, canc := context.WithTimeout(ctx, m.lockTimeout)
	defer canc()

	cloneLockSpan, _ := tracetools.StartSpanFromContext(ctx, "git.mirror.lock_wait.clone", m.tracingBackend)

	mirrorCloneLock, err := m.shell.LockFile(cloneCtx, mirrorDir+".clonelock")

	cloneLockSpan.SetAttributes(attribute.Bool("git.timed_out", errors.Is(err, context.DeadlineExceeded)))
	tracetools.FinishWithError(cloneLockSpan, err)

	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return mirrorReference{}, ErrTimedOutAcquiringLock{Name: "clone", Err: err}
		}
		return mirrorReference{}, fmt.Errorf("unable to acquire clone lock: %w", err)
	}
	defer mirrorCloneLock.Unlock() //nolint:errcheck // Best-effort cleanup - primary unlock checked below.

	// Reclaim interrupted staging under the clone lock even if a mirror exists.
	stagingDir := remoteMirrorStagingDir(mirrorDir)
	var stagingCleanupErr error
	if osutil.FileExists(stagingDir) {
		m.shell.Commentf("Removing interrupted mirror staging dir %q", stagingDir)
		if err := os.RemoveAll(stagingDir); err != nil {
			stagingCleanupErr = fmt.Errorf("removing interrupted mirror staging dir %q: %w", stagingDir, err)
			m.shell.Warningf("%v", stagingCleanupErr)
		}
	}

	_, statErr := os.Stat(mirrorDir)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return mirrorReference{}, fmt.Errorf("checking mirror dir %q: %w", mirrorDir, statErr)
	}
	mirrorExists := statErr == nil
	if mirrorExists {
		incomplete, err := isIncompleteMirror(ctx, sh, mirrorDir)
		if err != nil {
			return mirrorReference{}, err
		}
		if incomplete {
			m.shell.Warningf("Existing mirror dir %q is incomplete; removing it before re-cloning", mirrorDir)
			if err := os.RemoveAll(mirrorDir); err != nil {
				return mirrorReference{}, fmt.Errorf("removing incomplete mirror dir %q: %w", mirrorDir, err)
			}
			mirrorExists = false
		}
	}

	if !mirrorExists {
		if err := m.create(ctx, sh, req, mirrorDir, stagingDir, stagingCleanupErr); err != nil {
			return mirrorReference{}, err
		}
		return m.finishUpdate(ctx, sh, req, mirrorDir, req.fetch.revisionRefs(req.commit))
	}

	// If it exists, immediately release the clone lock.
	if err := mirrorCloneLock.Unlock(); err != nil {
		return mirrorReference{}, fmt.Errorf("unable to release clone lock: %w", err)
	}

	if m.debug {
		m.shell.Commentf("Acquiring mirror repository update lock")
	}

	// Lock the mirror dir to prevent concurrent updates
	updateCtx, canc := context.WithTimeout(ctx, m.lockTimeout)
	defer canc()

	updateLockSpan, _ := tracetools.StartSpanFromContext(ctx, "git.mirror.lock_wait.update", m.tracingBackend)

	mirrorUpdateLock, err := m.shell.LockFile(updateCtx, mirrorDir+".updatelock")

	updateLockSpan.SetAttributes(attribute.Bool("git.timed_out", errors.Is(err, context.DeadlineExceeded)))
	tracetools.FinishWithError(updateLockSpan, err)

	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return mirrorReference{}, ErrTimedOutAcquiringLock{Name: "update", Err: err}
		}
		return mirrorReference{}, fmt.Errorf("unable to acquire update lock: %w", err)
	}
	defer func() {
		if err := mirrorUpdateLock.Unlock(); err != nil {
			finalErr = errors.Join(finalErr, fmt.Errorf("unable to release update lock: %w", err))
		}
	}()

	lfsRefs := req.fetch.revisionRefs(req.commit)
	commitAlreadyPresent := false
	if req.mainRepo {
		// Another process may have fetched the commit while we waited for the lock.
		//
		// Presence-only by design: proving the object is also reachable from a
		// mirror ref requires a global `for-each-ref --contains` scan, which costs
		// minutes on large mirrors. An unpinned object pruned by mirror gc fails one
		// job with a retryable git error that the retry-clean path heals. Do not add
		// a global reachability scan here; if stronger pinning is ever needed, check
		// only the expected refs.
		if hasGitCommit(ctx, sh, mirrorDir, req.commit) {
			m.shell.Commentf("Commit %q exists in mirror", req.commit)
			commitAlreadyPresent = true
		}
	}

	if !commitAlreadyPresent {
		m.shell.Commentf("Updating existing repository mirror to find commit %s", req.commit)
	}

	// Update the origin of the repository so we can gracefully handle
	// repository renames. This must happen before a remote-mirror hit can skip
	// the canonical fetch: dirForRepository is lossy, so distinct canonical
	// URLs can share one durable mirror directory.
	urlChanged, err := updateRemoteURL(ctx, sh, mirrorDir, req.repository)
	if err != nil {
		return mirrorReference{}, fmt.Errorf("setting remote URL: %w", err)
	}

	remoteMirrorHit := false
	if req.mainRepo && !commitAlreadyPresent {
		if req.speculative.source(speculativePathWarmMirror) == speculativeSourceRemoteMirror {
			hit, err := fetchCommitFromRemoteMirror(
				ctx,
				sh,
				req.commit,
				req.speculative.plan.remoteMirror,
				&req.speculative.result,
				mirrorDir,
				[]string{"--no-tags"},
				remoteMirrorOnHostRefspec(req.commit, req.branch),
			)
			if err != nil {
				return mirrorReference{}, err
			}
			if hit {
				// The helper requires both a successful ref write and local
				// object presence: a fetch can succeed while its ref write fails,
				// leaving unreferenced objects that mirror gc may prune from under
				// --reference checkouts. Keep going through rename maintenance
				// instead of returning early.
				remoteMirrorHit = true
			}
		}
	}

	if req.mainRepo && !commitAlreadyPresent && !remoteMirrorHit {
		var refspecs []string
		var retry bool
		fetch := gitFetch

		switch req.fetch.kind {
		case refspecCustom:
			// If a custom refspec is provided, use it instead of the branch
			m.shell.Commentf("Fetching and mirroring custom refspec %s", req.fetch.ref)
			refspecs = []string{req.fetch.ref}
		case refspecGithubPRMerge, refspecGithubPRHead:
			refspecs = []string{req.fetch.ref}
			if req.fetch.kind == refspecGithubPRMerge {
				// As in fetchSource: a missing merge ref usually means a real
				// merge conflict, so fail fast rather than retrying for ~2m.
				m.shell.Commentf("Fetching and mirroring pull request merge commit from GitHub")
			} else {
				m.shell.Commentf("Fetching and mirroring pull request head from GitHub")
				// Unlike fetchSource, retry even when the commit is known.
				retry = true
				if req.commit != "" && req.commit != "HEAD" {
					fetch = func(ctx context.Context, args gitFetchArgs) error {
						return gitFetchPRHead(ctx, req.commit, args)
					}
				}
			}
		case refspecBranch, refspecCommit:
			// Refresh the build's branch or tag even for a pinned commit.
			// Use the workspace's HEAD fetch rules so a tag cannot shadow
			// a branch with the same name.
			fetch = func(ctx context.Context, args gitFetchArgs) error {
				return gitFetchHeadRef(ctx, req.fetch.headRefs, args)
			}
		}

		// Fetch the refspecs from the upstream repository into the mirror.
		if err := traceOp(ctx, m.tracingBackend, "git.mirror.fetch", func(ctx context.Context) error {
			return fetch(ctx, gitFetchArgs{
				Shell:      sh,
				GitFlags:   mirrorGitFlags(mirrorDir),
				Repository: "origin",
				RefSpecs:   refspecs,
				Retry:      retry,
			})
		}); err != nil {
			return mirrorReference{}, fmt.Errorf("%w%s", err, req.fetch.failureHint())
		}
		if req.commit == "HEAD" {
			// Match the workspace checkout: use this fetch's resolved ref,
			// even when a custom refspec did not update a local branch.
			lfsRefs = []string{"FETCH_HEAD"}
		}
	}
	if !req.mainRepo {
		// This is a mirror of a submodule.
		// Update without specifying particular ref, since we don't know which
		// ref is needed for the main build.
		// (If it doesn't contain the needed ref, then the build would fail on
		// a clean host or with a clean checkout.)
		// TODO: Investigate getting the ref from the main repo and passing
		// that in here.
		cmd := sh.Command("git", append(mirrorGitFlags(mirrorDir), "fetch", "origin")...)
		if err := traceOp(ctx, m.tracingBackend, "git.mirror.fetch", func(ctx context.Context) error {
			return cmd.Run(ctx)
		}); err != nil {
			return mirrorReference{}, err
		}
	}

	if urlChanged {
		// Let's opportunistically fsck and gc.
		// 1. In case of remote URL confusion (bug introduced in #1959), and
		// 2. There's possibly some object churn when remotes are renamed.
		if err := sh.Command("git", "--git-dir", mirrorDir, "fsck").Run(ctx); err != nil {
			m.shell.Warningf("Couldn't run git fsck: %v", err)
		}
		if err := sh.Command("git", append(mirrorGitFlags(mirrorDir), "gc")...).Run(ctx); err != nil {
			m.shell.Warningf("Couldn't run git gc: %v", err)
		}
	}

	return m.finishUpdate(ctx, sh, req, mirrorDir, lfsRefs)
}

// create creates a missing mirror while the caller holds the clone
// lock. The lock makes staging exclusive and protects publication to mirrorDir.
func (m mirrorStore) create(ctx context.Context, sh *shell.Shell, req mirrorRequest, mirrorDir, stagingDir string, stagingCleanupErr error) error {
	m.shell.Commentf("Cloning a mirror of the repository to %q", mirrorDir)
	flags := []string{"--mirror"} // note --mirror implies --bare
	mirrorFlags, err := shellwords.Split(m.cloneFlags)
	if err != nil {
		m.shell.Errorf("Invalid --git-clone-mirror-flags %q (%s)", m.cloneFlags, err)
		return err
	}
	flags = append(flags, mirrorFlags...)

	cloneMirror := func(
		ctx context.Context,
		gitFlags []string,
		source, destination string,
		runOpts ...shell.RunCommandOpt,
	) error {
		return traceOp(ctx, m.tracingBackend, "git.mirror.clone", func(ctx context.Context) error {
			return gitClone(ctx, sh, gitFlags, flags, source, destination, runOpts...)
		})
	}
	removeFailedMirror := func(path string) error {
		if !osutil.FileExists(path) {
			return nil
		}
		m.shell.Commentf("Removing mirror dir %q due to failed clone", path)
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("removing failed mirror %q: %w", path, err)
		}
		return nil
	}

	useRemoteMirror := false
	switch req.speculative.source(speculativePathColdMirror) {
	case speculativeSourceCloneKit:
		if stagingCleanupErr == nil {
			// Only one speculative accelerator: a failed CloneKit attempt goes
			// straight to canonical Git, not a second remote-mirror clone.
			req.speculative.result.outcome = remoteMirrorOutcomeSkipped
			req.speculative.result.skipReason = remoteMirrorSkipCloneKit
			hit, err := m.tryCloneKitMirror(ctx, sh, req.speculative.plan.cloneKit, req.repository, stagingDir, mirrorDir)
			if err != nil || hit {
				return err
			}
			break
		}
		// CloneKit needs clean staging, so it is not tried. An eligible
		// on-host remote mirror instead reports the staging failure, as it
		// would had it been chosen. This is the existing reported outcome,
		// not a temporary state.
		useRemoteMirror = req.speculative.plan.remoteMirror.site == remoteMirrorSiteOnHostMirror
	case speculativeSourceRemoteMirror:
		useRemoteMirror = true
	}
	if useRemoteMirror {
		target, result := req.speculative.plan.remoteMirror, &req.speculative.result
		started := time.Now()
		err := stagingCleanupErr
		if err == nil {
			// Match direct git-clone directory creation: apply the process
			// umask and inherit parent setgid/default ACLs.
			err = os.Mkdir(stagingDir, 0o777)
		}
		if err == nil {
			gitFlags, extraEnv := target.bulkGitFlags(ctx, sh, result)
			err = cloneMirror(
				ctx,
				gitFlags,
				target.url,
				stagingDir,
				shell.AlwaysHidePrompt(),
				shell.WithExtraEnv(extraEnv),
			)
		}
		if err == nil {
			// Agents predating remote mirrors may share this mirror volume,
			// so remote.origin.url must always be canonical. Canonicalize the
			// temporary repository before atomically publishing it to the
			// shared mixed-version cache.
			err = sh.Command(
				"git", "--git-dir", stagingDir,
				"remote", "set-url", "origin", req.repository,
			).Run(ctx)
		}
		hasCommit := false
		if err == nil {
			hasCommit = hasGitCommit(ctx, sh, stagingDir, req.commit)
			if ctxErr := ctx.Err(); ctxErr != nil {
				if cleanupErr := removeFailedMirror(stagingDir); cleanupErr != nil {
					return errors.Join(ctxErr, cleanupErr)
				}
				return ctxErr
			}
			err = os.Rename(stagingDir, mirrorDir)
		}
		result.duration = time.Since(started)
		if err == nil {
			if hasCommit {
				result.outcome = remoteMirrorOutcomeHit
			} else {
				// A lagging clone is still useful: the checkout's canonical
				// --reference clone transfers only the missing delta.
				result.outcome = remoteMirrorOutcomeMiss
			}
			return nil
		}

		if stagingCleanupErr == nil {
			if cleanupErr := removeFailedMirror(stagingDir); cleanupErr != nil {
				// Staging is independent of the canonical destination.
				// Preserve the cleanup failure in the log, but still let
				// the optional mirror optimization fail open.
				m.shell.Warningf("Failed to clean remote mirror staging before canonical fallback: %v", cleanupErr)
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result.outcome = classifyRemoteMirrorCloneError(err)
		result.refusal = classifyRemoteMirrorRefusal(err)
		m.shell.Commentf("Remote Git mirror clone failed; falling back to canonical repository")
	}

	if stagingCleanupErr == nil && !osutil.FileExists(stagingDir) {
		// Stage the canonical clone in stagingDir and publish it atomically so
		// a hard-killed process cannot leave a half-made mirror at mirrorDir.
		// Match direct git-clone directory creation: apply the process umask
		// and inherit parent setgid/default ACLs.
		if err := os.Mkdir(stagingDir, 0o777); err != nil {
			return fmt.Errorf("creating mirror staging dir %q: %w", stagingDir, err)
		}
		if err := cloneMirror(ctx, nil, req.repository, stagingDir); err != nil {
			if cleanupErr := removeFailedMirror(stagingDir); cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if cleanupErr := removeFailedMirror(stagingDir); cleanupErr != nil {
				return errors.Join(ctxErr, cleanupErr)
			}
			return ctxErr
		}
		if err := os.Rename(stagingDir, mirrorDir); err != nil {
			err = fmt.Errorf("publishing mirror dir %q: %w", mirrorDir, err)
			if cleanupErr := removeFailedMirror(stagingDir); cleanupErr != nil {
				return errors.Join(err, cleanupErr)
			}
			return err
		}
		return nil
	}

	if err := cloneMirror(ctx, nil, req.repository, mirrorDir); err != nil {
		if cleanupErr := removeFailedMirror(mirrorDir); cleanupErr != nil {
			return errors.Join(err, cleanupErr)
		}
		return err
	}
	return nil
}

// isIncompleteMirror reports whether an existing mirrorDir is a half-made
// mirror left behind by an interrupted first clone (such as an empty
// directory, a directory missing HEAD, or a bare repository missing
// remote.origin.url).
//
// It returns an error rather than true whenever inspection cannot complete
// safely (cancelled context, stat permission/I/O error, missing git binary,
// signal termination, or non-1 git exit status such as 128) so callers never
// remove a healthy or inaccessible mirror.
func isIncompleteMirror(ctx context.Context, sh *shell.Shell, mirrorDir string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	info, err := os.Stat(mirrorDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("checking mirror dir %q: %w", mirrorDir, err)
	}
	if !info.IsDir() {
		return false, nil
	}

	headPath := filepath.Join(mirrorDir, "HEAD")
	headInfo, err := os.Stat(headPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, fmt.Errorf("checking mirror HEAD %q: %w", headPath, err)
	}
	if headInfo.IsDir() {
		return false, fmt.Errorf("checking mirror HEAD %q: expected file, found directory", headPath)
	}

	_, err = sh.Command("git", "--git-dir", mirrorDir, "config", "--get-all", "remote.origin.url").RunAndCaptureStdout(ctx)
	if err == nil {
		return false, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if shell.IsExitError(err) && !shell.IsExitSignaled(err) && shell.ExitCode(err) == 1 {
		return true, nil
	}
	return false, fmt.Errorf("checking mirror remote URL in %q: %w", mirrorDir, err)
}

// tryCloneKitMirror seeds and publishes a cold mirror under the clone lock.
// A failed seed or publication falls back to canonical Git unless the checkout
// itself was cancelled.
func (m mirrorStore) tryCloneKitMirror(parent context.Context, sh *shell.Shell, source cloneKitSource, repository, stagingDir, mirrorDir string) (bool, error) {
	span, ctx := tracetools.StartSpanFromContext(parent, "origin-clonekit", m.tracingBackend)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	started := time.Now()
	stage, outcome := "credentials", "error"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome), attribute.String("stage", stage), attribute.String("source", source.kind), attribute.Bool("fallback", outcome != "hit" && parent.Err() == nil), attribute.Float64("duration_seconds", time.Since(started).Seconds()))
		tracetools.FinishWithError(span, nil)
		m.shell.Commentf("Origin CloneKit: %s (%s)", outcome, stage)
	}()

	stage, err := seedOriginCloneKit(ctx, sh, source.url, repository, stagingDir)
	if err == nil {
		// Keep the seed deadline in force until publication. Count a hit only
		// after the complete mirror becomes visible at its shared path.
		err = ctx.Err()
		if err == nil {
			err = os.Rename(stagingDir, mirrorDir)
		}
	}
	if err == nil {
		outcome = "hit"
		return true, nil
	}
	if errors.Is(err, errCloneKitMiss) {
		outcome = "miss"
	}
	if ctx.Err() != nil {
		outcome = "timeout"
	}
	// Every worker and Git process has completed before staging can be removed.
	if cleanupErr := os.RemoveAll(stagingDir); cleanupErr != nil {
		stage = "cleanup"
		// Canonical destination is independent. Leave interrupted staging for
		// next clone-lock acquisition and continue canonical checkout.
	}
	if err := parent.Err(); err != nil {
		outcome = "cancelled"
		return false, err
	}
	return false, nil
}

// finishUpdate is the last step of every mirror clone or update path. It
// runs while the caller holds the mirror's clone or update lock, before
// creating a snapshot or cloning the workspace. When the Git LFS mirror cache
// is enabled, it first prefetches the job's LFS objects (identified by the
// first of lfsRefs that resolves) into the main repository's mirror. That
// prefetch is optional: on failure the workspace still fetches with its own
// configuration and retries, reusing cached objects where possible.
func (m mirrorStore) finishUpdate(ctx context.Context, sh *shell.Shell, req mirrorRequest, mirrorDir string, lfsRefs []string) (mirrorReference, error) {
	if req.cacheLFS && req.mainRepo {
		if err := m.prefetchLFS(ctx, sh, req, mirrorDir, lfsRefs); err != nil {
			if ctx.Err() != nil {
				return mirrorReference{}, ctx.Err()
			}
			m.shell.Warningf("Unable to prefetch Git LFS objects into mirror; deferring to checkout: %v", err)
		}
	}
	if !req.snapshot {
		return mirrorReference{dir: mirrorDir}, nil
	}
	return m.snapshot(ctx, sh, req.repository, mirrorDir)
}

// snapshot creates a snapshot of the mirror for checkout to use as --reference.
//
// This "snapshot" is a clone of the *mirror* in a nearby directory, but on a
// filesystem that supports hardlinks (most modern filesystems), the git objects
// in this clone will be hardlinks into the mirror - quick to create and taking
// up negligible extra space. Doing this ensures that any object changes in the
// mirror (due to, say, git gc) won't corrupt the downstream reference clone
// (the checkout). When the mirror updates, it may write new object files and
// unlink old object files, but the snapshot continues to have access to the old
// files via its hardlinks. (At that point, the snapshot takes up more space.)
//
// Like the (clean) checkout, the snapshot only needs to exist as long as the
// current job, but we specifically remove the snapshot at the end of the job,
// since the filesystem containing mirrors (typically) persists across jobs -
// leaving them will let them accumulate and drift from the mirror, taking up
// space. (In contrast, the checkout may cease to exist if the agent is
// ephemeral, so cleaning up the checkout at the end of the job might or might
// not be wasted effort.) Ephemeral agents can flag that they don't keep
// their checkouts by just enabling clean checkout.
//
// Why no snapshots if clean checkout is disabled:
// Disabling clean checkout is how checkouts are reused (for efficiency), so
// the checkout can exist with its dependency on the snapshot forever, so
// we can't delete the snapshot (otherwise we will corrupt the checkout), so
// the mirror volume will gradually fill up with snapshots.
// And while the mirror is updated with new objects in each job, the snapshots
// are not updated, so the non-clean checkout will probably redundantly fetch
// its update from the remote, so we would need extra logic to disable the
// mirror update unless the checkout turns out to be a fresh clone.
// It's not impossible (perhaps we need a process to age-out existing checkouts)
// but something to think about, and when we have a good implementation enable
// it for more cases.
//
// Why no snapshots if the command phase isn't included:
// The cleanup mechanism happens when this instance of the executor tears down,
// not when the last executor among many tears down. In a split-phase setup
// (such as in agent-stack-k8s) where one container runs the checkout phase and
// another runs the command phase, the snapshot would be deleted after the
// checkout phase, which could break many git operations in the command phase.
// Presently we have no way to pass cleanup instructions between containers,
// which would enable this case.
func (m mirrorStore) snapshot(ctx context.Context, sh *shell.Shell, repository, mirrorDir string) (mirrorReference, error) {
	snapshotBaseDir := filepath.Join(m.path, "snapshots")

	// Create the snapshots base dir if it doesn't exist
	if !osutil.FileExists(snapshotBaseDir) {
		m.shell.Commentf("Creating %q", snapshotBaseDir)
		// See comment above about umask
		if err := os.MkdirAll(snapshotBaseDir, 0o777); err != nil {
			return mirrorReference{}, fmt.Errorf("creating base directory for snapshots: %w", err)
		}
	}

	// Create a unique directory for this snapshot.
	// MkdirTemp ensures the new dir won't collide with other agents.
	snapshotDir, err := os.MkdirTemp(snapshotBaseDir, dirForRepository(repository))
	if err != nil {
		return mirrorReference{}, fmt.Errorf("creating snapshot directory: %w", err)
	}
	if err := os.Chmod(snapshotDir, 0o777&^osutil.Umask); err != nil {
		return mirrorReference{}, fmt.Errorf("changing permissions on snapshot directory: %w", err)
	}

	// Finally, clone the snapshot. Yes, it's a --mirror of a --mirror.
	m.shell.Commentf("Creating mirror snapshot in %q", snapshotDir)
	if err := traceOp(ctx, m.tracingBackend, "git.mirror.snapshot", func(ctx context.Context) error {
		return gitClone(ctx, sh, nil, []string{"--mirror"}, mirrorDir, snapshotDir)
	}); err != nil {
		return mirrorReference{snapshotDir: snapshotDir}, err
	}

	return mirrorReference{dir: snapshotDir, snapshotDir: snapshotDir}, nil
}

// updateRemoteURL updates the URL for 'origin' and reports whether the
// URL changed from something else. If gitDir == "", it assumes the
// local repo is in the current directory, otherwise it includes --git-dir.
// If the remote has changed, it logs some extra information.
func updateRemoteURL(ctx context.Context, sh *shell.Shell, gitDir, repository string) (bool, error) {
	// Update the origin of the repository so we can gracefully handle
	// repository renames.

	// First check what the existing remote is, for both logging and debugging
	// purposes.

	// Check if there are multiple URLs configured (e.g., via git remote set-url --add).
	args := []string{"config", "--get-all", "remote.origin.url"}
	if gitDir != "" {
		args = append([]string{"--git-dir", gitDir}, args...)
	}
	allURLs, err := sh.Command("git", args...).RunAndCaptureStdout(ctx)
	if err != nil {
		return false, err
	}

	var gotURL string
	urls := strings.Split(strings.TrimSpace(allURLs), "\n")
	if len(urls) > 1 {
		// Multiple URLs configured - fall back to git remote get-url which
		// handles this correctly (returns primary fetch URL).
		args = []string{"remote", "get-url", "origin"}
		if gitDir != "" {
			args = append([]string{"--git-dir", gitDir}, args...)
		}
		gotURL, err = sh.Command("git", args...).RunAndCaptureStdout(ctx)
		if err != nil {
			return false, err
		}
	} else {
		// Single URL - use config output directly to avoid insteadOf transformation.
		gotURL = urls[0]
	}

	if gotURL == repository {
		// No need to update anything
		return false, nil
	}

	gd := gitDir
	if gd == "" {
		gd = sh.Getwd()
	}

	sh.Commentf("Remote URL for git directory %s has changed (%s -> %s)!", gd, gotURL, repository)
	sh.Commentf("This is usually because the repository has been renamed.")
	sh.Commentf("If this is unexpected, you may see failures.")

	args = []string{"remote", "set-url", "origin", repository}
	if gitDir != "" {
		args = append([]string{"--git-dir", gitDir}, args...)
	}
	return true, sh.Command("git", args...).Run(ctx)
}

type ErrTimedOutAcquiringLock struct {
	Name string
	Err  error
}

func (e ErrTimedOutAcquiringLock) Error() string {
	return fmt.Sprintf("timed out acquiring %s lock: %v", e.Name, e.Err)
}

func (e ErrTimedOutAcquiringLock) Unwrap() error { return e.Err }
