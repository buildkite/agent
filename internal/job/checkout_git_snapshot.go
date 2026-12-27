package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/cache"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/version"
	"github.com/buildkite/shellwords"
)

// Git snapshots keep a job's .git (full, blobless or treeless) in Buildkite
// Cache, restore it before the default checkout, and save it again afterwards.
// The agent's own checkout then fetches only what the snapshot lacks, or
// nothing when a per-commit patch is cached. On a miss the default checkout
// clones as usual. Only Git metadata is cached, never the worktree.
//
// Two kinds of cache entry are kept:
//
//   - Snapshot: the repository's objects and refs. Its key ends with a period
//     number (gitSnapshotMaxAge seconds long), so each key is written at most
//     once, and a job saves a new one only when the restored snapshot is at
//     least gitSnapshotMaxAge old: about once a day per repository.
//   - Patch: a Git bundle holding what one snapshot lacks to check out one
//     commit. It is saved only after a patch miss, usually by the first job to
//     build a commit, under an exact, write-once key.
//
// The snapshot's kind follows the job's Git clone flags (see gitSnapshotFilter):
// a restored .git means the agent fetches instead of cloning, so those flags
// would otherwise never apply.
//
// A snapshot replaces every kind of Git mirror for the job, so they never mix.
// Restore and save failures only log warnings: they never fail a usable checkout.
const (
	gitSnapshotKeyPrefix = "buildkite-agent-git-snapshot-v1"
	gitSnapshotMaxAge    = 24 * 60 * 60 // seconds
	gitSnapshotWorkers   = "8"

	// gitSnapshotCreatedAtFile holds the snapshot's creation time (Unix seconds)
	// inside its archived .git.
	gitSnapshotCreatedAtFile = "git-snapshot-created-at"
	gitSnapshotBundleFile    = "git-snapshot.bundle"
)

var (
	gitSnapshotFullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
	gitSnapshotURLAuth = regexp.MustCompile(`^https?://[^/]*@`)
	errGitSnapshotMiss = errors.New("no usable snapshot")
)

// gitSnapshot is one job's snapshot state, kept between restore and save.
type gitSnapshot struct {
	shell        *shell.Shell
	repository   string
	checkoutPath string
	filter       string // partial clone filter: tree:0, blob:none, or "" for a full clone
	now          int64
	cacheAPI     *api.Client
	cacheConfig  cache.Config // registry and store; Dir is set per call

	createdAt     int64  // creation time of the restored snapshot; 0 after a miss
	patchBase     string // snapshot commit whose patch to the checked-out commit to save
	commitPresent bool   // BUILDKITE_COMMIT was local after restore
}

// restoreGitSnapshot seeds an empty checkout directory from the job's Git
// snapshot when BUILDKITE_GIT_SNAPSHOTS is enabled and the
// agent's default checkout will run.
//
// Snapshots replace every kind of Git mirror, so the job ignores the agent's
// Git mirror even when it skips the snapshot. The mirror stays on disk,
// untouched, for other jobs. CheckoutPhase likewise drops the remote Git
// mirror and Git accelerator.
func (e *Executor) restoreGitSnapshot(ctx context.Context, checkoutPath string) error {
	if !e.GitSnapshots {
		return nil
	}
	if e.GitMirrorsPath != "" {
		e.shell.Commentf("Git snapshots are enabled; not using the Git mirror for this job")
		e.GitMirrorsPath = ""
		e.shell.Env.Remove("BUILDKITE_GIT_MIRRORS_PATH")
	}
	if e.SkipCheckout || e.Repository == "" || e.hasPluginHook("checkout") || e.hasGlobalHook("checkout") {
		return nil
	}

	e.shell.Headerf("Restoring Git snapshot")
	// A checkout an earlier job cloned with --reference still reads the
	// mirror's objects, so start this job from an empty directory instead.
	if _, err := os.Lstat(filepath.Join(checkoutPath, ".git", "objects", "info", "alternates")); err == nil {
		e.shell.Commentf("The existing checkout depends on the Git mirror; removing it")
		if err := e.checkoutDir.remove(e.shell, checkoutPath); err != nil {
			return err
		}
		if err := e.checkoutDir.create(e.shell, checkoutPath); err != nil {
			return err
		}
	}
	var skip string
	switch {
	case e.CleanCheckout:
		skip = "a clean checkout was requested"
	case gitSnapshotURLAuth.MatchString(e.Repository):
		skip = "the repository URL contains credentials"
	}
	filter, filterErr := gitSnapshotFilter(e.GitCloneFlags)
	if skip == "" && filterErr != nil {
		skip = filterErr.Error()
	}
	if skip == "" && filter == "" && e.shell.Env.GetString("BUILDKITE_KUBERNETES_EXEC", "") != "true" {
		// Without a filter in the clone flags, the default checkout clones a
		// sparse checkout with --filter=blob:none (see checkoutWorkdir.prepare;
		// a snapshot job has no on-host mirror), so the snapshot must match.
		sparse, err := resolveSparseCheckout(ctx, e.shell, e.GitSparseCheckoutPaths, e.GitSparseCheckoutMode)
		switch {
		case err != nil:
			skip = err.Error()
		case sparse.active():
			filter = "blob:none"
		}
	}
	if skip == "" {
		if _, err := os.Lstat(filepath.Join(checkoutPath, ".git")); err == nil {
			skip = "the checkout directory already has a repository"
		}
	}
	if skip != "" {
		e.shell.Commentf("Skipping Git snapshot: %s", skip)
		return nil
	}

	s := &gitSnapshot{
		shell: e.shell, repository: e.Repository, checkoutPath: checkoutPath, filter: filter, now: time.Now().Unix(),
		// logger.Discard keeps the access token (in HTTP debug dumps) out of the job log.
		cacheAPI: api.NewClient(logger.Discard, api.Config{
			Endpoint:     e.shell.Env.GetString("BUILDKITE_AGENT_ENDPOINT", ""),
			Token:        e.shell.Env.GetString("BUILDKITE_AGENT_ACCESS_TOKEN", ""),
			DisableHTTP2: e.shell.Env.GetBool("BUILDKITE_NO_HTTP2", false),
			UserAgent:    version.UserAgent(),
		}),
		cacheConfig: cache.Config{
			Registry:  e.shell.Env.GetString("BUILDKITE_AGENT_CACHE_REGISTRY", ""),
			BucketURL: e.shell.Env.GetString("BUILDKITE_AGENT_CACHE_STORE_URL", ""),
			LocalDir:  e.shell.Env.GetString("BUILDKITE_AGENT_CACHE_LOCAL_DIR", ""),
		},
	}
	started := time.Now()
	restoreCtx, cancel := e.gitSnapshotContext(ctx)
	defer cancel()
	err := s.restore(restoreCtx, e.Commit)
	if err == nil {
		// A cache that timed out reports a miss, but isn't trusted to save.
		err = restoreCtx.Err()
	}
	if err != nil {
		e.shell.Warningf("Couldn't restore a Git snapshot, checking out without one: %v", redactGitSnapshotError(err))
		return nil
	}
	if s.createdAt > 0 {
		e.shell.Commentf("Git snapshot (%s) restored in %s", s.kind(), time.Since(started).Round(time.Millisecond))
	} else {
		e.shell.Commentf("No Git snapshot (%s) yet; checkout will clone and this job will save one", s.kind())
	}
	e.gitSnapshot = s

	// hasGitCommit never lazily fetches, so skip-fetch is cheap for a missing
	// commit too, but only a present one saves the fetch. Strict mode keeps
	// the agent's configured value.
	if s.commitPresent && !e.GitSkipFetchExistingCommits && e.CheckoutOverrideMode != env.CheckoutOverrideStrict {
		e.shell.Commentf("Commit %s is in the Git snapshot; skipping its fetch", e.Commit)
		e.GitSkipFetchExistingCommits = true
	}

	// A fetch with --tags but no --force refuses to move a tag, so a restored
	// tag that moved upstream would fail every checkout attempt. When that
	// fetch will run, it refills every tag from origin anyway, so drop the
	// restored ones and the checkout gets the tags a fresh clone would. When
	// the fetch is skipped (see fetchSource), keep them, as a clone has them.
	// After a miss there is no .git, and the checkout clones.
	fetchSkipped := e.GitSkipFetchExistingCommits && e.Commit != "HEAD" &&
		hasGitCommit(ctx, e.shell, filepath.Join(checkoutPath, ".git"), e.Commit)
	if s.createdAt > 0 && !fetchSkipped && gitFetchFlagsFetchAllTags(e.GitFetchFlags) {
		if err := s.dropTags(restoreCtx, checkoutPath); err != nil {
			e.shell.Warningf("Couldn't remove the Git snapshot's tags before fetching all tags: %v", redactGitSnapshotError(err))
		}
	}
	return nil
}

// saveGitSnapshot saves the patch and snapshot the restore found missing or
// stale. It never fails the job.
func (e *Executor) saveGitSnapshot(ctx context.Context) {
	if e.gitSnapshot == nil {
		return
	}
	ctx, cancel := e.gitSnapshotContext(ctx)
	defer cancel()
	if err := e.gitSnapshot.save(ctx); err != nil {
		e.shell.Warningf("Couldn't save the Git snapshot; the checkout is unaffected: %v", redactGitSnapshotError(err))
	}
}

// gitSnapshotFilter returns the partial clone filter the job's Git clone flags
// ask for, so a restored snapshot holds what the job's own clone would: tree:0,
// blob:none, or "" for a full clone. Any other filter, several, a shallow
// clone, or clone-time Git config means no snapshot.
func gitSnapshotFilter(cloneFlags string) (string, error) {
	args, err := shellwords.Split(cloneFlags)
	if err != nil {
		return "", errors.New("the Git clone flags can't be parsed")
	}
	var filters []string
	for i, arg := range args {
		// Git accepts abbreviated long options, such as --fil.
		name, value, hasValue := strings.Cut(arg, "=")
		switch {
		case strings.HasPrefix(name, "--no-fi"):
			return "", errors.New("the Git clone flags turn off partial clone filters")
		case strings.HasPrefix(name, "--dep"), strings.HasPrefix(name, "--shallow-"):
			// A shallow clone can't stand alone as a snapshot for other jobs.
			return "", errors.New("the Git clone flags ask for a shallow clone")
		case strings.HasPrefix(name, "--con") && strings.HasPrefix("--config", name), gitShortFlagsSetConfig(arg):
			// A restored snapshot is fetched into, never cloned, so clone-time
			// config such as core.autocrlf would apply only on a miss.
			return "", errors.New("the Git clone flags set Git config")
		case !strings.HasPrefix(name, "--fi") || !strings.HasPrefix("--filter", name):
			continue
		case !hasValue && i+1 < len(args):
			value = args[i+1]
		}
		filters = append(filters, value)
	}
	switch {
	case len(filters) == 0:
		return "", nil
	case len(filters) == 1 && (filters[0] == "tree:0" || filters[0] == "blob:none"):
		return filters[0], nil
	default:
		return "", errors.New("the Git clone flags use a partial clone filter other than tree:0 or blob:none")
	}
}

// gitShortFlagsSetConfig reports whether arg is a bundle of short clone
// options, such as -c or -vc, that includes -c. Options after one that takes
// a value, such as -b, are that option's value.
func gitShortFlagsSetConfig(arg string) bool {
	if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") {
		return false
	}
	for _, c := range arg[1:] {
		switch c {
		case 'c':
			return true
		case 'o', 'b', 'u', 'j':
			return false
		}
	}
	return false
}

// gitFetchFlagsFetchAllTags reports whether the job's Git fetch flags fetch
// every tag (--tags, -t) without overwriting existing ones (--force, -f). The
// last of --tags and --no-tags (-n) wins, as does the last of --force and
// --no-force. It accepts Git's abbreviated long options and bundles of short
// options such as -vt, where options after one that takes a value, such as -j
// or -o, are that option's value. Flags that can't be parsed fail the checkout
// anyway, so they report false.
func gitFetchFlagsFetchAllTags(fetchFlags string) bool {
	args, err := shellwords.Split(fetchFlags)
	if err != nil {
		return false
	}
	tags, force := false, false
	for _, arg := range args {
		switch {
		case arg == "--":
			return tags && !force
		case strings.HasPrefix(arg, "--"):
			// Abbreviations must be long enough to be unambiguous to Git.
			switch {
			case strings.HasPrefix(arg, "--t") && strings.HasPrefix("--tags", arg):
				tags = true
			case strings.HasPrefix(arg, "--no-ta") && strings.HasPrefix("--no-tags", arg):
				tags = false
			case strings.HasPrefix(arg, "--fo") && strings.HasPrefix("--force", arg):
				force = true
			case strings.HasPrefix(arg, "--no-fo") && strings.HasPrefix("--no-force", arg):
				force = false
			}
		case strings.HasPrefix(arg, "-"):
		short:
			for _, c := range arg[1:] {
				switch c {
				case 't':
					tags = true
				case 'n':
					tags = false
				case 'f':
					force = true
				case 'j', 'o':
					break short
				}
			}
		}
	}
	return tags && !force
}

// kind names the snapshot's clone filter, with "full" for a full clone.
func (s *gitSnapshot) kind() string {
	if s.filter == "" {
		return "full"
	}
	return s.filter
}

// gitSnapshotContext bounds a restore or save by BUILDKITE_GIT_CHECKOUT_TIMEOUT,
// like each checkout attempt. A restore that times out falls back to the
// ordinary checkout.
func (e *Executor) gitSnapshotContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.GitCheckoutTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Duration(e.GitCheckoutTimeout)*time.Second)
}

func (s *gitSnapshot) restore(ctx context.Context, commit string) error {
	// Prepare beside the checkout so the final rename stays on one filesystem.
	scratch, err := os.MkdirTemp(filepath.Dir(s.checkoutPath), ".git-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch) //nolint:errcheck // Best-effort cleanup.
	repo := filepath.Join(scratch, "repo")
	if err := os.Mkdir(repo, 0o777); err != nil {
		return err
	}

	// On a miss, leave .git absent: the default checkout clones with the
	// job's own clone flags and retries, and the save afterwards seeds the cache.
	switch err := s.restoreSnapshot(ctx, repo); {
	case errors.Is(err, errGitSnapshotMiss):
		s.createdAt = 0
		return nil
	case err != nil:
		return err
	}

	base, err := s.git(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	// A plain fetch advertises this ref in negotiation.
	if _, err := s.git(ctx, repo, "update-ref", "refs/heads/buildkite-snapshot", base); err != nil {
		return err
	}
	// HEAD and branch builds save a patch for the commit the agent resolves.
	if commit != base && (!gitSnapshotFullSHA.MatchString(commit) || !s.restorePatch(ctx, scratch, repo, base, commit)) {
		s.patchBase = base
	}

	s.commitPresent = gitSnapshotFullSHA.MatchString(commit) && hasGitCommit(ctx, s.shell, filepath.Join(repo, ".git"), commit)

	if err := os.MkdirAll(s.checkoutPath, 0o777); err != nil {
		return err
	}
	return os.Rename(filepath.Join(repo, ".git"), filepath.Join(s.checkoutPath, ".git"))
}

// restoreSnapshot restores the snapshot into repo/.git, keeping only objects and
// refs, and records its creation time. It returns errGitSnapshotMiss when the
// cache has no usable snapshot.
func (s *gitSnapshot) restoreSnapshot(ctx context.Context, repo string) error {
	restored, err := s.restoreCache(ctx, repo, s.snapshotCache())
	if err != nil {
		s.shell.Commentf("Git snapshot cache restore failed: %v", redactGitSnapshotError(err))
		return errGitSnapshotMiss
	}
	if !restored {
		return errGitSnapshotMiss
	}

	// A symlinked .git would point the cleanup below at another directory.
	gitDir := filepath.Join(repo, ".git")
	if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
		return errGitSnapshotMiss
	}
	data, err := os.ReadFile(filepath.Join(gitDir, gitSnapshotCreatedAtFile))
	if err != nil {
		return errGitSnapshotMiss
	}
	created, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || created <= 0 || created > s.now {
		return errGitSnapshotMiss
	}

	// Anyone who can write the cache entry controls its contents, so keep only
	// content-addressed objects and refs. Hooks, config, index, alternates and
	// shallow state never reach the checkout.
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "objects", "refs":
			if !entry.IsDir() {
				return errGitSnapshotMiss
			}
		case "HEAD", "packed-refs":
			if !entry.Type().IsRegular() {
				return errGitSnapshotMiss
			}
		default:
			if err := os.RemoveAll(filepath.Join(gitDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"alternates", "http-alternates"} {
		if err := os.Remove(filepath.Join(gitDir, "objects", "info", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	if err := s.configureOrigin(ctx, repo); err != nil {
		return err
	}
	if err := s.pruneRefs(ctx, repo); err != nil {
		return err
	}
	if _, err := s.git(ctx, repo, "cat-file", "-e", "HEAD^{tree}"); err != nil {
		return errGitSnapshotMiss
	}
	s.createdAt = created
	return nil
}

// pruneRefs deletes every ref but the snapshot's own head, remote-tracking
// branches and tags. A cached local branch would shadow the freshly fetched
// one in a branch-name build, and replacement refs would redirect Git's reads
// of the checked-out commit.
func (s *gitSnapshot) pruneRefs(ctx context.Context, repo string) error {
	return s.deleteRefs(ctx, repo, func(ref string) bool {
		return ref == "refs/heads/buildkite-snapshot" ||
			strings.HasPrefix(ref, "refs/remotes/origin/") || strings.HasPrefix(ref, "refs/tags/")
	})
}

// dropTags deletes every tag in repo.
func (s *gitSnapshot) dropTags(ctx context.Context, repo string) error {
	return s.deleteRefs(ctx, repo, func(ref string) bool {
		return !strings.HasPrefix(ref, "refs/tags/")
	})
}

// deleteRefs deletes every ref in repo that keep rejects.
func (s *gitSnapshot) deleteRefs(ctx context.Context, repo string, keep func(ref string) bool) error {
	refs, err := s.git(ctx, repo, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return err
	}
	var deletes strings.Builder
	for ref := range strings.SplitSeq(refs, "\n") {
		if ref != "" && !keep(ref) {
			fmt.Fprintf(&deletes, "delete %s\n", ref)
		}
	}
	if deletes.Len() == 0 {
		return nil
	}
	_, err = s.shell.CloneWithStdin(strings.NewReader(deletes.String())).Command("git", s.gitArgs(repo, "update-ref", "--no-deref", "--stdin")...).
		RunAndCaptureStdout(ctx, shell.ShowStderr(false), shell.WithExtraEnv(gitSnapshotOfflineEnv()))
	return err
}

// restorePatch restores and applies the patch from snapshot commit base to
// target. Objects are content-addressed, so a bad patch can only be incomplete;
// checkoutReady rejects that too, and the agent then fetches as usual.
func (s *gitSnapshot) restorePatch(ctx context.Context, scratch, repo, base, target string) bool {
	bundle := filepath.Join(scratch, "patch", gitSnapshotBundleFile)
	restored, err := s.restoreCache(ctx, scratch, s.patchCache(base, target))
	if err == nil && !restored {
		err = errGitSnapshotMiss
	}
	if err == nil {
		if info, statErr := os.Lstat(bundle); statErr != nil || !info.Mode().IsRegular() {
			err = errGitSnapshotMiss
		}
	}
	if err == nil {
		_, err = s.git(ctx, repo, "bundle", "verify", "--quiet", bundle)
	}
	if err == nil {
		_, err = s.git(ctx, repo, "bundle", "unbundle", bundle)
	}
	if err == nil && !s.checkoutReady(ctx, repo, base, target) {
		err = errGitSnapshotMiss
	}
	if err == nil {
		// Advertise the target in negotiation for any later fetch.
		_, err = s.git(ctx, repo, "update-ref", "refs/buildkite-snapshot/patch", target)
	}
	s.shell.Commentf("Git snapshot patch hit: %t", err == nil)
	return err == nil
}

func (s *gitSnapshot) save(ctx context.Context) error {
	gitDir := filepath.Join(s.checkoutPath, ".git")
	// Never publish a shallow, mirror-dependent, or ordinary full clone, such as
	// one a retried checkout made after removing the restored repository.
	independent := s.shell.Env.GetString("GIT_ALTERNATE_OBJECT_DIRECTORIES", "") == ""
	if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
		independent = false
	}
	for _, name := range []string{"shallow", filepath.Join("objects", "info", "alternates")} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
			independent = false
		}
	}
	if independent {
		promisor, _ := s.git(ctx, s.checkoutPath, "config", "--get", "remote.origin.promisor")
		filter, _ := s.git(ctx, s.checkoutPath, "config", "--get", "remote.origin.partialclonefilter")
		// The clone must be exactly the kind this job's key names: a full clone
		// has no promisor remote, a partial one the same filter.
		independent = filter == s.filter && (promisor == "true") == (s.filter != "")
	}
	if !independent {
		s.shell.Commentf("Not saving the Git snapshot: the checkout is not an independent %s clone", s.kind())
		return nil
	}

	commit, err := s.git(ctx, s.checkoutPath, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	saveSnapshot := s.now-s.createdAt >= gitSnapshotMaxAge
	if s.patchBase == "" && !saveSnapshot {
		return nil
	}

	s.shell.Headerf("Saving Git snapshot")
	scratch, err := os.MkdirTemp(filepath.Dir(s.checkoutPath), ".git-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch) //nolint:errcheck // Best-effort cleanup.

	if s.patchBase != "" && s.patchBase != commit {
		if err := s.savePatch(ctx, scratch, s.patchBase, commit); err != nil {
			s.shell.Warningf("Couldn't save the Git snapshot patch; the checkout is unaffected: %v", redactGitSnapshotError(err))
		}
	}
	if !saveSnapshot {
		return nil
	}

	started := time.Now()
	// Copy objects and refs only: no credentials, hooks, index, sparse, LFS or
	// submodule state, and no hardlinks into the job's mutable repository.
	repo := filepath.Join(scratch, "repo")
	if _, err := s.git(ctx, scratch, "init", "--template=", repo); err != nil {
		return err
	}
	for _, name := range []string{"objects", "refs"} {
		if err := os.CopyFS(filepath.Join(repo, ".git", name), os.DirFS(filepath.Join(gitDir, name))); err != nil {
			return fmt.Errorf("copying %s: %w", name, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(gitDir, "packed-refs")); err == nil {
		if err := os.WriteFile(filepath.Join(repo, ".git", "packed-refs"), data, 0o666); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := s.git(ctx, repo, "symbolic-ref", "HEAD", "refs/heads/buildkite-snapshot"); err != nil {
		return err
	}
	if _, err := s.git(ctx, repo, "update-ref", "refs/heads/buildkite-snapshot", commit); err != nil {
		return err
	}
	if err := s.pruneRefs(ctx, repo); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", gitSnapshotCreatedAtFile), []byte(strconv.FormatInt(time.Now().Unix(), 10)+"\n"), 0o666); err != nil {
		return err
	}
	created, err := s.saveCache(ctx, repo, s.snapshotCache())
	if err != nil {
		return err
	}
	if created {
		s.shell.Commentf("Saved Git snapshot of %s in %s", commit, time.Since(started).Round(time.Millisecond))
	} else {
		s.shell.Commentf("Another job already saved this period's Git snapshot; not replacing it")
	}
	return nil
}

// savePatch saves what the snapshot at base lacks to check out target, as a v3
// bundle filtered like the snapshot: a treeless patch omits the intermediate
// commits' trees, a blobless one carries them, and a full one carries every
// object. Unbundling a filtered patch makes a promisor pack, so objects it
// intentionally omits stay lazily fetchable like the snapshot's own.
func (s *gitSnapshot) savePatch(ctx context.Context, scratch, base, target string) error {
	if !s.checkoutReady(ctx, s.checkoutPath, base, target) {
		s.shell.Commentf("Not saving a Git snapshot patch: the commit's objects are incomplete")
		return nil
	}
	var history []string
	switch s.filter {
	case "tree:0":
		history = []string{"rev-list", target, "^" + base}
	case "blob:none":
		history = []string{"rev-list", "--objects", "--filter=blob:none", "--missing=allow-any", target, "^" + base}
	default:
		history = []string{"rev-list", "--objects", target, "^" + base}
	}
	commits, err := s.git(ctx, s.checkoutPath, history...)
	if err != nil {
		return err
	}
	trees, err := s.git(ctx, s.checkoutPath, "rev-list", "--objects", "--missing=allow-any", target+"^{tree}", "^"+base+"^{tree}")
	if err != nil {
		return err
	}

	dir := filepath.Join(scratch, "patch")
	if err := os.Mkdir(dir, 0o777); err != nil {
		return err
	}
	pack, err := s.shell.CloneWithStdin(strings.NewReader(commits+"\n"+trees+"\n")).Command("git", s.gitArgs(s.checkoutPath, "pack-objects", "-q", filepath.Join(dir, "pack"))...).
		RunAndCaptureStdout(ctx, shell.ShowStderr(false), shell.WithExtraEnv(gitSnapshotOfflineEnv()))
	if err != nil {
		return err
	}
	if err := writeGitSnapshotBundle(filepath.Join(dir, gitSnapshotBundleFile), filepath.Join(dir, "pack-"+pack+".pack"), s.filter, base, target); err != nil {
		return err
	}
	for _, name := range []string{"pack-" + pack + ".pack", "pack-" + pack + ".idx"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}

	created, err := s.saveCache(ctx, scratch, s.patchCache(base, target))
	if err == nil && created {
		s.shell.Commentf("Saved Git snapshot patch to %s", target)
	}
	return err
}

func writeGitSnapshotBundle(path, pack, filter, base, target string) (retErr error) {
	in, err := os.Open(pack)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // Read-only.
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, out.Close()) }()
	header := "# v3 git bundle\n@object-format=sha1\n"
	if filter != "" {
		header += "@filter=" + filter + "\n"
	}
	if _, err := fmt.Fprintf(out, "%s-%s snapshot\n%s refs/buildkite-snapshot/patch\n\n", header, base, target); err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return err
}

// checkoutReady reports whether target can be checked out without the network:
// every commit back to base and target's whole tree are local. A full clone
// has no promisor remote to fetch from later, so it also needs every object
// back to base.
func (s *gitSnapshot) checkoutReady(ctx context.Context, repo, base, target string) bool {
	history := []string{"rev-list", "--missing=print", target, "^" + base}
	if s.filter == "" {
		history = []string{"rev-list", "--objects", "--no-object-names", "--missing=print", target, "^" + base}
	}
	commits, err := s.git(ctx, repo, history...)
	if err != nil {
		return false
	}
	objects, err := s.git(ctx, repo, "rev-list", "--objects", "--no-object-names", "--missing=print", target+"^{tree}")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(commits+"\n"+objects, "\n") {
		if strings.HasPrefix(line, "?") {
			return false
		}
	}
	return true
}

// configureOrigin replaces repo's config with a clone of the job's repository,
// partial when the snapshot is. Restored snapshots never keep their own config.
func (s *gitSnapshot) configureOrigin(ctx context.Context, repo string) error {
	if err := os.Remove(filepath.Join(repo, ".git", "config")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	config := [][2]string{
		{"core.repositoryformatversion", "0"},
		{"core.bare", "false"},
		{"remote.origin.url", s.repository},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"fetch.recurseSubmodules", "false"},
		{"gc.auto", "0"},
		{"checkout.workers", gitSnapshotWorkers},
		{"checkout.thresholdForParallelism", "1"},
	}
	if s.filter != "" {
		config = append(config, [2]string{"remote.origin.promisor", "true"}, [2]string{"remote.origin.partialclonefilter", s.filter})
	}
	for _, kv := range config {
		if _, err := s.git(ctx, repo, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// snapshotCache is the snapshot's cache entry. Its key ends with the current
// period, and the repository part limits fallback, so a snapshot from an
// earlier period restores but never one from another repository or kind.
func (s *gitSnapshot) snapshotCache() configuration.Cache {
	return configuration.Cache{
		Name: "git_snapshot",
		CacheKey: []configuration.KeyPart{
			gitSnapshotKeyPart(gitSnapshotKeyPrefix),
			{Source: configuration.SourceLiteral, Arg: s.repositoryKey(), FallbackLimit: true},
			gitSnapshotKeyPart(strconv.FormatInt(s.now/gitSnapshotMaxAge, 10)),
		},
		TargetPaths: []string{".git"},
	}
}

// patchCache is the cache entry for the patch from snapshot commit base to
// target. Its key is exact: a fallback could only return objects for another
// commit.
func (s *gitSnapshot) patchCache(base, target string) configuration.Cache {
	return configuration.Cache{
		Name: "git_snapshot_patch",
		CacheKey: []configuration.KeyPart{
			gitSnapshotKeyPart(gitSnapshotKeyPrefix),
			gitSnapshotKeyPart("patch"),
			gitSnapshotKeyPart(s.repositoryKey()),
			gitSnapshotKeyPart(base),
			gitSnapshotKeyPart(target),
		},
		TargetPaths: []string{"patch"},
	}
}

// repositoryKey identifies the repository and clone kind, so full, blobless
// and treeless snapshots never mix.
func (s *gitSnapshot) repositoryKey() string {
	sum := sha256.Sum256([]byte(s.repository + "\n" + s.kind()))
	return hex.EncodeToString(sum[:])
}

func gitSnapshotKeyPart(value string) configuration.KeyPart {
	return configuration.KeyPart{Source: configuration.SourceLiteral, Arg: value}
}

// restoreCache restores entry into dir, logs which key it restored, and
// reports whether it restored one. A miss leaves the target absent.
func (s *gitSnapshot) restoreCache(ctx context.Context, dir string, entry configuration.Cache) (bool, error) {
	cfg := s.cacheConfig
	cfg.Dir = dir
	results, err := cache.Restore(ctx, s.cacheAPI, cfg, []configuration.Cache{entry})
	if err != nil {
		return false, err
	}
	result := results[0]
	switch {
	case result.FallbackUsed && result.CacheRestored:
		s.shell.Commentf("Cache %s restored from fallback key %s", entry.Name, result.Key)
	case result.CacheRestored:
		s.shell.Commentf("Cache %s restored from key %s", entry.Name, result.Key)
	case result.NotRestoredReason != "":
		s.shell.Commentf("Cache %s: %s", entry.Name, result.NotRestoredReason)
	}
	return result.CacheRestored, nil
}

// saveCache saves entry from dir unless its key already has an entry, and
// reports whether it created one.
func (s *gitSnapshot) saveCache(ctx context.Context, dir string, entry configuration.Cache) (bool, error) {
	cfg := s.cacheConfig
	cfg.Dir = dir
	results, err := cache.Save(ctx, s.cacheAPI, cfg, []configuration.Cache{entry})
	if err != nil {
		return false, err
	}
	return results[0].CacheEntryCreated, nil
}

// git runs Git in dir without hooks, maintenance, submodule recursion or the
// network, and returns its trimmed stdout. A missing object fails instead of
// being lazily fetched, and stderr is hidden because failures there mean a miss.
func (s *gitSnapshot) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := s.shell.Command("git", s.gitArgs(dir, args...)...).
		RunAndCaptureStdout(ctx, shell.ShowStderr(false), shell.WithExtraEnv(gitSnapshotOfflineEnv()))
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

func (s *gitSnapshot) gitArgs(dir string, args ...string) []string {
	return append([]string{
		"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0", "-c", "fetch.recurseSubmodules=false",
		"-c", "advice.defaultBranchName=false", "-C", dir,
	}, args...)
}

// gitSnapshotOfflineEnv disables lazy fetches. The empty protocol allowlist
// covers Git without GIT_NO_LAZY_FETCH (before 2.43.4 and 2.45.1).
func gitSnapshotOfflineEnv() *env.Environment {
	return env.FromMap(map[string]string{"GIT_NO_LAZY_FETCH": "1", "GIT_ALLOW_PROTOCOL": ""})
}

func redactGitSnapshotError(err error) string {
	return redact.URLCredentialsInText(err.Error())
}
