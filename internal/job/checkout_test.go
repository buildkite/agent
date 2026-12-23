package job

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent/v4/internal/job/githttptest"
	"github.com/buildkite/agent/v4/internal/race"
	"github.com/buildkite/agent/v4/internal/shell"
)

// mustNewGitCheckoutAttempt returns e.newGitCheckoutAttempt(), failing the
// test if the executor's Git flag settings can't be split.
func mustNewGitCheckoutAttempt(t testing.TB, e *Executor) *gitCheckoutAttempt {
	t.Helper()
	attempt, err := e.newGitCheckoutAttempt()
	if err != nil {
		t.Fatalf("e.newGitCheckoutAttempt() error = %v", err)
	}
	return attempt
}

// setupCheckoutTestRepo prepares a githttptest server hosting a freshly
// initialised repository named projectName with a pushed "feature-branch". It
// configures a git identity (so no global git config is needed or created),
// allocates build and checkout directories, and points the executor at them via
// BuildPath, Repository and the BUILDKITE_BUILD_CHECKOUT_PATH env var. Cleanup
// is registered on t. It returns the server and the commit hash at the tip of
// feature-branch.
func setupCheckoutTestRepo(t *testing.T, e *Executor, projectName string) (*githttptest.Server, string) {
	t.Helper()

	// Configure a git identity so commits don't rely on (or create) a global
	// git config in the home directory.
	t.Setenv("GIT_AUTHOR_NAME", "Buildkite Agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Buildkite Agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@example.com")

	s := githttptest.NewServer()
	t.Cleanup(s.Close)

	if err := s.CreateRepository(projectName); err != nil {
		t.Fatalf("s.CreateRepository(%q) error = %v, want nil", projectName, err)
	}
	if out, err := s.InitRepository(projectName); err != nil {
		t.Fatalf("s.InitRepository(%q) error = %v, output: %s", projectName, err, string(out))
	}

	commit, out, err := s.PushBranch(projectName, "feature-branch")
	if err != nil {
		t.Fatalf("s.PushBranch(%q, feature-branch) error = %v, output: %s", projectName, err, string(out))
	}

	// os.MkdirTemp (with best-effort cleanup) rather than t.TempDir(): on
	// Windows, git child processes can hold handles past their exit, and
	// t.TempDir()'s strict cleanup would fail the test.
	buildDir, err := os.MkdirTemp("", "build-path-")
	if err != nil {
		t.Fatalf("os.MkdirTemp(build-path-) error = %v, want nil", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(buildDir) //nolint:errcheck // Best-effort cleanup.
	})

	checkoutDir, err := os.MkdirTemp("", "checkout-path-")
	if err != nil {
		t.Fatalf("os.MkdirTemp(checkout-path-) error = %v, want nil", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(checkoutDir) //nolint:errcheck // Best-effort cleanup.
	})

	e.BuildPath = buildDir
	e.Repository = s.RepoURL(projectName)
	e.shell.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutDir)
	if err := e.shell.Chdir(checkoutDir); err != nil {
		t.Fatal(err)
	}

	return s, commit
}

func TestDefaultCheckoutPhaseKeepsResultsOnCheckoutFailure(t *testing.T) {
	sh := shell.NewTestShell(t)
	e := &Executor{shell: sh, ExecutorConfig: ExecutorConfig{
		Branch:                "feature-branch",
		PullRequest:           "false",
		GitCommitVerification: GitCommitVerificationFailClosed,
		GitCheckoutFlags:      "--not-a-checkout-option",
		GitCleanFlags:         "-fdx",
		CleanCheckout:         true,
		GitMirrorsPath:        shortTempDir(t),
		GitMirrorsLockTimeout: 30,
	}}
	_, commit := setupCheckoutTestRepo(t, e, "checkout-partial-results")
	e.Commit = commit[:12]

	err := e.defaultCheckoutPhase(t.Context(), 0, remoteMirrorSource{})
	if err == nil || !strings.Contains(err.Error(), "checking out commit") {
		t.Fatalf("defaultCheckoutPhase() = %v, want a failure after verification", err)
	}
	if e.Commit != commit || !e.commitVerified {
		t.Errorf("commit after failure = %q (verified=%t), want %q verified", e.Commit, e.commitVerified, commit)
	}
	snapshot, _ := sh.Env.Get("BUILDKITE_REPO_MIRROR")
	if snapshot == "" || snapshot == expectedOnHostMirrorDir(e) || len(e.cleanupDirs) != 1 || e.cleanupDirs[0] != snapshot {
		t.Errorf("cleanup directories = %v, want only the attempt's mirror snapshot (mirror used: %q)", e.cleanupDirs, snapshot)
	}
}

// A successful attempt applies the mirror it used, even when that is no mirror,
// and the full SHA of an abbreviated commit.
func TestDefaultCheckoutPhaseAppliesMirrorAndResolvedCommit(t *testing.T) {
	sh := shell.NewTestShell(t)
	e := &Executor{shell: sh, ExecutorConfig: ExecutorConfig{
		Branch:               "feature-branch",
		GitCleanFlags:        "-fdx",
		GitMirrorsPath:       shortTempDir(t),
		GitMirrorsSkipUpdate: true, // with no mirror yet, the mirror step uses none
	}}
	_, commit := setupCheckoutTestRepo(t, e, "checkout-applies-results")
	e.Commit = commit[:12]
	sh.Env.Set("BUILDKITE_COMMIT", e.Commit)
	sh.Env.Set("BUILDKITE_AGENT_ACCESS_TOKEN", "token")
	sh.Env.Set("BUILDKITE_REPO_MIRROR", "stale-from-previous-attempt")

	if err := e.defaultCheckoutPhase(t.Context(), 0, remoteMirrorSource{}); err != nil {
		t.Fatalf("defaultCheckoutPhase() = %v, want nil", err)
	}
	if mirror, ok := sh.Env.Get("BUILDKITE_REPO_MIRROR"); !ok || mirror != "" {
		t.Errorf("BUILDKITE_REPO_MIRROR = %q (set=%t), want set and empty", mirror, ok)
	}
	if got := sh.Env.GetString("BUILDKITE_COMMIT", ""); got != commit {
		t.Errorf("BUILDKITE_COMMIT = %q, want %q", got, commit)
	}
}

// A missing PR head must not prevent fetching the build commit, including when
// it is hidden from all advertised refs (as can happen with fork PRs).
func TestDefaultCheckoutPhaseMissingPRHead(t *testing.T) {
	for _, mirrors := range []bool{false, true} {
		for _, test := range []struct{ name, mode, ref string }{
			{"same repository", GitCommitVerificationStrict, "refs/heads/feature-branch"},
			{"fork", GitCommitVerificationStrict, "refs/hidden/build"},
			{"fail-closed", GitCommitVerificationFailClosed, "refs/hidden/build"},
		} {
			t.Run(fmt.Sprintf("mirrors=%t/%s", mirrors, test.name), func(t *testing.T) {
				sh := shell.NewTestShell(t)
				e := &Executor{shell: sh, ExecutorConfig: ExecutorConfig{
					PullRequest: "124", PipelineProvider: "github",
					Branch: "feature-branch", GitCleanFlags: "-f -d -x",
					GitCommitVerification: test.mode, GitMirrorsLockTimeout: 30,
				}}
				const project = "missing-pr-head"
				s, commit := setupCheckoutTestRepo(t, e, project)
				// Keep only main in the existing mirror, so the update must fetch
				// the build commit rather than take the already-present fast path.
				runGitForMirrorTest(t, "", "push", s.RepoURL(project), ":refs/heads/feature-branch")
				if mirrors {
					e.GitMirrorsPath = t.TempDir()
					cloneOnHostMirrorToPath(t, e.Repository, expectedOnHostMirrorDir(e))
				}
				if out, err := s.CreateRef(project, test.ref, commit); err != nil {
					t.Fatalf("CreateRef: %v\n%s", err, out)
				}
				for key, value := range map[string]string{
					"uploadpack.hideRefs": "refs/hidden/", "uploadpack.allowAnySHA1InWant": "true",
				} {
					if err := s.ConfigureRepository(project, key, value); err != nil {
						t.Fatal(err)
					}
				}
				e.Commit = commit
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				err := e.defaultCheckoutPhase(ctx, 1, remoteMirrorSource{})
				if test.mode == GitCommitVerificationFailClosed {
					if !errors.Is(err, ErrCommitVerificationUnavailable) {
						t.Fatalf("defaultCheckoutPhase() = %v, want verification unavailable for PR", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("defaultCheckoutPhase() = %v, want successful pinned checkout", err)
				}
				got, err := sh.Command("git", "rev-parse", "HEAD").RunAndCaptureStdout(t.Context())
				if err != nil || strings.TrimSpace(got) != commit {
					t.Fatalf("checkout HEAD = %q, %v; want %s", got, err, commit)
				}
				if mirrors && !hasGitCommit(t.Context(), sh, expectedOnHostMirrorDir(e), commit) {
					t.Fatal("mirror update did not obtain build commit")
				}
			})
		}
	}
}

func TestDefaultCheckoutPhaseMissingPRHeadCommitFallback(t *testing.T) {
	for _, test := range []struct {
		name, ref   string
		shortCommit bool
	}{
		{"short branch commit", "refs/heads/feature-branch", true},
		{"short tag commit", "refs/tags/build-commit", true},
		{"unadvertised ancestor", "refs/heads/feature-branch", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			sh := shell.NewTestShell(t)
			e := &Executor{shell: sh, ExecutorConfig: ExecutorConfig{
				PullRequest: "124", PipelineProvider: "github",
				Branch: "feature-branch", GitCleanFlags: "-f -d -x",
				GitCommitVerification: GitCommitVerificationStrict, CheckoutAttempts: 1,
			}}
			const project = "pr-commit-fallback"
			s, commit := setupCheckoutTestRepo(t, e, project)
			tip := commit
			if !test.shortCommit {
				// Protocol v0 rejects direct SHA requests for ancestors of an
				// advertised branch when upload-pack lacks the capability.
				sh.Env.Set("GIT_CONFIG_COUNT", "1")
				sh.Env.Set("GIT_CONFIG_KEY_0", "protocol.version")
				sh.Env.Set("GIT_CONFIG_VALUE_0", "0")
				history := cloneExistingCheckoutForRemoteMirrorTest(t, e.Repository)
				runGitForMirrorTest(t, history, "checkout", "--detach", commit)
				runGitForMirrorTest(t, history, "commit", "--allow-empty", "-m", "Advance branch beyond build commit")
				runGitForMirrorTest(t, history, "push", "origin", "HEAD:refs/heads/feature-branch")
				tip = gitOutputForRemoteCheckoutTest(t, history, "rev-parse", "HEAD")
			}
			// Start with a checkout that lacks the build commit. Only the
			// heads-and-tags fallback can obtain it when direct fetching fails.
			runGitForMirrorTest(t, "", "push", e.Repository, ":refs/heads/feature-branch")
			checkout, _ := sh.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
			runGitForMirrorTest(t, "", "clone", e.Repository, checkout)
			if err := exec.Command("git", "-C", checkout, "cat-file", "-e", commit).Run(); err == nil {
				t.Fatal("checkout already contains build commit")
			}
			if out, err := s.CreateRef(project, test.ref, tip); err != nil {
				t.Fatalf("CreateRef: %v\n%s", err, out)
			}
			e.Commit = commit
			if test.shortCommit {
				e.Commit = commit[:12]
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := e.checkout(ctx, e.defaultCheckoutWithMirror(remoteMirrorSource{url: e.GitRemoteMirrorURL})); err != nil {
				t.Fatalf("checkout() = %v, want successful pinned checkout in one attempt", err)
			}
			got, err := sh.Command("git", "rev-parse", "HEAD").RunAndCaptureStdout(t.Context())
			if err != nil || strings.TrimSpace(got) != commit {
				t.Fatalf("checkout HEAD = %q, %v; want %s", got, err, commit)
			}
		})
	}
}

func TestDefaultCheckoutPhaseDelayedPRHeadAfterCommitFetchFails(t *testing.T) {
	for _, shortCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("shortCommit=%t", shortCommit), func(t *testing.T) {
			sh := shell.NewTestShell(t)
			// Protocol v0 rejects an unadvertised SHA before the PR ref exists.
			sh.Env.Set("GIT_CONFIG_COUNT", "1")
			sh.Env.Set("GIT_CONFIG_KEY_0", "protocol.version")
			sh.Env.Set("GIT_CONFIG_VALUE_0", "0")
			e := &Executor{shell: sh, ExecutorConfig: ExecutorConfig{
				PullRequest: "124", PipelineProvider: "github", Branch: "feature-branch",
				GitCleanFlags: "-f -d -x", GitMirrorsPath: t.TempDir(),
				GitMirrorsLockTimeout: 30, CheckoutAttempts: 1,
			}}
			const project = "delayed-pr-head"
			s, commit := setupCheckoutTestRepo(t, e, project)
			if out, err := s.CreateRef(project, "refs/hidden/build", commit); err != nil {
				t.Fatalf("CreateRef: %v\n%s", err, out)
			}
			runGitForMirrorTest(t, "", "push", s.RepoURL(project), ":refs/heads/feature-branch")
			if err := s.ConfigureRepository(project, "uploadpack.hideRefs", "refs/hidden/"); err != nil {
				t.Fatal(err)
			}

			var advertisements atomic.Int32
			published := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.Config.Handler.ServeHTTP(w, r)
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs") && advertisements.Add(1) == 3 {
					// The initial PR fetch and direct commit fetch have failed.
					// Publish only after another missing-ref advertisement, so
					// recovery must actually wait and retry the PR ref.
					_, err := s.CreateRef(project, "refs/pull/124/head", commit)
					published <- err
				}
			}))
			t.Cleanup(server.Close)
			e.Repository = server.URL + "/" + project + ".git"
			cloneOnHostMirrorToPath(t, e.Repository, expectedOnHostMirrorDir(e))
			advertisements.Store(0)
			e.Commit = commit
			if shortCommit {
				e.Commit = commit[:12]
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if err := e.checkout(ctx, e.defaultCheckoutWithMirror(remoteMirrorSource{url: e.GitRemoteMirrorURL})); err != nil {
				t.Fatalf("checkout() = %v, want delayed PR ref recovery in one checkout attempt", err)
			}
			select {
			case err := <-published:
				if err != nil {
					t.Fatalf("publishing delayed PR ref: %v", err)
				}
			default:
				t.Fatal("checkout succeeded before the PR ref was published")
			}
			got, err := sh.Command("git", "rev-parse", "HEAD").RunAndCaptureStdout(ctx)
			if err != nil || strings.TrimSpace(got) != commit {
				t.Fatalf("checkout HEAD = %q, %v; want %s", got, err, commit)
			}
			if !hasGitCommit(ctx, sh, expectedOnHostMirrorDir(e), commit) {
				t.Fatal("mirror update did not obtain the delayed PR commit")
			}
		})
	}
}

func TestPRHeadFetchRecoveryErrors(t *testing.T) {
	for _, mirrors := range []bool{false, true} {
		for _, failure := range []string{"missing commit", "HTTP error", "unknown commit", "custom refspec"} {
			t.Run(fmt.Sprintf("mirrors=%t/%s", mirrors, failure), func(t *testing.T) {
				canonical := newOnHostMirrorHTTPRepo(t, "canonical")
				e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), "HEAD")
				e.PullRequest = "124"
				e.PipelineProvider = "github"
				gitDir := ".git"
				if mirrors {
					gitDir = expectedOnHostMirrorDir(e)
					cloneOnHostMirrorToPath(t, e.Repository, gitDir)
				} else {
					checkout := cloneExistingCheckoutForRemoteMirrorTest(t, e.Repository)
					if err := e.shell.Chdir(checkout); err != nil {
						t.Fatal(err)
					}
				}
				commit, _, err := canonical.PushBranch("canonical", "feature-branch")
				if err != nil {
					t.Fatal(err)
				}
				e.Commit = commit
				switch failure {
				case "missing commit":
					e.Commit = strings.Repeat("0", 40)
				case "HTTP error":
					// If an arbitrary fetch failure triggered commit recovery,
					// the next request would succeed and mask this real error.
					canonical.FailNextRequests(1)
				case "unknown commit":
					e.Commit = "HEAD"
				case "custom refspec":
					e.RefSpec = "refs/custom/missing"
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				if mirrors {
					_, err = mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(ctx, e.Repository, nil)
				} else {
					err = mustNewGitCheckoutAttempt(t, e).fetchSource(ctx, false, nil)
				}
				if err == nil {
					t.Fatal("fetch succeeded, want failure preserved")
				}
				if failure == "missing commit" {
					if mirrors {
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("fetch error = %v, want deadline waiting for missing PR ref", err)
						}
					} else {
						var gerr *gitError
						if !errors.As(err, &gerr) || gerr.Type != gitErrorFetchRefNotOnRemote {
							t.Fatalf("fetch error = %v, want commit not on remote", err)
						}
					}
				}
				if hasGitCommit(t.Context(), e.shell, gitDir, commit) {
					t.Fatal("failed fetch unexpectedly obtained the build commit")
				}
			})
		}
	}
}

func TestDefaultCheckoutPhase(t *testing.T) {
	ctx := t.Context()

	shell, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	tests := []struct {
		name        string
		executor    *Executor
		projectName string
		checkoutDir string
		refSpec     string
		// When resolveCommit is true, the executor's Commit is set to the actual
		// commit hash pushed to the test repo (instead of "HEAD") to exercise
		// the "known commit" fetch code paths.
		resolveCommit bool
	}{
		{
			name: "Default checkout phase with HEAD commit",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					Commit:        "HEAD",
					Branch:        "main",
					CleanCheckout: false,
					GitCleanFlags: "-f -d -x",
				},
			},
			projectName: "project-name-head",
		},
		{
			name: "Default checkout phase with specific commit",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					// Commit is intentionally unset here; resolveCommit sets it
					// to the real pushed hash at runtime.
					Branch:        "feature-branch",
					CleanCheckout: false,
					GitCleanFlags: "-f -d -x",
				},
			},
			projectName:   "project-name-specific-commit",
			resolveCommit: true,
		},
		{
			name: "Default checkout phase with custom refspec",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					Commit:                       "HEAD",
					Branch:                       "main",
					CleanCheckout:                false,
					GitCleanFlags:                "-f -d -x",
					RefSpec:                      "refs/custom",
					PullRequest:                  "124",
					PipelineProvider:             "github",
					PullRequestHeadCommit:        "not-the-head",
					PullRequestUsingMergeRefspec: true,
				},
			},
			projectName: "project-name-refspec",
			refSpec:     "refs/custom",
		},
		{
			name: "Default checkout phase with pull request",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					PullRequest:           "124",
					PullRequestHeadCommit: "not-the-head",
					Commit:                "HEAD",
					Branch:                "main",
					CleanCheckout:         false,
					GitCleanFlags:         "-f -d -x",
					PipelineProvider:      "github",
				},
			},
			projectName: "project-name-pull-request",
			refSpec:     "refs/pull/124/head",
		},
		{
			name: "Default checkout phase with pull request using merge refspec",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					PullRequest:                  "124",
					Commit:                       "HEAD",
					Branch:                       "main",
					CleanCheckout:                false,
					GitCleanFlags:                "-f -d -x",
					PipelineProvider:             "github",
					PullRequestUsingMergeRefspec: true,
				},
			},
			projectName: "project-name-pull-request",
			refSpec:     "refs/pull/124/merge",
		},
		{
			name: "Default checkout phase with pull request and known commit (typical case)",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					PullRequest:      "124",
					Branch:           "feature-branch",
					CleanCheckout:    false,
					GitCleanFlags:    "-f -d -x",
					PipelineProvider: "github",
				},
			},
			projectName:   "project-name-pull-request-known-commit",
			refSpec:       "refs/pull/124/head",
			resolveCommit: true,
		},
		{
			name: "Default checkout phase with pull request using merge refspec and known commit",
			executor: &Executor{
				shell: shell,
				ExecutorConfig: ExecutorConfig{
					PullRequest:                  "124",
					Branch:                       "feature-branch",
					CleanCheckout:                false,
					GitCleanFlags:                "-f -d -x",
					PipelineProvider:             "github",
					PullRequestHeadCommit:        "not-the-head",
					PullRequestUsingMergeRefspec: true,
				},
			},
			projectName:   "project-name-pull-request-merge-known-commit",
			refSpec:       "refs/pull/124/merge",
			resolveCommit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, commit := setupCheckoutTestRepo(t, tt.executor, tt.projectName)

			if tt.refSpec != "" {
				if out, err := s.CreateRef(tt.projectName, tt.refSpec, commit); err != nil {
					t.Fatalf("s.CreateRef(%q, %q) error = %v, output: %s", tt.projectName, tt.refSpec, err, string(out))
				}
			}

			if tt.resolveCommit {
				tt.executor.Commit = commit
			}

			if err := tt.executor.defaultCheckoutPhase(ctx, 1, remoteMirrorSource{}); err != nil {
				t.Fatalf("tt.executor.defaultCheckoutPhase(ctx, 1) error = %v, want nil", err)
			}
		})
	}
}

// Quotes are legal in git ref names, so a Commit=HEAD build must fetch its
// branch name as given. Word-splitting turns he'll'o into hello, which exists
// here at a different commit, and fails to parse release'candidate at all.
func TestDefaultCheckoutPhaseWithQuoteInBranchName(t *testing.T) {
	for _, branch := range []string{"he'll'o", "release'candidate"} {
		for _, mirrors := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mirrors=%t", branch, mirrors), func(t *testing.T) {
				sh, err := shell.New()
				if err != nil {
					t.Fatalf("shell.New() error = %v, want nil", err)
				}
				e := &Executor{
					shell: sh,
					ExecutorConfig: ExecutorConfig{
						Commit:                "HEAD",
						Branch:                branch,
						GitCleanFlags:         "-f -d -x",
						GitMirrorsLockTimeout: 30,
					},
				}
				const projectName = "project-quoted-branch"
				s, branchTip := setupCheckoutTestRepo(t, e, projectName)

				var mirror string
				if mirrors {
					// Mirror the repository before the branch exists, so only
					// the job's mirror update can bring it in.
					e.GitMirrorsPath = shortTempDir(t)
					mirror = expectedOnHostMirrorDir(e)
					runGitForMirrorTest(t, "", "clone", "--mirror", e.Repository, mirror)
				}

				mainTip, _, _ := strings.Cut(gitOutputForRemoteCheckoutTest(t, "", "ls-remote", e.Repository, "refs/heads/main"), "\t")
				refs := map[string]string{
					"refs/heads/" + branch:                              branchTip,
					"refs/heads/" + strings.ReplaceAll(branch, "'", ""): mainTip,
				}
				for ref, commit := range refs {
					if out, err := s.CreateRef(projectName, ref, commit); err != nil {
						t.Fatalf("s.CreateRef(%q, %q) error = %v, output: %s", ref, commit, err, out)
					}
				}

				if err := e.defaultCheckoutPhase(t.Context(), 1, remoteMirrorSource{}); err != nil {
					t.Fatalf("e.defaultCheckoutPhase(ctx, 1) error = %v, want nil", err)
				}

				checkoutDir, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
				if got := gitOutputForRemoteCheckoutTest(t, checkoutDir, "rev-parse", "HEAD"); got != branchTip {
					t.Errorf("checkout HEAD = %q, want %q (main = %q)", got, branchTip, mainTip)
				}
				if mirrors {
					if got := gitOutputForMirrorTest(t, mirror, "rev-parse", "refs/heads/"+branch); got != branchTip {
						t.Errorf("mirror refs/heads/%s = %q, want %q", branch, got, branchTip)
					}
				}
			})
		}
	}
}

// git resolves a bare name against refs/tags/ before refs/heads/, so a
// Commit=HEAD build fetching its bare branch name would build a tag that shares
// the name. A branch build must get the branch, a tag build (BUILDKITE_TAG) the
// tag, and a build naming a tag in BUILDKITE_BRANCH alone must still find it.
func TestDefaultCheckoutPhaseWithSameNamedBranchAndTag(t *testing.T) {
	for _, test := range []struct {
		name       string
		tag        string // BUILDKITE_TAG
		branch     bool   // whether refs/heads/release exists; refs/tags/release always does
		wantTag    bool   // whether the build should check out the tag rather than the branch
		translated bool   // whether git translates its messages
	}{
		{name: "branch with same-named tag", branch: true},
		{name: "tag build", tag: "release", wantTag: true},
		{name: "tag build with same-named branch", tag: "release", branch: true, wantTag: true},
		{name: "tag named by branch", wantTag: true},
		// Finding no branch is recognised by git's English error text.
		{name: "tag named by branch with translated git", wantTag: true, translated: true},
	} {
		for _, mirrors := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mirrors=%t", test.name, mirrors), func(t *testing.T) {
				sh, err := shell.New()
				if err != nil {
					t.Fatalf("shell.New() error = %v, want nil", err)
				}
				e := &Executor{
					shell: sh,
					ExecutorConfig: ExecutorConfig{
						Commit:                "HEAD",
						Branch:                "release",
						Tag:                   test.tag,
						GitCleanFlags:         "-f -d -x",
						GitMirrorsLockTimeout: 30,
					},
				}
				const projectName = "project-branch-and-tag"
				s, branchTip := setupCheckoutTestRepo(t, e, projectName)

				var mirror string
				if mirrors {
					// Mirror the repository before the refs exist, so only the
					// job's mirror update can bring them in.
					e.GitMirrorsPath = shortTempDir(t)
					mirror = expectedOnHostMirrorDir(e)
					runGitForMirrorTest(t, "", "clone", "--mirror", e.Repository, mirror)
				}

				tagTip, _, _ := strings.Cut(gitOutputForRemoteCheckoutTest(t, "", "ls-remote", e.Repository, "refs/heads/main"), "\t")
				refs := map[string]string{"refs/tags/release": tagTip}
				if test.branch {
					refs["refs/heads/release"] = branchTip
				}
				for ref, commit := range refs {
					if out, err := s.CreateRef(projectName, ref, commit); err != nil {
						t.Fatalf("s.CreateRef(%q, %q) error = %v, output: %s", ref, commit, err, out)
					}
				}

				if test.translated {
					// LANGUAGE has no effect in the C locale, but does in C.UTF-8.
					translated := []string{"LC_ALL=C.UTF-8", "LANGUAGE=fr"}
					scratch := shortTempDir(t)
					runGitForMirrorTest(t, "", "init", "--quiet", scratch)
					cmd := exec.Command("git", "fetch", e.Repository, "refs/heads/release")
					cmd.Dir = scratch
					cmd.Env = append(os.Environ(), translated...)
					if out, _ := cmd.CombinedOutput(); strings.Contains(string(out), "couldn't find remote ref") {
						t.Skipf("git does not translate its messages here: %s", out)
					}
					for _, kv := range translated {
						name, value, _ := strings.Cut(kv, "=")
						e.shell.Env.Set(name, value)
					}
				}

				if err := e.defaultCheckoutPhase(t.Context(), 1, remoteMirrorSource{}); err != nil {
					t.Fatalf("e.defaultCheckoutPhase(ctx, 1) error = %v, want nil", err)
				}

				want := branchTip
				if test.wantTag {
					want = tagTip
				}
				checkoutDir, _ := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
				if got := gitOutputForRemoteCheckoutTest(t, checkoutDir, "rev-parse", "HEAD"); got != want {
					t.Errorf("checkout HEAD = %q, want %q (branch = %q, tag = %q)", got, want, branchTip, tagTip)
				}
				if mirrors {
					// The mirror's FETCH_HEAD names the commit whose LFS objects
					// the mirror prefetches.
					if got := gitOutputForMirrorTest(t, mirror, "rev-parse", "FETCH_HEAD"); got != want {
						t.Errorf("mirror FETCH_HEAD = %q, want %q (branch = %q, tag = %q)", got, want, branchTip, tagTip)
					}
					if !test.wantTag {
						if got := gitOutputForMirrorTest(t, mirror, "rev-parse", "refs/heads/release"); got != branchTip {
							t.Errorf("mirror refs/heads/release = %q, want %q", got, branchTip)
						}
					}
				}
			})
		}
	}
}

func TestCommitSecondParent(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		commit string
		want   string
		ok     bool
	}{
		{
			name:   "merge commit",
			commit: "tree tree-id\nparent base-id\nparent head-id\nauthor Example\n\nMessage\n",
			want:   "head-id",
			ok:     true,
		},
		{
			name:   "non-merge commit",
			commit: "tree tree-id\nparent base-id\nauthor Example\n\nparent fake-head-in-message\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := commitSecondParent(test.commit)
			if got != test.want || ok != test.ok {
				t.Errorf("commitSecondParent() = (%q, %t), want (%q, %t)", got, ok, test.want, test.ok)
			}
		})
	}
}

func TestPrepareGitSSHKey(t *testing.T) {
	t.Parallel()

	sh, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	t.Run("no key configured", func(t *testing.T) {
		executor := &Executor{shell: sh}

		sshKeyPath, cleanup, err := mustNewGitCheckoutAttempt(t, executor).prepareGitSSHKey()
		if err != nil {
			t.Fatalf("executor.prepareGitSSHKey() error = %v, want nil", err)
		}
		if sshKeyPath != "" {
			t.Fatalf("executor.prepareGitSSHKey() path = %q, want empty", sshKeyPath)
		}
		if cleanup != nil {
			t.Fatal("executor.prepareGitSSHKey() cleanup != nil, want nil")
		}
	})

	t.Run("creates key file, augments GIT_SSH_COMMAND, and restores environment", func(t *testing.T) {
		checkoutParent := t.TempDir()
		checkoutPath := filepath.Join(checkoutParent, "checkout")
		sh.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutPath)
		sh.Env.Set("GIT_SSH_COMMAND", "ssh -F ~/.ssh/config")

		executor := &Executor{
			shell: sh,
			ExecutorConfig: ExecutorConfig{
				GitSSHKey:    "super-secret-key",
				PipelineSlug: "test/pipeline",
			},
		}

		sshKeyPath, cleanup, err := mustNewGitCheckoutAttempt(t, executor).prepareGitSSHKey()
		if err != nil {
			t.Fatalf("executor.prepareGitSSHKey() error = %v, want nil", err)
		}
		if cleanup == nil {
			t.Fatal("executor.prepareGitSSHKey() cleanup = nil, want non-nil")
		}
		sshKeyDir := filepath.Dir(sshKeyPath)
		if got, want := filepath.Dir(sshKeyDir), checkoutParent; got != want {
			t.Fatalf("filepath.Dir(sshKeyDir) = %q, want %q", got, want)
		}
		if matched, err := filepath.Match(filepath.Join(checkoutParent, ".buildkite-ssh-key-test-pipeline-*"), sshKeyDir); err != nil || !matched {
			t.Fatalf("sshKeyDir = %q, want buildkite ssh key pattern match (err=%v)", sshKeyDir, err)
		}
		contents, err := os.ReadFile(sshKeyPath)
		if err != nil {
			t.Fatalf("os.ReadFile(%q) error = %v, want nil", sshKeyPath, err)
		}
		if got, want := string(contents), "super-secret-key\n"; got != want {
			t.Fatalf("ssh key contents = %q, want %q", got, want)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(sshKeyPath)
			if err != nil {
				t.Fatalf("os.Stat(%q) error = %v, want nil", sshKeyPath, err)
			}
			if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
				t.Fatalf("ssh key permissions = %o, want %o", got, want)
			}
			dirInfo, err := os.Stat(sshKeyDir)
			if err != nil {
				t.Fatalf("os.Stat(%q) error = %v, want nil", sshKeyDir, err)
			}
			if got, want := dirInfo.Mode().Perm(), os.FileMode(0o700); got != want {
				t.Fatalf("ssh key directory permissions = %o, want %o", got, want)
			}
		}
		if got, want := sh.Env.GetString("GIT_SSH_COMMAND", ""), gitSSHCommandForKeyFile(sshKeyPath, "ssh -F ~/.ssh/config"); got != want {
			t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, want)
		}

		if err := cleanup(); err != nil {
			t.Fatalf("cleanup() error = %v, want nil", err)
		}
		if _, err := os.Stat(sshKeyDir); !os.IsNotExist(err) {
			t.Fatalf("os.Stat(%q) error = %v, want not exist", sshKeyDir, err)
		}
		if got, want := sh.Env.GetString("GIT_SSH_COMMAND", ""), "ssh -F ~/.ssh/config"; got != want {
			t.Fatalf("restored GIT_SSH_COMMAND = %q, want %q", got, want)
		}
	})

	t.Run("creates key file with default ssh command when none exists", func(t *testing.T) {
		checkoutParent := t.TempDir()
		checkoutPath := filepath.Join(checkoutParent, "checkout")
		sh.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutPath)
		sh.Env.Remove("GIT_SSH_COMMAND")

		executor := &Executor{
			shell: sh,
			ExecutorConfig: ExecutorConfig{
				GitSSHKey: "super-secret-key",
			},
		}

		sshKeyPath, cleanup, err := mustNewGitCheckoutAttempt(t, executor).prepareGitSSHKey()
		if err != nil {
			t.Fatalf("executor.prepareGitSSHKey() error = %v, want nil", err)
		}
		if cleanup == nil {
			t.Fatal("executor.prepareGitSSHKey() cleanup = nil, want non-nil")
		}
		if got, want := sh.Env.GetString("GIT_SSH_COMMAND", ""), gitSSHCommandForKeyFile(sshKeyPath, ""); got != want {
			t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, want)
		}

		if err := cleanup(); err != nil {
			t.Fatalf("cleanup() error = %v, want nil", err)
		}
		if _, exists := sh.Env.Get("GIT_SSH_COMMAND"); exists {
			t.Fatal("GIT_SSH_COMMAND was restored, want unset")
		}
	})
}

func TestGitSSHCommandForKeyFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		previous string
		want     string
	}{
		{
			name: "posix path, no previous command",
			path: "/home/buildkite-agent/builds/agent-1/.buildkite-ssh-key-1234/id",
			want: "ssh -i '/home/buildkite-agent/builds/agent-1/.buildkite-ssh-key-1234/id' -o IdentitiesOnly=yes",
		},
		{
			name:     "posix path, with previous command",
			path:     "/home/buildkite-agent/builds/agent-1/.buildkite-ssh-key-1234/id",
			previous: "ssh -F ~/.ssh/config",
			want:     "ssh -F ~/.ssh/config -i '/home/buildkite-agent/builds/agent-1/.buildkite-ssh-key-1234/id' -o IdentitiesOnly=yes",
		},
		{
			// GIT_SSH_COMMAND is parsed by git's bundled POSIX-style shell on
			// every OS, including Windows (via MSYS2 sh.exe), not by cmd.exe.
			// The backslashes in a Windows path must survive inside single
			// quotes, or the identity file path is corrupted.
			name: "windows path preserves backslashes",
			path: `D:\buildkite-agent\builds\agent-1\.buildkite-ssh-key-1234\id`,
			want: `ssh -i 'D:\buildkite-agent\builds\agent-1\.buildkite-ssh-key-1234\id' -o IdentitiesOnly=yes`,
		},
		{
			name: "path with single quote is escaped",
			path: "/home/o'brien/.buildkite-ssh-key/id",
			want: `ssh -i '/home/o'\''brien/.buildkite-ssh-key/id' -o IdentitiesOnly=yes`,
		},
		{
			name: "path with single quote is escaped - windows",
			path: `C:\Users\o'brien\buildkite-agent\builds\agent-1\.buildkite-ssh-key-1234\id`,
			want: `ssh -i 'C:\Users\o'\''brien\buildkite-agent\builds\agent-1\.buildkite-ssh-key-1234\id' -o IdentitiesOnly=yes`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := gitSSHCommandForKeyFile(tc.path, tc.previous); got != tc.want {
				t.Fatalf("gitSSHCommandForKeyFile(%q, %q) = %q, want %q", tc.path, tc.previous, got, tc.want)
			}
		})
	}
}

func TestDefaultCheckoutPhase_CleansUpGitSSHKeyOnError(t *testing.T) {
	t.Parallel()

	sh, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	checkoutParent := t.TempDir()
	checkoutPath := filepath.Join(checkoutParent, "checkout")
	sh.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutPath)

	executor := &Executor{
		shell: sh,
		ExecutorConfig: ExecutorConfig{
			Repository:    filepath.Join(checkoutParent, "does-not-exist.git"),
			Commit:        "HEAD",
			Branch:        "main",
			GitCleanFlags: "-fdq",
			GitSSHKey:     "super-secret-key",
			PipelineSlug:  "test-pipeline",
		},
	}
	t.Cleanup(func() {
		if executor.checkoutDir.root != nil {
			_ = executor.checkoutDir.root.Close()
			executor.checkoutDir.root = nil
		}
	})

	if err := executor.checkoutDir.create(sh, checkoutPath); err != nil {
		t.Fatal(err)
	}
	if err := executor.defaultCheckoutPhase(t.Context(), 1, remoteMirrorSource{}); err == nil {
		t.Fatal("executor.defaultCheckoutPhase(t.Context(), 1) error = nil, want non-nil")
	}

	matches, err := filepath.Glob(filepath.Join(checkoutParent, ".buildkite-ssh-key-*"))
	if err != nil {
		t.Fatalf("filepath.Glob() error = %v, want nil", err)
	}
	if len(matches) != 0 {
		t.Fatalf("ssh key files left behind: %v", matches)
	}
}

// TestDefaultCheckoutPhase_MergeRefspecFailsFast checks that a missing PR
// merge ref fails immediately instead of being retried (~2min). The retried
// pr-head case is covered by TestDefaultCheckoutPhase_DelayedRefCreation.
func TestDefaultCheckoutPhase_MergeRefspecFailsFast(t *testing.T) {
	ctx := t.Context()

	shell, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	executor := &Executor{
		shell: shell,
		ExecutorConfig: ExecutorConfig{
			// The merge ref refs/pull/999/merge is never created, so the fetch
			// must fail. With Commit == "HEAD" this takes the gitFetch path
			// where retry is false for a merge refspec, so it fails fast.
			PullRequest:                  "999",
			Commit:                       "HEAD",
			Branch:                       "main",
			CleanCheckout:                false,
			GitCleanFlags:                "-f -d -x",
			PipelineProvider:             "github",
			PullRequestUsingMergeRefspec: true,
		},
	}

	setupCheckoutTestRepo(t, executor, "project-name-merge-fail-fast")

	// A single failed fetch takes milliseconds; the retry path (pr-head) would
	// take ~2m17s. A generous threshold cleanly distinguishes "did not retry"
	// from "retried" without being flaky.
	const maxDuration = 60 * time.Second
	start := time.Now()
	err = executor.defaultCheckoutPhase(ctx, 1, remoteMirrorSource{})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("executor.defaultCheckoutPhase(ctx, 1) error = nil, want non-nil (missing merge ref)")
	}
	if elapsed >= maxDuration {
		t.Fatalf("executor.defaultCheckoutPhase(ctx, 1) took %s, want < %s — merge refspec should not be retried", elapsed, maxDuration)
	}

	const wantHint = "This is possibly due to a merge conflict, or GitHub being unable to create the merge ref automatically"
	if !strings.Contains(err.Error(), wantHint) {
		t.Fatalf("executor.defaultCheckoutPhase(ctx, 1) error = %q, want it to contain %q", err.Error(), wantHint)
	}
}

func TestCheckoutRetryDecision(t *testing.T) {
	t.Parallel()

	failure := errors.New("checkout error")
	signal := &shell.ExitError{Code: -1, Err: errors.New("signal: terminated")}
	for _, tt := range []struct {
		name     string
		err      error
		ctxErr   error
		stop     bool
		clean    bool
		warning  string
		exitCode int // Zero means no error override.
	}{
		{name: "disproven commit beats timeout", err: errors.Join(ErrCommitVerificationFailed, errCheckoutAttemptTimedOut), stop: true},
		{name: "missing base branch", err: errNoBaseBranchToFetch, stop: true},
		{name: "fetch writes no ref", err: errBaseBranchFetchWritesNoRef, stop: true},
		{name: "append fetch head", err: errAppendFetchHead, stop: true},
		{name: "timeout beats unavailable verification and signal", err: errors.Join(errCheckoutAttemptTimedOut, ErrCommitVerificationUnavailable, signal), clean: true},
		{name: "verification unavailable", err: ErrCommitVerificationUnavailable, stop: true},
		{
			name:  "HEAD verification source fetch retries cleanly",
			err:   errors.Join(ErrCommitVerificationUnavailable, &gitError{error: failure, Type: gitErrorFetchRetryClean}),
			clean: true,
		},
		{name: "signal", err: signal, stop: true, warning: "Checkout was interrupted by a signal"},
		{
			name: "lock timeout", err: fmt.Errorf("mirror setup: %w", ErrTimedOutAcquiringLock{Name: "mirror", Err: failure}),
			stop: true, warning: "Checkout could not acquire the mirror lock before timing out", exitCode: 94,
		},
		{
			name: "unsafe fetch state beats both cancellations", err: &gitError{error: context.Canceled, Type: gitErrorFetchRetryClean},
			ctxErr: context.Canceled, clean: true,
		},
		{
			name: "terminal unsafe fetch still cleans", err: &gitError{error: failure, Type: gitErrorFetchRetryClean, stopCheckoutRetry: true},
			stop: true, clean: true,
		},
		{
			name: "attempt cancellation beats parent cancellation", err: fmt.Errorf("checkout: %w", context.Canceled),
			ctxErr: context.Canceled, stop: true, warning: "Checkout was cancelled",
		},
		{
			name: "parent cancellation beats ordinary Git cleanup", err: &gitError{error: failure, Type: gitErrorClone},
			ctxErr: context.Canceled, stop: true, warning: "Checkout was cancelled due to context cancellation",
		},
		{name: "clone failure cleans", err: &gitError{error: failure, Type: gitErrorClone}, clean: true},
		{name: "terminal clone failure still cleans", err: &gitError{error: failure, Type: gitErrorClone, stopCheckoutRetry: true}, stop: true, clean: true},
		{name: "ordinary fetch keeps checkout", err: &gitError{error: failure, Type: gitErrorFetch}},
		{name: "terminal ordinary fetch stops", err: &gitError{error: failure, Type: gitErrorFetch, stopCheckoutRetry: true}, stop: true},
		{name: "unknown error cleans", err: failure, clean: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyCheckoutAttemptError(tt.ctxErr, tt.err)
			if got.stopRetry != tt.stop || got.cleanWorkdir != tt.clean || got.warning != tt.warning {
				t.Errorf("classification = (stop %t, clean %t, warning %q), want (%t, %t, %q)",
					got.stopRetry, got.cleanWorkdir, got.warning, tt.stop, tt.clean, tt.warning)
			}
			if tt.exitCode == 0 {
				if got.overrideErr != nil {
					t.Errorf("error override = %v, want nil", got.overrideErr)
				}
			} else if shell.ExitCode(got.overrideErr) != tt.exitCode || !errors.Is(got.overrideErr, tt.err) {
				t.Errorf("error override = %v, want exit code %d wrapping %v", got.overrideErr, tt.exitCode, tt.err)
			}
		})
	}
}

func TestCommitVerificationFailClosedRetriesCheckoutTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sh := shell.NewTestShell(t)
		checkoutPath := filepath.Join(t.TempDir(), "checkout")
		sh.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutPath)
		sh.Env.Set("BUILDKITE_CAPTURE_GIT_ERRORS", "true")
		sh.Env.Set("BUILDKITE_AGENT_JOB_API_CAPTURE_ERROR", "true")
		e := &Executor{
			shell: sh,
			ExecutorConfig: ExecutorConfig{
				Repository:            "https://example.com/repo.git",
				Branch:                "main",
				Commit:                "1234567890abcdef1234567890abcdef12345678",
				GitCommitVerification: GitCommitVerificationFailClosed,
				GitCheckoutTimeout:    2,
				CheckoutAttempts:      2,
			},
		}
		defer func() {
			if e.checkoutDir.root != nil {
				_ = e.checkoutDir.root.Close()
			}
		}()
		var reports gitErrorReports
		ctx := context.WithValue(t.Context(), gitErrorReportsKey{}, &reports)
		partialCheckout := filepath.Join(checkoutPath, "partial")
		attempts := 0
		err := e.checkout(ctx, func(ctx context.Context, previousAttempts int) error {
			attempts++
			if previousAttempts == 0 {
				if err := e.checkoutDir.create(sh, checkoutPath); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(partialCheckout, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				// Only the Git operation is fake: the real attempt deadline
				// cancels verification and the real retry loop handles its error.
				<-ctx.Done()
				return fmt.Errorf("%w: %w", ErrCommitVerificationUnavailable, errors.Join(ctx.Err(), &shell.ExitError{Code: -1, Err: errors.New("signal: terminated")}))
			}
			if _, err := os.Stat(partialCheckout); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial checkout was not removed: %v", err)
			}
			// This advances virtual time, leaving room within a fresh deadline.
			time.Sleep(time.Second)
			if err := ctx.Err(); err != nil {
				t.Fatalf("retry did not receive a fresh timeout budget: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("checkout did not recover from the verification timeout: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("checkout attempts = %d, want 2", attempts)
		}
		if len(reports) != 1 || reports[0].Code != "buildkite.git_checkout_timed_out" {
			t.Fatalf("captured errors = %v, want one checkout timeout", reports)
		}
	})
}

func TestCheckoutDirectoryFailedReplacementClearsRoot(t *testing.T) {
	t.Parallel()
	sh := shell.NewTestShell(t)
	dir := t.TempDir()
	var checkout checkoutDirectory
	if err := checkout.replaceRoot(sh, dir); err != nil {
		t.Fatal(err)
	}
	previous := checkout.root
	t.Cleanup(func() { _ = previous.Close() })

	if err := checkout.replaceRoot(sh, filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replaceRoot error = %v, want os.ErrNotExist", err)
	}
	if checkout.root != nil {
		t.Error("failed replacement left a checkout root installed")
	}
	if _, err := previous.Stat("."); !errors.Is(err, os.ErrClosed) {
		t.Errorf("stat using previous root error = %v, want os.ErrClosed", err)
	}
}

func TestSkipCheckout(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	sh, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	executor := &Executor{
		shell: sh,
		ExecutorConfig: ExecutorConfig{
			Repository:   "https://github.com/buildkite/agent.git",
			SkipCheckout: true,
		},
	}

	err = executor.checkout(ctx, executor.defaultCheckoutWithMirror(remoteMirrorSource{url: executor.GitRemoteMirrorURL}))
	if err != nil {
		t.Fatalf("executor.checkout(ctx) error = %v, want nil", err)
	}
}

func TestDefaultCheckoutPhase_DelayedRefCreation(t *testing.T) {
	if race.IsRaceTest {
		t.Skip("this test simulates the agent recovering from a race condition, and needs to create one to test it.")
	}

	ctx := t.Context()

	shell, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	tt := struct {
		executor    *Executor
		projectName string
		checkoutDir string
		refSpec     string
	}{
		executor: &Executor{
			shell: shell,
			ExecutorConfig: ExecutorConfig{
				PullRequest:      "124",
				Commit:           "HEAD",
				Branch:           "main",
				CleanCheckout:    false,
				GitCleanFlags:    "-f -d -x",
				PipelineProvider: "github",
			},
		},
		projectName: "project-name-pull-request",
		refSpec:     "refs/pull/124/head",
	}

	s, commit := setupCheckoutTestRepo(t, tt.executor, tt.projectName)

	// Concurrently sleep for 5 seconds to delay ref being created
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			// continue below
		}
		if out, err := s.CreateRef(tt.projectName, tt.refSpec, commit); err != nil {
			t.Errorf("s.CreateRef(%q, %q) error = %v, output: %s", tt.projectName, tt.refSpec, err, string(out))
		}
	}()

	if err := tt.executor.defaultCheckoutPhase(ctx, 1, remoteMirrorSource{}); err != nil {
		t.Fatalf("tt.executor.defaultCheckoutPhase(ctx, 1) error = %v, want nil", err)
	}
}

func TestGitLFSBinaryMissing(t *testing.T) {
	// Not parallel: the test manipulates PATH via t.Setenv, which modifies
	// process-global state.

	if runtime.GOOS == "windows" {
		// Git for Windows bundles git-lfs.exe inside GIT_EXEC_PATH, which
		// `git lfs ...` resolves before PATH. We can't reliably simulate
		// "git-lfs unavailable to git" by restricting PATH on Windows.
		t.Skip("Git for Windows bundles git-lfs.exe inside GIT_EXEC_PATH; precheck can't be broken via PATH")
	}

	ctx := t.Context()

	// Provide a PATH where `git` is reachable but `git-lfs` is not, so the
	// precheck's `git lfs version` exits non-zero with `'lfs' is not a git
	// command`. This is the failure the precheck is meant to catch.
	t.Setenv("PATH", gitOnlyBinDir(t))
	// Also clear GIT_EXEC_PATH so an inherited value (e.g. from Apple Git or
	// a distro git package that bundles git-lfs in libexec/git-core) can't
	// satisfy `git lfs ...` behind our back.
	t.Setenv("GIT_EXEC_PATH", "")

	sh, err := shell.New()
	if err != nil {
		t.Fatalf("shell.New() error = %v, want nil", err)
	}

	executor := &Executor{
		shell: sh,
		ExecutorConfig: ExecutorConfig{
			Repository:    "https://github.com/buildkite/agent.git",
			GitLFSEnabled: true,
		},
	}

	err = executor.checkout(ctx, executor.defaultCheckoutWithMirror(remoteMirrorSource{url: executor.GitRemoteMirrorURL}))
	if err == nil {
		t.Fatalf("executor.checkout(ctx) error = nil, want error containing %q", "git lfs version")
	}
	if !strings.Contains(err.Error(), "git lfs version") {
		t.Errorf("executor.checkout(ctx) error = %q, want it to contain %q", err.Error(), "git lfs version")
	}
}

// gitOnlyBinDir returns a temp dir containing git (via a symlink on Unix or
// a .bat wrapper on Windows) but no git-lfs, so `git lfs ...` will fail with
// "'lfs' is not a git command" while plain git commands still work.
func gitOnlyBinDir(t *testing.T) string {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("exec.LookPath(\"git\") error = %v", err)
	}
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		// Use a .bat wrapper to avoid copying the multi-MB binary and to
		// sidestep the symlink-privilege requirement on Windows.
		wrapper := fmt.Sprintf("@echo off\r\n\"%s\" %%*\r\n", gitBin)
		if err := os.WriteFile(filepath.Join(binDir, "git.bat"), []byte(wrapper), 0o755); err != nil {
			t.Fatalf("os.WriteFile() error = %v", err)
		}
	} else {
		if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}
	}
	return binDir
}

func TestDefaultCheckoutPhase_GitLFS(t *testing.T) {
	// Not parallel: subtests manipulate PATH via t.Setenv, which modifies
	// process-global state.
	ctx := t.Context()

	t.Setenv("GIT_AUTHOR_NAME", "Buildkite Agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Buildkite Agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@example.com")

	// fakeLFSBinDir returns a temp dir that has git (via gitOnlyBinDir) plus a
	// fake git-lfs whose behaviour is defined by the provided scripts.
	// unixScript is a #!/bin/sh script; winBatch is a .bat file body.
	fakeLFSBinDir := func(t *testing.T, unixScript, winBatch string) string {
		t.Helper()
		binDir := gitOnlyBinDir(t)
		if runtime.GOOS == "windows" {
			if err := os.WriteFile(filepath.Join(binDir, "git-lfs.bat"), []byte(winBatch), 0o755); err != nil {
				t.Fatalf("os.WriteFile() error = %v", err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(binDir, "git-lfs"), []byte(unixScript), 0o755); err != nil {
				t.Fatalf("os.WriteFile() error = %v", err)
			}
		}
		return binDir
	}

	tests := []struct {
		name       string
		lfsEnabled bool
		setupPath  func(t *testing.T)
		wantErr    string
	}{
		{
			name:       "LFS disabled",
			lfsEnabled: false,
		},
		{
			name:       "LFS enabled binary present",
			lfsEnabled: true,
			setupPath: func(t *testing.T) {
				if _, err := exec.LookPath("git-lfs"); err != nil {
					t.Skip("git-lfs not installed")
				}
			},
		},
		{
			name:       "LFS enabled git lfs command fails",
			lfsEnabled: true,
			setupPath: func(t *testing.T) {
				// Git for Windows ships its own git-lfs.exe inside
				// GIT_EXEC_PATH, which git resolves before falling back to
				// PATH. We can't fool git's subcommand lookup with a PATH
				// override the way we can fool Go's exec.LookPath.
				if runtime.GOOS == "windows" {
					t.Skip("Not runnable on Windows: git for Windows uses bundled git-lfs.exe regardless of PATH")
				}
				t.Setenv("PATH", fakeLFSBinDir(t,
					"#!/bin/sh\nexit 1\n",
					"@echo off\r\nexit /b 1\r\n",
				))
			},
			wantErr: "installing git lfs filter",
		},
		{
			name:       "LFS enabled git lfs fetch fails",
			lfsEnabled: true,
			setupPath: func(t *testing.T) {
				if runtime.GOOS == "windows" {
					t.Skip("Not runnable on Windows: git for Windows uses bundled git-lfs.exe regardless of PATH")
				}
				t.Setenv("PATH", fakeLFSBinDir(t,
					"#!/bin/sh\ncase \"$1\" in\n  install) exit 0 ;;\n  *) exit 1 ;;\nesac\n",
					"@echo off\r\nif \"%1\"==\"install\" exit /b 0\r\nexit /b 1\r\n",
				))
			},
			wantErr: "git lfs fetch",
		},
	}

	s := githttptest.NewServer()
	t.Cleanup(s.Close)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up the remote repository BEFORE restricting PATH so that
			// githttptest's git operations use the real git binary.
			projectName := "test-" + strings.ReplaceAll(strings.ToLower(tt.name), " ", "-")
			if err := s.CreateRepository(projectName); err != nil {
				t.Fatalf("s.CreateRepository(%q) error = %v", projectName, err)
			}
			out, err := s.InitRepository(projectName)
			if err != nil {
				t.Fatalf("s.InitRepository(%q) error = %v, output: %s", projectName, err, out)
			}

			// Restrict PATH after the repo is initialised.
			if tt.setupPath != nil {
				tt.setupPath(t)
			}

			sh, err := shell.New()
			if err != nil {
				t.Fatalf("shell.New() error = %v", err)
			}

			// Use os.MkdirTemp + best-effort cleanup rather than t.TempDir():
			// on Windows, git's child processes (credential helpers, git-lfs
			// filter-process) can hold file handles open past their parent's
			// exit, and t.TempDir()'s strict cleanup fails the test.
			checkoutDir, err := os.MkdirTemp("", "checkout-path-")
			if err != nil {
				t.Fatalf("os.MkdirTemp() error = %v", err)
			}
			t.Cleanup(func() {
				os.RemoveAll(checkoutDir) //nolint:errcheck // Best-effort cleanup.
			})
			buildDir, err := os.MkdirTemp("", "build-path-")
			if err != nil {
				t.Fatalf("os.MkdirTemp() error = %v", err)
			}
			t.Cleanup(func() {
				os.RemoveAll(buildDir) //nolint:errcheck // Best-effort cleanup.
			})
			sh.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkoutDir)

			executor := &Executor{
				shell: sh,
				ExecutorConfig: ExecutorConfig{
					Commit:        "HEAD",
					Branch:        "main",
					GitCleanFlags: "-f -d -x",
					BuildPath:     buildDir,
					Repository:    s.RepoURL(projectName),
					GitLFSEnabled: tt.lfsEnabled,
				},
			}

			if err := sh.Chdir(checkoutDir); err != nil {
				t.Fatal(err)
			}
			err = executor.defaultCheckoutPhase(ctx, 1, remoteMirrorSource{})
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("defaultCheckoutPhase() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Errorf("defaultCheckoutPhase() error = nil, want error containing %q", tt.wantErr)
				return
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("defaultCheckoutPhase() error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}
