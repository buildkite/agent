package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/shellwords"
	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestRemoteMirrorEligibility(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a", 40)
	base := ExecutorConfig{
		Repository:         "https://canonical.example/acme/widgets.git",
		GitRemoteMirrorURL: "https://mirror.example/acme/widgets.git",
		Commit:             commit,
		Branch:             "main",
		PullRequest:        "false",
	}

	tests := []struct {
		name             string
		mutate           func(*Executor)
		previousAttempts int
		wantSite         remoteMirrorSite
		wantOutcome      remoteMirrorOutcome
		wantSkipReason   remoteMirrorSkipReason
	}{
		{
			name:           "fresh checkout",
			wantSite:       remoteMirrorSiteFreshClone,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name: "on-host mirror",
			mutate: func(e *Executor) {
				e.GitMirrorsPath = t.TempDir()
			},
			wantSite:       remoteMirrorSiteOnHostMirror,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name: "existing checkout",
			mutate: func(e *Executor) {
				checkout := checkoutPathForRemoteMirrorTest(t, e)
				if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantSite:       remoteMirrorSiteExistingCheckout,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name: "skip on-host update falls through to fresh checkout",
			mutate: func(e *Executor) {
				e.GitMirrorsPath = t.TempDir()
				e.GitMirrorsSkipUpdate = true
			},
			wantSite:       remoteMirrorSiteFreshClone,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name: "recursive submodule fresh clone",
			mutate: func(e *Executor) {
				e.GitCloneFlags = "--recurse-submodules"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipRecursiveSubmodules,
		},
		{
			name: "separate git dir fresh clone",
			mutate: func(e *Executor) {
				e.GitCloneFlags = "--separate-git-dir=/cache/repo.git"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipSeparateGitDir,
		},
		{
			name: "no URL",
			mutate: func(e *Executor) {
				e.GitRemoteMirrorURL = ""
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipNoURL,
		},
		{
			name: "non-HTTPS URL",
			mutate: func(e *Executor) {
				e.GitRemoteMirrorURL = "http://mirror.example/acme/widgets.git"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipNotHTTPS,
		},
		{
			name: "canonical changed after construction",
			mutate: func(e *Executor) {
				e.Repository = "https://other.example/acme/widgets.git"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipCanonicalChanged,
		},
		{
			name: "not a full object ID",
			mutate: func(e *Executor) {
				e.Commit = commit[:12]
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipNotFullObjectID,
		},
		{
			name: "uppercase object ID",
			mutate: func(e *Executor) {
				e.Commit = strings.ToUpper(commit)
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipNotFullObjectID,
		},
		{
			name: "empty branch",
			mutate: func(e *Executor) {
				e.Branch = ""
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipEmptyBranch,
		},
		{
			name: "branch path component too long",
			mutate: func(e *Executor) {
				e.Branch = strings.Repeat("a", remoteMirrorBranchComponentMax+1)
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipBranchTooLong,
		},
		{
			name: "custom refspec",
			mutate: func(e *Executor) {
				e.RefSpec = "refs/heads/main"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipCustomRefspec,
		},
		{
			name: "tag build",
			mutate: func(e *Executor) {
				e.Tag = "v1.0.0"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipTagBuild,
		},
		{
			name: "pull request head build",
			mutate: func(e *Executor) {
				e.PullRequest = "42"
			},
			wantSite:       remoteMirrorSiteFreshClone,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name: "pull request merge ref build",
			mutate: func(e *Executor) {
				e.PullRequest = "42"
				e.PullRequestUsingMergeRefspec = true
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipPullRequestMergeRef,
		},
		{
			name: "pull request without a known commit",
			mutate: func(e *Executor) {
				e.PullRequest = "42"
				e.Commit = "HEAD"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipNotFullObjectID,
		},
		{
			name: "pull request with refmap fetch flags",
			mutate: func(e *Executor) {
				e.PullRequest = "42"
				e.GitFetchFlags = "-v --refmap=+refs/pull/*:refs/pull/origin/*"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipPullRequestRefmap,
		},
		{
			name: "pull request with abbreviated refmap fetch flag",
			mutate: func(e *Executor) {
				e.PullRequest = "42"
				e.GitFetchFlags = "--ref=+refs/pull/*:refs/pull/origin/*"
			},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipPullRequestRefmap,
		},
		{
			name: "refmap fetch flags without a pull request",
			mutate: func(e *Executor) {
				e.GitFetchFlags = "--refmap=+refs/heads/*:refs/kept/*"
			},
			wantSite:       remoteMirrorSiteFreshClone,
			wantOutcome:    remoteMirrorOutcomeNotReached,
			wantSkipReason: remoteMirrorSkipNone,
		},
		{
			name:             "later checkout attempt",
			previousAttempts: 1,
			wantOutcome:      remoteMirrorOutcomeSkipped,
			wantSkipReason:   remoteMirrorSkipNotFirstAttempt,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := New(base)
			e.shell = shell.NewTestShell(t)
			checkoutPathForRemoteMirrorTest(t, e)
			if tc.mutate != nil {
				tc.mutate(e)
			}

			a := mustNewGitCheckoutAttempt(t, e)
			target, skipReason := a.remoteMirrorEligibility(tc.previousAttempts, e.GitRemoteMirrorURL, a.checkoutAlreadyExists())
			got := newSpeculativeAttempt(speculativePlan{remoteMirror: target, skipReason: skipReason})
			if target.site != tc.wantSite {
				t.Errorf("site = %q, want %q", target.site, tc.wantSite)
			}
			if got.result.outcome != tc.wantOutcome {
				t.Errorf("outcome = %q, want %q", got.result.outcome, tc.wantOutcome)
			}
			if got.skipReason() != tc.wantSkipReason {
				t.Errorf("skipReason = %q, want %q", got.skipReason(), tc.wantSkipReason)
			}
		})
	}
}

func TestHasRecursiveSubmoduleCloneFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		flags []string
		want  bool
	}{
		{flags: nil},
		{flags: []string{"--single-branch"}},
		{flags: []string{"--rec"}, want: true},
		{flags: []string{"--recurse"}, want: true},
		{flags: []string{"--recursive"}, want: true},
		{flags: []string{"--recursive=lib/foo"}, want: true},
		{flags: []string{"--recurse-submodules"}, want: true},
		{flags: []string{"--recurse-submodules=lib/foo"}, want: true},
		{flags: []string{"--rem"}, want: true},
		{flags: []string{"--remote-submodules"}, want: true},
	}
	for _, tc := range tests {
		if got := hasRecursiveSubmoduleCloneFlags(tc.flags); got != tc.want {
			t.Errorf("hasRecursiveSubmoduleCloneFlags(%q) = %t, want %t", tc.flags, got, tc.want)
		}
	}
}

func TestHasSeparateGitDirCloneFlag(t *testing.T) {
	t.Parallel()

	for _, flags := range [][]string{
		{"--sep=/cache/repo.git"},
		{"--separate-git-dir", "/cache/repo.git"},
	} {
		if !hasSeparateGitDirCloneFlag(flags) {
			t.Errorf("hasSeparateGitDirCloneFlag(%q) = false, want true", flags)
		}
	}
}

func TestRemoteMirrorOutcomeNotReachedIsZeroValue(t *testing.T) {
	t.Parallel()

	var got remoteMirrorOutcome
	if got != remoteMirrorOutcomeNotReached {
		t.Fatalf("zero remoteMirrorOutcome = %q, want not reached", got)
	}
}

func TestClassifyRemoteMirrorCloneError(t *testing.T) {
	t.Parallel()

	var timeout error = &gitError{error: errors.New("timed out"), Type: gitErrorCloneTimeout}
	tests := []struct {
		err  error
		want remoteMirrorOutcome
	}{
		{err: timeout, want: remoteMirrorOutcomeTimeout},
		{err: fmt.Errorf("clone: %w", timeout), want: remoteMirrorOutcomeTimeout},
		{err: &gitError{error: errors.New("failed"), Type: gitErrorClone}, want: remoteMirrorOutcomeError},
		{err: errors.New("boom"), want: remoteMirrorOutcomeError},
	}
	for _, tc := range tests {
		if got := classifyRemoteMirrorCloneError(tc.err); got != tc.want {
			t.Errorf("classifyRemoteMirrorCloneError(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestRemoteMirrorTelemetrySchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		plan            speculativePlan
		result          remoteMirrorResult
		wantAttrs       map[string]string
		wantLogContains []string
		wantLogExcludes []string
	}{
		{
			name: "not reached",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{
				site: remoteMirrorSiteFreshClone,
				url:  "https://token:secret@mirror.example/acme/widgets.git",
			}},
			result: remoteMirrorResult{outcome: remoteMirrorOutcomeNotReached},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome": "notReached",
				"git.remote_mirror.site":    "fresh-clone",
			},
			wantLogContains: []string{"outcome=notReached site=fresh-clone", "mirror.example"},
		},
		{
			name: "username-only credential",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{
				site: remoteMirrorSiteFreshClone,
				url:  "https://test-secret@mirror.example/acme/widgets.git",
			}},
			result: remoteMirrorResult{outcome: remoteMirrorOutcomeNotReached},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome": "notReached",
				"git.remote_mirror.site":    "fresh-clone",
			},
			wantLogContains: []string{"url=https://xxxxx@mirror.example/acme/widgets.git"},
		},
		{
			name: "skipped",
			// The plan's reason is reported when no site recorded one.
			plan:   speculativePlan{skipReason: remoteMirrorSkipNoURL},
			result: remoteMirrorResult{outcome: remoteMirrorOutcomeSkipped},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome":     "skipped",
				"git.remote_mirror.site":        "none",
				"git.remote_mirror.skip_reason": "no-url",
			},
			wantLogContains: []string{"outcome=skipped site=none skip_reason=no-url"},
		},
		{
			// A site's reason replaces the plan's, as when CloneKit seeds the
			// mirror without a remote mirror URL.
			name:   "CloneKit skip without remote mirror target",
			plan:   speculativePlan{skipReason: remoteMirrorSkipNoURL},
			result: remoteMirrorResult{outcome: remoteMirrorOutcomeSkipped, skipReason: remoteMirrorSkipCloneKit},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome":     "skipped",
				"git.remote_mirror.site":        "none",
				"git.remote_mirror.skip_reason": "origin-clonekit",
			},
			wantLogContains: []string{"outcome=skipped site=none skip_reason=origin-clonekit"},
			wantLogExcludes: []string{"url="},
		},
		{
			// CloneKit replaces the on-host remote mirror clone, but the
			// plan's site and URL still describe the eligible remote mirror.
			name: "CloneKit skip at on-host target",
			plan: speculativePlan{
				remoteMirror: remoteMirrorTarget{
					site: remoteMirrorSiteOnHostMirror,
					url:  "https://mirror.example/acme/widgets.git",
				},
				cloneKit: cloneKitSource{url: "https://mirror.example/acme/widgets.git", kind: "remote-mirror"},
			},
			result: remoteMirrorResult{
				outcome:    remoteMirrorOutcomeSkipped,
				skipReason: remoteMirrorSkipCloneKit,
			},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome":     "skipped",
				"git.remote_mirror.site":        "on-host-mirror",
				"git.remote_mirror.skip_reason": "origin-clonekit",
			},
			wantLogContains: []string{"outcome=skipped site=on-host-mirror skip_reason=origin-clonekit url=https://mirror.example/acme/widgets.git"},
		},
		{
			name: "Git accelerator refused",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{
				site:        remoteMirrorSiteFreshClone,
				url:         "https://cache.example.com/github.com/acme/widgets.git",
				accelerator: &gitAccelerator{},
			}},
			result: remoteMirrorResult{
				outcome:     remoteMirrorOutcomeError,
				credentials: remoteMirrorCredentialsSent,
				refusal:     remoteMirrorRefusalAuth,
			},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome":     "error",
				"git.remote_mirror.site":        "fresh-clone",
				"git.remote_mirror.source":      "git-accelerator",
				"git.remote_mirror.credentials": "sent",
				"git.remote_mirror.error":       "auth",
			},
			wantLogContains: []string{"outcome=error site=fresh-clone source=git-accelerator credentials=sent error=auth url=https://cache.example.com/github.com/acme/widgets.git"},
		},
		{
			name: "hit with duration",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{
				site: remoteMirrorSiteExistingCheckout,
				url:  "https://mirror.example/acme/widgets.git",
			}},
			result: remoteMirrorResult{
				outcome:  remoteMirrorOutcomeHit,
				duration: 1500 * time.Millisecond,
			},
			wantAttrs: map[string]string{
				"git.remote_mirror.outcome":     "hit",
				"git.remote_mirror.site":        "existing-checkout",
				"git.remote_mirror.duration_ms": "1500",
			},
			wantLogContains: []string{"outcome=hit site=existing-checkout duration=1.5s", "mirror.example"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			tracer := provider.Tracer(t.Name())
			_, span := tracer.Start(t.Context(), "test-span")

			e := New(ExecutorConfig{})
			var logs bytes.Buffer
			e.shell = shell.NewTestShell(t, shell.WithLogger(shell.NewWriterLogger(&logs, false, nil)))

			mustNewGitCheckoutAttempt(t, e).emitRemoteMirrorTelemetry(span, &speculativeAttempt{plan: tc.plan, result: tc.result})

			span.End()

			recorded := recorder.Ended()
			if got := len(recorded); got != 1 {
				t.Fatalf("len(recorder.Ended()) = %d, want 1", got)
			}
			gotSpan := recorded[0]

			gotAttrs := make(map[string]string)
			for _, kv := range gotSpan.Attributes() {
				gotAttrs[string(kv.Key)] = kv.Value.String()
				if string(kv.Key) == "git.remote_mirror.duration_ms" {
					if got, want := kv.Value.Type(), attribute.INT64; got != want {
						t.Errorf("attribute %q type = %v, want %v (numeric so tracing backends can use it as a measure)", kv.Key, got, want)
					}
				}
			}
			if diff := cmp.Diff(gotAttrs, tc.wantAttrs); diff != "" {
				t.Errorf("attributes diff (-got +want):\n%s", diff)
			}
			for key, value := range gotAttrs {
				if strings.Contains(key, "url") || strings.Contains(value, "mirror.example") || strings.Contains(value, "secret") {
					t.Errorf("metric-shaped telemetry leaks URL data: %q=%q", key, value)
				}
			}
			for _, want := range tc.wantLogContains {
				if got := logs.String(); !strings.Contains(got, want) {
					t.Errorf("job log = %q, want substring %q", got, want)
				}
			}
			for _, unwanted := range tc.wantLogExcludes {
				if got := logs.String(); strings.Contains(got, unwanted) {
					t.Errorf("job log = %q, want no substring %q", got, unwanted)
				}
			}
			if strings.Contains(logs.String(), "secret") {
				t.Errorf("job log leaks URL credentials: %q", logs.String())
			}
		})
	}
}

func TestGitCredentialHelperCommandQuotesExecutablePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credential helper fixture is a POSIX shell script")
	}

	agentDir := filepath.Join(t.TempDir(), "Buildkite Agent (arm64)")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(agentDir, "buildkite-agent")
	if err := os.WriteFile(
		agentPath,
		[]byte("#!/bin/sh\nprintf 'username=test-user\\npassword=test-password\\n'\n"),
		0o755,
	); err != nil {
		t.Fatal(err)
	}

	ctx := self.OverridePath(t.Context(), agentPath)
	helper := gitCredentialHelperCommand(ctx)
	if !strings.HasPrefix(helper, "!") {
		t.Fatalf("credential helper = %q, want Git shell-snippet prefix !", helper)
	}
	got, err := shellwords.Split(strings.TrimPrefix(helper, "!"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{agentPath, "git-credentials-helper"}
	if !slices.Equal(got, want) {
		t.Errorf("credential helper words = %q, want %q", got, want)
	}

	cmd := exec.Command(
		"git",
		"-c", "credential.helper=",
		"-c", "credential.helper="+helper,
		"credential", "fill",
	)
	cmd.Stdin = strings.NewReader("protocol=https\nhost=mirror.example\n\n")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git credential fill error = %v\n%s", err, output)
	}
	if got := string(output); !strings.Contains(got, "username=test-user") || !strings.Contains(got, "password=test-password") {
		t.Errorf("git credential fill output = %q, want helper credentials", got)
	}
}

func TestFormatDebugEnvironmentVariableRedactsRepositoryCredentials(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"BUILDKITE_REPO", "BUILDKITE_GIT_REMOTE_MIRROR_URL"} {
		for _, userinfo := range []string{"test-secret", "test-secret:", "token:secret"} {
			t.Run(name+"/"+userinfo, func(t *testing.T) {
				got := formatDebugEnvironmentVariable(name + "=https://" + userinfo + "@mirror.example/repo.git")
				if want := name + "=https://xxxxx@mirror.example/repo.git"; got != want {
					t.Errorf("formatDebugEnvironmentVariable() = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestRemoteMirrorBulkGitFlags(t *testing.T) {
	t.Parallel()

	flags, extraEnv := remoteMirrorTarget{url: "https://mirror.example/repo.git"}.bulkGitFlags(t.Context(), nil, &remoteMirrorResult{})
	if extraEnv != nil {
		t.Errorf("bulkGitFlags() extra env = %v, want none for a backend-provided mirror", extraEnv.ToSlice())
	}
	joined := strings.Join(flags, "\n")
	for _, want := range []string{
		"http.lowSpeedLimit=1000",
		"http.lowSpeedTime=60",
		"protocol.version=2",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("bulkGitFlags() = %q, want %q", flags, want)
		}
	}
}

func TestFetchCommitFromRemoteMirrorOutcomes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	commit := strings.Repeat("a", 40)
	tests := []struct {
		name        string
		mode        string
		wantHit     bool
		wantOutcome remoteMirrorOutcome
	}{
		{name: "hit", mode: "hit", wantHit: true, wantOutcome: remoteMirrorOutcomeHit},
		{name: "successful fetch without commit", mode: "absent", wantOutcome: remoteMirrorOutcomeMiss},
		{name: "remote does not have object", mode: "miss", wantOutcome: remoteMirrorOutcomeMiss},
		{name: "transport error", mode: "error", wantOutcome: remoteMirrorOutcomeError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newRemoteMirrorShimExecutor(t, commit, tc.mode)
			plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://mirror.example/acme/widgets.git"}}
			var result remoteMirrorResult
			// The canonical fallback reports a real failure, so the probe's own
			// miss or error is not reported, even when the job reports Git errors.
			e.shell.Env.Set("BUILDKITE_CAPTURE_GIT_ERRORS", "true")
			e.shell.Env.Set("BUILDKITE_AGENT_JOB_API_CAPTURE_ERROR", "true")
			var reports gitErrorReports
			ctx := context.WithValue(t.Context(), gitErrorReportsKey{}, &reports)

			got, err := fetchCommitFromRemoteMirror(ctx, e.shell, commit, plan.remoteMirror, &result, ".git", nil, commit)
			if err != nil {
				t.Fatalf("fetchCommitFromRemoteMirror() error = %v", err)
			}
			if len(reports) != 0 {
				t.Errorf("reports = %+v, want none for the mirror probe", reports)
			}
			if got != tc.wantHit {
				t.Errorf("hit = %t, want %t", got, tc.wantHit)
			}
			if result.outcome != tc.wantOutcome {
				t.Errorf("outcome = %q, want %q", result.outcome, tc.wantOutcome)
			}
			if result.duration <= 0 {
				t.Errorf("duration = %s, want positive", result.duration)
			}
		})
	}
}

func TestFetchCommitFromRemoteMirrorHidesURLPromptInDebug(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	commit := strings.Repeat("a", 40)
	e := newRemoteMirrorShimExecutor(t, commit, "hit")
	logs := &bytes.Buffer{}
	commandOutput := &process.Buffer{}
	sh, err := shell.New(
		shell.WithDebug(true),
		shell.WithEnv(e.shell.Env),
		shell.WithLogger(shell.NewWriterLogger(logs, false, nil)),
		shell.WithStdout(commandOutput),
	)
	if err != nil {
		t.Fatal(err)
	}
	e.shell = sh
	plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://token:secret@mirror.example/acme/widgets.git"}}
	var result remoteMirrorResult

	hit, err := fetchCommitFromRemoteMirror(t.Context(), e.shell, commit, plan.remoteMirror, &result, ".git", nil, commit)
	if err != nil {
		t.Fatalf("fetchCommitFromRemoteMirror() error = %v", err)
	}
	if !hit {
		t.Fatal("fetchCommitFromRemoteMirror() hit = false, want true")
	}
	if strings.Contains(logs.String(), plan.remoteMirror.url) || strings.Contains(logs.String(), "secret") {
		t.Errorf("debug job log leaks mirror URL credentials: %q", logs.String())
	}
}

func TestFetchCommitFromRemoteMirrorTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	oldTimeout := remoteMirrorProbeTimeout
	remoteMirrorProbeTimeout = 20 * time.Millisecond
	t.Cleanup(func() { remoteMirrorProbeTimeout = oldTimeout })

	for _, mode := range []string{"timeout", "timeout-confirmation"} {
		t.Run(mode, func(t *testing.T) {
			commit := strings.Repeat("a", 40)
			e := newRemoteMirrorShimExecutor(t, commit, mode)
			e.shell.Env.Set("BUILDKITE_CAPTURE_GIT_ERRORS", "true")
			e.shell.Env.Set("BUILDKITE_AGENT_JOB_API_CAPTURE_ERROR", "true")
			var reports gitErrorReports
			ctx := context.WithValue(t.Context(), gitErrorReportsKey{}, &reports)
			plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://mirror.example/acme/widgets.git"}}
			var result remoteMirrorResult

			hit, err := fetchCommitFromRemoteMirror(ctx, e.shell, commit, plan.remoteMirror, &result, ".git", nil, commit)
			if err != nil {
				t.Fatalf("fetchCommitFromRemoteMirror() error = %v", err)
			}
			if hit {
				t.Error("hit = true, want false")
			}
			if result.outcome != remoteMirrorOutcomeTimeout {
				t.Errorf("outcome = %q, want timeout", result.outcome)
			}
			if err := ctx.Err(); err != nil {
				t.Fatalf("checkout context expired: %v", err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %v, want one mirror timeout", reports)
			}
			if report := reports[0]; report.Code != "buildkite.git_remote_mirror_timed_out" || report.Message != "The remote Git mirror probe timed out, so the checkout fell back to the repository. This didn't fail the job on its own." {
				t.Errorf("report = %#v, want mirror timeout code and fixed message", report)
			}
		})
	}
}

func TestFetchCommitFromRemoteMirrorPropagatesCancellationDuringConfirmation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	commit := strings.Repeat("a", 40)
	e := newRemoteMirrorShimExecutor(t, commit, "cancel-confirmation")
	e.shell.Env.Set("BUILDKITE_CAPTURE_GIT_ERRORS", "true")
	e.shell.Env.Set("BUILDKITE_AGENT_JOB_API_CAPTURE_ERROR", "true")
	revStarted, _ := e.shell.Env.Get("REV_STARTED")
	plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://mirror.example/acme/widgets.git"}}
	var result remoteMirrorResult
	var reports gitErrorReports
	ctx := context.WithValue(t.Context(), gitErrorReportsKey{}, &reports)
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() {
		for {
			if _, err := os.Stat(revStarted); err == nil {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	hit, err := fetchCommitFromRemoteMirror(ctx, e.shell, commit, plan.remoteMirror, &result, ".git", nil, commit)
	if hit {
		t.Error("hit = true after cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if result.outcome != remoteMirrorOutcomeNotReached {
		t.Errorf("outcome = %q, want not reached", result.outcome)
	}
	if len(reports) != 0 {
		t.Errorf("reports = %v, want none after cancellation", reports)
	}
}

func TestFetchCommitFromRemoteMirrorPassesURLAfterOptionTerminator(t *testing.T) {
	t.Parallel()

	var gotLog [][]string
	e := New(ExecutorConfig{Commit: strings.Repeat("a", 40)})
	e.shell = shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))
	plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://mirror.example/--upload-pack=evil.git"}}
	var result remoteMirrorResult

	_, err := fetchCommitFromRemoteMirror(t.Context(), e.shell, e.Commit, plan.remoteMirror, &result, ".git", nil, e.Commit)
	if err != nil {
		t.Fatalf("fetchCommitFromRemoteMirror() error = %v", err)
	}

	if len(gotLog) == 0 {
		t.Fatal("fetchCommitFromRemoteMirror() ran no git command")
	}
	absoluteGit, err := e.shell.AbsolutePath("git")
	if err != nil {
		t.Fatal(err)
	}
	wantFetch := []string{absoluteGit, "--git-dir", ".git"}
	wantFetch = append(wantFetch, remoteMirrorGitFlags(t.Context())...)
	wantFetch = append(wantFetch, "fetch", "--", plan.remoteMirror.url, e.Commit)
	if !slices.Equal(gotLog[0], wantFetch) {
		t.Errorf("git fetch args = %q, want %q", gotLog[0], wantFetch)
	}
}

func TestFetchCommitFromRemoteMirrorDoesNotFailOpenAfterCancellation(t *testing.T) {
	t.Parallel()

	e := New(ExecutorConfig{Commit: strings.Repeat("a", 40)})
	e.shell = shell.NewTestShell(t, shell.WithDryRun(true))
	plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: "https://mirror.example/acme/widgets.git"}}
	var result remoteMirrorResult
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	hit, err := fetchCommitFromRemoteMirror(ctx, e.shell, e.Commit, plan.remoteMirror, &result, ".git", nil, e.Commit)
	if hit {
		t.Error("fetchCommitFromRemoteMirror() hit = true after cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("fetchCommitFromRemoteMirror() error = %v, want context.Canceled", err)
	}
	if result.outcome != remoteMirrorOutcomeNotReached {
		t.Errorf("outcome = %q, want not reached after cancellation", result.outcome)
	}
}

func checkoutPathForRemoteMirrorTest(t *testing.T, e *Executor) string {
	t.Helper()
	if checkout, ok := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH"); ok {
		return checkout
	}
	checkout := t.TempDir()
	e.shell.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkout)
	return checkout
}

func newRemoteMirrorShimExecutor(t *testing.T, commit, mode string) *Executor {
	t.Helper()

	binDir := t.TempDir()
	script := `#!/bin/sh
for arg do
	case "$arg" in
	fetch)
		case "$FETCH_MODE" in
		miss) printf '%s\n' "fatal: remote error: upload-pack: not our ref $EXPECTED_COMMIT" >&2; exit 128 ;;
		error) printf '%s\n' "fatal: transport broke" >&2; exit 1 ;;
		timeout) /bin/sleep 30; exit 1 ;;
		*) exit 0 ;;
		esac
		;;
	rev-list)
		case "$FETCH_MODE" in
		hit) printf '%s\n' "$EXPECTED_COMMIT"; exit 0 ;;
		timeout-confirmation) /bin/sleep 30; exit 1 ;;
		cancel-confirmation) : > "$REV_STARTED"; /bin/sleep 30; exit 1 ;;
		*) exit 1 ;;
		esac
		;;
	esac
done
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	e := New(ExecutorConfig{Commit: commit})
	e.shell = shell.NewTestShell(t)
	e.shell.Env.Set("PATH", binDir)
	e.shell.Env.Set("FETCH_MODE", mode)
	e.shell.Env.Set("EXPECTED_COMMIT", commit)
	e.shell.Env.Set("REV_STARTED", filepath.Join(t.TempDir(), "rev-started"))
	return e
}
