package clicommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/core"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
	"github.com/urfave/cli/v3"
)

func TestAgentStartFeatures_OpenTelemetryTracing(t *testing.T) {
	t.Parallel()

	features := AgentStartConfig{OpenTelemetryTracing: true}.Features(t.Context())
	if !slices.Contains(features, "opentelemetry-tracing") {
		t.Fatalf("Features() = %v, want opentelemetry-tracing", features)
	}
}

func setupHooksPath(t *testing.T) (string, func()) {
	t.Helper()

	hooksPath, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	return hooksPath, func() { _ = os.RemoveAll(hooksPath) }
}

func writeAgentHook(t *testing.T, dir, hookName, fixtureName string) string {
	t.Helper()

	filename := hookName
	fixtureFilename := fixtureName + ".sh"
	if runtime.GOOS == "windows" {
		filename = hookName + ".bat"
		fixtureFilename = fixtureName + ".bat"
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() = %v", err)
	}
	fixturePath := filepath.Join(wd, "..", "test", "fixtures", "agent-hook", fixtureFilename)
	script, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) = %v", fixturePath, err)
	}

	filepath := filepath.Join(dir, filename)
	t.Logf("Creating %q from %q", filepath, fixturePath)
	if err := os.WriteFile(filepath, script, 0o755); err != nil {
		t.Fatalf("%+v", err)
	}
	return filepath
}

func testAgentWorker(id, name string) *agent.AgentWorker {
	return agent.NewAgentWorker(
		logger.Discard,
		&api.AgentRegisterResponse{UUID: id, Name: name},
		nil,
		api.NewClient(logger.Discard, api.Config{}),
		agent.AgentWorkerConfig{},
	)
}

func TestAgentStartupHook(t *testing.T) {
	t.Parallel()

	cfg := func(hooksPath string) AgentStartConfig {
		return AgentStartConfig{
			HooksPath:    hooksPath,
			GlobalConfig: GlobalConfig{NoColor: true},
		}
	}
	prompt := "$"
	if runtime.GOOS == "windows" {
		prompt = ">"
	}

	t.Run("with agent-startup hook", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		defer closer()
		filepath := writeAgentHook(t, hooksPath, "agent-startup", "hello-world")
		log := logger.NewBuffer()
		err := agentStartupHook(log, cfg(hooksPath), nil)
		if err != nil {
			t.Fatalf("%+v", log.Messages)
		}
		if diff := cmp.Diff(log.Messages, []string{
			"[info] " + prompt + " " + filepath,
			"[info] hello world",
		}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})

	t.Run("with no agent-startup hook", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		defer closer()

		log := logger.NewBuffer()
		err := agentStartupHook(log, cfg(hooksPath), nil)
		if err != nil {
			t.Fatalf("%+v", log.Messages)
		}
		if diff := cmp.Diff(log.Messages, []string{}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})

	t.Run("with bad hooks path", func(t *testing.T) {
		t.Parallel()

		log := logger.NewBuffer()
		err := agentStartupHook(log, cfg("zxczxczxc"), nil)
		if err != nil {
			t.Fatalf("%+v", log.Messages)
		}
		if diff := cmp.Diff(log.Messages, []string{}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})
}

func TestAgentStartupHookWithAdditionalPaths(t *testing.T) {
	t.Parallel()

	cfg := func(hooksPath, additionalHooksPath string) AgentStartConfig {
		return AgentStartConfig{
			HooksPath:            hooksPath,
			AdditionalHooksPaths: []string{additionalHooksPath},
			GlobalConfig:         GlobalConfig{NoColor: true},
		}
	}
	prompt := "$"
	if runtime.GOOS == "windows" {
		prompt = ">"
	}

	t.Run("with additional agent-startup hook", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		filepath := writeAgentHook(t, hooksPath, "agent-startup", "hello-new-world")
		defer closer()

		additionalHooksPath, additionalCloser := setupHooksPath(t)
		addFilepath := writeAgentHook(t, additionalHooksPath, "agent-startup", "hello-additional-world")
		defer additionalCloser()

		log := logger.NewBuffer()
		err := agentStartupHook(log, cfg(hooksPath, additionalHooksPath), nil)
		if err != nil {
			t.Fatalf("%+v", log.Messages)
		}
		if diff := cmp.Diff(log.Messages, []string{
			"[info] " + prompt + " " + filepath,
			"[info] hello new world",
			"[info] " + prompt + " " + addFilepath,
			"[info] hello additional world",
		}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})
}

func TestAgentStartupHookEnv(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		desc      string
		workers   []*agent.AgentWorker
		wantIDs   string
		wantNames string
	}{
		{
			desc: "empty",
		},
		{
			desc:      "single agent",
			workers:   []*agent.AgentWorker{testAgentWorker("agent-123", "test-agent-1")},
			wantIDs:   "agent-123",
			wantNames: "test-agent-1",
		},
		{
			desc: "multiple agents",
			workers: []*agent.AgentWorker{
				testAgentWorker("agent-123", "test-agent-1"),
				testAgentWorker("agent-456", "test-agent-2"),
			},
			wantIDs:   "agent-123,agent-456",
			wantNames: "test-agent-1,test-agent-2",
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			env := agentLifecycleHookEnv(tc.workers)
			gotIDs, hasIDs := env.Get("BUILDKITE_AGENT_IDS")
			if !hasIDs {
				t.Fatal("BUILDKITE_AGENT_IDS is not set")
			}
			if got := gotIDs; got != tc.wantIDs {
				t.Errorf("BUILDKITE_AGENT_IDS = %q, want %q", got, tc.wantIDs)
			}
			gotNames, hasNames := env.Get("BUILDKITE_AGENT_NAMES")
			if !hasNames {
				t.Fatal("BUILDKITE_AGENT_NAMES is not set")
			}
			if got := gotNames; got != tc.wantNames {
				t.Errorf("BUILDKITE_AGENT_NAMES = %q, want %q", got, tc.wantNames)
			}
		})
	}
}

func TestAgentStartupHookWithRegisteredAgentsEnv(t *testing.T) {
	t.Parallel()

	cfg := func(hooksPath string) AgentStartConfig {
		return AgentStartConfig{
			HooksPath:    hooksPath,
			GlobalConfig: GlobalConfig{NoColor: true},
		}
	}
	prompt := "$"
	if runtime.GOOS == "windows" {
		prompt = ">"
	}

	hooksPath, closer := setupHooksPath(t)
	defer closer()

	filepath := writeAgentHook(t, hooksPath, "agent-startup", "env-hook")

	log := logger.NewBuffer()
	err := agentStartupHook(log, cfg(hooksPath), []*agent.AgentWorker{
		testAgentWorker("agent-123", "test-agent-1"),
		testAgentWorker("agent-456", "test-agent-2"),
	})
	if err != nil {
		t.Fatalf("%+v", log.Messages)
	}
	if diff := cmp.Diff(log.Messages, []string{
		"[info] " + prompt + " " + filepath,
		"[info] ids=agent-123,agent-456",
		"[info] names=test-agent-1,test-agent-2",
	}); diff != "" {
		t.Errorf("log.Messages diff (-got +want):\n%s", diff)
	}
}

func TestAgentShutdownHook(t *testing.T) {
	t.Parallel()

	cfg := func(hooksPath string) AgentStartConfig {
		return AgentStartConfig{
			HooksPath:    hooksPath,
			GlobalConfig: GlobalConfig{NoColor: true},
		}
	}
	prompt := "$"
	if runtime.GOOS == "windows" {
		prompt = ">"
	}

	t.Run("with agent-shutdown hook", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		defer closer()
		filepath := writeAgentHook(t, hooksPath, "agent-shutdown", "hello-world")
		log := logger.NewBuffer()
		agentShutdownHook(log, cfg(hooksPath), nil)

		if diff := cmp.Diff(log.Messages, []string{
			"[info] " + prompt + " " + filepath,
			"[info] hello world",
		}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})

	t.Run("with no agent-shutdown hook", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		defer closer()

		log := logger.NewBuffer()
		agentShutdownHook(log, cfg(hooksPath), nil)
		if diff := cmp.Diff(log.Messages, []string{}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})

	t.Run("with bad hooks path", func(t *testing.T) {
		t.Parallel()

		log := logger.NewBuffer()
		agentShutdownHook(log, cfg("zxczxczxc"), nil)
		if diff := cmp.Diff(log.Messages, []string{}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})

	t.Run("with registered agents env", func(t *testing.T) {
		t.Parallel()

		hooksPath, closer := setupHooksPath(t)
		defer closer()

		filepath := writeAgentHook(t, hooksPath, "agent-shutdown", "env-hook")

		log := logger.NewBuffer()
		agentShutdownHook(log, cfg(hooksPath), []*agent.AgentWorker{
			testAgentWorker("agent-123", "test-agent-1"),
			testAgentWorker("agent-456", "test-agent-2"),
		})

		if diff := cmp.Diff(log.Messages, []string{
			"[info] " + prompt + " " + filepath,
			"[info] ids=agent-123,agent-456",
			"[info] names=test-agent-1,test-agent-2",
		}); diff != "" {
			t.Errorf("log.Messages diff (-got +want):\n%s", diff)
		}
	})
}

func TestAgentStartObjectAttributes(t *testing.T) {
	// Prevent token scrubbing from re-executing the test process.
	t.Setenv("BUILDKITE_AGENT_TOKEN", "")
	for _, tc := range []struct {
		name, config, env string
		args              []string
		invalid           bool
	}{
		{name: "default"},
		{name: "invalid config", config: `object-attributes='private-invalid-json'`, invalid: true},
		{name: "invalid environment", env: "private-invalid-json", invalid: true},
		{name: "null map", args: []string{"--object-attributes=null"}, invalid: true},
		{name: "null member", args: []string{`--object-attributes={"private":null}`}, invalid: true},
		{name: "non-string member", args: []string{`--object-attributes={"private":true}`}, invalid: true},
		{name: "empty input", args: []string{"--object-attributes="}, invalid: true},
		{name: "provider limits deferred", config: `object-attributes='{"branch":"feature/payments","empty":""}'`},
		{name: "CLI replaces invalid defaults", config: `object-attributes='private-invalid-json'`, env: "private-invalid-json", args: []string{"--object-attributes={}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES", tc.env)
			if tc.env == "" {
				if err := os.Unsetenv("BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES"); err != nil {
					t.Fatal(err)
				}
			}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"message":"Invalid token"}`)
			}))
			defer server.Close()
			configPath := filepath.Join(t.TempDir(), "agent.cfg")
			if err := os.WriteFile(configPath, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := *AgentStartCommand
			app := &cli.Command{
				Name: "buildkite-agent", Commands: []*cli.Command{&cmd},
				Writer: io.Discard, ErrWriter: io.Discard,
				ExitErrHandler: func(context.Context, *cli.Command, error) {},
			}
			args := []string{"buildkite-agent", "start", "--config", configPath, "--token", "test-token", "--endpoint", server.URL, "--build-path", t.TempDir()}
			err := app.Run(t.Context(), append(args, tc.args...))
			if err == nil {
				t.Fatal("start succeeded, want validation or registration error")
			}
			if tc.invalid {
				if !strings.Contains(err.Error(), "object-attributes") || strings.Contains(err.Error(), "private") {
					t.Errorf("expected attribute validation error without customer values, got %v", err)
				}
				if got := requests.Load(); got != 0 {
					t.Errorf("invalid defaults made %d registration requests", got)
				}
			} else if got := requests.Load(); got != 1 {
				t.Errorf("valid defaults made %d registration requests, want 1; error: %v", got, err)
			}
		})
	}
}

func TestAgentStartRegistrationRejected(t *testing.T) {
	// Prevent token scrubbing from re-executing the test process.
	t.Setenv("BUILDKITE_AGENT_TOKEN", "")

	for _, tc := range []struct {
		name     string
		status   int
		message  string
		wantExit int
	}{
		{
			name:     "job unacquirable",
			status:   http.StatusUnprocessableEntity,
			message:  "Job is not eligible for job acquisition registration",
			wantExit: 27,
		},
		{
			name:     "other validation failure",
			status:   http.StatusUnprocessableEntity,
			message:  "Job acquisition tokens require acquire-job mode",
			wantExit: 1,
		},
		{
			name:     "invalid token",
			status:   http.StatusUnauthorized,
			message:  "Invalid job acquisition token",
			wantExit: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/register" {
					t.Errorf("request = %s %s, want POST /register", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"message":%q}`, tc.message)
			}))
			defer server.Close()

			configPath := filepath.Join(t.TempDir(), "buildkite-agent.cfg")
			if err := os.WriteFile(configPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// Clone the command: Run mutates it.
			cmd := *AgentStartCommand
			app := &cli.Command{
				Name:           "buildkite-agent",
				Commands:       []*cli.Command{&cmd},
				ExitErrHandler: func(context.Context, *cli.Command, error) {},
			}
			err := app.Run(t.Context(), []string{
				"buildkite-agent", "start",
				"--config", configPath,
				"--token", "test-token",
				"--endpoint", server.URL,
				"--build-path", t.TempDir(),
				"--acquire-job", "job-123",
			})
			if err == nil {
				t.Fatal("agent start succeeded, want registration failure")
			}
			gotExit := 1
			var exitErr cli.ExitCoder
			if errors.As(err, &exitErr) {
				gotExit = exitErr.ExitCode()
			}
			if gotExit != tc.wantExit {
				t.Errorf("exit code = %d, want %d (error: %v)", gotExit, tc.wantExit, err)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("requests = %d, want 1 (no retries or job acquisition)", got)
			}
		})
	}
}

func TestAgentStartJobLocked_ExitCode28(t *testing.T) {
	t.Parallel()

	// Test that the CLI command logic returns the correct exit code when ErrJobLocked is returned
	// This simulates what happens in the AgentStartCommand.Run method
	testErr := core.ErrJobLocked

	var cliErr error
	if errors.Is(testErr, core.ErrJobLocked) {
		const jobLockedExitCode = 28
		cliErr = cli.Exit(testErr, jobLockedExitCode)
	}

	var exitErr cli.ExitCoder
	if got := errors.As(cliErr, &exitErr); !got {
		t.Errorf("Expected cli.ExitCoder, got: %v", cliErr)
	}
	if got, want := exitErr.ExitCode(), 28; got != want {
		t.Errorf("Expected exit code 28 for job locked, got: %d", exitErr.ExitCode())
	}
}

func TestAgentStartJobAcquisitionRejected_ExitCode27(t *testing.T) {
	t.Parallel()

	// Test that the CLI command logic returns the correct exit code when ErrJobAcquisitionRejected is returned
	// This simulates what happens in the AgentStartCommand.Run method
	testErr := core.ErrJobAcquisitionRejected

	var cliErr error
	if errors.Is(testErr, core.ErrJobAcquisitionRejected) {
		const acquisitionFailedExitCode = 27
		cliErr = cli.Exit(testErr, acquisitionFailedExitCode)
	}

	var exitErr cli.ExitCoder
	if got := errors.As(cliErr, &exitErr); !got {
		t.Errorf("Expected cli.ExitCoder, got: %v", cliErr)
	}
	if got, want := exitErr.ExitCode(), 27; got != want {
		t.Errorf("Expected exit code 27 for job acquisition rejected, got: %d", exitErr.ExitCode())
	}
}

func TestAgentStartCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// AgentStartConfig uses NoCommandEval, so the zero value leaves command-eval
	// enabled; disabling command-eval floors every mode to strict.
	tests := []struct {
		name string
		cfg  AgentStartConfig
		want env.CheckoutOverrideMode
	}{
		{name: "default_from_job", cfg: AgentStartConfig{}, want: env.CheckoutOverrideFromJob},
		{name: "explicit_strict", cfg: AgentStartConfig{CheckoutOverrideMode: "strict"}, want: env.CheckoutOverrideStrict},
		{name: "explicit_none", cfg: AgentStartConfig{CheckoutOverrideMode: "none"}, want: env.CheckoutOverrideNone},
		{name: "no_command_eval_floors_none_to_strict", cfg: AgentStartConfig{CheckoutOverrideMode: "none", NoCommandEval: true}, want: env.CheckoutOverrideStrict},
		{name: "no_command_eval_floors_from_job_to_strict", cfg: AgentStartConfig{CheckoutOverrideMode: "from-job", NoCommandEval: true}, want: env.CheckoutOverrideStrict},
		{name: "no_command_eval_leaves_strict", cfg: AgentStartConfig{CheckoutOverrideMode: "strict", NoCommandEval: true}, want: env.CheckoutOverrideStrict},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.cfg.checkoutOverrideMode()
			if err != nil {
				t.Fatalf("checkoutOverrideMode() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("checkoutOverrideMode() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAgentStartProgramStatusEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cfg           AgentStartConfig
		explicitlySet bool
		want          bool
	}{
		{name: "exec_default", cfg: AgentStartConfig{Executor: agent.ExecutorExec}, want: true},
		{name: "kubernetes_default", cfg: AgentStartConfig{Executor: agent.ExecutorKubernetes}, want: false},
		{name: "docker_default", cfg: AgentStartConfig{Executor: agent.ExecutorDocker}, want: false},
		{name: "exec_turned_off", cfg: AgentStartConfig{Executor: agent.ExecutorExec, NoProgramStatus: true}, explicitlySet: true, want: false},
		{name: "kubernetes_turned_on", cfg: AgentStartConfig{Executor: agent.ExecutorKubernetes}, explicitlySet: true, want: true},
		{name: "kubernetes_turned_off", cfg: AgentStartConfig{Executor: agent.ExecutorKubernetes, NoProgramStatus: true}, explicitlySet: true, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.cfg.programStatusEnabled(tc.explicitlySet); got != tc.want {
				t.Errorf("programStatusEnabled(%t) = %t, want %t", tc.explicitlySet, got, tc.want)
			}
		})
	}
}

func TestAgentStartCheckoutOverrideModeInvalid(t *testing.T) {
	t.Parallel()
	cfg := AgentStartConfig{CheckoutOverrideMode: "bogus"}
	if _, err := cfg.checkoutOverrideMode(); err == nil {
		t.Error("checkoutOverrideMode() with invalid mode: want error, got nil")
	}
}

func TestBootstrapCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// BootstrapConfig uses CommandEval; the zero value disables command-eval and
	// floors the mode to strict, so cases that keep a laxer mode must set
	// CommandEval.
	tests := []struct {
		name string
		cfg  BootstrapConfig
		want env.CheckoutOverrideMode
	}{
		{name: "default_from_job", cfg: BootstrapConfig{CommandEval: true}, want: env.CheckoutOverrideFromJob},
		{name: "explicit_strict", cfg: BootstrapConfig{CheckoutOverrideMode: "strict", CommandEval: true}, want: env.CheckoutOverrideStrict},
		{name: "explicit_none", cfg: BootstrapConfig{CheckoutOverrideMode: "none", CommandEval: true}, want: env.CheckoutOverrideNone},
		{name: "command_eval_disabled_floors_none_to_strict", cfg: BootstrapConfig{CheckoutOverrideMode: "none", CommandEval: false}, want: env.CheckoutOverrideStrict},
		{name: "command_eval_disabled_floors_from_job_to_strict", cfg: BootstrapConfig{CheckoutOverrideMode: "from-job", CommandEval: false}, want: env.CheckoutOverrideStrict},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.cfg.checkoutOverrideMode()
			if err != nil {
				t.Fatalf("checkoutOverrideMode() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("checkoutOverrideMode() = %v, want %v", got, tc.want)
			}
		})
	}
}
