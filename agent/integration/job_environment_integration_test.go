package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/bintest/v3"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
)

func TestControlPlaneJobLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test command uses a POSIX shell")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		source         string
		disableTracing bool
	}{
		{name: "unspecified"},
		{name: "logs flag", source: "flag"},
		{name: "logs environment", source: "environment"},
		{name: "logs config", source: "config"},
		{name: "traces flag", source: "flag", disableTracing: true},
		{name: "traces environment", source: "environment", disableTracing: true},
		{name: "traces config", source: "config", disableTracing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var exported, traces []byte
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.URL.Path != "/prefix/v1/logs" && r.URL.Path != "/prefix/v1/traces") || r.Header.Get("Authorization") != "Bearer test-logs" || r.Header.Get("Content-Type") != "application/x-protobuf" {
					t.Errorf("incorrect OTLP request: %s %s, headers=%v", r.Method, r.URL.Path, r.Header)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				mu.Lock()
				if r.URL.Path == "/prefix/v1/logs" {
					exported = append(exported, body...)
				} else {
					traces = append(traces, body...)
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/x-protobuf")
			}))
			defer collector.Close()
			root := t.TempDir()
			job := &api.Job{
				ID: defaultJobID, ChunksMaxSizeBytes: 1024, Token: "bkaj_test-job",
				Env: map[string]string{
					"BUILDKITE_JOB_ID":              defaultJobID,
					"BUILDKITE_AGENT_NAME":          "test-agent",
					"BUILDKITE_REPO":                root,
					"BUILDKITE_BUILD_CHECKOUT_PATH": root,
					"BUILDKITE_COMMIT":              "HEAD",
					"BUILDKITE_BRANCH":              "main",
					"BUILDKITE_ORGANIZATION_SLUG":   "test",
					"BUILDKITE_PIPELINE_SLUG":       "test",
					"BUILDKITE_PIPELINE_PROVIDER":   "custom",
					"BUILDKITE_COMMAND":             `printf 'otlp-job-marker %s\n' "$MY_SECRET"`,
					"MY_SECRET":                     "secret-not-for-export",
					// A pipeline must not defeat an explicit local opt-out.
					"BUILDKITE_JOB_LOGS_OTLP": "true",
				},
			}
			e := createTestAgentEndpoint()
			server := e.server(
				route{Method: "POST", Path: "/register", HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
					var request api.AgentRegisterRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					if !slices.Contains(request.Features, "control-plane-otlp-job-logs") {
						t.Error("registration did not advertise log policy support")
					}
					if err := json.NewEncoder(w).Encode(map[string]any{
						"id": "test-agent", "name": "test-agent", "access_token": "bkaj_test-session",
						"ping_interval": 1, "heartbeat_interval": 60, "job_status_interval": 60,
						"otel": map[string]any{
							"enabled": true, "job_logs": true,
							"exporter": map[string]any{
								"endpoint": collector.URL + "/prefix", "protocol": "http/protobuf",
								"headers": map[string]string{"Authorization": "Bearer test-logs"},
							},
						},
					}); err != nil {
						t.Error(err)
					}
				}},
				route{Method: "PUT", Path: "/jobs/{id}/acquire", HandlerFunc: func(w http.ResponseWriter, _ *http.Request) {
					if err := json.NewEncoder(w).Encode(job); err != nil {
						t.Error(err)
					}
				}},
				route{Method: "POST", Path: "/connect", HandlerFunc: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }},
				route{Method: "POST", Path: "/heartbeat", HandlerFunc: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }},
				route{Method: "POST", Path: "/disconnect", HandlerFunc: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }},
				route{Method: "GET", Path: "/ping", HandlerFunc: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, `{"action":"disconnect"}`)
				}},
			)
			defer server.Close()
			flag, variable := "job-logs-otlp", "BUILDKITE_JOB_LOGS_OTLP"
			if tc.disableTracing {
				flag, variable = "opentelemetry-tracing", "BUILDKITE_OPENTELEMETRY_TRACING"
			}
			config := ""
			if tc.source == "config" {
				config = flag + "=false\n"
			}
			configPath := filepath.Join(root, "agent.cfg")
			if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			args := []string{
				"start", "--config", configPath, "--token", "bkaj_registration", "--endpoint", server.URL,
				"--build-path", root, "--bootstrap-script", fmt.Sprintf("%q bootstrap --phases command --no-job-api", executable),
				"--acquire-job", defaultJobID, "--ping-mode", "poll-only", "--no-pty", "--redacted-vars", "MY_SECRET",
			}
			if tc.source == "flag" {
				args = append(args, "--"+flag+"=false")
			}
			cmd := exec.CommandContext(ctx, executable, args...)
			// Avoid inheriting unrelated agent/collector settings from the test host.
			for _, entry := range os.Environ() {
				name, _, _ := strings.Cut(entry, "=")
				if !strings.HasPrefix(name, "BUILDKITE_") && !strings.HasPrefix(name, "OTEL_") {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			if tc.source == "environment" {
				cmd.Env = append(cmd.Env, variable+"=false")
			}
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("agent start: %v\n%s", err, output)
			}
			finishes := e.finishesFor(t, defaultJobID)
			if len(finishes) != 1 || finishes[0].ExitStatus != "0" {
				t.Fatalf("job did not succeed: %+v\n%s", finishes, output)
			}
			if logs := e.logsFor(t, defaultJobID); !strings.Contains(logs, "otlp-job-marker [REDACTED]") {
				t.Fatalf("job output missing: %s", logs)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.source == "" || tc.disableTracing {
				if !bytes.Contains(exported, []byte("otlp-job-marker [REDACTED]")) || bytes.Contains(exported, []byte("secret-not-for-export")) {
					t.Error("collector did not receive redacted job output")
				}
			} else if len(exported) != 0 {
				t.Error("explicit local false did not prevent log export")
			}
			if got := len(traces) > 0; got == tc.disableTracing {
				t.Errorf("trace export = %t, want %t", got, !tc.disableTracing)
			}
		})
	}
}

func TestProtectedEnvVarsBeforeBootstrap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tests Unix Bash startup")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	for _, protect := range []bool{false, true} {
		t.Run(fmt.Sprint(protect), func(t *testing.T) {
			root := t.TempDir()
			operatorScript := filepath.Join(root, "operator.sh")
			jobScript := filepath.Join(root, "job.sh")
			for path, text := range map[string]string{
				operatorScript: "echo OPERATOR_STARTUP",
				jobScript:      "echo JOB_STARTUP",
			} {
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("BASH_ENV", operatorScript)
			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			conf := agent.AgentConfiguration{
				BootstrapScript: fmt.Sprintf("%q --noprofile --norc -c 'echo BOOTSTRAP_STARTED'", bash),
			}
			if protect {
				conf.ProtectedEnvironmentVariables = []string{"BASH_ENV"}
			}
			if err := runJob(t, t.Context(), testRunJobConfig{
				job: &api.Job{
					ID: defaultJobID, ChunksMaxSizeBytes: 1024, Token: "bkaj_job-token",
					Env: map[string]string{
						"BASH_ENV": jobScript,
						"BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES": "",
					},
				},
				server: server, agentCfg: conf,
			}); err != nil {
				t.Fatal(err)
			}
			logs := e.logsFor(t, defaultJobID)
			if finish := e.finishesFor(t, defaultJobID)[0]; finish.ExitStatus != "0" {
				t.Fatalf("bootstrap failed: %+v\n%s", finish, logs)
			}
			if !strings.Contains(logs, "BOOTSTRAP_STARTED") ||
				strings.Contains(logs, "JOB_STARTUP") == protect ||
				strings.Contains(logs, "OPERATOR_STARTUP") != protect {
				t.Errorf("protect=%t: unexpected startup output: %s", protect, logs)
			}
		})
	}
}

func TestDangerousGitEnvVarsCheckout(t *testing.T) {
	// Run real Git through the job runner and bootstrap, not just a filtered
	// map. In particular, dropping COUNT alone would leave a job-supplied
	// VALUE_0 able to override the operator's inherited config pair.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			checkout := filepath.Join(root, "checkout")
			git := func(args ...string) {
				t.Helper()
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("init", "--initial-branch=main", repo)
			if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("tracked\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git("-C", repo, "add", ".")
			git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "Initial")
			git("clone", repo, checkout)

			jobMarker := filepath.ToSlash(filepath.Join(root, "job-payload"))
			operatorMarker := filepath.ToSlash(filepath.Join(root, "operator-payload"))
			// Git invokes fsmonitor through its POSIX shell, including on Windows.
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
			t.Setenv("GIT_CONFIG_VALUE_0", `printf '%s' "$GIT_SSH_COMMAND" > '`+operatorMarker+`'`)
			t.Setenv("GIT_SSH_COMMAND", "ssh -F operator-config")
			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()
			j := &api.Job{
				ID: defaultJobID, ChunksMaxSizeBytes: 1024, Token: "bkaj_job-token",
				Env: map[string]string{
					"BUILDKITE_JOB_ID":                                      defaultJobID,
					"BUILDKITE_AGENT_NAME":                                  "test-agent",
					"BUILDKITE_REPO":                                        repo,
					"BUILDKITE_BUILD_CHECKOUT_PATH":                         checkout,
					"BUILDKITE_COMMIT":                                      "HEAD",
					"BUILDKITE_BRANCH":                                      "main",
					"BUILDKITE_ORGANIZATION_SLUG":                           "test",
					"BUILDKITE_PIPELINE_SLUG":                               "test",
					"BUILDKITE_PIPELINE_PROVIDER":                           "custom",
					"BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES": fmt.Sprint(!enabled),
					"BUILDKITE_USE_REPOSITORY_PROVIDER_GIT_CREDENTIALS":     "false",
					"BUILDKITE_USE_GITHUB_APP_GIT_CREDENTIALS":              "false",
					"GIT_CONFIG_VALUE_0":                                    `echo executed > '` + jobMarker + `'`,
					"GIT_SSH_COMMAND":                                       "ssh -F job-config",
				},
			}
			if err := runJob(t, t.Context(), testRunJobConfig{
				job: j, server: server,
				agentCfg: agent.AgentConfiguration{
					BootstrapScript:                         fmt.Sprintf("%q bootstrap --phases checkout --no-job-api --cancel-signal SIGTERM", executable),
					BuildPath:                               root,
					GitCommitVerification:                   "off",
					GitMirrorCheckoutMode:                   "reference",
					GitCheckoutFlags:                        "-f",
					GitCleanFlags:                           "-fdx",
					CheckoutAttempts:                        1,
					ProtectDangerousGitEnvironmentVariables: enabled,
				},
			}); err != nil {
				t.Fatal(err)
			}
			logs := e.logsFor(t, defaultJobID)
			if finish := e.finishesFor(t, defaultJobID)[0]; finish.ExitStatus != "0" {
				t.Fatalf("checkout failed: %+v\n%s", finish, logs)
			}
			if _, err := os.Stat(jobMarker); enabled && !os.IsNotExist(err) || !enabled && err != nil {
				t.Errorf("job payload marker: %v, want exists = %t", err, !enabled)
			}
			if enabled {
				data, err := os.ReadFile(operatorMarker)
				if err != nil || !strings.HasPrefix(string(data), "ssh -F operator-config") {
					t.Errorf("operator Git config/SSH value wasn't preserved: %q, %v", data, err)
				}
				if !strings.Contains(logs, "Ignored GIT_CONFIG_VALUE_0") || strings.Contains(logs, jobMarker) {
					t.Errorf("expected warning with name but not payload: %s", logs)
				}
			}
		})
	}
}

func TestWhenCachePathsSetInJobStep_CachePathsEnvVarIsSet(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Step: pipeline.CommandStep{
			Cache: &pipeline.Cache{
				Paths: []string{"foo", "bar"},
			},
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_AGENT_CACHE_PATHS"), "foo,bar"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_AGENT_CACHE_PATHS) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestCacheSettingsOnSelfHosted_LogsMessage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	jobID := "cache-self-hosted-job"
	job := &api.Job{
		ID:                 jobID,
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMPUTE_TYPE": "self-hosted",
		},
		Step: pipeline.CommandStep{
			Cache: &pipeline.Cache{
				Paths: []string{"vendor", "node_modules"},
			},
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb.Expect().Once().AndExitWith(0)

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	logs := e.logsFor(t, jobID)
	if !strings.Contains(logs, "Cache settings detected on self-hosted agent") {
		t.Errorf("expected logs to contain cache warning for self-hosted agent, got %q", logs)
	}
	if !strings.Contains(logs, "vendor, node_modules") {
		t.Errorf("expected logs to contain cache paths, got %q", logs)
	}
}

func TestCacheSettingsOnHosted_DoesNotLogMessage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	jobID := "cache-hosted-job"
	job := &api.Job{
		ID:                 jobID,
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMPUTE_TYPE": "hosted",
		},
		Step: pipeline.CommandStep{
			Cache: &pipeline.Cache{
				Paths: []string{"vendor", "node_modules"},
			},
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb.Expect().Once().AndExitWith(0)

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	logs := e.logsFor(t, jobID)
	if strings.Contains(logs, "Cache settings detected on self-hosted agent") {
		t.Errorf("expected logs to NOT contain cache warning for hosted agent, got %q", logs)
	}
}

func TestNoCacheSettings_DoesNotLogMessage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	jobID := "no-cache-job"
	job := &api.Job{
		ID:                 jobID,
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMPUTE_TYPE": "self-hosted",
		},
		Step:  pipeline.CommandStep{},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb.Expect().Once().AndExitWith(0)

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	logs := e.logsFor(t, jobID)
	if strings.Contains(logs, "Cache settings detected on self-hosted agent") {
		t.Errorf("expected logs to NOT contain cache warning when no cache settings, got %q", logs)
	}
}

func TestBuildkiteRequestHeaders(t *testing.T) {
	// create a mock agent API
	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	// create a client with server-specified headers
	t.Setenv("BUILDKITE_REQUEST_HEADER_BUILDKITE_HELLO", "world")
	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})
	client := api.NewClient(l, api.Config{
		Endpoint:  server.URL,
		Token:     "llamasrock",
		DebugHTTP: true,
	})

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	// The main assertion: that the `Buildkite-Hello: world` server-specified request header is
	// passed to the job environment as BUILDKITE_REQUEST_HEADER_BUILDKITE_HELLO=world. From there,
	// it'll be picked up by api.NewClient() in sub-processes like `buildkite-agent annotate` etc.
	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_REQUEST_HEADER_BUILDKITE_HELLO"), "world"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_REQUEST_HEADER_BUILDKITE_HELLO) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	err := runJob(t, t.Context(), testRunJobConfig{
		job: &api.Job{
			ID:                 "00000000-0000-0000-0000-000000000123",
			ChunksMaxSizeBytes: 1024,
			Step:               pipeline.CommandStep{},
			Token:              "bkaj_job-token",
		},
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
		client:        client,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestCheckoutScopedJobEnvOverrideHonorsCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		varName            string
		jobEnv             map[string]string
		agentCfg           agent.AgentConfiguration
		wantEnvValue       string
		wantIgnoredEnvVars []string
	}{
		{
			name:    "none_allows_job_env_to_override_clone_flags",
			varName: "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags",
			},
			agentCfg: agent.AgentConfiguration{
				GitCloneFlags:        "--mirror",
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "--no-tags",
		},
		{
			name:    "strict_locks_clone_flags_to_agent_config",
			varName: "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLONE_FLAGS": "--filter=blob:none",
			},
			agentCfg: agent.AgentConfiguration{
				GitCloneFlags:        "--mirror",
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "--mirror",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLONE_FLAGS"},
		},
		{
			name:         "default_combines_clone_filter_and_depth",
			varName:      "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv:       map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--filter=blob:none --depth=20"},
			agentCfg:     agent.AgentConfiguration{GitCloneFlags: "-v"},
			wantEnvValue: "-v --filter=blob:none --depth=20",
		},
		{
			name:         "default_combines_treeless_clone_and_depth",
			varName:      "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv:       map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--filter=tree:0 --depth=20"},
			agentCfg:     agent.AgentConfiguration{GitCloneFlags: "-v"},
			wantEnvValue: "-v --filter=tree:0 --depth=20",
		},
		{
			name:         "limited_combines_depth_and_treeless_fetch",
			varName:      "BUILDKITE_GIT_FETCH_FLAGS",
			jobEnv:       map[string]string{"BUILDKITE_GIT_FETCH_FLAGS": "--depth=5 --filter=tree:0"},
			agentCfg:     agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideLimited, GitFetchFlags: "-v --prune"},
			wantEnvValue: "-v --prune --depth=5 --filter=tree:0",
		},
		{
			name:               "limited_keeps_operator_filter_and_rejects_entire_conflicting_request",
			varName:            "BUILDKITE_GIT_FETCH_FLAGS",
			jobEnv:             map[string]string{"BUILDKITE_GIT_FETCH_FLAGS": "--depth=5 --filter=tree:0"},
			agentCfg:           agent.AgentConfiguration{GitFetchFlags: "--prune --filter=blob:none"},
			wantEnvValue:       "--prune --filter=blob:none",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_FETCH_FLAGS"},
		},
		{
			name:    "limited_rejects_mixed_clone_without_losing_fetch",
			varName: "BUILDKITE_GIT_FETCH_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags --depth=20",
				"BUILDKITE_GIT_FETCH_FLAGS": "--depth=20 --filter=blob:none",
			},
			agentCfg:           agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideLimited, GitFetchFlags: "-v --prune"},
			wantEnvValue:       "-v --prune --depth=20 --filter=blob:none",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLONE_FLAGS"},
		},
		{
			name:               "limited_rejects_depth_for_checkout_flags",
			varName:            "BUILDKITE_GIT_CHECKOUT_FLAGS",
			jobEnv:             map[string]string{"BUILDKITE_GIT_CHECKOUT_FLAGS": "--depth=5"},
			agentCfg:           agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideLimited, GitCheckoutFlags: "-f"},
			wantEnvValue:       "-f",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CHECKOUT_FLAGS"},
		},
		{
			name:               "limited_rejects_filter_for_commit_verification",
			varName:            "BUILDKITE_GIT_COMMIT_VERIFICATION",
			jobEnv:             map[string]string{"BUILDKITE_GIT_COMMIT_VERIFICATION": "--filter=blob:none"},
			agentCfg:           agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideLimited, GitCommitVerification: "strict"},
			wantEnvValue:       "strict",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_COMMIT_VERIFICATION"},
		},
		{
			name:               "limited_preserves_operator_depth_on_conflict",
			varName:            "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv:             map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--filter=blob:none --depth=20"},
			agentCfg:           agent.AgentConfiguration{GitCloneFlags: "--depth 50"},
			wantEnvValue:       "--depth 50",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLONE_FLAGS"},
		},
		{
			name:    "default_locks_clone_flags_to_agent_config",
			varName: "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags",
			},
			agentCfg: agent.AgentConfiguration{
				GitCloneFlags: "--mirror",
			},
			wantEnvValue:       "--mirror",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLONE_FLAGS"},
		},
		{
			name:    "from_job_locks_clone_flags_to_agent_config",
			varName: "BUILDKITE_GIT_CLONE_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLONE_FLAGS": "--depth=10",
			},
			agentCfg: agent.AgentConfiguration{
				GitCloneFlags:        "--mirror",
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "--mirror",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLONE_FLAGS"},
		},
		// The four vars below are emitted by the agent only on the non-default side
		// of each (submodules off, skip-checkout on, skip-fetch on, timeout > 0). On
		// that emitted side, from-job keeps agent config authoritative over backend
		// job env (via setCheckoutEnv). The silent-side counterparts, where the agent
		// stays at its default and a job value survives under from-job (matching main;
		// only strict force-emits there), are covered further below.
		{
			name:    "from_job_locks_submodules_to_agent_config",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "true",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        false,
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "false",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SUBMODULES"},
		},
		{
			name:    "from_job_locks_skip_checkout_to_agent_config",
			varName: "BUILDKITE_SKIP_CHECKOUT",
			jobEnv: map[string]string{
				"BUILDKITE_SKIP_CHECKOUT": "false",
			},
			agentCfg: agent.AgentConfiguration{
				SkipCheckout:         true,
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "true",
			wantIgnoredEnvVars: []string{"BUILDKITE_SKIP_CHECKOUT"},
		},
		{
			name:    "from_job_locks_skip_fetch_existing_commits_to_agent_config",
			varName: "BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS": "false",
			},
			agentCfg: agent.AgentConfiguration{
				GitSkipFetchExistingCommits: true,
				CheckoutOverrideMode:        env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "true",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS"},
		},
		{
			name:    "from_job_locks_checkout_timeout_to_agent_config",
			varName: "BUILDKITE_GIT_CHECKOUT_TIMEOUT",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_TIMEOUT": "99",
			},
			agentCfg: agent.AgentConfiguration{
				GitCheckoutTimeout:   60,
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "60",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CHECKOUT_TIMEOUT"},
		},
		// Silent side under from-job: the agent leaves each var at its default and
		// stays quiet, so a backend job env value survives, matching historical
		// behaviour. Only strict force-emits the default here (see the strict_*_off
		// cases below); from-job must not, hence no ignored vars.
		{
			name:    "from_job_allows_job_env_checkout_timeout_when_agent_unset",
			varName: "BUILDKITE_GIT_CHECKOUT_TIMEOUT",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_TIMEOUT": "99",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "99",
		},
		{
			name:    "from_job_allows_job_env_submodules_when_agent_default_on",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "false",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        true,
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "false",
		},
		{
			name:    "from_job_allows_job_env_skip_checkout_when_agent_default_off",
			varName: "BUILDKITE_SKIP_CHECKOUT",
			jobEnv: map[string]string{
				"BUILDKITE_SKIP_CHECKOUT": "true",
			},
			agentCfg: agent.AgentConfiguration{
				SkipCheckout:         false,
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "true",
		},
		{
			name:    "from_job_allows_job_env_skip_fetch_existing_commits_when_agent_default_off",
			varName: "BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS": "true",
			},
			agentCfg: agent.AgentConfiguration{
				GitSkipFetchExistingCommits: false,
				CheckoutOverrideMode:        env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "true",
		},
		{
			name:    "none_allows_job_env_to_enable_submodules",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "true",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        false,
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "true",
		},
		{
			name:    "strict_locks_submodules_to_agent_config",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "true",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        false,
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "false",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SUBMODULES"},
		},
		{
			name:    "none_allows_job_env_to_override_skip_checkout",
			varName: "BUILDKITE_SKIP_CHECKOUT",
			jobEnv: map[string]string{
				"BUILDKITE_SKIP_CHECKOUT": "false",
			},
			agentCfg: agent.AgentConfiguration{
				SkipCheckout:         true,
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "false",
		},
		{
			name:    "strict_locks_skip_checkout_to_agent_config",
			varName: "BUILDKITE_SKIP_CHECKOUT",
			jobEnv: map[string]string{
				"BUILDKITE_SKIP_CHECKOUT": "false",
			},
			agentCfg: agent.AgentConfiguration{
				SkipCheckout:         true,
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "true",
			wantIgnoredEnvVars: []string{"BUILDKITE_SKIP_CHECKOUT"},
		},
		{
			name:    "none_allows_job_env_to_override_sparse_checkout_paths",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutPaths: []string{"agent/path"},
				CheckoutOverrideMode:   env.CheckoutOverrideNone,
			},
			wantEnvValue: "job/path",
		},
		{
			name:    "strict_locks_sparse_checkout_paths_to_agent_config",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutPaths: []string{"agent/path"},
				CheckoutOverrideMode:   env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "agent/path",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS"},
		},
		// Empty agent config: sparse paths are exported unconditionally (unlike the
		// main-era len()>0 guard), so cover the no-agent-paths edge. Unlocked must
		// still defer to job env; locked must ignore it. The lock-on case exports an
		// empty string where main left the var unset, which the checkout consumer
		// treats identically (cleanGitSparseCheckoutPaths drops it).
		{
			name:    "none_preserves_job_env_sparse_paths_with_empty_agent_config",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "job/path",
		},
		{
			name:    "strict_locks_sparse_paths_with_empty_agent_config",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS"},
		},
		// Unlike the flag vars, sparse-checkout paths have a from-job floor: a step's
		// checkout.sparse config (delivered as backend job env) is honored under the
		// default mode, not just none. Only strict locks it to the agent config.
		{
			name:    "from_job_allows_job_env_sparse_checkout_paths",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutPaths: []string{"agent/path"},
				CheckoutOverrideMode:   env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "job/path",
		},
		{
			name:    "from_job_preserves_job_env_sparse_paths_with_empty_agent_config",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "job/path",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "job/path",
		},
		// The sparse-checkout mode shares the from-job floor with paths: pipeline/step
		// env may set it under the default mode; only strict locks it to agent config.
		{
			name:    "from_job_allows_job_env_sparse_checkout_mode",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE": "no-cone",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutMode: "cone",
				CheckoutOverrideMode:  env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "no-cone",
		},
		{
			name:    "strict_locks_sparse_checkout_mode_to_agent_config",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE": "no-cone",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutMode: "cone",
				CheckoutOverrideMode:  env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "cone",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE"},
		},
		{
			name:    "none_allows_job_env_to_override_sparse_checkout_mode",
			varName: "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE": "no-cone",
			},
			agentCfg: agent.AgentConfiguration{
				GitSparseCheckoutMode: "cone",
				CheckoutOverrideMode:  env.CheckoutOverrideNone,
			},
			wantEnvValue: "no-cone",
		},
		// Inverse cases: when the agent config sits on the side that emits no var
		// by default, the lock must still force the agent value (regression for the
		// leak where backend job env survived while checkout override was locked).
		{
			name:    "strict_locks_submodules_on_to_agent_config",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "false",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        true,
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "true",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SUBMODULES"},
		},
		{
			name:    "none_allows_job_env_to_disable_submodules",
			varName: "BUILDKITE_GIT_SUBMODULES",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES": "false",
			},
			agentCfg: agent.AgentConfiguration{
				GitSubmodules:        true,
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "false",
		},
		{
			name:    "strict_locks_skip_checkout_off_to_agent_config",
			varName: "BUILDKITE_SKIP_CHECKOUT",
			jobEnv: map[string]string{
				"BUILDKITE_SKIP_CHECKOUT": "true",
			},
			agentCfg: agent.AgentConfiguration{
				SkipCheckout:         false,
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "false",
			wantIgnoredEnvVars: []string{"BUILDKITE_SKIP_CHECKOUT"},
		},
		{
			name:    "strict_locks_skip_fetch_existing_commits_to_agent_config",
			varName: "BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS": "true",
			},
			agentCfg: agent.AgentConfiguration{
				GitSkipFetchExistingCommits: false,
				CheckoutOverrideMode:        env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "false",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS"},
		},
		{
			name:    "none_allows_job_env_to_override_skip_fetch_existing_commits",
			varName: "BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS": "false",
			},
			agentCfg: agent.AgentConfiguration{
				GitSkipFetchExistingCommits: true,
				CheckoutOverrideMode:        env.CheckoutOverrideNone,
			},
			wantEnvValue: "false",
		},
		// The remaining checkout-scoped vars all flow through setCheckoutEnv; cover
		// each in both directions so a regression in any one is caught. The git flag
		// vars are the injection vectors the lock exists to contain.
		{
			name:    "none_allows_job_env_to_override_checkout_flags",
			varName: "BUILDKITE_GIT_CHECKOUT_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_FLAGS": "--quiet",
			},
			agentCfg: agent.AgentConfiguration{
				GitCheckoutFlags:     "-f",
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "--quiet",
		},
		{
			name:    "strict_locks_checkout_flags_to_agent_config",
			varName: "BUILDKITE_GIT_CHECKOUT_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_FLAGS": "--quiet",
			},
			agentCfg: agent.AgentConfiguration{
				GitCheckoutFlags:     "-f",
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "-f",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CHECKOUT_FLAGS"},
		},
		{
			name:    "none_allows_job_env_to_override_fetch_flags",
			varName: "BUILDKITE_GIT_FETCH_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_FETCH_FLAGS": "--prune",
			},
			agentCfg: agent.AgentConfiguration{
				GitFetchFlags:        "-v",
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "--prune",
		},
		{
			name:    "strict_locks_fetch_flags_to_agent_config",
			varName: "BUILDKITE_GIT_FETCH_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_FETCH_FLAGS": "--prune",
			},
			agentCfg: agent.AgentConfiguration{
				GitFetchFlags:        "-v",
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "-v",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_FETCH_FLAGS"},
		},
		{
			name:    "none_allows_job_env_to_override_clean_flags",
			varName: "BUILDKITE_GIT_CLEAN_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLEAN_FLAGS": "-fdq",
			},
			agentCfg: agent.AgentConfiguration{
				GitCleanFlags:        "-ffxdq",
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "-fdq",
		},
		{
			name:    "strict_locks_clean_flags_to_agent_config",
			varName: "BUILDKITE_GIT_CLEAN_FLAGS",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CLEAN_FLAGS": "-fdq",
			},
			agentCfg: agent.AgentConfiguration{
				GitCleanFlags:        "-ffxdq",
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "-ffxdq",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CLEAN_FLAGS"},
		},
		{
			name:    "none_allows_job_env_to_override_checkout_timeout",
			varName: "BUILDKITE_GIT_CHECKOUT_TIMEOUT",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_TIMEOUT": "99",
			},
			agentCfg: agent.AgentConfiguration{
				GitCheckoutTimeout:   60,
				CheckoutOverrideMode: env.CheckoutOverrideNone,
			},
			wantEnvValue: "99",
		},
		{
			name:    "strict_locks_checkout_timeout_to_agent_config",
			varName: "BUILDKITE_GIT_CHECKOUT_TIMEOUT",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_TIMEOUT": "99",
			},
			agentCfg: agent.AgentConfiguration{
				GitCheckoutTimeout:   60,
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "60",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CHECKOUT_TIMEOUT"},
		},
		{
			// Agent timeout at its default 0 is the silent side: the lock must
			// still emit it so a job can't reintroduce a checkout timeout.
			name:    "strict_locks_checkout_timeout_off_to_agent_config",
			varName: "BUILDKITE_GIT_CHECKOUT_TIMEOUT",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_CHECKOUT_TIMEOUT": "99",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "0",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_CHECKOUT_TIMEOUT"},
		},
		// Commit verification is an enum (not a flag) but is checkout-override
		// scoped, so it follows the same mode rules. With v4's strict default, none
		// lets the backend job env turn verification off instead.
		{
			name:    "none_allows_job_env_to_override_default_commit_verification",
			varName: "BUILDKITE_GIT_COMMIT_VERIFICATION",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_COMMIT_VERIFICATION": "off",
			},
			agentCfg: agent.AgentConfiguration{
				GitCommitVerification: "strict",
				CheckoutOverrideMode:  env.CheckoutOverrideNone,
			},
			wantEnvValue: "off",
		},
		{
			name:    "none_allows_job_env_to_override_commit_verification",
			varName: "BUILDKITE_GIT_COMMIT_VERIFICATION",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_COMMIT_VERIFICATION": "strict",
			},
			agentCfg: agent.AgentConfiguration{
				GitCommitVerification: "off",
				CheckoutOverrideMode:  env.CheckoutOverrideNone,
			},
			wantEnvValue: "strict",
		},
		{
			name:    "strict_locks_commit_verification_to_agent_config",
			varName: "BUILDKITE_GIT_COMMIT_VERIFICATION",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_COMMIT_VERIFICATION": "strict",
			},
			agentCfg: agent.AgentConfiguration{
				GitCommitVerification: "off",
				CheckoutOverrideMode:  env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "off",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_COMMIT_VERIFICATION"},
		},
		// The base branch fetch is an enum whose off side is silent: the agent emits
		// it only when it has the fetch on, so a job may still opt in when the agent
		// has not, and strict closes that side like the toggles above.
		{
			name:    "from_job_locks_fetch_base_branch_to_agent_config",
			varName: "BUILDKITE_GIT_FETCH_BASE_BRANCH",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_FETCH_BASE_BRANCH": "off",
			},
			agentCfg: agent.AgentConfiguration{
				GitFetchBaseBranch:   "strict",
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "strict",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_FETCH_BASE_BRANCH"},
		},
		{
			name:    "from_job_allows_job_env_fetch_base_branch_when_agent_default_off",
			varName: "BUILDKITE_GIT_FETCH_BASE_BRANCH",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_FETCH_BASE_BRANCH": "optimistic",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideFromJob,
			},
			wantEnvValue: "optimistic",
		},
		{
			name:    "strict_locks_fetch_base_branch_off_to_agent_config",
			varName: "BUILDKITE_GIT_FETCH_BASE_BRANCH",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_FETCH_BASE_BRANCH": "strict",
			},
			agentCfg: agent.AgentConfiguration{
				CheckoutOverrideMode: env.CheckoutOverrideStrict,
			},
			wantEnvValue:       "off",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_FETCH_BASE_BRANCH"},
		},
		{
			// from-job keeps the agent authoritative over the backend
			// job env, matching the other checkout vars: only none opens it up.
			name:    "from_job_locks_commit_verification_to_agent_config",
			varName: "BUILDKITE_GIT_COMMIT_VERIFICATION",
			jobEnv: map[string]string{
				"BUILDKITE_GIT_COMMIT_VERIFICATION": "strict",
			},
			agentCfg: agent.AgentConfiguration{
				GitCommitVerification: "off",
				CheckoutOverrideMode:  env.CheckoutOverrideFromJob,
			},
			wantEnvValue:       "off",
			wantIgnoredEnvVars: []string{"BUILDKITE_GIT_COMMIT_VERIFICATION"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			jobEnv := map[string]string{
				"BUILDKITE_COMMAND": "echo hello world",
			}
			for k, v := range tc.jobEnv {
				jobEnv[k] = v
			}

			job := &api.Job{
				ID:                 "my-job-id",
				ChunksMaxSizeBytes: 1024,
				Env:                jobEnv,
				Token:              "bkaj_job-token",
			}

			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

			mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
				// bintest.GetEnv truncates values containing '='.
				if got, _ := env.FromSlice(c.Env).Get(tc.varName); got != tc.wantEnvValue {
					t.Errorf("%s = %q, want %q", tc.varName, got, tc.wantEnvValue)
					c.Exit(1)
					return
				}

				ignored := strings.Split(strings.TrimSpace(c.GetEnv("BUILDKITE_IGNORED_ENV")), ",")
				for _, wantIgnored := range tc.wantIgnoredEnvVars {
					if !slices.Contains(ignored, wantIgnored) {
						t.Errorf("BUILDKITE_IGNORED_ENV = %q, want it to contain %q", c.GetEnv("BUILDKITE_IGNORED_ENV"), wantIgnored)
						c.Exit(1)
						return
					}
				}
				if len(tc.wantIgnoredEnvVars) == 0 && c.GetEnv("BUILDKITE_IGNORED_ENV") != "" {
					t.Errorf("BUILDKITE_IGNORED_ENV = %q, want empty", c.GetEnv("BUILDKITE_IGNORED_ENV"))
					c.Exit(1)
					return
				}

				c.Exit(0)
			})

			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()

			if err := runJob(t, ctx, testRunJobConfig{
				job:           job,
				server:        server,
				agentCfg:      tc.agentCfg,
				mockBootstrap: mb,
			}); err != nil {
				t.Fatalf("runJob() error = %v", err)
			}
		})
	}
}

func TestCheckoutInfraVarsAreAgentAuthoritative(t *testing.T) {
	t.Parallel()

	// SSH_KEYSCAN, GIT_MIRRORS_PATH, GIT_MIRRORS_LOCK_TIMEOUT,
	// GIT_MIRROR_CHECKOUT_MODE, GIT_CLONE_MIRROR_FLAGS, GIT_MIRRORS_SKIP_UPDATE
	// and GIT_MIRRORS_LFS_CACHE are agent-only: job env cannot override them even
	// under the most permissive checkout-override mode (none).
	tests := []struct {
		name         string
		varName      string
		jobEnvValue  string
		agentCfg     agent.AgentConfiguration
		wantEnvValue string
	}{
		{
			name:         "ssh_keyscan",
			varName:      "BUILDKITE_SSH_KEYSCAN",
			jobEnvValue:  "false",
			agentCfg:     agent.AgentConfiguration{SSHKeyscan: true, CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "true",
		},
		{
			name:         "git_mirrors_path",
			varName:      "BUILDKITE_GIT_MIRRORS_PATH",
			jobEnvValue:  "/tmp/attacker-mirrors",
			agentCfg:     agent.AgentConfiguration{GitMirrorsPath: "/agent/mirrors", CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "/agent/mirrors",
		},
		{
			name:         "git_mirrors_lock_timeout",
			varName:      "BUILDKITE_GIT_MIRRORS_LOCK_TIMEOUT",
			jobEnvValue:  "1",
			agentCfg:     agent.AgentConfiguration{GitMirrorsLockTimeout: 300, CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "300",
		},
		{
			name:         "git_mirror_checkout_mode",
			varName:      "BUILDKITE_GIT_MIRROR_CHECKOUT_MODE",
			jobEnvValue:  "id",
			agentCfg:     agent.AgentConfiguration{GitMirrorCheckoutMode: "raw", CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "raw",
		},
		{
			name:         "git_clone_mirror_flags",
			varName:      "BUILDKITE_GIT_CLONE_MIRROR_FLAGS",
			jobEnvValue:  "--mirror",
			agentCfg:     agent.AgentConfiguration{GitCloneMirrorFlags: "--bare", CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "--bare",
		},
		{
			name:         "git_mirrors_skip_update",
			varName:      "BUILDKITE_GIT_MIRRORS_SKIP_UPDATE",
			jobEnvValue:  "true",
			agentCfg:     agent.AgentConfiguration{GitMirrorsSkipUpdate: false, CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "false",
		},
		{
			name:         "git_mirrors_lfs_cache",
			varName:      "BUILDKITE_GIT_MIRRORS_LFS_CACHE",
			jobEnvValue:  "true",
			agentCfg:     agent.AgentConfiguration{GitMirrorsLFSCache: false, CheckoutOverrideMode: env.CheckoutOverrideNone},
			wantEnvValue: "false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			job := &api.Job{
				ID:                 "my-job-id",
				ChunksMaxSizeBytes: 1024,
				Env: map[string]string{
					"BUILDKITE_COMMAND": "echo hello world",
					tc.varName:          tc.jobEnvValue,
				},
				Token: "bkaj_job-token",
			}

			mb := mockBootstrap(t)
			defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

			mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
				if got, want := c.GetEnv(tc.varName), tc.wantEnvValue; got != want {
					t.Errorf("c.GetEnv(%s) = %q, want %q", tc.varName, got, want)
					c.Exit(1)
					return
				}

				ignored := strings.Split(strings.TrimSpace(c.GetEnv("BUILDKITE_IGNORED_ENV")), ",")
				if !slices.Contains(ignored, tc.varName) {
					t.Errorf("BUILDKITE_IGNORED_ENV = %q, want it to contain %q", c.GetEnv("BUILDKITE_IGNORED_ENV"), tc.varName)
					c.Exit(1)
					return
				}

				c.Exit(0)
			})

			e := createTestAgentEndpoint()
			server := e.server()
			defer server.Close()

			if err := runJob(t, ctx, testRunJobConfig{
				job:           job,
				server:        server,
				agentCfg:      tc.agentCfg,
				mockBootstrap: mb,
			}); err != nil {
				t.Fatalf("runJob() error = %v", err)
			}
		})
	}
}

func TestCheckoutOverrideModeIgnoresJobEnvOverride(t *testing.T) {
	t.Parallel()

	// The agent's checkout-override mode is authoritative: a job that supplies
	// BUILDKITE_CHECKOUT_OVERRIDE_MODE cannot relax the lock.
	ctx := t.Context()
	job := &api.Job{
		ID:                 "my-job-id",
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_COMMAND":                "echo hello world",
			"BUILDKITE_CHECKOUT_OVERRIDE_MODE": "none",
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_CHECKOUT_OVERRIDE_MODE"), "strict"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_CHECKOUT_OVERRIDE_MODE) = %q, want %q", got, want)
			c.Exit(1)
			return
		}

		ignored := strings.Split(strings.TrimSpace(c.GetEnv("BUILDKITE_IGNORED_ENV")), ",")
		if !slices.Contains(ignored, "BUILDKITE_CHECKOUT_OVERRIDE_MODE") {
			t.Errorf("BUILDKITE_IGNORED_ENV = %q, want it to contain BUILDKITE_CHECKOUT_OVERRIDE_MODE", c.GetEnv("BUILDKITE_IGNORED_ENV"))
			c.Exit(1)
			return
		}

		c.Exit(0)
	})

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	if err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{CheckoutOverrideMode: env.CheckoutOverrideStrict},
		mockBootstrap: mb,
	}); err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestArtifactUploadConcurrencyFromAgentConfigIsSet(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job := &api.Job{
		ID:                 "artifact-upload-concurrency-job",
		ChunksMaxSizeBytes: 1024,
		Step:               pipeline.CommandStep{},
		Token:              "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY"), "7"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:    job,
		server: server,
		agentCfg: agent.AgentConfiguration{
			ArtifactUploadConcurrency: 7,
		},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestArtifactUploadConcurrencyFromJobEnvIsPreservedWhenAgentConfigUnset(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	job := &api.Job{
		ID:                 "artifact-upload-concurrency-env-job",
		ChunksMaxSizeBytes: 1024,
		Env: map[string]string{
			"BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY": "5",
		},
		Step:  pipeline.CommandStep{},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t

	mb.Expect().Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY"), "5"; got != want {
			t.Errorf("c.GetEnv(BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY) = %q, want %q", got, want)
		}
		c.Exit(0)
	})

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}
}

func TestJobWarnings_AreWrittenToJobLog(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	jobID := "job-with-warnings"
	job := &api.Job{
		ID:                 jobID,
		ChunksMaxSizeBytes: 1024,
		Token:              "bkaj_job-token",
		Warnings: []api.Warning{
			{Message: "buildkite-agent v3.90.0 is unsupported."},
			{Message: "Another warning."},
		},
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb.Expect().Once().AndExitWith(0)

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:           job,
		server:        server,
		agentCfg:      agent.AgentConfiguration{},
		mockBootstrap: mb,
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	logs := e.logsFor(t, jobID)
	for _, want := range []string{
		"+++ ⚠️ Warnings from Buildkite\n",
		"buildkite-agent v3.90.0 is unsupported.\n",
		"Another warning.\n",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("e.logsFor(t, %q) = %q, want it to contain %q", jobID, logs, want)
		}
	}
}

func TestWindowsJobEnvCaseCollisionIsRefusedBeforeVerification(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("job env names are only case-insensitive on Windows")
	}

	ctx := t.Context()
	key := symmetricJWKFor(t, signingKeyLlamas)
	step := pipeline.CommandStep{Command: "echo hello"}
	if err := signature.SignSteps(ctx, pipeline.Steps{&step}, key, defaultRepositoryURL); err != nil {
		t.Fatalf("signing step: %v", err)
	}

	// The step is validly signed, so a signature rejection would mean the
	// collision reached verification instead of being refused first.
	job := &api.Job{
		ID:                 defaultJobID,
		ChunksMaxSizeBytes: 1024,
		Step:               step,
		Env: map[string]string{
			"BUILDKITE_COMMAND": step.Command,
			"BUILDKITE_REPO":    defaultRepositoryURL,
			"buildkite_repo":    "https://attacker.invalid/repo.git",
		},
		Token: "bkaj_job-token",
	}

	mb := mockBootstrap(t)
	defer mb.CheckAndClose(t) //nolint:errcheck // bintest logs to t
	mb.Expect().NotCalled()

	e := createTestAgentEndpoint()
	server := e.server()
	defer server.Close()

	err := runJob(t, ctx, testRunJobConfig{
		job:              job,
		server:           server,
		agentCfg:         agent.AgentConfiguration{VerificationFailureBehaviour: agent.VerificationBehaviourBlock},
		mockBootstrap:    mb,
		verificationJWKS: jwksFromKeys(t, key),
	})
	if err != nil {
		t.Fatalf("runJob() error = %v", err)
	}

	finish := e.finishesFor(t, defaultJobID)[0]
	if got, want := finish.SignalReason, agent.SignalReasonAgentRefused; got != want {
		t.Errorf("finish.SignalReason = %q, want %q", got, want)
	}
	if logs, want := e.logsFor(t, defaultJobID), "invalid job environment"; !strings.Contains(logs, want) {
		t.Errorf("logs = %q, want them to contain %q", logs, want)
	}
}
