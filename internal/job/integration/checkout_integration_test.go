package integration

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/bintest/v3"
)

// Example commit info:
//
// commit 65e2f46931cf9fe1ba9e445d92d213cfa3be5312
// abbrev-commit 65e2f46931
// Author:     Example Human <legit@example.com>
//
//	hello world
var commitPattern = bintest.MatchPattern(`(?ms)\Acommit [0-9a-f]+\nabbrev-commit [0-9a-f]+\n.*^Author:`)

// allowGitCheckoutWorkersProbe lets bintest git mocks pass through the
// checkout.workers config probe regardless of GOMAXPROCS or retry count.
func allowGitCheckoutWorkersProbe(git *bintest.Mock, realGit string) {
	for _, args := range [][]any{
		{"config", "--get", "checkout.workers"},
		{"config", "--get-regexp", `^(checkout\.workers$|includeif\.)`},
	} {
		ex := git.Expect(args...).AtLeastOnce().Optionally()
		if realGit != "" {
			ex.AndPassthroughToLocalCommand(realGit)
		}
	}
}

// We expect this arg multiple times, just define it once.
const gitShowFormatArg = "--format=commit %H%nabbrev-commit %h%nAuthor: %an <%ae>%n%n%w(0,4,4)%B"

func skipIfGitSparseCheckoutUnsupported(t *testing.T) {
	t.Helper()
	skipIfGitOlderThan(t, 27, "git sparse-checkout set")
}

// skipIfGitSparseCheckoutNoConeUnsupported skips tests that need non-cone mode:
// `sparse-checkout set` only learned --no-cone in git 2.35.
func skipIfGitSparseCheckoutNoConeUnsupported(t *testing.T) {
	t.Helper()
	skipIfGitOlderThan(t, 35, "git sparse-checkout set --no-cone")
}

func skipIfGitOlderThan(t *testing.T, minMinor int, what string) {
	t.Helper()

	out, err := exec.Command("git", "--version").Output()
	if err != nil {
		t.Skipf("git --version failed: %v", err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(string(out), "git version %d.%d", &major, &minor); err != nil {
		t.Skipf("couldn't parse git version from %q: %v", strings.TrimSpace(string(out)), err)
	}
	if major < 2 || (major == 2 && minor < minMinor) {
		t.Skipf("%s requires git >= 2.%d, got %s", what, minMinor, strings.TrimSpace(string(out)))
	}
}

// envVars is an ordered set of "NAME=value" job env entries, for tests that run
// several builds and change one variable at a time. Setting by name keeps those
// tests from depending on the position of an entry in the slice.
type envVars struct {
	entries []string
}

func newEnvVars(entries ...string) *envVars {
	return &envVars{entries: entries}
}

func (e *envVars) set(name, value string) {
	entry := name + "=" + value
	for i, existing := range e.entries {
		if strings.HasPrefix(existing, name+"=") {
			e.entries[i] = entry
			return
		}
	}
	e.entries = append(e.entries, entry)
}

func (e *envVars) slice() []string { return slices.Clone(e.entries) }

func addSparseCheckoutFixture(t *testing.T, repo *gitRepository) {
	t.Helper()

	files := map[string]string{
		".buildkite/pipeline.yml": "steps:\n  - command: true\n",
		"src/main.txt":            "hello from src\n",
		"docs/readme.md":          "hello from docs\n",
	}
	for name, contents := range files {
		path := filepath.Join(repo.Path, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q) error = %v, want nil", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) error = %v, want nil", path, err)
		}
		if err := repo.Add(name); err != nil {
			t.Fatalf("repo.Add(%q) error = %v, want nil", name, err)
		}
	}
	if err := repo.Commit("Add sparse checkout fixture"); err != nil {
		t.Fatalf("repo.Commit(Add sparse checkout fixture) error = %v, want nil", err)
	}
}

func requireCheckoutPath(t *testing.T, checkoutDir, name string, exists bool) {
	t.Helper()

	path := filepath.Join(checkoutDir, filepath.FromSlash(name))
	_, err := os.Stat(path)
	switch {
	case exists && err != nil:
		t.Fatalf("os.Stat(%q) error = %v, want nil", path, err)
	case !exists && !errors.Is(err, os.ErrNotExist):
		t.Fatalf("os.Stat(%q) error = %v, want not exist", path, err)
	}
}

func requireGitConfigAbsent(t *testing.T, checkoutDir, key string) {
	t.Helper()

	repo := &gitRepository{Path: checkoutDir}
	output, err := repo.Execute("config", "--get", key)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("git config --get %s = %q, %v; want key absent", key, strings.TrimSpace(output), err)
	}
}

func TestLimitedCheckoutWarning(t *testing.T) {
	t.Parallel()
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tester.Close()
	tester.RunAndCheck(t,
		"BUILDKITE_AGENT_DEBUG=false",
		"BUILDKITE_SKIP_CHECKOUT=true",
		"BUILDKITE_IGNORED_ENV=BUILDKITE_GIT_FETCH_FLAGS,BUILDKITE_GIT_CHECKOUT_FLAGS",
		"BUILDKITE_GIT_FETCH_FLAGS=private-fetch-value",
	)
	if !strings.Contains(tester.Output, "Ignored BUILDKITE_GIT_FETCH_FLAGS: limited mode") || !strings.Contains(tester.Output, "--filter=blob:none and --filter=tree:0 in any combination") {
		t.Errorf("missing limited mode explanation: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "Ignored BUILDKITE_GIT_CHECKOUT_FLAGS") || strings.Contains(tester.Output, "Ignored BUILDKITE_GIT_CHECKOUT_FLAGS: limited mode") {
		t.Errorf("expected a generic warning for checkout flags: %s", tester.Output)
	}
	if strings.Contains(tester.Output, "private-fetch-value") {
		t.Error("checkout warning exposed the flag value")
	}
}

func TestCheckingOutLocalGitProject(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLONE_MIRROR_FLAGS=--config pack.threads=35",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

// TestCheckingOutLocalGitProjectWithSparseCheckoutFallsBackOnOldGit exercises
// the fallback path in resolveSparseCheckout when git is older than 2.27 (below
// the cone-mode floor). It overrides `git --version` via AndCallFunc to
// report an old git version, while every other invocation passes through to
// the real binary.
//
// The fallback is observable via: the warning in output, the absence of
// auto-added --filter=blob:none on both clone and fetch, and the absence of
// `sparse-checkout set --cone`. The user's own --sparse in
// BUILDKITE_GIT_CLONE_FLAGS still initialises a sparse config, so the test
// also asserts `sparse-checkout disable` runs to undo it.
func TestCheckingOutLocalGitProjectWithSparseCheckoutFallsBackOnOldGit(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=src/",
	}

	// bintest's mock dispatch always prefers a mock-level passthrough over any
	// per-expectation AndCallFunc (see bintest Mock.Invoke), so we can't set
	// PassthroughToLocalCommand on the mock — it would run real git for
	// `--version` and skip our lie. Instead, register each expectation
	// individually and passthrough to real git per-expectation, leaving
	// `--version` free to use AndCallFunc.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("exec.LookPath(git) error = %v", err)
	}

	git := tester.MustMock(t, "git")

	git.Expect("--version").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintln(c.Stdout, "git version 2.20.0")
		c.Exit(0)
	})

	expect := func(args ...any) *bintest.Expectation {
		return git.Expect(args...).AndPassthroughToLocalCommand(realGit)
	}
	allowGitCheckoutWorkersProbe(git, realGit)

	// `git clone --sparse` initialises a sparse-checkout config, so the
	// fallback path runs `sparse-checkout disable` to undo it. Crucially,
	// `sparse-checkout set --cone ...` must NOT appear — its absence from
	// this sequence is what proves the fallback worked.
	expect("clone", "-v", "--sparse", "--", tester.Repo.Path, ".")
	expect("clean", "-fdq")
	expect("fetch", "-v", "--", "origin", "refs/heads/main")
	expect("config", "--get", "core.sparseCheckout")
	expect("sparse-checkout", "disable")
	expect("config", "--worktree", "--list")
	// Whether `config --unset extensions.worktreeConfig` fires depends on the
	// real git version: `sparse-checkout disable` on git >= ~2.36 leaves
	// core.sparsecheckout=false (and friends) in the worktree config, so
	// `config --worktree --list` returns non-empty and the unset is skipped.
	// On older git the worktree config is empty and the unset does fire.
	expect("config", "--unset", "extensions.worktreeConfig").Optionally()
	expect("-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD")
	expect("clean", "-fdq")
	expect("rev-parse", "HEAD")
	expect("--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg)

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	if want := "Sparse checkout requires git >= 2.27, got 2.20; falling back to full checkout"; !strings.Contains(tester.Output, want) {
		t.Errorf("bootstrap output missing fallback warning %q\noutput:\n%s", want, tester.Output)
	}

	// With sparse checkout disabled, every path from the fixture must be on
	// disk.
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", true)
}

// TestCheckingOutLocalGitProjectWithSparseCheckoutPinsConeOnOldGit covers git
// 2.27–2.34, where `sparse-checkout set` takes no mode option. It fakes the
// version the same way as the fallback test above, so real git still does the
// work: `sparse-checkout init --cone` is a real command in every supported
// version, and the resulting tree is real cone-mode output.
//
// The observable difference is core.sparseCheckoutCone and the top-level file:
// cone mode includes files alongside the requested directory's ancestors, so
// test.txt lands in the working tree, whereas the non-cone interpretation that
// `git clone --sparse` leaves behind on these versions would omit it.
func TestCheckingOutLocalGitProjectWithSparseCheckoutPinsConeOnOldGit(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=src/",
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("exec.LookPath(git) error = %v", err)
	}

	git := tester.MustMock(t, "git")

	git.Expect("--version").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintln(c.Stdout, "git version 2.30.2")
		c.Exit(0)
	})

	expect := func(args ...any) *bintest.Expectation {
		return git.Expect(args...).AndPassthroughToLocalCommand(realGit)
	}
	allowGitCheckoutWorkersProbe(git, realGit)

	expect("clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, ".")
	expect("clean", "-fdq")
	expect("fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main")
	// The mode is pinned through config, and `set` is called without the option
	// this git would misread as a pattern.
	expect("sparse-checkout", "init", "--cone")
	expect("sparse-checkout", "set", "--", "src/")
	expect("-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD")
	expect("clean", "-fdq")
	expect("rev-parse", "HEAD")
	expect("--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg)

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	cone, err := checkoutRepo.Execute("config", "--get", "core.sparseCheckoutCone")
	if err != nil {
		t.Fatalf("git config --get core.sparseCheckoutCone error = %v", err)
	}
	if got := strings.TrimSpace(cone); got != "true" {
		t.Errorf("core.sparseCheckoutCone = %q, want %q", got, "true")
	}

	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "test.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", false)
}

// TestCheckingOutLocalGitProjectWithSparseCheckoutAutoAddsBlobNoneFilter
// covers the agent's auto-injection of --filter=blob:none onto the clone when
// sparse checkout paths are configured but the user did NOT supply any
// --filter in BUILDKITE_GIT_CLONE_FLAGS. The other sparse integration tests
// all pre-supply --filter=blob:none, which short-circuits the auto-add and
// therefore doesn't exercise the "add it" branch of the clone-flag logic in
// defaultCheckoutPhase.
func TestCheckingOutLocalGitProjectWithSparseCheckoutAutoAddsBlobNoneFilter(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/,src/",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--sparse", "--filter=blob:none", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "--filter=blob:none", "-v", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", ".buildkite/", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
}

func TestCheckingOutLocalGitProjectWithSparseCheckoutInKubernetesDoesNotAddBlobNoneFilter(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/,src/",
		"BUILDKITE_KUBERNETES_EXEC=true",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", ".buildkite/", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
	requireGitConfigAbsent(t, tester.CheckoutDir(), "remote.origin.promisor")
	requireGitConfigAbsent(t, tester.CheckoutDir(), "remote.origin.partialclonefilter")
}

// TestCheckingOutLocalGitProjectWithSparseCheckoutInKubernetesPreservesUserFilter
// asserts that when the user supplies their own --filter in
// BUILDKITE_GIT_CLONE_FLAGS, sparse checkout preserves it on clone and does NOT
// prepend --filter=blob:none to fetch. git clone --filter=X writes
// remote.origin.partialclonefilter=X into the repo config, and subsequent
// fetches inherit it automatically — so re-passing our own filter would
// override the user's choice for that fetch.
func TestCheckingOutLocalGitProjectWithSparseCheckoutInKubernetesPreservesUserFilter(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=tree:0",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/,src/",
		"BUILDKITE_KUBERNETES_EXEC=true",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		// User's --filter=tree:0 is preserved; --sparse is still auto-added.
		{"clone", "-v", "--filter=tree:0", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		// Fetch does NOT get --filter=blob:none prepended — the user's
		// tree:0 filter is already stored in repo config and inherited here.
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", ".buildkite/", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
}

func TestCheckingOutLocalGitProjectWithSparseCheckout(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/,src/",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", ".buildkite/", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
}

func TestCheckingOutLocalGitProjectWithSparseCheckoutNoCone(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutNoConeUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	// Non-cone mode treats paths as gitignore-style patterns: include everything
	// at the top level and under .buildkite/ and src/, but exclude docs/.
	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=/*,!/docs/",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE=no-cone",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--no-cone", "--", "/*", "!/docs/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)
}

// TestCheckingOutLocalGitProjectSwitchingSparseCheckoutModes reuses one checkout
// dir across three builds that switch between cone and non-cone mode. Sparse
// state (core.sparseCheckout, core.sparseCheckoutCone, the sparse-checkout file)
// persists in the checkout dir between builds on a real agent, so each build has
// to end up with exactly the paths it asked for regardless of what the previous
// one left behind.
func TestCheckingOutLocalGitProjectSwitchingSparseCheckoutModes(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutNoConeUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := newEnvVars(
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=src/",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE=cone",
	)

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")
	agent := tester.MockAgent(t)

	// First build: cone mode with a single directory.
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)
	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	tester.RunAndCheck(t, env.slice()...)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", false)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)

	// Second build: same checkout dir, switched to non-cone patterns that exclude
	// only docs/. --no-cone has to actually take effect over the cone config the
	// first build left behind, otherwise git would reject the leading-slash
	// patterns or silently treat them as directory names.
	env.set("BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS", "/*,!/docs/")
	env.set("BUILDKITE_GIT_SPARSE_CHECKOUT_MODE", "no-cone")
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(0)
	git.ExpectAll([][]any{
		{"--version"},
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--no-cone", "--", "/*", "!/docs/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
	})

	tester.RunAndCheck(t, env.slice()...)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)

	// Third build: back to cone mode, which must not inherit the non-cone patterns.
	env.set("BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS", "docs/")
	env.set("BUILDKITE_GIT_SPARSE_CHECKOUT_MODE", "cone")
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(0)
	git.ExpectAll([][]any{
		{"--version"},
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", "docs/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
	})

	tester.RunAndCheck(t, env.slice()...)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", false)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", false)
}

// TestCheckingOutLocalGitProjectWithFlagShapedSparseCheckoutPath pins the `--`
// separator in front of the sparse paths. Sparse paths can come from the
// pipeline, and `git sparse-checkout set` quietly accepts an option in their
// place: without the separator, a path named "--stdin" is consumed as the
// --stdin option, git reads its patterns from an empty stdin, and the directory
// silently disappears from the checkout instead of being the only thing in it.
func TestCheckingOutLocalGitProjectWithFlagShapedSparseCheckoutPath(t *testing.T) {
	t.Parallel()
	// The expectations below include the mode flag, which the agent only sends
	// when git accepts it.
	skipIfGitOlderThan(t, 35, "pinning the sparse checkout mode")

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	// A directory whose name looks like a git option.
	const flagShapedDir = "--stdin"
	path := filepath.Join(tester.Repo.Path, flagShapedDir, "file.txt")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q) error = %v, want nil", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("hello from a flag-shaped directory\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v, want nil", path, err)
	}
	if err := tester.Repo.Add(flagShapedDir + "/file.txt"); err != nil {
		t.Fatalf("tester.Repo.Add(%q) error = %v, want nil", flagShapedDir, err)
	}
	if err := tester.Repo.Commit("Add flag-shaped directory"); err != nil {
		t.Fatalf("tester.Repo.Commit() error = %v, want nil", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=" + flagShapedDir,
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", flagShapedDir},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)

	requireCheckoutPath(t, tester.CheckoutDir(), flagShapedDir+"/file.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", false)
}

func TestCheckingOutLocalGitProjectWithGitSSHKey(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	const sshKey = "super-secret-key"
	const existingGitSSHCommand = "ssh -F ~/.ssh/config"
	var sshKeyPath string

	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		switch i.Args[0] {
		case "clone", "fetch":
			var gitSSHCommand string
			for _, envVar := range i.Env {
				if after, ok := strings.CutPrefix(envVar, "GIT_SSH_COMMAND="); ok {
					gitSSHCommand = after
					break
				}
			}
			if gitSSHCommand == "" {
				return fmt.Errorf("GIT_SSH_COMMAND not set for git %q", i.Args[0])
			}

			const prefix = existingGitSSHCommand + " -o StrictHostKeyChecking=accept-new -i "
			const suffix = " -o IdentitiesOnly=yes"
			if !strings.HasPrefix(gitSSHCommand, prefix) || !strings.HasSuffix(gitSSHCommand, suffix) {
				return fmt.Errorf("unexpected GIT_SSH_COMMAND %q", gitSSHCommand)
			}

			sshKeyPath = strings.Trim(strings.TrimSuffix(strings.TrimPrefix(gitSSHCommand, prefix), suffix), "'")
			contents, err := os.ReadFile(sshKeyPath)
			if err != nil {
				return fmt.Errorf("reading ssh key file %q: %w", sshKeyPath, err)
			}
			if want := sshKey + "\n"; string(contents) != want {
				return fmt.Errorf("ssh key file contents = %q, want %q", string(contents), want)
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(sshKeyPath)
				if err != nil {
					return fmt.Errorf("stating ssh key file %q: %w", sshKeyPath, err)
				}
				if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
					return fmt.Errorf("ssh key permissions = %o, want %o", got, want)
				}
			}
		}
		return nil
	})
	git.Expect().AtLeastOnce().WithAnyArguments()

	tester.RunAndCheck(
		t,
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SSH_KEY="+sshKey,
		"GIT_SSH_COMMAND="+existingGitSSHCommand,
	)

	if sshKeyPath == "" {
		t.Fatal("expected to observe an ssh key path during checkout")
	}
	if _, err := os.Stat(sshKeyPath); !os.IsNotExist(err) {
		t.Fatalf("os.Stat(%q) error = %v, want not exist", sshKeyPath, err)
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(tester.CheckoutDir()), ".buildkite-ssh-key-*"))
	if err != nil {
		t.Fatalf("filepath.Glob() error = %v, want nil", err)
	}
	if len(matches) != 0 {
		t.Fatalf("ssh key files left behind: %v", matches)
	}
}

func TestCheckingOutLocalGitProjectWithSparseCheckoutReconfiguresExistingGitDir(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	addSparseCheckoutFixture(t, tester.Repo)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --filter=blob:none --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --filter=blob:none",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=src/",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")
	agent := tester.MockAgent(t)

	// First run: create an initial sparse checkout.
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)
	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--filter=blob:none", "--sparse", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	tester.RunAndCheck(t, env...)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", false)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)

	// Second run: keep the same checkout dir but switch the sparse paths.
	env[len(env)-1] = "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=.buildkite/"
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(0)
	git.ExpectAll([][]any{
		{"--version"},
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", ".buildkite/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
	})

	tester.RunAndCheck(t, env...)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", false)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", false)

	// Third run: disable sparse checkout entirely and restore the full tree.
	env = env[:len(env)-1]
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(0)
	git.ExpectAll([][]any{
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--filter=blob:none", "--", "origin", "refs/heads/main"},
		{"config", "--get", "core.sparseCheckout"},
		{"sparse-checkout", "disable"},
		{"config", "--worktree", "--list"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
	})

	tester.RunAndCheck(t, env...)
	requireCheckoutPath(t, tester.CheckoutDir(), ".buildkite/pipeline.yml", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "src/main.txt", true)
	requireCheckoutPath(t, tester.CheckoutDir(), "docs/readme.md", true)
}

func TestCheckingOutLocalGitProjectWithSubmodules(t *testing.T) {
	t.Parallel()

	// Git for windows seems to struggle with local submodules in the temp dir
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	submoduleRepo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRepository() error = %v", err)
	}
	defer func() {
		if err := submoduleRepo.CloseErr(); err != nil {
			t.Errorf("submoduleRepo.Close() = %v", err)
		}
	}()

	out, err := tester.Repo.Execute("-c", "protocol.file.allow=always", "submodule", "add", submoduleRepo.Path)
	if err != nil {
		t.Fatalf("tester.Repo.Execute(submodule, add, %q) error = %v\nout = %s", submoduleRepo.Path, err, out)
	}

	out, err = tester.Repo.Execute("commit", "-am", "Add example submodule")
	if err != nil {
		t.Fatalf(`tester.Repo.Execute(commit, -am, "Add example submodule") error = %v\nout = %s`, err, out)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG=protocol.file.allow=always",
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"submodule", "foreach", "--recursive", "git clean -fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"submodule", "sync", "--recursive"},
		{"config", "--file", ".gitmodules", "--null", "--get-regexp", "submodule\\..+\\.url"},
		{"-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive", "--force"},
		{"submodule", "foreach", "--recursive", "git reset --hard"},
		{"clean", "-fdq"},
		{"submodule", "foreach", "--recursive", "git clean -fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutLocalGitProjectWithSparseCheckoutSkipsSubmodules(t *testing.T) {
	t.Parallel()
	skipIfGitSparseCheckoutUnsupported(t)

	// Git for windows seems to struggle with local submodules in the temp dir
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	submoduleRepo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	defer submoduleRepo.Close()

	out, err := tester.Repo.Execute("-c", "protocol.file.allow=always", "submodule", "add", submoduleRepo.Path)
	if err != nil {
		t.Fatalf("tester.Repo.Execute(submodule, add, %q) error = %v\nout = %s", submoduleRepo.Path, err, out)
	}

	out, err = tester.Repo.Execute("commit", "-am", "Add example submodule")
	if err != nil {
		t.Fatalf(`tester.Repo.Execute(commit, -am, "Add example submodule") error = %v\nout = %s`, err, out)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --sparse",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS=src/",
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")
	git.Expect("submodule", "sync", "--recursive").NotCalled()
	git.Expect("submodule", "update").WithAnyArguments().NotCalled()
	git.ExpectAll([][]any{
		{"--version"},
		{"clone", "-v", "--sparse", "--filter=blob:none", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"submodule", "foreach", "--recursive", "git clean -fdq"},
		{"fetch", "--filter=blob:none", "-v", "--", "origin", "refs/heads/main"},
		{"sparse-checkout", "set", "--cone", "--", "src/"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
	if got, want := tester.Output, "Submodule initialization skipped during sparse checkout"; !strings.Contains(got, want) {
		t.Fatalf("bootstrap output does not contain %q:\n%s", want, got)
	}
}

func TestCheckingOutLocalGitProjectWithSubmodulesDisabled(t *testing.T) {
	t.Parallel()

	// Git for windows seems to struggle with local submodules in the temp dir
	if runtime.GOOS == "windows" {
		t.Skip()
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	submoduleRepo, err := createTestGitRespository()
	if err != nil {
		t.Fatalf("createTestGitRespository() error = %v", err)
	}
	defer submoduleRepo.Close()

	out, err := tester.Repo.Execute("-c", "protocol.file.allow=always", "submodule", "add", submoduleRepo.Path)
	if err != nil {
		t.Fatalf("tester.Repo.Execute(submodule, add, %q) error = %v\nout = %s", submoduleRepo.Path, err, out)
	}

	out, err = tester.Repo.Execute("commit", "-am", "Add example submodule")
	if err != nil {
		t.Fatalf(`tester.Repo.Execute(commit, -am, "Add example submodule") error = %v\nout = %s`, err, out)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_SUBMODULES=false",
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"submodule", "foreach", "--recursive", "git clean -fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutShallowCloneOfLocalGitProject(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--depth=1",
		"BUILDKITE_GIT_CLONE_MIRROR_FLAGS=--bare",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=--depth=1",
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"clone", "--depth=1", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "--depth=1", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutLocalGitProjectWithShortCommitHash(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester(mainCtx) error = %v, want nil", err)
	}
	defer tester.Close()

	// Do one checkout
	tester.RunAndCheck(t)

	// Create another commit on the same branch in the remote repo
	err = tester.Repo.ExecuteAll([][]string{
		{"commit", "--allow-empty", "-m", "Another commit"},
	})
	if err != nil {
		t.Fatalf("tester.Repo.ExecuteAll([][]string{\n\t{\"commit\", \"--allow-empty\", \"-m\", \"Another commit\"},\n}) error = %v, want nil", err)
	}

	commitHash, err := tester.Repo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	shortCommitHash := commitHash[:7]
	branchTip := strings.TrimSpace(commitHash)

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// Git should attempt to fetch the shortHash, but fail. Then fallback to fetching
	// all the heads and tags, resolve the short hash to the full commit ID,
	// verify that commit against main, and check it out.
	const branchTipRef = "refs/buildkite-agent/commit-verification-branch-tip"
	git.ExpectAll([][]any{
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--", "origin", shortCommitHash},
		{"config", "remote.origin.fetch"},
		{"fetch", "-v", "--prune", "--", "origin", "+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"},
		{"rev-parse", "--verify", "--end-of-options", shortCommitHash + "^{commit}"},
		{"fetch", "-v", "--prune", "--", "origin", "+refs/heads/main:" + branchTipRef},
		{"rev-parse", branchTipRef},
		{"merge-base", "--is-ancestor", branchTip, branchTip},
		{"update-ref", "-d", branchTipRef},
		{"-c", "advice.detachedHead=false", "checkout", "-f", branchTip},
		{"clean", "-ffxdq"},
		{"rev-parse", branchTip},
		{"--no-pager", "log", "-1", branchTip, "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	env := []string{
		fmt.Sprintf("BUILDKITE_COMMIT=%s", shortCommitHash),
	}
	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}

	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "HEAD", got, want)
	}
}

func TestCheckingOutGitHubPullRequestWithCommitHash(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", strings.TrimSpace(commitHash)),
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckingOutGitHubPullRequestAndCustomRefmap(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local",                               // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_GIT_FETCH_FLAGS=--refmap=+refs/pull/*:refs/pull/origin/*", // Track remote pull request refs locally
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", strings.TrimSpace(commitHash)),
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}

	// This local ref should match remote refs/pull/123/head
	localPullRefCommit, err := checkoutRepo.RevParse("refs/pull/origin/123/head")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "refs/pull/origin/123/head", err)
	}
	if got, want := commitHash, localPullRefCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckingOutGitHubPullRequestWithCommitHashAfterForcePush(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", strings.TrimSpace(commitHash)),
	}

	// Amend the pull request, so commitHash is no longer reachable from refs/pull/123/head
	err = tester.Repo.CheckoutBranch("update-test-txt")
	if err != nil {
		t.Fatalf("tester.Repo.CheckoutBranch(%q) error = %v, want nil", "update-test-txt", err)
	}

	err = os.WriteFile(
		filepath.Join(tester.Repo.Path, "test.txt"),
		[]byte("This is an amended test pull request"),
		0o600,
	)
	if err != nil {
		t.Fatalf("os.WriteFile(%q, []byte(\"This is an amended test pull request\"), %d) error = %v, want nil", filepath.Join(tester.Repo.Path, "test.txt"), 0o600, err)
	}

	err = tester.Repo.Add("test.txt")
	if err != nil {
		t.Fatalf("tester.Repo.Add(%q) error = %v, want nil", "test.txt", err)
	}

	_, err = tester.Repo.Execute("commit", "--amend", "-m", "Amended PR Commit")
	if err != nil {
		t.Fatalf("tester.Repo.Execute(%q, %q, %q, %q) error = %v, want nil", "commit", "--amend", "-m", "Amended PR Commit", err)
	}

	_, err = tester.Repo.Execute("update-ref", "refs/pull/123/head", "HEAD")
	if err != nil {
		t.Fatalf("tester.Repo.Execute(%q, %q, %q) error = %v, want nil", "update-ref", "refs/pull/123/head", "HEAD", err)
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckingOutGitHubPullRequestWithShortCommitHash(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}
	shortCommitHash := commitHash[:7]

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", shortCommitHash),
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckoutHeadRejectsAppendFetchFlags(t *testing.T) {
	t.Parallel()

	for _, flags := range []string{"--append", "--ap", "-a", "-va", "-av", "--atomic --append"} {
		t.Run(flags, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()
			tester.MockAgent(t).Expect("meta-data", "exists", job.CommitMetadataKey).
				Min(0).Max(bintest.InfiniteTimes).AndExitWith(0)

			// Populate a reused checkout and FETCH_HEAD with main before asking
			// for the distinct PR head. Without rejection, --append builds main.
			tester.RunAndCheck(t)
			checkout := &gitRepository{Path: tester.CheckoutDir()}
			stale, err := checkout.RevParse("FETCH_HEAD")
			if err != nil {
				t.Fatal(err)
			}
			want, err := tester.Repo.RevParse("refs/pull/123/head")
			if err != nil {
				t.Fatal(err)
			}
			if stale == want {
				t.Fatal("fixture must have distinct stale and requested commits")
			}

			env := []string{
				"BUILDKITE_BRANCH=update-test-txt",
				"BUILDKITE_PULL_REQUEST=123",
				"BUILDKITE_PIPELINE_PROVIDER=github",
				"BUILDKITE_COMMIT=HEAD",
				"BUILDKITE_GIT_FETCH_BASE_BRANCH=off",
				"BUILDKITE_GIT_FETCH_FLAGS=" + flags,
			}
			if err := tester.Run(t, env...); err == nil {
				got, _ := checkout.RevParse("HEAD")
				t.Fatalf("checkout succeeded with append flags: HEAD = %s, stale = %s, requested = %s", got, stale, want)
			}
			if !strings.Contains(tester.Output, "cannot use --append (-a) with BUILDKITE_COMMIT=HEAD") {
				t.Fatalf("missing actionable error in output:\n%s", tester.Output)
			}
			// The invalid configuration must not trigger a clean-checkout retry.
			if got, err := checkout.RevParse("HEAD"); err != nil || got != stale {
				t.Fatalf("rejected checkout changed HEAD: got %q, %v; want %q", got, err, stale)
			}

			// Append remains valid when checkout uses an explicit commit instead.
			env = append(env, "BUILDKITE_COMMIT="+strings.TrimSpace(want))
			tester.RunAndCheck(t, env...)
			if got, err := checkout.RevParse("HEAD"); err != nil || got != want {
				t.Fatalf("pinned checkout HEAD = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestCheckoutHeadWithAppendCommitVerification(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"strict", "off", "fail-closed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()
			tester.MockAgent(t).Expect("meta-data", "exists", job.CommitMetadataKey).
				Min(0).Max(bintest.InfiniteTimes).AndExitWith(0)
			tester.RunAndCheck(t)

			checkout := &gitRepository{Path: tester.CheckoutDir()}
			stale, err := checkout.RevParse("HEAD")
			if err != nil {
				t.Fatal(err)
			}
			want, err := tester.Repo.RevParse("update-test-txt")
			if err != nil {
				t.Fatal(err)
			}
			if stale == want {
				t.Fatal("fixture must have distinct default and requested branch tips")
			}

			err = tester.Run(t,
				"BUILDKITE_GIT_COMMIT_VERIFICATION="+mode,
				"BUILDKITE_COMMIT=HEAD",
				"BUILDKITE_BRANCH=update-test-txt",
				"BUILDKITE_PULL_REQUEST=false",
				"BUILDKITE_GIT_FETCH_FLAGS=--append --depth=1",
			)
			if mode == "fail-closed" {
				if err != nil {
					t.Fatalf("checkout error = %v; output:\n%s", err, tester.Output)
				}
				// With --append, each fetch leaves an entry for the requested tip.
				entries, err := os.ReadFile(filepath.Join(checkout.Path, ".git", "FETCH_HEAD"))
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Count(string(entries), strings.TrimSpace(want)+"\t"); got != 1 {
					t.Errorf("fetched branch tip %d times, want once; FETCH_HEAD:\n%s", got, entries)
				}
				if depth, err := checkout.Execute("rev-list", "--count", "HEAD"); err != nil || strings.TrimSpace(depth) != "1" {
					t.Errorf("checkout depth = %q, %v; want 1", depth, err)
				}
			} else {
				if err == nil || !strings.Contains(tester.Output, "cannot use --append (-a) with BUILDKITE_COMMIT=HEAD") {
					t.Fatalf("expected append rejection, got %v; output:\n%s", err, tester.Output)
				}
				want = stale
			}
			if got, err := checkout.RevParse("HEAD"); err != nil || got != want {
				t.Errorf("checkout HEAD = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestMalformedGitFlagsKeepExistingCheckout(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tester.Close()

	tester.MockAgent(t).Expect("meta-data", "exists", job.CommitMetadataKey).
		Min(0).Max(bintest.InfiniteTimes).AndExitWith(0)
	tester.RunAndCheck(t)
	checkout := &gitRepository{Path: tester.CheckoutDir()}
	want, err := checkout.RevParse("HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Even when HEAD and --append also conflict, report the syntax error
	// first, without retrying or discarding the reused checkout.
	if err := tester.Run(t,
		"BUILDKITE_COMMIT=HEAD",
		"BUILDKITE_GIT_FETCH_FLAGS=--append",
		"BUILDKITE_GIT_CHECKOUT_FLAGS=--option='",
		"BUILDKITE_CHECKOUT_ATTEMPTS=2",
	); err == nil {
		t.Fatal("checkout succeeded with malformed flags")
	}
	if !strings.Contains(tester.Output, "splitting --git-checkout-flags") {
		t.Errorf("missing flag syntax error in output:\n%s", tester.Output)
	}
	if got := strings.Count(tester.Output, "Checkout failed!"); got != 1 {
		t.Errorf("checkout failures = %d, want 1 (no retry)", got)
	}
	if got, err := checkout.RevParse("HEAD"); err != nil || got != want {
		t.Errorf("rejected checkout changed HEAD: got %q, %v; want %q", got, err, want)
	}
}

func TestCheckoutRetryRecreatesMissingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("an open checkout root prevents removing the directory on Windows")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tester.Close()

	var removed atomic.Bool
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		if slices.Contains(i.Args, "checkout") && removed.CompareAndSwap(false, true) {
			// Fail without a cleanup-triggering error after the directory is
			// gone, so only the next attempt can recreate it.
			if err := os.RemoveAll(tester.CheckoutDir()); err != nil {
				return fmt.Errorf("removing checkout: %w", err)
			}
			return errors.New("checkout directory removed")
		}
		return nil
	})
	git.Expect().AtLeastOnce().WithAnyArguments()

	tester.RunAndCheck(t, "BUILDKITE_CHECKOUT_ATTEMPTS=2")
	if !removed.Load() {
		t.Fatal("test did not remove the checkout before the retry")
	}
	checkout := &gitRepository{Path: tester.CheckoutDir()}
	want, err := tester.Repo.RevParse("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := checkout.RevParse("HEAD"); err != nil || got != want {
		t.Errorf("recreated checkout HEAD = %q, %v; want %q", got, err, want)
	}
}

func TestCheckingOutGitHubPullRequestAtHead(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		"BUILDKITE_COMMIT=HEAD",
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckingOutGitHubPullRequestMergeRefspec(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/merge")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/merge", err)
	}
	pullRequestHead, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}
	pullRequestHead = strings.TrimSpace(pullRequestHead)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local --depth=1", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_GIT_FETCH_FLAGS=-v --prune --depth=1",
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		"BUILDKITE_PULL_REQUEST_HEAD_COMMIT=" + pullRequestHead,
		"BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC=true",
	}

	git := tester.MustMock(t, "git").PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"clone", "--no-local", "--depth=1", "--", tester.Repo.Path, "."},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--depth=1", "--", "origin", "refs/pull/123/merge"},
		{"cat-file", "commit", "FETCH_HEAD"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-ffxdq"},
		{"rev-parse", "FETCH_HEAD"},
		{"rev-parse", "HEAD"},
	})

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/merge", got, want)
	}
}

func TestCheckingOutGitHubPullRequestMergeRefspecRetriesStaleHead(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	if err := tester.Repo.CheckoutBranch("update-test-txt"); err != nil {
		t.Fatalf("tester.Repo.CheckoutBranch(%q) error = %v", "update-test-txt", err)
	}
	if _, err := tester.Repo.Execute("reset", "--hard", "main"); err != nil {
		t.Fatalf("tester.Repo.Execute(reset --hard main) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(tester.Repo.Path, "test.txt"), []byte("This is the force-pushed pull request"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(test.txt) error = %v", err)
	}
	if err := tester.Repo.Add("test.txt"); err != nil {
		t.Fatalf("tester.Repo.Add(%q) error = %v", "test.txt", err)
	}
	if err := tester.Repo.Commit("Force-pushed PR commit"); err != nil {
		t.Fatalf("tester.Repo.Commit() error = %v", err)
	}
	expectedHead, err := tester.Repo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v", "HEAD", err)
	}
	expectedHead = strings.TrimSpace(expectedHead)
	if _, err := tester.Repo.Execute("update-ref", "refs/pull/123/head", expectedHead); err != nil {
		t.Fatalf("tester.Repo.Execute(update-ref) error = %v", err)
	}
	if err := tester.Repo.CheckoutBranch("main"); err != nil {
		t.Fatalf("tester.Repo.CheckoutBranch(%q) error = %v", "main", err)
	}
	if _, err := tester.Repo.Execute("merge", "--no-ff", "-m", "Current pull request merge", "update-test-txt"); err != nil {
		t.Fatalf("tester.Repo.Execute(merge) error = %v", err)
	}
	currentMerge, err := tester.Repo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v", "HEAD", err)
	}
	currentMerge = strings.TrimSpace(currentMerge)
	if _, err := tester.Repo.Execute("reset", "--hard", "HEAD~1"); err != nil {
		t.Fatalf("tester.Repo.Execute(reset --hard HEAD~1) error = %v", err)
	}

	var fetches, clones atomic.Int32
	var updatedRemote atomic.Bool
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		switch i.Args[0] {
		case "clone":
			clones.Add(1)
		case "fetch":
			if slices.Contains(i.Args, "refs/pull/123/merge") {
				fetches.Add(1)
			}
		case "cat-file":
			if slices.Equal(i.Args[1:], []string{"commit", "FETCH_HEAD"}) && updatedRemote.CompareAndSwap(false, true) {
				if _, err := tester.Repo.Execute("update-ref", "refs/pull/123/merge", currentMerge); err != nil {
					return fmt.Errorf("updating simulated GitHub merge ref: %w", err)
				}
			}
		}
		return nil
	})
	git.Expect().AtLeastOnce().WithAnyArguments()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local",
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		"BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC=true",
		"BUILDKITE_PULL_REQUEST_HEAD_COMMIT=" + expectedHead,
		"BUILDKITE_CHECKOUT_ATTEMPTS=2",
	}

	if err := tester.Run(t, env...); err != nil {
		t.Fatalf("tester.Run() error = %v, want nil after retry. Output:\n%s", err, tester.Output)
	}
	tester.CheckMocks(t)

	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v", "HEAD", err)
	}
	if got, want := strings.TrimSpace(checkoutCommit), currentMerge; got != want {
		t.Errorf("checked out commit = %q, want current merge %q", got, want)
	}
	if got, want := fetches.Load(), int32(2); got != want {
		t.Errorf("merge-ref fetches = %d, want %d", got, want)
	}
	if got, want := clones.Load(), int32(1); got != want {
		t.Errorf("clones = %d, want %d (stale merge retries must reuse the checkout)", got, want)
	}
}

func TestCheckingOutGitHubPullRequestMergeRefspecExhaustsRetriesForStaleHead(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	expectedHead, err := tester.Repo.RevParse("main")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v", "main", err)
	}
	expectedHead = strings.TrimSpace(expectedHead)
	actualHead, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v", "refs/pull/123/head", err)
	}
	actualHead = strings.TrimSpace(actualHead)

	var fetches, clones atomic.Int32
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		switch i.Args[0] {
		case "clone":
			clones.Add(1)
		case "fetch":
			if slices.Contains(i.Args, "refs/pull/123/merge") {
				fetches.Add(1)
			}
		}
		return nil
	})
	git.Expect().AtLeastOnce().WithAnyArguments()

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).NotCalled()

	err = tester.Run(t,
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local",
		"BUILDKITE_BRANCH=update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		"BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC=true",
		"BUILDKITE_PULL_REQUEST_HEAD_COMMIT="+expectedHead,
		"BUILDKITE_CHECKOUT_ATTEMPTS=2",
	)
	if err == nil {
		t.Fatalf("tester.Run() error = nil, want stale merge head failure. Output:\n%s", tester.Output)
	}
	tester.CheckMocks(t)

	if got, want := fetches.Load(), int32(2); got != want {
		t.Errorf("merge-ref fetches = %d, want %d", got, want)
	}
	if got, want := clones.Load(), int32(1); got != want {
		t.Errorf("clones = %d, want %d (stale merge retries must reuse the checkout)", got, want)
	}
	for _, want := range []string{
		"does not match the build's pull request head",
		"expected \"" + expectedHead + "\"",
		"got \"" + actualHead + "\"",
	} {
		if !strings.Contains(tester.Output, want) {
			t.Errorf("output does not contain %q. Output:\n%s", want, tester.Output)
		}
	}
}

func TestCheckingOutGitHubPullRequestAtHeadFromFork(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("refs/pull/123/head")
	if err != nil {
		t.Fatalf("tester.Repo.RevParse(%q) error = %v, want nil", "refs/pull/123/head", err)
	}

	// Remove the branch ref to simulate this being a PR from a fork
	_, err = tester.Repo.Execute("branch", "-D", "update-test-txt")
	if err != nil {
		t.Fatalf("tester.Repo.Execute(%q, %q, %q) error = %v, want nil", "branch", "-D", "update-test-txt", err)
	}

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=--no-local", // Disable the fast local clone method, which automatically copies all refs
		"BUILDKITE_BRANCH=forker:update-test-txt",
		"BUILDKITE_PULL_REQUEST=123",
		"BUILDKITE_PIPELINE_PROVIDER=github",
		"BUILDKITE_COMMIT=HEAD",
	}

	tester.RunAndCheck(t, env...)

	// Check state of the checkout directory
	checkoutRepo := &gitRepository{Path: tester.CheckoutDir()}
	checkoutRepoCommit, err := checkoutRepo.RevParse("HEAD")
	if err != nil {
		t.Fatalf("checkoutRepo.RevParse(%q) error = %v, want nil", "HEAD", err)
	}
	if got, want := commitHash, checkoutRepoCommit; got != want {
		t.Fatalf("tester.Repo.RevParse(%q) = %q, want %q", "refs/pull/123/head", got, want)
	}
}

func TestCheckoutErrorIsRetried(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
	}

	// Simulate state from a previous checkout
	if err := os.MkdirAll(tester.CheckoutDir(), 0o755); err != nil {
		t.Fatalf("error creating dir to clone from: %s", err)
	}
	cmd := exec.Command("git", "clone", "-v", "--", tester.Repo.Path, ".")
	cmd.Dir = tester.CheckoutDir()
	if _, err = cmd.Output(); err != nil {
		t.Fatalf("error cloning test repo: %s", err)
	}

	// Make the git dir dirty to simulate a SIGKILLed git process
	gitDir := path.Join(tester.CheckoutDir(), ".git")
	lockFilePath := path.Join(gitDir, "index.lock")
	f, err := os.Create(lockFilePath)
	if err != nil {
		t.Fatalf("error creating lock file: %s", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("error closing lock file: %s", err)
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestFetchErrorIsRetried(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v --depth=1",
		"BUILDKITE_GIT_CLEAN_FLAGS=-ffxdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v --prune --depth=1",
	}

	// Simulate state from a previous checkout
	if err := os.MkdirAll(tester.CheckoutDir(), 0o755); err != nil {
		t.Fatalf("error creating dir to clone from: %s", err)
	}
	cmd := exec.Command("git", "clone", "-v", "--", tester.Repo.Path, ".")
	cmd.Dir = tester.CheckoutDir()
	if _, err = cmd.Output(); err != nil {
		t.Fatalf("error cloning test repo: %s", err)
	}

	// Make the git dir dirty to simulate a SIGKILLed git process
	gitDir := path.Join(tester.CheckoutDir(), ".git")
	lockFilePath := path.Join(gitDir, "shallow.lock")
	f, err := os.Create(lockFilePath)
	if err != nil {
		t.Fatalf("error creating lock file: %s", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("error closing lock file: %s", err)
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// But assert which ones are called
	git.ExpectAll([][]any{
		{"config", "--get-all", "remote.origin.url"},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--depth=1", "--", "origin", "refs/heads/main"},
		{"clone", "-v", "--depth=1", "--", tester.Repo.Path, "."},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--depth=1", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-ffxdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutSetsCorrectGitMetadataAndSendsItToBuildkite(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t)
}

func TestCheckingOutWithSSHKeyscan(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	git := tester.MustMock(t, "git")
	git.IgnoreUnexpectedInvocations()

	git.Expect("clone", "-v", "--", "git@github.com:buildkite/agent.git", ".").
		AndExitWith(0)

	env := []string{
		"BUILDKITE_REPO=git@github.com:buildkite/agent.git",
		"BUILDKITE_SSH_KEYSCAN=true",
	}

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutWithoutSSHKeyscan(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_REPO=https://github.com/buildkite/bash-example.git",
		"BUILDKITE_SSH_KEYSCAN=false",
	}

	tester.RunAndCheck(t, env...)
}

func TestCheckingOutWithSSHKeyscanAndUnscannableRepo(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	git := tester.MustMock(t, "git")
	git.IgnoreUnexpectedInvocations()

	git.Expect("clone", "-v", "--", "https://github.com/buildkite/bash-example.git", ".").
		AndExitWith(0)

	env := []string{
		"BUILDKITE_REPO=https://github.com/buildkite/bash-example.git",
		"BUILDKITE_SSH_KEYSCAN=true",
	}

	tester.RunAndCheck(t, env...)
}

func TestCleaningAnExistingCheckout(t *testing.T) {
	t.Skip("TODO: Figure out what this test is actually supposed to be testing")

	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Create an existing checkout
	out, err := tester.Repo.Execute("clone", "-v", "--", tester.Repo.Path, tester.CheckoutDir())
	if err != nil {
		t.Fatalf(`tester.Repo.Execute(clone, -v, --, %q, %q) error = %v\nout = %s`, tester.Repo.Path, tester.CheckoutDir(), err, out)
	}
	testpath := filepath.Join(tester.CheckoutDir(), "test.txt")
	if err := os.WriteFile(testpath, []byte("llamas"), 0o700); err != nil {
		t.Fatalf("os.WriteFile(test.txt, llamas, 0o700) = %v", err)
	}

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.
		Expect("meta-data", "exists", job.CommitMetadataKey).
		AndExitWith(0)

	tester.RunAndCheck(t)

	// This used to check if os.IsExist(err) == true.
	// Unfortunately, os.IsExist(err) is not the same as !os.IsNotExist(err)
	// (https://go.dev/play/p/j8z6jsF5qJs) and the code under test isn't
	// removing the file.
	if _, err := os.Stat(testpath); !os.IsNotExist(err) {
		t.Errorf("os.Stat(test.txt) error = nil, want no such file or directory")
	}
}

func TestForcingACleanCheckout(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.
		Expect("meta-data", "exists", job.CommitMetadataKey).
		AndExitWith(0)

	tester.RunAndCheck(t, "BUILDKITE_CLEAN_CHECKOUT=true")

	if !strings.Contains(tester.Output, "Cleaning pipeline checkout") {
		t.Fatalf(`tester.Output does not contain "Cleaning pipeline checkout"`)
	}
}

func TestSkippingCheckout(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.RunAndCheck(t, "BUILDKITE_SKIP_CHECKOUT=true")

	if !strings.Contains(tester.Output, "Skipping checkout") {
		t.Errorf(`tester.Output does not contain "Skipping checkout"`)
	}

	// Verify no git commands were run (no clone, fetch, checkout)
	if strings.Contains(tester.Output, "git clone") {
		t.Errorf(`tester.Output should not contain "git clone" when checkout is skipped`)
	}

	// Verify no git commit metadata was checked or sent when checkout is skipped
	if strings.Contains(tester.Output, "Checking to see if git commit information needs to be sent to Buildkite") {
		t.Errorf(`tester.Output should not contain "Checking to see if git commit information needs to be sent to Buildkite" when checkout is skipped`)
	}
}

func TestCheckoutOnAnExistingRepositoryWithoutAGitFolder(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Create an existing checkout
	out, err := tester.Repo.Execute("clone", "-v", "--", tester.Repo.Path, tester.CheckoutDir())
	if err != nil {
		t.Fatalf(`tester.Repo.Execute(clone, -v, --, %q, %q) error = %v\nout = %s`, tester.Repo.Path, tester.CheckoutDir(), err, out)
	}

	if err := os.RemoveAll(filepath.Join(tester.CheckoutDir(), ".git", "refs")); err != nil {
		t.Fatalf("os.RemoveAll(.git/refs) = %v", err)
	}

	agent := tester.MockAgent(t)
	agent.
		Expect("meta-data", "exists", job.CommitMetadataKey).
		AndExitWith(0)

	tester.RunAndCheck(t)
}

func TestCheckoutRetriesOnCleanFailure(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	var cleanCounter int32

	// Mock out all git commands, passing them through to the real thing unless it's a checkout
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		if i.Args[0] == "clean" {
			c := atomic.AddInt32(&cleanCounter, 1)

			// NB: clean gets run twice per checkout
			if c == 1 {
				return errors.New("Sunspots have caused git clean to fail")
			}
		}
		return nil
	})

	git.Expect().AtLeastOnce().WithAnyArguments()
	tester.RunAndCheck(t)
}

func TestCheckoutRetriesOnCloneFailure(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	var cloneCounter int32

	// Mock out all git commands, passing them through to the real thing unless it's a checkout
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		if i.Args[0] == "clone" {
			c := atomic.AddInt32(&cloneCounter, 1)
			if c == 1 {
				return errors.New("Sunspots have caused git clone to fail")
			}
		}
		return nil
	})

	git.Expect().AtLeastOnce().WithAnyArguments()
	tester.RunAndCheck(t)
}

func TestCheckoutDoesNotRetryOnHookFailure(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	var checkoutCounter int32

	tester.ExpectGlobalHook("checkout").Once().AndCallFunc(func(c *bintest.Call) {
		counter := atomic.AddInt32(&checkoutCounter, 1)
		_, _ = fmt.Fprintf(c.Stdout, "Checkout invocation %d\n", counter)
		if counter == 1 {
			_, _ = fmt.Fprintf(c.Stdout, "Sunspots have caused checkout to fail\n")
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	if err := tester.Run(t); err == nil {
		t.Fatalf("tester.Run(t) = %v, want non-nil error", err)
	}

	tester.CheckMocks(t)
}

func TestRepositorylessCheckout(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Not supported on windows")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	script := []string{
		"#!/usr/bin/env bash",
		"export BUILDKITE_REPO=",
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, "environment"), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(environment, script, 0o700) = %v", err)
	}

	tester.MustMock(t, "git").Expect().NotCalled()

	tester.ExpectGlobalHook("pre-checkout").Once()
	tester.ExpectGlobalHook("post-checkout").Once()
	tester.ExpectGlobalHook("pre-command").Once()
	tester.ExpectGlobalHook("post-command").Once()
	tester.ExpectGlobalHook("pre-exit").Once()

	tester.RunAndCheck(t)
}

func TestGitCheckoutWithCommitResolved(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{"BUILDKITE_COMMIT_RESOLVED=true"}

	git := tester.MustMock(t, "git").PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-ffxdq"},
		{"rev-parse", "HEAD"},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).Exactly(0)

	tester.RunAndCheck(t, env...)
}

func TestGitCheckoutWithoutCommitResolved(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{"BUILDKITE_COMMIT_RESOLVED=false"}

	git := tester.MustMock(t, "git").PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-ffxdq"},
		{"rev-parse", "HEAD"},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(0).Exactly(1)

	tester.RunAndCheck(t, env...)
}

func TestGitCheckoutWithoutCommitResolvedAndNoMetaData(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{"BUILDKITE_COMMIT_RESOLVED=false"}

	git := tester.MustMock(t, "git").PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-ffxdq"},
		{"fetch", "-v", "--prune", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-ffxdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1).Exactly(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestMultipleRemoteURLsFallsBackToGetURL(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
	}

	// Simulate state from a previous checkout
	if err := os.MkdirAll(tester.CheckoutDir(), 0o755); err != nil {
		t.Fatalf("error creating dir to clone from: %s", err)
	}
	cmd := exec.Command("git", "clone", "-v", "--", tester.Repo.Path, ".")
	cmd.Dir = tester.CheckoutDir()
	if _, err = cmd.Output(); err != nil {
		t.Fatalf("error cloning test repo: %s", err)
	}

	// Add a second remote URL to simulate multi-URL configuration
	cmd = exec.Command("git", "remote", "set-url", "--add", "origin", "https://example.com/extra.git")
	cmd.Dir = tester.CheckoutDir()
	if _, err = cmd.Output(); err != nil {
		t.Fatalf("error adding second remote URL: %s", err)
	}

	// Actually execute git commands, but with expectations
	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// Assert the expected git commands - should call config --get-all first,
	// then fall back to remote get-url when multiple URLs are detected
	git.ExpectAll([][]any{
		{"config", "--get-all", "remote.origin.url"},
		{"remote", "get-url", "origin"},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	// Mock out the meta-data calls to the agent after checkout
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

func TestCommitVerificationWithValidCommit(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Get the real commit SHA from the test repo
	commitHash, err := tester.Repo.RevParse("main")
	if err != nil {
		t.Fatalf("RevParse(main) error = %v", err)
	}
	commitHash = strings.TrimSpace(commitHash)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", commitHash),
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// Expect the normal checkout flow with commit verification inserted between
	// fetch and checkout: resolve the commit to its ID, fetch the branch tip into
	// a dedicated ref (source
	// refs/heads/main, so a same-named tag can't win the ref lookup) rather than
	// reading FETCH_HEAD, resolve that ref, then merge-base --is-ancestor against
	// the SHA. Here the branch (main) tip is the build commit itself, so both
	// merge-base args are commitHash. Since this is a full clone (not shallow) and
	// the commit verifies, merge-base succeeds immediately, so no rev-parse
	// --is-shallow-repository is needed. The dedicated ref is deleted on return.
	const branchTipRef = "refs/buildkite-agent/commit-verification-branch-tip"
	git.ExpectAll([][]any{
		{"clone", "-v", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", commitHash},
		{"rev-parse", "--verify", "--end-of-options", commitHash + "^{commit}"},
		{"fetch", "-v", "--", "origin", "+refs/heads/main:" + branchTipRef},
		{"rev-parse", branchTipRef},
		{"merge-base", "--is-ancestor", commitHash, commitHash},
		{"update-ref", "-d", branchTipRef},
		{"-c", "advice.detachedHead=false", "checkout", "-f", commitHash},
		{"clean", "-fdq"},
		{"rev-parse", commitHash},
		{"--no-pager", "log", "-1", commitHash, "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t, env...)
}

// TestCommitVerificationRetriesTransientBranchFetch proves the branch-tip fetch
// survives a transient failure. Without a retry a single fetch blip degrades the
// check to "unavailable" (warn, never blocking) with no second chance, since the
// outer checkout retry loop does not re-run a verification that returned nil.
func TestCommitVerificationRetriesTransientBranchFetch(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	commitHash, err := tester.Repo.RevParse("main")
	if err != nil {
		t.Fatalf("RevParse(main) error = %v", err)
	}
	commitHash = strings.TrimSpace(commitHash)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", commitHash),
	}

	// Fail the first branch-tip fetch (its refspec sources refs/heads/main) to
	// simulate a transient blip, then let the retry pass through to real git. A
	// Before error exits the mocked git non-zero, which is what the retrier sees.
	var branchFetchAttempts atomic.Int32
	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		isBranchTipFetch := i.Args[0] == "fetch" && slices.ContainsFunc(i.Args, func(a string) bool {
			return strings.Contains(a, "refs/heads/main")
		})
		if isBranchTipFetch {
			if branchFetchAttempts.Add(1) == 1 {
				return fmt.Errorf("simulated transient fetch failure")
			}
		}
		return nil
	})
	git.Expect().AtLeastOnce().WithAnyArguments()

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	if err := tester.Run(t, env...); err != nil {
		t.Fatalf("tester.Run() error = %v, want nil (build should pass after the fetch retries). Output:\n%s", err, tester.Output)
	}
	if got := branchFetchAttempts.Load(); got < 2 {
		t.Errorf("branch-tip fetch attempts = %d, want >= 2 (fetch should retry after a transient failure)", got)
	}
	// The retry must let verification actually run, not degrade to "unavailable".
	if strings.Contains(tester.Output, "verification unavailable") {
		t.Errorf("verification degraded to unavailable despite the retry; output:\n%s", tester.Output)
	}
}

func TestCommitVerificationFailsWithInvalidCommit(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Get the commit from the update-test-txt branch (not on main)
	commitHash, err := tester.Repo.RevParse("update-test-txt")
	if err != nil {
		t.Fatalf("RevParse(update-test-txt) error = %v", err)
	}
	commitHash = strings.TrimSpace(commitHash)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		// The non-PR sentinel. The agent sets this on every ordinary build, so
		// verification must still run (a naive PullRequest != "" skip would disable
		// it for almost every build).
		"BUILDKITE_PULL_REQUEST=false",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", commitHash),
	}

	// Use real git (no mock) and assert on the outcome rather than the exact
	// command sequence: the build must fail because the commit is not on the branch.
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).Min(0).Max(bintest.InfiniteTimes).AndExitWith(1)
	agent.IgnoreUnexpectedInvocations()

	// This should fail: the commit is not on main.
	err = tester.Run(t, env...)
	if err == nil {
		t.Fatalf("expected build to fail with commit verification error, but it passed")
	}
	if !strings.Contains(tester.Output, "is not on branch") {
		t.Errorf("expected a commit-verification failure in the output, got:\n%s", tester.Output)
	}
	// The retry loop fast-breaks on a provably-off-branch commit, so verification
	// runs once rather than re-cloning through the full backoff (default 6
	// attempts). checkCommitOnBranch logs "Verifying commit" once per attempt.
	if got := strings.Count(tester.Output, "Verifying commit"); got != 1 {
		t.Errorf("commit verification ran %d times, want 1 (fast-break should prevent retries)", got)
	}
}

// TestCommitVerificationRejectsRefThatChangesAfterVerification covers a
// BUILDKITE_COMMIT name that git resolves to the temporary branch-tip ref while
// verification runs, and to a different commit once that ref is deleted.
// Verification must check the commit the name resolves to at checkout.
func TestCommitVerificationRejectsRefThatChangesAfterVerification(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// A tag with the same name as the temporary ref, pointing at a commit
	// that isn't on main.
	const revision = "buildkite-agent/commit-verification-branch-tip"
	offBranch, err := tester.Repo.RevParse("update-test-txt")
	if err != nil {
		t.Fatalf("RevParse(update-test-txt) error = %v", err)
	}
	if _, err := tester.Repo.Execute("tag", revision, strings.TrimSpace(offBranch)); err != nil {
		t.Fatalf("git tag error = %v", err)
	}

	agent := tester.MockAgent(t)
	agent.IgnoreUnexpectedInvocations()

	err = tester.Run(t,
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		"BUILDKITE_PULL_REQUEST=false",
		"BUILDKITE_COMMIT="+revision,
	)
	if err == nil || !strings.Contains(tester.Output, "is not on branch") {
		t.Fatalf("off-branch revision was not rejected: error = %v, output:\n%s", err, tester.Output)
	}
}

// A BUILDKITE_COMMIT that names a branch with no local branch is checked out
// from origin's remote-tracking branch, so verification must check that commit
// rather than reporting itself unavailable for a name it can't resolve.
func TestCommitVerificationResolvesBranchNameLikeCheckout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, branch string
		wantErr      bool
	}{
		// update-test-txt isn't on main, so this must be rejected.
		{name: "off branch", branch: "main", wantErr: true},
		// Its own branch contains it, so this must still build.
		{name: "on branch", branch: "update-test-txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			agent := tester.MockAgent(t)
			agent.IgnoreUnexpectedInvocations()

			err = tester.Run(t,
				"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
				"BUILDKITE_PULL_REQUEST=false",
				"BUILDKITE_BRANCH="+tc.branch,
				"BUILDKITE_COMMIT=update-test-txt",
			)
			if tc.wantErr {
				if err == nil || !strings.Contains(tester.Output, "is not on branch") {
					t.Fatalf("off-branch branch name was not rejected: error = %v, output:\n%s", err, tester.Output)
				}
				return
			}
			if err != nil || strings.Contains(tester.Output, "verification unavailable") {
				t.Fatalf("on-branch branch name was not verified: error = %v, output:\n%s", err, tester.Output)
			}
			want, err := tester.Repo.RevParse("update-test-txt")
			if err != nil {
				t.Fatalf("RevParse(update-test-txt) error = %v", err)
			}
			got, err := (&gitRepository{Path: tester.CheckoutDir()}).RevParse("HEAD")
			if err != nil {
				t.Fatalf("checkout RevParse(HEAD) error = %v", err)
			}
			if got != want {
				t.Errorf("checked out %q, want update-test-txt tip %q", got, want)
			}
		})
	}
}

// TestCommitVerificationFailsForCommitNotOnNonDefaultBranch is the regression
// test for the case the old bare-branch-name check missed: a build on a branch
// other than the repository default. The clone only materialises the default
// branch as a local ref, so checking a commit against the bare build-branch name
// used to resolve to nothing and silently degrade to "unavailable" (warn, never
// block), even for a commit that is genuinely not on that branch.
func TestCommitVerificationFailsForCommitNotOnNonDefaultBranch(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Add a commit on main (the default branch) that diverges from update-test-txt,
	// so it is genuinely not reachable from that non-default branch.
	if err := tester.Repo.CheckoutBranch("main"); err != nil {
		t.Fatalf("CheckoutBranch(main) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(tester.Repo.Path, "main-only.txt"), []byte("main only"), 0o600); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	if err := tester.Repo.Add("main-only.txt"); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	if err := tester.Repo.Commit("Commit only on main"); err != nil {
		t.Fatalf("Commit error = %v", err)
	}
	offBranchCommit, err := tester.Repo.RevParse("main")
	if err != nil {
		t.Fatalf("RevParse(main) error = %v", err)
	}
	offBranchCommit = strings.TrimSpace(offBranchCommit)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		"BUILDKITE_BRANCH=update-test-txt",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", offBranchCommit),
	}

	// Use real git (no mock) and assert on the outcome rather than the exact
	// command sequence: the build must fail because the commit is not on the branch.
	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).Min(0).Max(bintest.InfiniteTimes).AndExitWith(1)
	agent.IgnoreUnexpectedInvocations()

	err = tester.Run(t, env...)
	if err == nil {
		t.Fatalf("expected build to fail: commit %s is not on branch update-test-txt, but it passed. Output:\n%s", offBranchCommit, tester.Output)
	}
	if !strings.Contains(tester.Output, "is not on branch") {
		t.Errorf("expected a commit-verification failure in the output, got:\n%s", tester.Output)
	}
}

// TestCommitVerificationPassesForCommitOnNonDefaultBranch is the happy-path
// companion to the failure regression above: a valid commit that IS on a
// non-default branch must verify and let the build proceed. The clone only
// materialises the default branch as a local ref, so this exercises the
// branch-tip fetch end-to-end, proving non-default verification passes rather
// than silently degrading to "unavailable".
func TestCommitVerificationPassesForCommitOnNonDefaultBranch(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// The tip of update-test-txt is genuinely on that non-default branch.
	onBranchCommit, err := tester.Repo.RevParse("update-test-txt")
	if err != nil {
		t.Fatalf("RevParse(update-test-txt) error = %v", err)
	}
	onBranchCommit = strings.TrimSpace(onBranchCommit)

	env := []string{
		"BUILDKITE_GIT_CLONE_FLAGS=-v",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
		"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
		"BUILDKITE_BRANCH=update-test-txt",
		fmt.Sprintf("BUILDKITE_COMMIT=%s", onBranchCommit),
	}

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	if err := tester.Run(t, env...); err != nil {
		t.Fatalf("tester.Run() error = %v, want nil (commit is on update-test-txt). Output:\n%s", err, tester.Output)
	}
	// Verification must actually run and pass, not skip or degrade.
	if !strings.Contains(tester.Output, "Verifying commit") {
		t.Errorf("expected verification to run (%q not in output):\n%s", "Verifying commit", tester.Output)
	}
	if strings.Contains(tester.Output, "is not on branch") {
		t.Errorf("verification wrongly reported the commit off-branch; output:\n%s", tester.Output)
	}
	if strings.Contains(tester.Output, "verification unavailable") {
		t.Errorf("verification degraded to unavailable; output:\n%s", tester.Output)
	}
}

func TestCommitVerificationFailClosedEnabledByPreCommandHook(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		args     []string
		env      []string
		wantFail bool
		wantMode string
	}{
		{name: "checkout phase omitted", args: []string{"--phases", "command"}, wantFail: true},
		{name: "skip checkout", env: []string{"BUILDKITE_SKIP_CHECKOUT=true"}, wantFail: true},
		{name: "unavailable branch", env: []string{"BUILDKITE_BRANCH=deleted-branch"}, wantFail: true},
		{name: "verified checkout", wantMode: "fail-closed"},
		{name: "locked strict", args: []string{"--phases", "command", "--checkout-override-mode", "strict"}, wantMode: "strict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()
			commit, err := tester.Repo.RevParse("main")
			if err != nil {
				t.Fatal(err)
			}
			preCommandMarker := filepath.Join(t.TempDir(), "pre-command-ran")
			commandMarker := filepath.Join(t.TempDir(), "command-ran")
			postCommandMarker := filepath.Join(t.TempDir(), "post-command-ran")
			preCommand := fmt.Sprintf("#!/bin/sh\nexport BUILDKITE_GIT_COMMIT_VERIFICATION=fail-closed\necho ran > %q\n", preCommandMarker)
			postCommand := fmt.Sprintf("#!/bin/sh\necho ran > %q\n", postCommandMarker)
			command := fmt.Sprintf("echo $BUILDKITE_GIT_COMMIT_VERIFICATION > %q", commandMarker)
			if runtime.GOOS == "windows" {
				preCommand = fmt.Sprintf("@echo off\nset BUILDKITE_GIT_COMMIT_VERIFICATION=fail-closed\necho ran > %q\n", preCommandMarker)
				postCommand = fmt.Sprintf("@echo off\necho ran > %q\n", postCommandMarker)
				command = fmt.Sprintf("echo %%BUILDKITE_GIT_COMMIT_VERIFICATION%% > %q", commandMarker)
			}
			for name, script := range map[string]string{"pre-command": preCommand, "post-command": postCommand} {
				if err := os.WriteFile(filepath.Join(tester.HooksDir, hookFileName(name)), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			api := newJobErrorsAPI(t, nil)
			env := append(api.env(),
				"BUILDKITE_GIT_COMMIT_VERIFICATION=strict",
				"BUILDKITE_COMMIT="+strings.TrimSpace(commit),
				"BUILDKITE_COMMAND="+command,
			)
			env = append(env, tc.env...)
			tester.Args = append(tester.Args, tc.args...)
			err = tester.Run(t, env...)
			if (err != nil) != tc.wantFail {
				t.Errorf("bootstrap error = %v, want failure = %t; output:\n%s", err, tc.wantFail, tester.Output)
			}
			if contents, err := os.ReadFile(preCommandMarker); err != nil || strings.TrimSpace(string(contents)) != "ran" {
				t.Fatalf("pre-command hook did not run: contents = %q, error = %v", contents, err)
			}
			var wantCodes []string
			if tc.wantFail {
				wantCodes = []string{"buildkite.git_commit_verification_unavailable"}
			}
			if got := api.codes(); !slices.Equal(got, wantCodes) {
				t.Errorf("captured error codes = %v, want %v", got, wantCodes)
			}
			for name, marker := range map[string]string{"command": commandMarker, "post-command": postCommandMarker} {
				contents, err := os.ReadFile(marker)
				if tc.wantFail {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s ran without successful verification: contents = %q, error = %v", name, contents, err)
					}
					continue
				}
				want := "ran"
				if name == "command" {
					want = tc.wantMode
				}
				if err != nil || strings.TrimSpace(string(contents)) != want {
					t.Errorf("%s marker = %q, want %q; error = %v", name, contents, want, err)
				}
			}
		})
	}
}

func TestCommitVerificationFailClosed(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"strict", "fail-closed"} {
		for _, tc := range []struct {
			name       string
			commitRef  string
			env        []string
			emptyEnv   string
			hook       string
			phases     string
			wantError  string
			strictFail bool
		}{
			{name: "verified tip"},
			{name: "verified ancestor", env: []string{"BUILDKITE_BRANCH=update-test-txt"}},
			{name: "off branch", commitRef: "update-test-txt", wantError: "is not on branch", strictFail: true},
			{name: "unavailable branch", env: []string{"BUILDKITE_BRANCH=deleted-branch"}, wantError: "unable to fetch branch"},
			{name: "HEAD", env: []string{"BUILDKITE_COMMIT=HEAD"}},
			{name: "tag", env: []string{"BUILDKITE_TAG=v1.0.0"}, wantError: "tag build"},
			{name: "pull request", env: []string{"BUILDKITE_PULL_REQUEST=123"}, wantError: "pull request build"},
			{name: "custom refspec", env: []string{"BUILDKITE_REFSPEC=refs/heads/main"}, wantError: "custom refspec"},
			{name: "skip checkout", env: []string{"BUILDKITE_SKIP_CHECKOUT=true"}, wantError: "checkout is skipped"},
			{name: "no repository", emptyEnv: "BUILDKITE_REPO", wantError: "no repository specified"},
			{name: "agent checkout hook", hook: "agent", wantError: "custom checkout hook"},
			{name: "plugin checkout hook", hook: "plugin", wantError: "custom checkout hook"},
			{name: "checkout phase omitted", phases: "command", wantError: "requires successful verification in the checkout phase"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				if tc.emptyEnv != "" && runtime.GOOS == "windows" {
					t.Skip("cmd.exe unsets empty variables, which does not clear the executor config")
				}
				tester, err := NewExecutorTester(mainCtx)
				if err != nil {
					t.Fatal(err)
				}
				defer tester.Close()

				ref := tc.commitRef
				if ref == "" {
					ref = "main"
				}
				commit, err := tester.Repo.RevParse(ref)
				if err != nil {
					t.Fatal(err)
				}
				commit = strings.TrimSpace(commit)
				commandMarker := filepath.Join(t.TempDir(), "command-ran")
				hookMarker := filepath.Join(t.TempDir(), "hook-ran")
				api := newJobErrorsAPI(t, nil)
				env := []string{
					"BUILDKITE_GIT_COMMIT_VERIFICATION=" + mode,
					"BUILDKITE_COMMIT=" + commit,
					"BUILDKITE_PULL_REQUEST=false",
					"BUILDKITE_COMMAND=" + fmt.Sprintf("echo ran > %q", commandMarker),
				}
				env = append(env, api.env()...)
				env = append(env, tc.env...)
				var clones atomic.Int32
				if tc.name == "unavailable branch" {
					git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
						if i.Args[0] == "clone" {
							clones.Add(1)
						}
						return nil
					})
					git.Expect().AtLeastOnce().WithAnyArguments()
				}
				if tc.phases != "" {
					tester.Args = append(tester.Args, "--phases", tc.phases)
				}
				if tc.emptyEnv != "" {
					// Bootstrap requires these values initially, but hooks can clear them.
					script := "#!/bin/sh\nexport " + tc.emptyEnv + "=\n"
					if err := os.WriteFile(filepath.Join(tester.HooksDir, "environment"), []byte(script), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if tc.hook != "" {
					hookName := "checkout"
					script := []string{"#!/bin/sh", fmt.Sprintf("echo ran > %q", hookMarker)}
					if runtime.GOOS == "windows" {
						hookName += ".bat"
						script[0] = "@echo off"
					}
					if tc.hook == "agent" {
						if err := os.WriteFile(filepath.Join(tester.HooksDir, hookName), []byte(strings.Join(script, "\n")), 0o700); err != nil {
							t.Fatal(err)
						}
					} else {
						p := createTestPlugin(t, map[string][]string{hookName: script})
						defer p.Close()
						plugins, err := p.ToJSON()
						if err != nil {
							t.Fatal(err)
						}
						env = append(env, "BUILDKITE_PLUGINS="+plugins)
					}
				}

				wantFail := tc.strictFail || (mode == "fail-closed" && tc.wantError != "")
				err = tester.Run(t, env...)
				if (err != nil) != wantFail {
					t.Fatalf("bootstrap error = %v, want failure = %t; output:\n%s", err, wantFail, tester.Output)
				}
				if wantFail && !strings.Contains(tester.Output, tc.wantError) {
					t.Errorf("expected rejection containing %q; output:\n%s", tc.wantError, tester.Output)
				}
				if tc.name == "unavailable branch" && clones.Load() != 1 {
					t.Errorf("unavailable verification caused %d clones, want 1", clones.Load())
				}
				var wantCodes []string
				if wantFail {
					if tc.strictFail {
						wantCodes = []string{"buildkite.git_commit_verification_failed"}
					} else {
						wantCodes = []string{"buildkite.git_commit_verification_unavailable"}
					}
				}
				if got := api.codes(); !slices.Equal(got, wantCodes) {
					t.Errorf("captured error codes = %v, want %v", got, wantCodes)
				}
				contents, err := os.ReadFile(commandMarker)
				if wantFail {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("command ran without successful verification: contents = %q, error = %v", contents, err)
					}
				} else if err != nil || strings.TrimSpace(string(contents)) != "ran" {
					t.Errorf("command did not run: contents = %q, error = %v; output:\n%s", contents, err, tester.Output)
				}
				if tc.hook != "" {
					_, err := os.Stat(hookMarker)
					if mode == "fail-closed" && !errors.Is(err, os.ErrNotExist) {
						t.Errorf("custom checkout hook ran in fail-closed mode: %v", err)
					} else if mode == "strict" && err != nil {
						t.Errorf("strict mode did not run the custom checkout hook: %v", err)
					}
				}
				if tc.wantError == "" {
					checkedOut, err := tester.Repo.Execute("-C", tester.CheckoutDir(), "rev-parse", "HEAD")
					if err != nil || strings.TrimSpace(checkedOut) != commit {
						t.Errorf("checked out %q, want %q; error = %v", checkedOut, commit, err)
					}
				}
			})
		}
	}
}

func TestParallelCheckoutWorkersDefaultAndConfigPrecedence(t *testing.T) {
	t.Parallel()
	skipIfGitOlderThan(t, 32, "parallel checkout and GIT_CONFIG_GLOBAL")

	envValue := func(environ []string, key string) (string, bool) {
		prefix := key + "="
		for _, entry := range environ {
			if val, ok := strings.CutPrefix(entry, prefix); ok {
				return val, true
			}
		}
		return "", false
	}

	writeGlobalConfig := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) error = %v", path, err)
		}
		return path
	}

	t.Run("injects capped default without leaking to repo config or command", func(t *testing.T) {
		t.Parallel()

		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()

		var cloneWorkers, checkoutWorkers atomic.Value
		git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
			switch {
			case len(i.Args) > 0 && i.Args[0] == "clone":
				if k, _ := envValue(i.Env, "GIT_CONFIG_KEY_0"); k == "checkout.workers" {
					v, _ := envValue(i.Env, "GIT_CONFIG_VALUE_0")
					cloneWorkers.Store(v)
				}
			case slices.Contains(i.Args, "checkout"):
				if k, _ := envValue(i.Env, "GIT_CONFIG_KEY_0"); k == "checkout.workers" {
					v, _ := envValue(i.Env, "GIT_CONFIG_VALUE_0")
					checkoutWorkers.Store(v)
				}
			}
			return nil
		})
		git.Expect().WithAnyArguments().AtLeastOnce()

		cmd := `test -z "${GIT_CONFIG_COUNT:-}"`
		if runtime.GOOS == "windows" {
			cmd = `cmd /c if defined GIT_CONFIG_COUNT exit /b 1`
		}
		tester.RunAndCheck(t,
			"GOMAXPROCS=16",
			"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, ""),
			"GIT_CONFIG_NOSYSTEM=1",
			"BUILDKITE_COMMAND="+cmd,
		)

		if got, _ := cloneWorkers.Load().(string); got != "8" {
			t.Errorf("git clone checkout.workers = %q, want %q", got, "8")
		}
		if got, _ := checkoutWorkers.Load().(string); got != "8" {
			t.Errorf("git checkout checkout.workers = %q, want %q", got, "8")
		}
		requireGitConfigAbsent(t, tester.CheckoutDir(), "checkout.workers")
	})

	t.Run("respects global git config", func(t *testing.T) {
		t.Parallel()

		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()

		var sawInjected atomic.Bool
		git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
			if _, ok := envValue(i.Env, "GIT_CONFIG_COUNT"); ok {
				sawInjected.Store(true)
			}
			return nil
		})
		git.Expect().WithAnyArguments().AtLeastOnce()

		tester.RunAndCheck(t,
			"GOMAXPROCS=8",
			"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, "[checkout]\n\tworkers = 1\n"),
			"GIT_CONFIG_NOSYSTEM=1",
		)

		if sawInjected.Load() {
			t.Errorf("GIT_CONFIG_COUNT was injected despite global checkout.workers config")
		}
	})

	t.Run("respects checkout.workers in clone flags across clone and checkout", func(t *testing.T) {
		t.Parallel()

		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()

		var sawInjected atomic.Bool
		git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
			if _, ok := envValue(i.Env, "GIT_CONFIG_COUNT"); ok {
				sawInjected.Store(true)
			}
			return nil
		})
		git.Expect().WithAnyArguments().AtLeastOnce()

		tester.RunAndCheck(t,
			"GOMAXPROCS=8",
			"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, ""),
			"GIT_CONFIG_NOSYSTEM=1",
			"BUILDKITE_GIT_CLONE_FLAGS=-v -c checkout.workers=1",
		)

		if sawInjected.Load() {
			t.Errorf("GIT_CONFIG_COUNT was injected despite -c checkout.workers=1 in BUILDKITE_GIT_CLONE_FLAGS")
		}
	})

	t.Run("skips probe and injection when GOMAXPROCS is 1", func(t *testing.T) {
		t.Parallel()

		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()

		var sawProbe, sawInjected atomic.Bool
		git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
			if slices.Equal(i.Args, []string{"config", "--get", "checkout.workers"}) ||
				slices.Equal(i.Args, []string{"config", "--get-regexp", `^(checkout\.workers$|includeif\.)`}) {
				sawProbe.Store(true)
			}
			if _, ok := envValue(i.Env, "GIT_CONFIG_COUNT"); ok {
				sawInjected.Store(true)
			}
			return nil
		})
		git.Expect().WithAnyArguments().AtLeastOnce()

		tester.RunAndCheck(t,
			"GOMAXPROCS=1",
			"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, ""),
			"GIT_CONFIG_NOSYSTEM=1",
		)

		if sawProbe.Load() {
			t.Errorf("git config --get checkout.workers was probed when GOMAXPROCS=1")
		}
		if sawInjected.Load() {
			t.Errorf("GIT_CONFIG_COUNT was injected when GOMAXPROCS=1")
		}
	})

	t.Run("spawns real git checkout workers by default and honors sequential opt-out", func(t *testing.T) {
		t.Parallel()

		runWithConfig := func(t *testing.T, globalConfig string) bool {
			t.Helper()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			// Exceed Git's default checkout.thresholdForParallelism (100).
			for i := range 120 {
				name := fmt.Sprintf("files/f-%03d.txt", i)
				p := filepath.Join(tester.Repo.Path, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatalf("os.MkdirAll() error = %v", err)
				}
				if err := os.WriteFile(p, []byte("hello\n"), 0o600); err != nil {
					t.Fatalf("os.WriteFile() error = %v", err)
				}
			}
			if err := tester.Repo.Add("files"); err != nil {
				t.Fatalf("tester.Repo.Add() error = %v", err)
			}
			if err := tester.Repo.Commit("Add 120 files"); err != nil {
				t.Fatalf("tester.Repo.Commit() error = %v", err)
			}

			tester.RunAndCheck(t,
				"GOMAXPROCS=4",
				"GIT_TRACE=1",
				"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, globalConfig),
				"GIT_CONFIG_NOSYSTEM=1",
			)
			return strings.Contains(tester.Output, "checkout--worker")
		}

		if !runWithConfig(t, "") {
			t.Errorf("expected real git checkout--worker processes with default config")
		}
		if runWithConfig(t, "[checkout]\n\tworkers = 1\n") {
			t.Errorf("unexpected git checkout--worker processes when global config sets checkout.workers = 1")
		}
	})

	t.Run("respects includeIf gitdir config across fresh clone and checkout", func(t *testing.T) {
		t.Parallel()

		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()

		resolvedBuildDir, err := filepath.EvalSymlinks(tester.BuildDir)
		if err != nil {
			resolvedBuildDir = tester.BuildDir
		}
		includedCfg := writeGlobalConfig(t, "[checkout]\n\tworkers = 1\n")
		globalCfg := writeGlobalConfig(t, fmt.Sprintf("[includeIf \"gitdir:%s/\"]\n\tpath = %s\n",
			filepath.ToSlash(resolvedBuildDir),
			filepath.ToSlash(includedCfg),
		))

		var sawInjected atomic.Bool
		git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
			if _, ok := envValue(i.Env, "GIT_CONFIG_COUNT"); ok {
				sawInjected.Store(true)
			}
			return nil
		})
		git.Expect().WithAnyArguments().AtLeastOnce()

		tester.RunAndCheck(t,
			"GOMAXPROCS=8",
			"GIT_CONFIG_GLOBAL="+globalCfg,
			"GIT_CONFIG_NOSYSTEM=1",
		)

		if sawInjected.Load() {
			t.Errorf("GIT_CONFIG_COUNT was injected despite matching includeIf gitdir checkout.workers config")
		}
	})

	t.Run("injects workers on submodule update unless clone config sets it and leaves submodule foreach untouched", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("local submodule wiring is finicky on Windows temp dirs")
		}

		runCase := func(t *testing.T, cloneConfig string, wantUpdateInjected bool) {
			t.Helper()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			submoduleRepo, err := createTestGitRespository()
			if err != nil {
				t.Fatalf("createTestGitRespository() error = %v", err)
			}
			defer submoduleRepo.Close()

			out, err := tester.Repo.Execute("-c", "protocol.file.allow=always", "submodule", "add", submoduleRepo.Path)
			if err != nil {
				t.Fatalf("submodule add error = %v\nout = %s", err, out)
			}
			if out, err = tester.Repo.Execute("commit", "-am", "Add submodule"); err != nil {
				t.Fatalf("commit submodule error = %v\nout = %s", err, out)
			}

			var sawSubmoduleUpdate, sawSubmoduleForeach atomic.Bool
			var submoduleUpdateInjected, submoduleForeachInjected atomic.Bool
			git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
				if !slices.Contains(i.Args, "submodule") {
					return nil
				}
				_, injected := envValue(i.Env, "GIT_CONFIG_COUNT")
				if slices.Contains(i.Args, "update") {
					sawSubmoduleUpdate.Store(true)
					if injected {
						submoduleUpdateInjected.Store(true)
					}
				}
				if slices.Contains(i.Args, "foreach") {
					sawSubmoduleForeach.Store(true)
					if injected {
						submoduleForeachInjected.Store(true)
					}
				}
				return nil
			})
			git.Expect().WithAnyArguments().AtLeastOnce()

			tester.RunAndCheck(t,
				"GOMAXPROCS=8",
				"GIT_CONFIG_GLOBAL="+writeGlobalConfig(t, ""),
				"GIT_CONFIG_NOSYSTEM=1",
				"BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG="+cloneConfig,
			)

			if !sawSubmoduleUpdate.Load() {
				t.Fatalf("expected git submodule update to be invoked")
			}
			if !sawSubmoduleForeach.Load() {
				t.Fatalf("expected git submodule foreach to be invoked")
			}
			if got := submoduleUpdateInjected.Load(); got != wantUpdateInjected {
				t.Errorf("submodule update GIT_CONFIG_COUNT injected = %v, want %v (clone config %q)", got, wantUpdateInjected, cloneConfig)
			}
			if submoduleForeachInjected.Load() {
				t.Errorf("GIT_CONFIG_COUNT was injected on git submodule foreach (clone config %q)", cloneConfig)
			}
		}

		t.Run("default injects on update only", func(t *testing.T) {
			t.Parallel()
			runCase(t, "protocol.file.allow=always", true)
		})

		t.Run("respects checkout.workers in submodule clone config", func(t *testing.T) {
			t.Parallel()
			runCase(t, "protocol.file.allow=always,checkout.workers=1", false)
		})
	})
}

type subDirMatcher struct {
	dir string
}

func (mf subDirMatcher) Match(s string) (bool, string) {
	if filepath.Dir(filepath.Clean(s)) == mf.dir {
		return true, ""
	}
	return false, fmt.Sprintf("%q wasn't a sub directory of %q", s, mf.dir)
}

func (mf subDirMatcher) String() string {
	return fmt.Sprintf("subDirMatcher(%q)", mf.dir)
}

func matchSubDir(dir string) bintest.Matcher {
	return subDirMatcher{dir: filepath.Clean(dir)}
}
