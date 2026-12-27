package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/bintest/v3"
)

// fakeGitSnapshotCache is an in-memory Buildkite Cache registry served over
// HTTP, with archives in a local file store. Saves are write-once, and a
// restore that misses falls back to the newest entry with the same target
// paths and mandatory key parts, as the backend does. Git is never mocked.
type fakeGitSnapshotCache struct {
	server                *httptest.Server
	storage               string
	failRestore, failSave bool
	restoreDelay          time.Duration

	mu      sync.Mutex
	entries map[string]fakeCacheEntry
	pending map[string]api.CacheEntryRetrieveResp
	saves   int
	ops     []string
}

type fakeCacheEntry struct {
	resp api.CacheEntryRetrieveResp
	seq  int // save order, so fallback picks the newest
}

func newFakeGitSnapshotCache(t *testing.T) *fakeGitSnapshotCache {
	t.Helper()
	f := &fakeGitSnapshotCache{
		storage: t.TempDir(),
		entries: map[string]fakeCacheEntry{},
		pending: map[string]api.CacheEntryRetrieveResp{},
	}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f
}

// env points a job at the fake registry and store.
func (f *fakeGitSnapshotCache) env() []string {
	return []string{
		"BUILDKITE_AGENT_ENDPOINT=" + f.server.URL,
		"BUILDKITE_AGENT_CACHE_REGISTRY=test",
		"BUILDKITE_AGENT_CACHE_STORE_URL=file://" + f.storage,
	}
}

func fakeCacheAddr(targetPaths []string, key []api.CacheKeyPart) string {
	values := make([]string, len(key))
	for i, part := range key {
		values[i] = part.Value
	}
	return strings.Join(targetPaths, "\x00") + "#" + strings.Join(values, "#")
}

// kind names an operation's entry by its target path.
func fakeCacheKind(targetPaths []string) string {
	if slices.Equal(targetPaths, []string{".git"}) {
		return "snapshot"
	}
	return "patch"
}

func (f *fakeGitSnapshotCache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	notFound := func() {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Cache entry not found"}`)
	}
	// 400 is not retried, so a failure costs one request.
	fail := func() {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"fake cache failure"}`)
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /cache_registries/test":
		reply(api.CacheRegistryResp{Store: "local_file"})

	case "POST /cache_registries/test/retrieve":
		var req api.CacheEntryRetrieveReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.restoreDelay > 0 {
			select {
			case <-time.After(f.restoreDelay):
			case <-r.Context().Done():
			}
			fail()
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ops = append(f.ops, "restore "+fakeCacheKind(req.TargetPaths))
		if f.failRestore {
			fail()
			return
		}
		if entry, ok := f.entries[fakeCacheAddr(req.TargetPaths, req.CacheKey)]; ok {
			reply(entry.resp)
			return
		}
		var best *fakeCacheEntry
		for _, entry := range f.entries {
			if f.fallbackMatches(req, entry.resp) && (best == nil || entry.seq > best.seq) {
				best = &entry
			}
		}
		if best == nil {
			notFound()
			return
		}
		resp := best.resp
		resp.Fallback = true
		reply(resp)

	case "POST /cache_registries/test/peek":
		var req api.CacheEntryPeekReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ops = append(f.ops, "save "+fakeCacheKind(req.TargetPaths))
		if f.failSave {
			fail()
			return
		}
		entry, ok := f.entries[fakeCacheAddr(req.TargetPaths, req.CacheKey)]
		if !ok {
			notFound()
			return
		}
		reply(api.CacheEntryPeekResp{Blobs: entry.resp.Blobs})

	case "PUT /cache_registries/test/store":
		var req api.CacheEntryCreateReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		id := fmt.Sprintf("upload-%d", len(f.pending)+1)
		f.pending[id] = api.CacheEntryRetrieveResp{TargetPaths: req.TargetPaths, CacheKey: req.CacheKey, Blobs: req.Blobs, Store: "local_file"}
		reply(api.CacheEntryCreateResp{UploadID: id})

	case "PUT /cache_registries/test/commit":
		var req api.CacheEntryCommitReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		entry := f.pending[req.UploadID]
		addr := fakeCacheAddr(entry.TargetPaths, entry.CacheKey)
		if _, exists := f.entries[addr]; !exists { // Write-once: the existing entry wins.
			f.saves++
			f.entries[addr] = fakeCacheEntry{resp: entry, seq: f.saves}
		}
		reply(api.CacheEntryCommitResp{})

	case "POST /cache_registries/test/confirm":
		reply(api.CacheEntryConfirmResp{})

	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// fallbackMatches reports whether entry shares req's target paths and
// mandatory key parts.
func (f *fakeGitSnapshotCache) fallbackMatches(req api.CacheEntryRetrieveReq, entry api.CacheEntryRetrieveResp) bool {
	if !slices.Equal(req.TargetPaths, entry.TargetPaths) || len(req.CacheKey) != len(entry.CacheKey) {
		return false
	}
	for i, part := range req.CacheKey {
		if part.Mandatory && part.Value != entry.CacheKey[i].Value {
			return false
		}
	}
	return true
}

// takeOps returns and clears the cache operations recorded so far.
func (f *fakeGitSnapshotCache) takeOps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ops := f.ops
	f.ops = nil
	return ops
}

// snapshotKeys returns the key of every saved snapshot.
func (f *fakeGitSnapshotCache) snapshotKeys() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys [][]string
	for _, entry := range f.entries {
		if fakeCacheKind(entry.resp.TargetPaths) == "snapshot" {
			key := make([]string, len(entry.resp.CacheKey))
			for i, part := range entry.resp.CacheKey {
				key[i] = part.Value
			}
			keys = append(keys, key)
		}
	}
	return keys
}

// restoreSnapshot restores the snapshot saved under exactly key into dir/.git.
func (f *fakeGitSnapshotCache) restoreSnapshot(t *testing.T, key []string, dir string) {
	t.Helper()
	results, err := cache.Restore(t.Context(), f.client(), f.config(dir), []configuration.Cache{fakeSnapshotCache(key)})
	if err != nil || !results[0].CacheHit {
		t.Fatalf("restoring snapshot %q: %+v, %v; want a hit", key, results, err)
	}
}

// saveSnapshot saves dir/.git as the snapshot under key.
func (f *fakeGitSnapshotCache) saveSnapshot(t *testing.T, key []string, dir string) {
	t.Helper()
	results, err := cache.Save(t.Context(), f.client(), f.config(dir), []configuration.Cache{fakeSnapshotCache(key)})
	if err != nil || !results[0].CacheEntryCreated {
		t.Fatalf("saving snapshot %q: %+v, %v; want a new entry", key, results, err)
	}
}

// removeSnapshot deletes the snapshot saved under key.
func (f *fakeGitSnapshotCache) removeSnapshot(key []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := make([]api.CacheKeyPart, len(key))
	for i, value := range key {
		parts[i] = api.CacheKeyPart{Value: value}
	}
	delete(f.entries, fakeCacheAddr([]string{".git"}, parts))
}

func (f *fakeGitSnapshotCache) client() *api.Client {
	return api.NewClient(logger.Discard, api.Config{Endpoint: f.server.URL, Token: "token"})
}

func (f *fakeGitSnapshotCache) config(dir string) cache.Config {
	return cache.Config{Registry: "test", BucketURL: "file://" + f.storage, Dir: dir}
}

func fakeSnapshotCache(key []string) configuration.Cache {
	parts := make([]configuration.KeyPart, len(key))
	for i, value := range key {
		parts[i] = configuration.KeyPart{Source: configuration.SourceLiteral, Arg: value}
	}
	return configuration.Cache{Name: "git_snapshot", CacheKey: parts, TargetPaths: []string{".git"}}
}

// runGitSnapshotJob runs one job with Git snapshots and Git mirrors both
// configured, checks it checked out commit, and checks the mirror went unused.
func runGitSnapshotJob(t *testing.T, cache *fakeGitSnapshotCache, repoURL, commit string, env ...string) *ExecutorTester {
	t.Helper()
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	t.Cleanup(tester.Close)
	if err := tester.EnableGitMirrors(); err != nil {
		t.Fatalf("EnableGitMirrors() error = %v", err)
	}
	// Another job's mirror, which must survive untouched.
	otherMirror := filepath.Join(tester.GitMirrorsDir, "other-job-mirror")
	if err := os.MkdirAll(otherMirror, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherMirror, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", bintest.MatchAny()).Optionally().AndExitWith(0)

	tester.RunAndCheck(t, slices.Concat(cache.env(), []string{
		"BUILDKITE_GIT_SNAPSHOTS=true",
		"BUILDKITE_REPO=" + repoURL,
		"BUILDKITE_COMMIT=" + commit,
		"BUILDKITE_GIT_COMMIT_VERIFICATION=off",
	}, env)...)

	checkout := tester.CheckoutDir()
	if got := gitOutput(t, checkout, "rev-parse", "HEAD"); got != commit {
		t.Errorf("checked out %q, want %q\n%s", got, commit, tester.Output)
	}
	if got := gitOutput(t, checkout, "status", "--porcelain"); got != "" {
		t.Errorf("git status --porcelain = %q, want a clean worktree", got)
	}
	// Skipped and abandoned restores leave an ordinary clone.
	// Restored snapshots and clones alike follow the job's clone flags.
	// A sparse checkout without a filter in the clone flags clones blobless.
	want := ""
	if slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=") }) {
		want = "blob:none"
	}
	for _, filter := range []string{"tree:0", "blob:none"} {
		if slices.ContainsFunc(env, func(v string) bool { return strings.Contains(v, "--filter="+filter) }) {
			want = filter
		}
	}
	if got, _ := (&gitRepository{Path: checkout}).Execute("config", "--default=", "--get", "remote.origin.partialclonefilter"); strings.TrimSpace(got) != want {
		t.Errorf("remote.origin.partialclonefilter = %q, want %q", strings.TrimSpace(got), want)
	}
	if entries, _ := os.ReadDir(tester.GitMirrorsDir); len(entries) != 1 || entries[0].Name() != "other-job-mirror" {
		t.Errorf("Git mirrors dir has %v, want only the untouched existing mirror", entries)
	}
	if got, err := os.ReadFile(filepath.Join(otherMirror, "HEAD")); err != nil || string(got) != "ref: refs/heads/main\n" {
		t.Errorf("existing mirror HEAD = %q (%v), want it unchanged", got, err)
	}
	return tester
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	repo := &gitRepository{Path: dir}
	out, err := repo.Execute(args...)
	if err != nil {
		t.Fatalf("git %v error = %v: %s", args, err, out)
	}
	return strings.TrimSpace(out)
}

// unreachable makes the source repository unreachable for the duration of fn,
// so a job passes only if it never fetches.
func unreachable(t *testing.T, repo *gitRepository, fn func()) {
	t.Helper()
	away := repo.Path + ".away"
	if err := os.Rename(repo.Path, away); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(away, repo.Path); err != nil {
			t.Fatal(err)
		}
	}()
	fn()
}

func TestGitSnapshots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()
	for name, flags := range map[string]string{
		"full":     "BUILDKITE_GIT_CLONE_FLAGS=-v",
		"blobless": "BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none",
		"treeless": "BUILDKITE_GIT_CLONE_FLAGS=-v --filter=tree:0",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testGitSnapshots(t, flags)
		})
	}
}

// testGitSnapshots runs a sequence of jobs on one repository and cache with
// the given clone flags setting.
func testGitSnapshots(t *testing.T, flags string) {
	t.Helper()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	if err := repo.ExecuteAll([][]string{
		{"config", "uploadpack.allowFilter", "true"},
		{"config", "uploadpack.allowAnySHA1InWant", "true"},
	}); err != nil {
		t.Fatal(err)
	}
	repoURL := "file://" + repo.Path
	first := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)

	// On a cold cache the default checkout clones with the job's clone flags,
	// and the job saves that clone. With no snapshot there is no patch.
	// The job's own cache name filter doesn't apply to snapshots.
	cold := runGitSnapshotJob(t, cache, repoURL, first, flags, "BUILDKITE_CACHE_NAMES=node")
	if cloneFlags := strings.TrimPrefix(flags, "BUILDKITE_GIT_CLONE_FLAGS="); !strings.Contains(cold.Output, "git clone "+cloneFlags+" -- "+repoURL+" .") {
		t.Errorf("cold job did not clone with the job's flags %q:\n%s", cloneFlags, cold.Output)
	}
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("cold cache operations = %q, want %q", got, want)
	}

	// The same commit checks out from the snapshot alone and saves nothing.
	local := "BUILDKITE_AGENT_CACHE_LOCAL_DIR=" + t.TempDir()
	unreachable(t, repo, func() {
		tester := runGitSnapshotJob(t, cache, repoURL, first, flags, local)
		if !strings.Contains(tester.Output, "skipping its fetch") {
			t.Errorf("output does not report skipping the fetch:\n%s", tester.Output)
		}
	})
	if got, want := cache.takeOps(), []string{"restore snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("snapshot hit operations = %q, want %q", got, want)
	}

	// A fresh checkout on the warm volume needs neither the blob store nor Git origin.
	storage := cache.storage
	cache.storage = t.TempDir()
	unreachable(t, repo, func() {
		runGitSnapshotJob(t, cache, repoURL, first, flags, local)
	})
	cache.storage = storage
	if got, want := cache.takeOps(), []string{"restore snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("local cache hit operations = %q, want %q", got, want)
	}

	// A new commit misses its patch, fetches, and saves only the patch: the
	// snapshot is less than a day old. An intermediate commit's file, deleted
	// again, is in history but not in the build's tree.
	for _, step := range []struct{ file, contents, message string }{
		{"intermediate.txt", "intermediate commit\n", "Intermediate commit"},
		{"snapshot.txt", "new commit\n", "Second commit"},
	} {
		if err := os.WriteFile(filepath.Join(repo.Path, step.file), []byte(step.contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := repo.Add(step.file); err != nil {
			t.Fatal(err)
		}
		if err := repo.Commit("%s", step.message); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.Execute("rm", "-q", "intermediate.txt"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("Remove intermediate file"); err != nil {
		t.Fatal(err)
	}
	second := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	runGitSnapshotJob(t, cache, repoURL, second, flags)
	if got, want := cache.takeOps(), []string{"restore snapshot", "restore patch", "save patch"}; !slices.Equal(got, want) {
		t.Fatalf("patch miss operations = %q, want %q", got, want)
	}

	// Later jobs on that commit apply the patch and never fetch. A full
	// snapshot has no promisor remote, so the patch must carry every object
	// back to the snapshot, including the intermediate commit's.
	unreachable(t, repo, func() {
		tester := runGitSnapshotJob(t, cache, repoURL, second, flags)
		if out, err := (&gitRepository{Path: tester.CheckoutDir()}).Execute("fsck", "--connectivity-only", "--no-dangling"); err != nil {
			t.Errorf("git fsck after a patch hit: %v\n%s", err, out)
		}
	})
	if got, want := cache.takeOps(), []string{"restore snapshot", "restore patch"}; !slices.Equal(got, want) {
		t.Fatalf("patch hit operations = %q, want %q", got, want)
	}

	// A branch-name build checks out the branch's new tip, not the branch as
	// it was when the snapshot was saved.
	if err := os.WriteFile(filepath.Join(repo.Path, "snapshot.txt"), []byte("third commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repo.Add("snapshot.txt"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("Third commit"); err != nil {
		t.Fatal(err)
	}
	third := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	runGitSnapshotJob(t, cache, repoURL, third, flags, "BUILDKITE_COMMIT=main")
	cache.takeOps()

	// A snapshot from two days ago restores by fallback, applies its existing
	// patch, and is refreshed under today's key from the job's checkout.
	keys := cache.snapshotKeys()
	if len(keys) != 1 {
		t.Fatalf("snapshot keys = %q, want one", keys)
	}
	today := keys[0]
	period, _ := strconv.ParseInt(today[len(today)-1], 10, 64)
	old := append(slices.Clone(today[:len(today)-1]), strconv.FormatInt(period-2, 10))
	aged := t.TempDir()
	cache.restoreSnapshot(t, today, aged)
	created := strconv.FormatInt(time.Now().Add(-48*time.Hour).Unix(), 10)
	if err := os.WriteFile(filepath.Join(aged, ".git", "git-snapshot-created-at"), []byte(created+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.saveSnapshot(t, old, aged)
	cache.removeSnapshot(today)
	cache.takeOps()
	stale := runGitSnapshotJob(t, cache, repoURL, second, flags)
	if got, want := cache.takeOps(), []string{"restore snapshot", "restore patch", "save snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("stale snapshot operations = %q, want %q", got, want)
	}
	if want := "Cache git_snapshot restored from fallback key " + strings.Join(old, "-"); !strings.Contains(stale.Output, want) {
		t.Errorf("output does not report the fallback restore %q:\n%s", want, stale.Output)
	}
	refreshed := t.TempDir()
	cache.restoreSnapshot(t, today, refreshed)
	if got := gitOutput(t, filepath.Join(refreshed, ".git"), "--git-dir", ".", "rev-parse", "refs/heads/buildkite-snapshot"); got != second {
		t.Errorf("refreshed snapshot is at %q, want the checked-out commit %q", got, second)
	}
}

// A stalled restore gives up at the checkout timeout and leaves the job to the
// agent's ordinary checkout.
func TestGitSnapshotsRestoreHonorsCheckoutTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	cache.restoreDelay = time.Minute

	started := time.Now()
	tester := runGitSnapshotJob(t, cache, "file://"+repo.Path, commit, "BUILDKITE_GIT_CHECKOUT_TIMEOUT=2")
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Errorf("job took %s, want the restore cut off at the 2s checkout timeout", elapsed)
	}
	if !strings.Contains(tester.Output, "Couldn't restore a Git snapshot") {
		t.Errorf("output does not warn about the abandoned restore:\n%s", tester.Output)
	}
}

// A job that skips the snapshot still ignores the Git mirror.
func TestGitSnapshotsSkippedJobIgnoresGitMirror(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)

	for _, test := range []struct{ env, reason string }{
		{"BUILDKITE_CLEAN_CHECKOUT=true", "a clean checkout was requested"},
		{"BUILDKITE_GIT_CLONE_FLAGS=-v --depth=1", "the Git clone flags ask for a shallow clone"},
		{"BUILDKITE_GIT_CLONE_FLAGS=-v -c core.autocrlf=true", "the Git clone flags set Git config"},
	} {
		tester := runGitSnapshotJob(t, cache, "file://"+repo.Path, commit, test.env)
		if got := cache.takeOps(); len(got) != 0 {
			t.Errorf("%s: cache operations = %q, want none for a skipped snapshot", test.env, got)
		}
		if !strings.Contains(tester.Output, "Skipping Git snapshot: "+test.reason) {
			t.Errorf("%s: output does not report the skip:\n%s", test.env, tester.Output)
		}
	}
}

// A checkout an earlier job cloned against the Git mirror is replaced, so the
// snapshot job no longer reads the mirror's objects.
func TestGitSnapshotsReplaceMirrorBackedCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	t.Cleanup(tester.Close)
	if err := tester.EnableGitMirrors(); err != nil {
		t.Fatalf("EnableGitMirrors() error = %v", err)
	}
	if _, err := tester.Repo.Execute("config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	commit := gitOutput(t, tester.Repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", bintest.MatchAny()).Min(0).Max(bintest.InfiniteTimes).AndExitWith(0)

	env := []string{"BUILDKITE_COMMIT=" + commit, "BUILDKITE_GIT_COMMIT_VERIFICATION=off"}
	tester.RunAndCheck(t, env...)
	alternates := filepath.Join(tester.CheckoutDir(), ".git", "objects", "info", "alternates")
	if _, err := os.Stat(alternates); err != nil {
		t.Fatalf("mirrored job left no alternates file (%v); the test needs a reference clone", err)
	}
	mirrors, _ := os.ReadDir(tester.GitMirrorsDir)

	tester.RunAndCheck(t, slices.Concat(env, cache.env(), []string{"BUILDKITE_GIT_SNAPSHOTS=true"})...)
	if _, err := os.Stat(alternates); !os.IsNotExist(err) {
		t.Errorf("checkout still has %s (%v), want it independent of the mirror", alternates, err)
	}
	if got := gitOutput(t, tester.CheckoutDir(), "rev-parse", "HEAD"); got != commit {
		t.Errorf("checked out %q, want %q", got, commit)
	}
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Errorf("cache operations = %q, want %q", got, want)
	}
	if after, _ := os.ReadDir(tester.GitMirrorsDir); len(after) != len(mirrors) {
		t.Errorf("Git mirrors dir went from %v to %v, want it untouched", mirrors, after)
	}
}

// Full and treeless snapshots of one repository are separate cache entries.
func TestGitSnapshotsFiltersDoNotMix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	if _, err := repo.Execute("config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	repoURL := "file://" + repo.Path
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)

	runGitSnapshotJob(t, cache, repoURL, commit)
	cache.takeOps()
	runGitSnapshotJob(t, cache, repoURL, commit, "BUILDKITE_GIT_CLONE_FLAGS=--filter=tree:0")
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Errorf("treeless job after a full snapshot: cache operations = %q, want a miss %q", got, want)
	}
	if keys := cache.snapshotKeys(); len(keys) != 2 {
		t.Errorf("snapshot keys = %q, want one per kind", keys)
	}
}

// A sparse checkout without a filter in the clone flags clones blobless, so it
// uses and seeds the blobless snapshot, not the full one.
func TestGitSnapshotsSparseCheckoutIsBlobless(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	if _, err := repo.Execute("config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	repoURL := "file://" + repo.Path
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	sparse := "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/"

	runGitSnapshotJob(t, cache, repoURL, commit)
	cache.takeOps()
	runGitSnapshotJob(t, cache, repoURL, commit, sparse)
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Errorf("sparse job after a full snapshot: cache operations = %q, want a miss and save %q", got, want)
	}
	if keys := cache.snapshotKeys(); len(keys) != 2 {
		t.Errorf("snapshot keys = %q, want full and blobless", keys)
	}
	unreachable(t, repo, func() {
		runGitSnapshotJob(t, cache, repoURL, commit, sparse)
	})
	if got, want := cache.takeOps(), []string{"restore snapshot"}; !slices.Equal(got, want) {
		t.Errorf("second sparse job: cache operations = %q, want a hit %q", got, want)
	}
}

// Snapshots replace the backend's remote Git mirror and the Git accelerator
// too: the job restores and saves its snapshot and never contacts either.
func TestGitSnapshotsIgnoreRemoteMirrorAndAccelerator(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	repoURL := "file://" + repo.Path
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	mirrors := []string{
		"BUILDKITE_GIT_REMOTE_MIRROR_URL=https://remote-mirror.invalid/repo.git",
		"BUILDKITE_GIT_ACCELERATOR_URL=https://accelerator.invalid",
		"BUILDKITE_GIT_ACCELERATOR_HOSTS=github.com",
		"BUILDKITE_AGENT_EXPERIMENT=git-accelerator-mirror",
	}

	for _, want := range [][]string{{"restore snapshot", "save snapshot"}, {"restore snapshot"}} {
		tester := runGitSnapshotJob(t, cache, repoURL, commit, mirrors...)
		if got := cache.takeOps(); !slices.Equal(got, want) {
			t.Errorf("cache operations = %q, want %q", got, want)
		}
		if !strings.Contains(tester.Output, "not using the remote Git mirror or Git accelerator") {
			t.Errorf("output does not report ignoring the remote mirror and accelerator:\n%s", tester.Output)
		}
		// Only the environment dump may name them.
		for line := range strings.SplitSeq(tester.Output, "\n") {
			if strings.Contains(line, ".invalid") && !strings.Contains(line, "BUILDKITE_") {
				t.Errorf("job used a remote mirror or accelerator: %s", line)
			}
		}
		if got := gitOutput(t, tester.CheckoutDir(), "config", "remote.origin.url"); got != repoURL {
			t.Errorf("remote.origin.url = %q, want %q", got, repoURL)
		}
	}
}

// Cache failures leave the job to the agent's ordinary checkout.
func TestGitSnapshotsCacheErrorsDoNotFailCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	if _, err := repo.Execute("config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	commit := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	cache.failRestore, cache.failSave = true, true

	tester := runGitSnapshotJob(t, cache, "file://"+repo.Path, commit)
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("cache operations = %q, want %q", got, want)
	}
	if !strings.Contains(tester.Output, "Couldn't save the Git snapshot") {
		t.Errorf("output does not warn about the failed save:\n%s", tester.Output)
	}
}

// A restored snapshot keeps its tags, but a fetch with --tags and no --force
// refuses to move one. A tag that moved upstream since the snapshot was saved
// must not fail the checkout of a job that fetches with --tags, and a job
// that skips its fetch keeps the snapshot's tags.
func TestGitSnapshotsMovedTag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git snapshots are only enabled on Linux hosted agents")
	}
	t.Parallel()

	repo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	t.Cleanup(repo.Close)
	if _, err := repo.Execute("config", "uploadpack.allowAnySHA1InWant", "true"); err != nil {
		t.Fatal(err)
	}
	if err := repo.ExecuteAll([][]string{{"tag", "v0"}, {"tag", "v1"}}); err != nil {
		t.Fatal(err)
	}
	repoURL := "file://" + repo.Path
	first := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	cache := newFakeGitSnapshotCache(t)
	flags := "BUILDKITE_GIT_FETCH_FLAGS=-v --prune --tags"

	runGitSnapshotJob(t, cache, repoURL, first, flags)
	if got, want := cache.takeOps(), []string{"restore snapshot", "save snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("cold cache operations = %q, want %q", got, want)
	}

	// The same commit is in the snapshot, so the job skips its fetch, and the
	// snapshot's tags are all the tags it gets.
	unreachable(t, repo, func() {
		tester := runGitSnapshotJob(t, cache, repoURL, first, flags)
		if got, want := gitOutput(t, tester.CheckoutDir(), "tag", "-l"), "v0\nv1"; got != want {
			t.Errorf("tags in a checkout that skipped its fetch = %q, want %q", got, want)
		}
	})
	if got, want := cache.takeOps(), []string{"restore snapshot"}; !slices.Equal(got, want) {
		t.Fatalf("snapshot hit operations = %q, want %q", got, want)
	}

	if err := os.WriteFile(filepath.Join(repo.Path, "snapshot.txt"), []byte("new commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repo.Add("snapshot.txt"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Commit("Second commit"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Execute("tag", "-f", "v1"); err != nil {
		t.Fatal(err)
	}
	second := gitOutput(t, repo.Path, "rev-parse", "HEAD")

	tester := runGitSnapshotJob(t, cache, repoURL, second, flags)
	if got, want := cache.takeOps(), []string{"restore snapshot", "restore patch", "save patch"}; !slices.Equal(got, want) {
		t.Errorf("restored job cache operations = %q, want %q", got, want)
	}
	if got := gitOutput(t, tester.CheckoutDir(), "rev-parse", "v1^{commit}"); got != second {
		t.Errorf("v1 in the checkout is at %q, want the moved tag's commit %q", got, second)
	}
	if got := gitOutput(t, tester.CheckoutDir(), "rev-parse", "v0^{commit}"); got != first {
		t.Errorf("v0 in the checkout is at %q, want %q", got, first)
	}

	// Without --tags the job never fetches tags (here it applies the patch
	// and doesn't fetch at all), so it keeps the snapshot's tags.
	unreachable(t, repo, func() {
		tester := runGitSnapshotJob(t, cache, repoURL, second)
		if got := gitOutput(t, tester.CheckoutDir(), "rev-parse", "v0^{commit}"); got != first {
			t.Errorf("v0 in a checkout without --tags is at %q, want the snapshot's %q", got, first)
		}
	})
	if got, want := cache.takeOps(), []string{"restore snapshot", "restore patch"}; !slices.Equal(got, want) {
		t.Errorf("patch hit operations = %q, want %q", got, want)
	}
}
