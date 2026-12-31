//go:build linux

package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/logger"
)

func TestSmolVMExecution(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("BUILDKITE_AGENT_TOKEN", "registration")
	t.Setenv("HOST_ONLY", "private")
	const cli = `#!/bin/sh
set -eu
test -z "${HOST_ONLY-}${BUILDKITE_AGENT_TOKEN-}${LD_PRELOAD-}"
case "$*" in *registration*|*sensitive*) exit 91;; esac
echo "$2" >> "$HOME/calls"
case "$2" in
  branch) test "$4" = base; echo "$6" > "$HOME/child"; test ! -f "$HOME/fail" ;;
  exec) if test "$3" = --name; then test "$4" = "$(cat "$HOME/child")"; echo 42; exit 0; fi
        test "$5" = "$(cat "$HOME/child")"; test "$3" = --stream
        test "$6" = --secret-env; test "$7" = BUILDKITE_COMMAND=BK_EXEC_0
        test "$BK_EXEC_0" = 'sensitive=$(false)'; test -z "${BK_EXEC_1-}"
        echo output; echo diagnostic >&2; exit 42 ;;
  delete) test "$4" = "$(cat "$HOME/child")"; test "$5" = --force; rm "$HOME/child" ;;
  *) exit 90 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "smolvm"), []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := JobRunnerConfig{Executor: ExecutorSmolVM, AgentConfiguration: AgentConfiguration{SmolVMParent: "base"}, Job: &api.Job{}}
	if _, err := newJobExecutor(logger.Discard, conf); err == nil {
		t.Fatal("accepted agent token fallback")
	}
	conf.Job.Token = "job-scoped"
	e, err := newJobExecutor(logger.Discard, conf)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, calls string }{
		{"exit", "branch exec exec delete"},
		{"cancel_before_run", ""},
		{"branch_failure", "branch delete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			log := filepath.Join(dir, "calls")
			if err := os.WriteFile(log, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			x, err := e.New(t.Context(), JobExecutionRequest{Output: &out, Env: []string{"BUILDKITE_COMMAND=sensitive=$(false)", "BUILDKITE_AGENT_TOKEN=registration", "LD_PRELOAD=guest"}})
			if err != nil {
				t.Fatal(err)
			}
			switch test.name {
			case "cancel_before_run":
				if err := x.Interrupt(); err != nil {
					t.Fatal(err)
				}
			case "branch_failure":
				if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err = x.Run(t.Context())
			if test.name == "exit" {
				if err != nil || x.WaitStatus().ExitStatus() != 42 || out.String() != "output\ndiagnostic\n" {
					t.Fatalf("status %v, error %v, logs %q", x.WaitStatus(), err, out.String())
				}
			} else if err == nil {
				t.Fatal("expected execution error")
			}
			if err := x.Cleanup(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(calls)), " "); got != test.calls {
				t.Errorf("calls %q, want %q", got, test.calls)
			}
		})
	}
}

// The parent must be a disposable, branchable machine with the agent installed.
func TestSmolVMLive(t *testing.T) {
	parent := os.Getenv("BUILDKITE_TEST_SMOLVM_PARENT")
	if parent == "" {
		t.Skip("set BUILDKITE_TEST_SMOLVM_PARENT to run with KVM")
	}
	t.Setenv("HOST_ONLY", "not-for-jobs")
	for _, tc := range []struct {
		name, command string
		exit          int
	}{
		{"success", `test -z "${HOST_ONLY-}" && test -s "$BUILDKITE_ENV_FILE" && test -s "$BUILDKITE_ENV_JSON_FILE" && test ! -f /tmp/previous && touch /tmp/previous && echo guest-$(uname -m)`, 0},
		{"failure", `test ! -f /tmp/previous || exit 99; exit 42`, 42},
		{"cancel", `echo waiting-$(uname -m); sleep 60`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r, err := NewJobRunner(ctx, logger.Discard, api.NewClient(logger.Discard, api.Config{Endpoint: "http://127.0.0.1:1", Token: "host-only"}), JobRunnerConfig{
				Executor:      ExecutorSmolVM,
				CancelSignal:  process.SIGTERM,
				JobContextDir: t.TempDir(),
				AgentConfiguration: AgentConfiguration{
					SmolVMParent:          parent,
					BuildPath:             "/tmp/builds",
					Shell:                 "/bin/sh -ec",
					CommandEval:           true,
					GitCommitVerification: "strict",
					GitMirrorCheckoutMode: "reference",
					CheckoutAttempts:      6,
					CancelSignalTimeout:   time.Second,
				},
				Job: &api.Job{ID: "demo", Token: "synthetic", ChunksMaxSizeBytes: 1024, Env: map[string]string{
					"BUILDKITE_COMMAND":           tc.command,
					"BUILDKITE_JOB_ID":            "demo",
					"BUILDKITE_REPO":              ".",
					"BUILDKITE_COMMIT":            "HEAD",
					"BUILDKITE_BRANCH":            "main",
					"BUILDKITE_PIPELINE_PROVIDER": "custom",
					"BUILDKITE_AGENT_NAME":        "a",
					"BUILDKITE_ORGANIZATION_SLUG": "o",
					"BUILDKITE_PIPELINE_SLUG":     "p",
					"BUILDKITE_BOOTSTRAP_PHASES":  "command",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			x := r.process
			defer func() {
				if err := x.Cleanup(t.Context()); err != nil {
					t.Error(err)
				}
			}()
			done := make(chan error, 1)
			go func() { done <- x.Run(ctx) }()
			var log strings.Builder
			if tc.name == "cancel" {
				for !strings.Contains(log.String(), "waiting-x86_64") {
					select {
					case <-x.Done():
						t.Fatalf("exited before streamed output: %v %s %s", <-done, log.String(), r.output.ReadAndTruncate())
					case <-time.After(20 * time.Millisecond):
						log.Write(r.output.ReadAndTruncate())
					}
				}
				if err := x.Interrupt(); err != nil {
					t.Error(err)
				}
			}
			err = <-done
			log.Write(r.output.ReadAndTruncate())
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			if tc.name == "cancel" && errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				t.Fatalf("%v: %s", err, log.String())
			}
			got := x.WaitStatus().ExitStatus()
			if tc.name == "cancel" && got == 0 || tc.name != "cancel" && got != tc.exit || tc.name == "success" && !strings.Contains(log.String(), "guest-x86_64") {
				t.Fatalf("exit %d, log %s", got, log.String())
			}
			t.Logf("bootstrap exit %d", got)
		})
	}
}
