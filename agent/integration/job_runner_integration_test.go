package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/dockerexec"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/metrics"
	"github.com/buildkite/bintest/v3"
	"github.com/buildkite/shellwords"
)

func TestDockerExecutorRunsJobBootstrap(t *testing.T) {
	if os.Getenv("BUILDKITE_TEST_DOCKER_EXECUTOR") == "" {
		t.Skip("set BUILDKITE_TEST_DOCKER_EXECUTOR and CGO_ENABLED=0 to test against a local Docker daemon")
	}
	t.Setenv("BUILDKITE_AGENT_TOKEN", "fake-registration-token")
	builds, jobContext := t.TempDir(), t.TempDir()
	const image = "alpine:3.20"
	for _, mountSocket := range []bool{true, false} {
		t.Run(fmt.Sprintf("mount-socket=%t", mountSocket), func(t *testing.T) {
			e := createTestAgentEndpoint()
			server := e.server()
			t.Cleanup(server.Close)
			docker, err := dockerexec.Prepare(t.Context(), logger.Discard, dockerexec.Config{
				Image: "not-the-job-image:unused", MountSocket: mountSocket,
				BuildPath: builds, JobContextDir: jobContext, SocketsPath: t.TempDir(),
				CancelSignal: process.SIGTERM,
			})
			if err != nil {
				t.Fatal(err)
			}
			socketCheck := "test -S /var/run/docker.sock"
			if !mountSocket {
				socketCheck = "test ! -S /var/run/docker.sock"
			}
			command := `set -eu
test -r /etc/alpine-release
test "$BUILDKITE_IMAGE" = alpine:3.20
test "$BUILDKITE_AGENT_ACCESS_TOKEN" = bkaj_job-token
test -z "${BUILDKITE_AGENT_TOKEN:-}"
test -z "${BUILDKITE_AGENT_BOOTSTRAP_EXIT_STATUS_FILE+x}"
test -r "$BUILDKITE_ENV_JSON_FILE"
test -S "$BUILDKITE_AGENT_JOB_API_SOCKET"
` + socketCheck + `
echo 'container bootstrap contract ok'
exit 125`
			if err := runJob(t, t.Context(), testRunJobConfig{
				job: &api.Job{
					ID: defaultJobID, Token: "bkaj_job-token", Image: image, ChunksMaxSizeBytes: 100_000,
					Env: map[string]string{
						"BUILDKITE_AGENT_NAME":        "docker-test-agent",
						"BUILDKITE_BRANCH":            "main",
						"BUILDKITE_COMMAND":           command,
						"BUILDKITE_COMMIT":            "HEAD",
						"BUILDKITE_IMAGE":             "untrusted-env-image",
						"BUILDKITE_JOB_ID":            defaultJobID,
						"BUILDKITE_ORGANIZATION_SLUG": "test",
						"BUILDKITE_PIPELINE_PROVIDER": "custom",
						"BUILDKITE_PIPELINE_SLUG":     "test",
						"BUILDKITE_REPO":              "https://example.invalid/repo.git",
					},
				},
				server: server, cancelSignal: process.SIGTERM,
				agentCfg: agent.AgentConfiguration{
					Executor: agent.ExecutorDocker, DockerExecutor: docker,
					BuildPath: builds, JobContextDir: jobContext, SkipCheckout: true, CommandEval: true,
					Shell: "/bin/sh -e -c", GitCommitVerification: "off", GitMirrorCheckoutMode: "reference",
					CheckoutOverrideMode: env.CheckoutOverrideFromJob,
				},
			}); err != nil {
				t.Fatal(err)
			}
			logs := e.logsFor(t, defaultJobID)
			finish := e.finishesFor(t, defaultJobID)
			if len(finish) != 1 || finish[0].ExitStatus != "125" || finish[0].SignalReason != "" || !strings.Contains(logs, "container bootstrap contract ok\n") {
				t.Fatalf("expected exit 125 and the bootstrap marker, got %v; job log:\n%s", finish, logs)
			}
			if entries, err := os.ReadDir(jobContext); err != nil || len(entries) != 0 {
				t.Errorf("job context not cleaned up: %v, %v", entries, err)
			}
		})
	}
}

func TestPostBootstrapHook(t *testing.T) {
	t.Parallel()
	ctx, _ := experiments.Enable(t.Context(), experiments.PostBootstrapHook)
	for _, tc := range []struct {
		name          string
		bootstrapExit int
		hookExit      int
		startFailure  bool
	}{
		{name: "success"},
		{name: "failed_bootstrap", bootstrapExit: 7},
		{name: "failed_hook", hookExit: 3},
		{name: "start_failure", bootstrapExit: -1, startFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hooksDir := t.TempDir()
			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			post := mockAgentHook(t, hooksDir, "post-bootstrap")
			defer post.CheckAndClose(t) //nolint:errcheck // bintest logs to t
			post.Expect().Once().AndCallFunc(func(c *bintest.Call) {
				for key, want := range map[string]string{
					"BUILDKITE_JOB_ID":                  defaultJobID,
					"BUILDKITE_AGENT_ACCESS_TOKEN":      "bkaj_job-token",
					"BUILDKITE_AGENT_ENDPOINT":          server.URL,
					"BUILDKITE_NO_HTTP2":                "false",
					"BUILDKITE_AGENT_DEBUG":             "false",
					"BUILDKITE_AGENT_DEBUG_HTTP":        "false",
					"BUILDKITE_BOOTSTRAP_EXIT_STATUS":   strconv.Itoa(tc.bootstrapExit),
					"BUILDKITE_BOOTSTRAP_SIGNAL":        "",
					"BUILDKITE_BOOTSTRAP_SIGNAL_REASON": "",
					"POST_BOOTSTRAP_UNTRUSTED":          "",
				} {
					if tc.startFailure && key == "BUILDKITE_BOOTSTRAP_SIGNAL_REASON" {
						want = agent.SignalReasonProcessRunError
					}
					if got := c.GetEnv(key); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				for _, key := range []string{"BUILDKITE_ENV_FILE", "BUILDKITE_ENV_JSON_FILE"} {
					if contents, err := os.ReadFile(c.GetEnv(key)); err != nil || !strings.Contains(string(contents), "POST_BOOTSTRAP_UNTRUSTED") {
						t.Errorf("%s must still contain the job environment: %v", key, err)
					}
				}
				if finishes := e.finishesFor(t, defaultJobID); len(finishes) != 0 {
					t.Error("job finished before post-bootstrap completed")
				}
				wantLog := "final bootstrap output"
				if tc.startFailure {
					wantLog = "Error running job:"
				}
				if !strings.Contains(e.logsFor(t, defaultJobID), wantLog) {
					t.Errorf("job logs must contain %q before post-bootstrap starts", wantLog)
				}
				if _, err := fmt.Fprintln(c.Stdout, "host cleanup output"); err != nil {
					t.Errorf("writing hook output: %v", err)
				}
				c.Exit(tc.hookExit)
			})
			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
			logs := logger.NewBuffer()
			cfg := testRunJobConfig{
				job: &api.Job{
					ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
					ChunksIntervalSeconds: 3600, // Keep final output buffered until the process exits.
					Env:                   map[string]string{"POST_BOOTSTRAP_UNTRUSTED": "must not be exported"},
				},
				server: server, agentCfg: agent.AgentConfiguration{HooksPath: hooksDir}, logger: logs,
			}
			if tc.startFailure {
				mb.Expect().NotCalled()
				cfg.agentCfg.BootstrapScript = filepath.Join(t.TempDir(), "missing-bootstrap")
			} else {
				mb.Expect().Once().AndCallFunc(func(c *bintest.Call) {
					if _, err := fmt.Fprintln(c.Stdout, "final bootstrap output"); err != nil {
						t.Errorf("writing bootstrap output: %v", err)
					}
					c.Exit(tc.bootstrapExit)
				})
				cfg.mockBootstrap = mb
			}
			if err := runJob(t, ctx, cfg); err != nil {
				t.Fatalf("runJob: %v", err)
			}
			finish := e.finishesFor(t, defaultJobID)[0]
			if finish.ExitStatus != strconv.Itoa(tc.bootstrapExit) {
				t.Errorf("exit status = %s, want %d", finish.ExitStatus, tc.bootstrapExit)
			}
			if strings.Contains(e.logsFor(t, defaultJobID), "host cleanup output") {
				t.Error("post-bootstrap output leaked into job logs")
			}
			if !strings.Contains(strings.Join(logs.Messages, "\n"), "host cleanup output") {
				t.Error("post-bootstrap output missing from agent logs")
			}
			if tc.hookExit != 0 && !strings.Contains(strings.Join(logs.Messages, "\n"), "[error] Finished post-bootstrap hook") {
				t.Error("post-bootstrap failure missing from agent logs")
			}
		})
	}
}

func TestPostBootstrapHookRequiresExperiment(t *testing.T) {
	t.Parallel()
	hooksDir := t.TempDir()
	post := mockAgentHook(t, hooksDir, "post-bootstrap")
	post.Expect().NotCalled()
	defer post.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb := mockBootstrap(t)
	mb.Expect().Once().AndExitWith(7)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()
	if err := runJob(t, t.Context(), testRunJobConfig{
		job: &api.Job{
			ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
			Env: map[string]string{"BUILDKITE_AGENT_EXPERIMENT": experiments.PostBootstrapHook},
		},
		server: server, mockBootstrap: mb,
		agentCfg: agent.AgentConfiguration{HooksPath: hooksDir, PostBootstrapTimeout: time.Second},
	}); err != nil {
		t.Fatal(err)
	}
	if finish := e.finishesFor(t, defaultJobID)[0]; finish.ExitStatus != "7" {
		t.Errorf("job exit status = %s, want 7", finish.ExitStatus)
	}
}

func TestPostBootstrapHookTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell and signals")
	}
	t.Parallel()
	ctx, _ := experiments.Enable(t.Context(), experiments.PostBootstrapHook)
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		timedOut bool
	}{
		{name: "default_one_second", timedOut: true},
		{name: "shorter_override", timeout: 50 * time.Millisecond, timedOut: true},
		{name: "longer_override", timeout: 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hooksDir := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(executable, "write-exec", filepath.Join(hooksDir, "post-bootstrap"))
			// Both the hook and its child ignore SIGTERM. The timeout must kill
			// their process group without another cancellation grace period.
			cmd.Stdin = strings.NewReader("#!/bin/sh\ntrap '' TERM\n(sleep 2; echo cleanup-finished) &\nwait\n")
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
			mb.Expect().Once().AndExitWith(7)
			logs := logger.NewBuffer()
			if err := runJob(t, ctx, testRunJobConfig{
				job: &api.Job{
					ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
					Env: map[string]string{"BUILDKITE_POST_BOOTSTRAP_TIMEOUT": "30s"},
				},
				server: server, mockBootstrap: mb, logger: logs,
				agentCfg: agent.AgentConfiguration{
					HooksPath: hooksDir, PostBootstrapTimeout: tc.timeout,
					CancelSignalTimeout: 30 * time.Second,
				},
			}); err != nil {
				t.Fatal(err)
			}
			output := strings.Join(logs.Messages, "\n")
			if got := strings.Contains(output, "post-bootstrap hook timed out"); got != tc.timedOut {
				t.Errorf("timeout warning present = %t, want %t", got, tc.timedOut)
			}
			if tc.timeout == 0 && !strings.Contains(output, "post-bootstrap hook timed out after 1s") {
				t.Error("unconfigured hook must use the one-second timeout")
			}
			if got := strings.Contains(output, "cleanup-finished"); got == tc.timedOut {
				t.Errorf("cleanup completed = %t, want %t", got, !tc.timedOut)
			}
			finish := e.finishesFor(t, defaultJobID)[0]
			if finish.ExitStatus != "7" || finish.Signal != "" || finish.SignalReason != "" {
				t.Errorf("job result = %+v, want exit 7 without a signal or signal reason", finish)
			}
		})
	}
}

func TestPostBootstrapHookAfterSIGKILL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX signals")
	}
	t.Parallel()
	experimentCtx, _ := experiments.Enable(t.Context(), experiments.PostBootstrapHook)
	for _, tc := range []struct {
		name          string
		reason        agent.CancelReason
		cancelContext bool
	}{
		{name: "cancel", reason: agent.CancelReasonJobState},
		{name: "timeout", reason: agent.CancelReasonJobTimeout},
		{name: "agent_stop", reason: agent.CancelReasonAgentStopping},
		{name: "cancelled_context", cancelContext: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(experimentCtx)
			defer cancel()
			hooksDir := t.TempDir()
			ready := make(chan struct{})
			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
			mb.Expect().Once().AndCallFunc(func(c *bintest.Call) {
				c.Exit(0)
				close(ready)
			})
			// Ignore SIGTERM so cancellation must escalate to SIGKILL. The
			// readiness command runs only once the signal disposition is set.
			bootstrap := filepath.Join(t.TempDir(), "bootstrap")
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(executable, "write-exec", bootstrap)
			cmd.Stdin = strings.NewReader(fmt.Sprintf("#!/bin/sh\ntrap '' TERM\n%q\nwhile :; do sleep 1; done\n", mb.Path))
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			post := mockAgentHook(t, hooksDir, "post-bootstrap")
			defer post.CheckAndClose(t) //nolint:errcheck // bintest logs to t
			post.Expect().Once().AndCallFunc(func(c *bintest.Call) {
				if got := c.GetEnv("BUILDKITE_BOOTSTRAP_SIGNAL"); got != "SIGKILL" {
					t.Errorf("signal = %q, want SIGKILL", got)
				}
				if got := c.GetEnv("BUILDKITE_BOOTSTRAP_EXIT_STATUS"); got != "-1" {
					t.Errorf("exit status = %q, want -1", got)
				}
				if !tc.cancelContext {
					want := agent.SignalReasonCancel
					if tc.reason == agent.CancelReasonAgentStopping {
						want = agent.SignalReasonAgentStop
					}
					if got := c.GetEnv("BUILDKITE_BOOTSTRAP_SIGNAL_REASON"); got != want {
						t.Errorf("signal reason = %q, want %q", got, want)
					}
				}
				if len(e.finishesFor(t, defaultJobID)) != 0 {
					t.Error("job finished before cleanup")
				}
				c.Exit(0)
			})
			m := metrics.NewCollector(logger.Discard, metrics.CollectorConfig{})
			jr, err := agent.NewJobRunner(ctx, logger.Discard, api.NewClient(logger.Discard, api.Config{Endpoint: server.URL}), agent.JobRunnerConfig{
				Job:                &api.Job{ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024},
				AgentConfiguration: agent.AgentConfiguration{HooksPath: hooksDir, BootstrapScript: bootstrap, CancelSignalTimeout: 10 * time.Millisecond},
				MetricsScope:       m.Scope(metrics.Tags{}),
				JobStatusInterval:  time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			cancelDone := make(chan struct{})
			go func() {
				defer close(cancelDone)
				select {
				case <-ready:
				case <-ctx.Done():
					return
				}
				if tc.cancelContext {
					cancel()
				} else if err := jr.Cancel(tc.reason); err != nil {
					t.Errorf("Cancel: %v", err)
				}
			}()
			if err := jr.Run(ctx, nil); err != nil {
				t.Errorf("Run: %v", err)
			}
			<-cancelDone
			if !tc.cancelContext {
				finish := e.finishesFor(t, defaultJobID)[0]
				if finish.ExitStatus != "-1" || finish.Signal != "SIGKILL" {
					t.Errorf("finish = %+v, want SIGKILL exit -1", finish)
				}
			}
		})
	}
}

func TestPreBootstrapHookScripts(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name     string
		contents string
		ext      string
		allowed  bool
	}

	testCases := []testCase{
		{
			name:     "sh_success",
			contents: "#!/bin/sh\necho hello from a pre-bootstrap hook!\n",
			ext:      "",
			allowed:  true,
		},
		{
			name:     "sh_failure",
			contents: "#!/bin/sh\nexit 1\n",
			ext:      "",
			allowed:  false,
		},
	}

	if runtime.GOOS == "windows" {
		testCases = append(
			testCases,
			testCase{
				name:     "bat_success",
				contents: "exit 0",
				ext:      ".bat",
				allowed:  true,
			},
			testCase{
				name:     "bat_failure",
				contents: "exit 1",
				ext:      ".bat",
				allowed:  false,
			},
			testCase{
				name:     "powershell_failure",
				contents: "Exit 0",
				ext:      ".ps1",
				allowed:  true,
			},
			testCase{
				name:     "powershell_failure",
				contents: "Exit 1",
				ext:      ".ps1",
				allowed:  false,
			},
		)
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			hooksDir, err := os.MkdirTemp("", "bootstrap-hooks")
			if err != nil {
				t.Fatalf("making bootstrap-hooks directory: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(hooksDir) })

			hookPath := filepath.Join(hooksDir, "pre-bootstrap"+tc.ext)
			testMainPath, err := os.Executable()
			if err != nil {
				t.Fatalf("os.Executable() error = %v, want nil", err)
			}

			// Write pre-bootstrap hook in a subprocess to avoid intermittent ETXTBSY errors on Linux
			cmd := exec.Command(testMainPath, "write-exec", hookPath)
			cmd.Stdin = strings.NewReader(tc.contents)
			err = cmd.Run()
			if err != nil {
				t.Fatalf("cmd.Run() error = %v, want nil", err)
			}

			// Creates a mock agent API
			e := createTestAgentEndpoint()
			server := e.server()
			t.Cleanup(server.Close)

			j := &api.Job{
				ID:                 defaultJobID,
				ChunksMaxSizeBytes: 1024,
				Env: map[string]string{
					"BUILDKITE_COMMAND": "echo hello world",
				},
				Token: "bkaj_job-token",
			}

			mb := mockBootstrap(t)
			if tc.allowed {
				mb.Expect().Once().AndExitWith(0)
			} else {
				mb.Expect().NotCalled()
			}
			err = runJob(t, ctx, testRunJobConfig{
				job:           j,
				server:        server,
				agentCfg:      agent.AgentConfiguration{HooksPath: hooksDir},
				mockBootstrap: mb,
			})
			if err != nil {
				t.Fatalf("runJob() error = %v", err)
			}

			mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
		})
	}
}

func TestPreBootstrapHookRefusesJob(t *testing.T) {
	t.Parallel()
	ctx, _ := experiments.Enable(t.Context(), experiments.PostBootstrapHook)

	hooksDir, err := os.MkdirTemp("", "bootstrap-hooks")
	if err != nil {
		t.Fatalf("making bootstrap-hooks directory: %v", err)
	}

	t.Cleanup(func() {
		os.RemoveAll(hooksDir) //nolint:errcheck // Hooks dir removal is best-effort cleanup.
	})

	mockPB := mockPreBootstrap(t, hooksDir)
	mockPB.Expect().Once().AndCallFunc(func(c *bintest.Call) {
		c.Exit(1) // Fail the pre-bootstrap hook
	})
	defer mockPB.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	post := mockAgentHook(t, hooksDir, "post-bootstrap")
	post.Expect().NotCalled()
	defer post.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	jobID := "my-job-id"
	j := &api.Job{
		ID:                 jobID,
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMMAND":              "echo hello world",
			"BUILDKITE_CAPTURE_AGENT_ERRORS": "true",
		},
		Token: "bkaj_job-token",
	}

	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	mb := mockBootstrap(t)
	mb.Expect().NotCalled()   // The bootstrap won't be called, as the pre-bootstrap hook failed
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	err = runJob(t, ctx, testRunJobConfig{
		job:           j,
		server:        server,
		agentCfg:      agent.AgentConfiguration{HooksPath: hooksDir},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	job := e.finishesFor(t, jobID)[0]

	if got, want := job.ExitStatus, "-1"; got != want {
		t.Errorf("job.ExitStatus = %q, want %q", got, want)
	}

	if got, want := job.SignalReason, "agent_refused"; got != want {
		t.Errorf("job.SignalReason = %q, want %q", got, want)
	}

	captured := e.capturedErrorsFor(t, jobID)
	if len(captured) != 1 || captured[0].Code != "buildkite.job_rejected" || !strings.HasPrefix(captured[0].Message, "This agent's pre-bootstrap hook rejected the job.") {
		t.Errorf("captured errors = %+v, want buildkite.job_rejected by the pre-bootstrap hook", captured)
	}
}

func TestPreBootstrapHookTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell and signals")
	}
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("experiment=%t", enabled), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if enabled {
				ctx, _ = experiments.Enable(ctx, experiments.PreBootstrapHookTimeout)
			}
			hooksDir := t.TempDir()
			hookPath := filepath.Join(hooksDir, "pre-bootstrap")
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(executable, "write-exec", hookPath)
			// A timeout must stop the child too, even when both ignore SIGTERM.
			cmd.Stdin = strings.NewReader("#!/bin/sh\ntrap '' TERM\necho validation-started\n(sleep 1; echo validation-completed) &\nwait\n")
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}

			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			wantExit, wantReason := "0", ""
			if enabled {
				wantExit, wantReason = "-1", "agent_refused"
			}
			logs := logger.NewBuffer()
			if err := runJob(t, ctx, testRunJobConfig{
				job: &api.Job{ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024, Env: map[string]string{
					"BUILDKITE_AGENT_EXPERIMENT":      experiments.PreBootstrapHookTimeout,
					"BUILDKITE_PRE_BOOTSTRAP_TIMEOUT": "30s",
					"BUILDKITE_CAPTURE_AGENT_ERRORS":  "true",
				}},
				server: server, logger: logs,
				agentCfg: agent.AgentConfiguration{
					HooksPath: hooksDir, PreBootstrapTimeout: 300 * time.Millisecond,
					BootstrapScript: "/bin/sh -c 'echo bootstrap-started'",
				},
			}); err != nil {
				t.Fatal(err)
			}

			finish := e.finishesFor(t, defaultJobID)[0]
			if finish.ExitStatus != wantExit || finish.SignalReason != wantReason {
				t.Errorf("job result = (%s, %s), want (%s, %s)", finish.ExitStatus, finish.SignalReason, wantExit, wantReason)
			}
			agentLogs := strings.Join(logs.Messages, "\n")
			if !strings.Contains(agentLogs, "validation-started") || strings.Contains(agentLogs, "validation-completed") == enabled {
				t.Errorf("unexpected hook output: %s", agentLogs)
			}
			jobLogs := e.logsFor(t, defaultJobID)
			if strings.Contains(jobLogs, "bootstrap-started") == enabled {
				t.Errorf("unexpected bootstrap output: %q", jobLogs)
			}
			if enabled {
				if want := fmt.Sprintf("pre-bootstrap hook timed out after 300ms: %q", hookPath); !strings.Contains(agentLogs, want) {
					t.Errorf("agent log missing %q: %s", want, agentLogs)
				}
				if !strings.Contains(jobLogs, "pre-bootstrap hook timed out") || strings.Contains(jobLogs, "validation-started") || strings.Contains(jobLogs, hookPath) {
					t.Errorf("job log should show the timeout, not the hook output or path: %q", jobLogs)
				}
				captured := e.capturedErrorsFor(t, defaultJobID)
				if len(captured) != 1 || captured[0].Code != "buildkite.job_rejected" || !strings.Contains(captured[0].Message, "pre-bootstrap hook timed out") {
					t.Errorf("captured errors = %+v, want a pre-bootstrap timeout rejection", captured)
				}
			}
		})
	}
}

func TestJobRunner_WhenBootstrapExits_ItSendsTheExitStatusToTheAPI(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	exits := []int{0, 1, 2, 3, 125}
	for _, exit := range exits {
		t.Run(fmt.Sprintf("exit-%d", exit), func(t *testing.T) {
			t.Parallel()

			j := &api.Job{
				ID:                 "my-job-id",
				ChunksMaxSizeBytes: 1024,
				Env: map[string]string{
					"BUILDKITE_COMMAND": "echo hello world",
				},
				Token: "bkaj_job-token",
			}

			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

			mb.Expect().Once().AndExitWith(exit)

			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()

			err := runJob(t, ctx, testRunJobConfig{
				job:           j,
				server:        server,
				agentCfg:      agent.AgentConfiguration{},
				mockBootstrap: mb,
			})
			if err != nil {
				t.Fatalf("runJob() error = %v", err)
			}

			finish := e.finishesFor(t, "my-job-id")[0]

			wantStatus, wantReason := strconv.Itoa(exit), ""
			if exit == 125 {
				// A legacy bootstrap has no separate status report.
				wantStatus, wantReason = "-1", agent.SignalReasonProcessRunError
			}
			if finish.ExitStatus != wantStatus || finish.SignalReason != wantReason {
				t.Errorf("finish status = (%q, %q), want (%q, %q)", finish.ExitStatus, finish.SignalReason, wantStatus, wantReason)
			}
		})
	}
}

func TestJobRunnerDistinguishesBootstrapExit125(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell and the Kubernetes Unix socket")
	}
	t.Setenv("BUILDKITE_CONTAINER_COUNT", "1")

	for _, executor := range []string{agent.ExecutorExec, agent.ExecutorKubernetes} {
		for _, tc := range []struct {
			name       string
			secrets    string
			wantLog    string
			wantStatus string
			wantReason string
		}{
			{name: "command", wantLog: "The command exited with status 125", wantStatus: "125"},
			{name: "setup", secrets: "{", wantLog: "failed to parse secrets JSON", wantStatus: "-1", wantReason: agent.SignalReasonProcessRunError},
		} {
			t.Run(executor+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()

				// Keep the path short enough for a Unix socket.
				dir, err := os.MkdirTemp("", "bk-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir) })

				endpoint := createTestAgentEndpoint()
				server := endpoint.server()
				t.Cleanup(server.Close)
				exe := self.Path(ctx)
				cfg := testRunJobConfig{
					job: &api.Job{
						ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
						Env: map[string]string{
							"BUILDKITE_AGENT_NAME":        "test-agent",
							"BUILDKITE_BRANCH":            "main",
							"BUILDKITE_COMMAND":           "test -z \"${BUILDKITE_AGENT_BOOTSTRAP_EXIT_STATUS_FILE+x}\" || exit 42; exit 125",
							"BUILDKITE_COMMIT":            "HEAD",
							"BUILDKITE_JOB_ID":            defaultJobID,
							"BUILDKITE_ORGANIZATION_SLUG": "test",
							"BUILDKITE_PIPELINE_PROVIDER": "custom",
							"BUILDKITE_PIPELINE_SLUG":     "test",
							"BUILDKITE_REPO":              "https://example.invalid/repo.git",
							"BUILDKITE_SECRETS_CONFIG":    tc.secrets,
						},
					},
					server: server, cancelSignal: process.SIGTERM,
					agentCfg: agent.AgentConfiguration{
						Executor: executor, BuildPath: dir, JobContextDir: dir, SkipCheckout: true,
						BootstrapScript: shellwords.Quote(exe) + " bootstrap",
						CommandEval:     true, Shell: "/bin/sh -e -c", GitCommitVerification: "off", GitMirrorCheckoutMode: "reference",
					},
				}
				runner := newTestJobRunner(t, ctx, cfg)

				var kube *exec.Cmd
				var kubeLog bytes.Buffer
				if executor == agent.ExecutorKubernetes {
					kube = exec.CommandContext(ctx, exe, "kubernetes-bootstrap",
						"--kubernetes-container-id=0", "--job-context-dir="+dir)
					kube.Env = append(os.Environ(), "BUILDKITE_COMMAND="+cfg.job.Env["BUILDKITE_COMMAND"])
					kube.Stdout, kube.Stderr = &kubeLog, &kubeLog
					if err := kube.Start(); err != nil {
						t.Fatal(err)
					}
				}
				runErr := runner.Run(ctx, nil)
				if kube != nil {
					var exitErr *exec.ExitError
					if err := kube.Wait(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 125 {
						t.Errorf("kubernetes-bootstrap error = %v, want exit 125; log:\n%s", err, &kubeLog)
					}
				}
				if runErr != nil {
					t.Fatal(runErr)
				}
				logs := endpoint.logsFor(t, defaultJobID)
				if !strings.Contains(logs, tc.wantLog) {
					t.Errorf("job log did not contain %q:\n%s", tc.wantLog, logs)
				}
				finishes := endpoint.finishesFor(t, defaultJobID)
				if len(finishes) != 1 || finishes[0].ExitStatus != tc.wantStatus || finishes[0].SignalReason != tc.wantReason {
					t.Fatalf("job result = %+v, want status %q and reason %q; log:\n%s", finishes, tc.wantStatus, tc.wantReason, logs)
				}
				reports, err := filepath.Glob(filepath.Join(dir, "bootstrap-exit-*"))
				if err != nil || len(reports) != 0 {
					t.Errorf("bootstrap reports after job cleanup = %v, %v; want none", reports, err)
				}
			})
		}
	}
}

func TestJobRunner_WhenJobHasToken_ItOverridesAccessToken(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	jobToken := "bkaj_actually-llamas-are-only-okay"

	j := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Token:              jobToken,
		Env: map[string]string{
			"BUILDKITE_COMMAND": "echo hello world",
		},
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_AGENT_ACCESS_TOKEN"), jobToken; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_AGENT_ACCESS_TOKEN) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           j,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestJobRunnerPassesCheckoutOverrideModeToBootstrapAndEnvFile(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	j := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMMAND": "echo hello world",
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	t.Cleanup(func() {
		if err := mb.CheckAndClose(t); err != nil {
			t.Errorf("mb.CheckAndClose(t) error = %v", err)
		}
	})

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_CHECKOUT_OVERRIDE_MODE"), "strict"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_CHECKOUT_OVERRIDE_MODE) = %q, want %q", got, want)
			c.Exit(1)
			return
		}

		envFile := c.GetEnv("BUILDKITE_ENV_FILE")
		contents, err := os.ReadFile(envFile)
		if err != nil {
			t.Errorf("os.ReadFile(%q) error = %v", envFile, err)
			c.Exit(1)
			return
		}

		if !strings.Contains(string(contents), "BUILDKITE_CHECKOUT_OVERRIDE_MODE") {
			t.Errorf("env file %q did not contain BUILDKITE_CHECKOUT_OVERRIDE_MODE", envFile)
			c.Exit(1)
			return
		}

		c.Exit(0)
	})

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           j,
		server:        server,
		agentCfg:      agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideStrict},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

// TODO 2023-07-17: What is this testing? How is it testing it?
// Maybe that the job runner pulls the access token from the API client? but that's all handled in the `runJob` helper...
func TestJobRunnerPassesAccessTokenToBootstrap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	j := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMMAND": "echo hello world",
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_AGENT_ACCESS_TOKEN"), "bkaj_job-token"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_AGENT_ACCESS_TOKEN) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           j,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestJobRunnerIgnoresPipelineChangesToProtectedVars(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	j := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMMAND":      "echo hello world",
			"BUILDKITE_COMMAND_EVAL": "false",
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_COMMAND_EVAL"), "true"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_COMMAND_EVAL) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	testCfg := testRunJobConfig{
		job:           j,
		server:        server,
		agentCfg:      agent.AgentConfiguration{CommandEval: true},
		mockBootstrap: mb,
	}

	if err := runJob(t, ctx, testCfg); err != nil {
		t.Errorf("runJob(t, ctx, %v) = %v", testCfg, err)
	}
}

func TestChunksIntervalSeconds_ControlsUploadTiming(t *testing.T) {
	t.Parallel()

	runTestWithInterval := func(t *testing.T, intervalSeconds int) int {
		t.Helper()

		var chunkCount atomic.Int64

		e := createTestAgentEndpoint()
		server := e.server(route{
			Method: "POST",
			Path:   "/jobs/{id}/chunks",
			HandlerFunc: func(rw http.ResponseWriter, req *http.Request) {
				chunkCount.Add(1)
				e.chunksHandler()(rw, req)
			},
		})
		t.Cleanup(server.Close)

		j := &api.Job{
			ID:                    defaultJobID,
			ChunksMaxSizeBytes:    100_000, // large number that will never get divided into multiple chunks
			ChunksIntervalSeconds: intervalSeconds,
			Env:                   map[string]string{},
			Token:                 "bkaj_job-token",
		}

		mb := mockBootstrap(t)
		mb.Expect().Once().AndCallFunc(func(c *bintest.Call) {
			start := time.Now()
			for time.Since(start) < 4*time.Second {
				_, _ = fmt.Fprintf(c.Stdout, "Log output at start+%v\n", time.Since(start))
				time.Sleep(100 * time.Millisecond)
			}
			c.Exit(0)
		})

		if err := runJob(t, t.Context(), testRunJobConfig{
			job:           j,
			server:        server,
			agentCfg:      agent.AgentConfiguration{},
			mockBootstrap: mb,
		}); err != nil {
			t.Fatalf("runJob() error = %v", err)
		}

		mb.CheckAndClose(t) //nolint:errcheck

		t.Logf("Interval %ds: %d chunks uploaded", intervalSeconds, chunkCount.Load())
		return int(chunkCount.Load())
	}

	t.Run("1s interval", func(t *testing.T) {
		t.Parallel()

		// With a 4s job:
		// 1s interval:
		//   first chunk + (chunks at +1s, +2s, +3s) + final chunk = 5 chunks
		// Except if the first chunk is made at 1s, in which case there could be
		// only 4 chunks (at around 1s, 2s, 3s, and a final chunk after 4s).
		if got, want := runTestWithInterval(t, 1), []int{4, 5}; !slices.Contains(want, got) {
			t.Errorf("runTestWithInterval(t, 1) = %d chunks, want one of %v", got, want)
		}
	})

	t.Run("2s interval", func(t *testing.T) {
		t.Parallel()

		// With a 4s job:
		// 2s interval:
		//   first chunk + chunk at +2s + final chunk around 4s = 3 chunks
		// Except if the first chunk is made at 2s, in which case there could be
		// only 2 chunks (at around 2s and a final chunk after 4s).
		if got, want := runTestWithInterval(t, 2), []int{2, 3}; !slices.Contains(want, got) {
			t.Errorf("runTestWithInterval(t, 2) = %d chunks, want one of %v", got, want)
		}
	})
}
