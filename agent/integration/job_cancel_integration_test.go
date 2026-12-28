package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
)

// TestCancelledJobLeavesNothingRunning cancels jobs in which something ignores
// SIGTERM. The agent can take another job once Run returns, so by then
// everything the job started must have been killed.
func TestCancelledJobLeavesNothingRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell and signals")
	}
	t.Parallel()

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}

	// Ignores SIGTERM, and writes a heartbeat to a file for up to 20 seconds. It
	// writes nothing to stdout or stderr, so a closed pipe doesn't stop it.
	const stubborn = `trap '' TERM
i=0
while [ $i -lt 200 ]; do echo alive >> "$TEST_DIR/heartbeat"; i=$((i+1)); sleep 0.1; done
`
	// Exits on SIGTERM.
	const polite = `touch "$TEST_DIR/started"; sleep 20`

	for _, tc := range []struct {
		name    string
		command string
		hook    string
		started string // the file that exists once the job can be cancelled
	}{
		{name: "command", command: stubborn, started: "heartbeat"},
		{name: "post-command hook", command: polite, hook: "post-command", started: "started"},
		{name: "pre-exit hook", command: polite, hook: "pre-exit", started: "started"},
	} {
		// Which process is killed first can be a race, so try more than once.
		for i := range 5 {
			t.Run(fmt.Sprintf("%s %d", tc.name, i), func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				hooksDir := t.TempDir()
				if tc.hook != "" {
					cmd := exec.Command(executable, "write-exec", filepath.Join(hooksDir, tc.hook))
					cmd.Stdin = strings.NewReader("#!/bin/sh\n" + stubborn)
					if err := cmd.Run(); err != nil {
						t.Fatalf("writing %s hook: %v", tc.hook, err)
					}
				}

				e := createTestAgentEndpoint()
				server := e.server()
				defer server.Close()

				jr := newTestJobRunner(t, t.Context(), testRunJobConfig{
					job: &api.Job{
						ID:                 defaultJobID,
						Token:              "bkaj_job-token",
						ChunksMaxSizeBytes: 1024,
						Env: map[string]string{
							"BUILDKITE_JOB_ID":              defaultJobID,
							"BUILDKITE_AGENT_NAME":          "test-agent",
							"BUILDKITE_ORGANIZATION_SLUG":   "test",
							"BUILDKITE_PIPELINE_SLUG":       "test",
							"BUILDKITE_PIPELINE_PROVIDER":   "custom",
							"BUILDKITE_COMMIT":              "HEAD",
							"BUILDKITE_BRANCH":              "main",
							"BUILDKITE_REPO":                "https://example.invalid/private.git",
							"BUILDKITE_BUILD_CHECKOUT_PATH": t.TempDir(),
							"BUILDKITE_COMMAND":             tc.command,
							"TEST_DIR":                      dir,
						},
					},
					server:       server,
					cancelSignal: process.SIGTERM,
					agentCfg: agent.AgentConfiguration{
						BootstrapScript:       fmt.Sprintf("%q bootstrap --phases command --no-job-api", executable),
						BuildPath:             t.TempDir(),
						HooksPath:             hooksDir,
						CommandEval:           true,
						GitMirrorCheckoutMode: "reference",
						GitCommitVerification: "off",
						Shell:                 "/bin/sh -e -c",
						CancelSignalTimeout:   time.Second,
						CancelCleanupTimeout:  5 * time.Second,
					},
				})

				runDone := make(chan error, 1)
				go func() { runDone <- jr.Run(t.Context(), nil) }()

				if err := waitForFile(filepath.Join(dir, tc.started), runDone); err != nil {
					t.Fatalf("starting the job: %v\n%s", err, e.logsFor(t, defaultJobID))
				}
				if err := jr.Cancel(agent.CancelReasonJobState); err != nil {
					t.Errorf("jr.Cancel() = %v", err)
				}
				if err := <-runDone; err != nil {
					t.Errorf("jr.Run() = %v", err)
				}

				heartbeat := filepath.Join(dir, "heartbeat")
				before, err := os.ReadFile(heartbeat)
				if err != nil {
					t.Fatalf("the process that ignores SIGTERM didn't run: %v", err)
				}
				time.Sleep(time.Second)
				after, err := os.ReadFile(heartbeat)
				if err != nil {
					t.Fatalf("os.ReadFile(%q) error = %v", heartbeat, err)
				}
				if len(after) != len(before) {
					t.Error("a process of the cancelled job was still running after the job finished")
				}
			})
		}
	}
}

// waitForFile waits until path exists, or the job finishes.
func waitForFile(path string, runDone <-chan error) error {
	timeout := time.After(30 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case err := <-runDone:
			return fmt.Errorf("job finished before %s existed (error: %w)", path, err)
		case <-timeout:
			return fmt.Errorf("timed out waiting for %s", path)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
