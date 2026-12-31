package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	envutil "github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
)

// Run the same executor as bootstrap, not the CLI or agent polling loop. A
// subprocess isolates its environment and process state from parallel tests.
func TestSignedCheckoutExecutionHelper(t *testing.T) {
	data := os.Getenv("SIGNED_CHECKOUT_EXECUTOR_CONFIG")
	if data == "" {
		return
	}
	var conf job.ExecutorConfig
	if err := json.Unmarshal([]byte(data), &conf); err != nil {
		t.Fatal(err)
	}
	conf.ReadFromEnvironment(envutil.FromSlice(os.Environ()))
	conf.Secrets = os.Getenv("BUILDKITE_SECRETS_CONFIG")
	os.Exit(job.New(conf).Run(t.Context()))
}

func signedCheckoutExecutionGit(t *testing.T, dir string, environ []string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, environ
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func signedCheckoutExecutionRepository(t *testing.T) (string, []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("execution command assertions require a POSIX shell")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "source")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	environ := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(root, "gitconfig"),
		"GIT_ALLOW_PROTOCOL=file", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Checkout Test", "GIT_AUTHOR_EMAIL=checkout@example.test",
		"GIT_COMMITTER_NAME=Checkout Test", "GIT_COMMITTER_EMAIL=checkout@example.test",
	}
	signedCheckoutExecutionGit(t, repo, environ, "init", "--initial-branch=main")
	for _, dir := range []string{"included", "excluded"} {
		if err := os.Mkdir(filepath.Join(repo, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "content"), []byte(dir), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(repo, "history"), []byte(fmt.Sprint(i)), 0o600); err != nil {
			t.Fatal(err)
		}
		signedCheckoutExecutionGit(t, repo, environ, "add", ".")
		signedCheckoutExecutionGit(t, repo, environ, "-c", "commit.gpgsign=false", "commit", "-m", fmt.Sprint("commit ", i))
	}
	commit := signedCheckoutExecutionGit(t, repo, environ, "rev-parse", "HEAD")
	local := (&url.URL{Scheme: "file", Path: filepath.ToSlash(repo)}).String()
	// Preserve the authenticated fixture URL while restricting Git to local file
	// transport. Neither user configuration nor production networking is used.
	signedCheckoutExecutionGit(t, repo, environ, "config", "--global", "url."+local+".insteadOf", checkoutTestRepo)
	return commit, environ
}

func signedCheckoutExecute(t *testing.T, r *JobRunner, inherited []string, checkout, probe string) string {
	t.Helper()
	execution, err := r.createEnvironment(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conf := job.ExecutorConfig{
		Command: r.conf.Job.Step.Command, JobID: r.conf.Job.ID,
		Repository: checkoutTestRepo, Commit: r.conf.Job.Env["BUILDKITE_COMMIT"], Branch: "main",
		PipelineProvider: "custom", AgentName: "signed-checkout-test", OrganizationSlug: "local", PipelineSlug: "local",
		CommandEval: true, CheckoutOverrideMode: envutil.CheckoutOverrideNone,
		Shell: "/bin/sh -e -c", Phases: []string{"checkout", "command"}, CheckoutAttempts: 1,
	}
	// The fixture command remains signed and unchanged. Append test-only checks
	// to observe the environment that the real executor gives its command.
	if probe != "" {
		conf.Command += "\n" + probe
	}
	data, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	environ := envutil.FromSlice(inherited)
	environ.Merge(envutil.FromSlice(execution))
	environ.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkout)
	environ.Set("BUILDKITE_COMMIT_RESOLVED", "true")
	environ.Set("SIGNED_CHECKOUT_EXECUTOR_CONFIG", string(data))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestSignedCheckoutExecutionHelper$")
	cmd.Env = environ.ToSlice()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bootstrap executor: %v\n%s", err, out)
	}
	return string(out)
}

func TestSignedCheckoutExecutionLocalRepository(t *testing.T) {
	commit, inherited := signedCheckoutExecutionRepository(t)
	key, keys := checkoutTestKey(t, "HS256")
	for _, tc := range []struct {
		name, config string
		execution    map[string]string
		skip         bool
	}{
		{name: "depth and sparse", config: "{\"checkout\":{\"depth\":2,\"submodules\":false,\"lfs\":false,\"sparse\":{\"paths\":[\"included\"]},\"flags\":{\"clone\":\"--no-tags\",\"fetch\":\"--prune\"}}}", execution: map[string]string{
			"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags --depth=2", "BUILDKITE_GIT_FETCH_FLAGS": "--prune --depth=2",
			"BUILDKITE_GIT_SUBMODULES": "false", "BUILDKITE_GIT_LFS_ENABLED": "false", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "included",
		}},
		{name: "skip", config: "{\"checkout\":{\"skip\":true}}", execution: map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true"}, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := checkoutTestStep(t, tc.config, nil)
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
				t.Fatal(err)
			}
			r := checkoutTestRunner(t, step, tc.execution, nil, runtime.GOOS)
			r.conf.Job.ID = "local-job"
			r.conf.Job.Env["BUILDKITE_COMMIT"] = commit
			if err := r.verifyJob(t.Context(), keys); err != nil {
				t.Fatal(err)
			}
			files := controlPlaneTestRunner(t, nil, AgentConfiguration{})
			r.envShellFile, r.envJSONFile, r.apiClient = files.envShellFile, files.envJSONFile, files.apiClient
			r.conf.AgentConfiguration = AgentConfiguration{CommandEval: true, CheckoutOverrideMode: envutil.CheckoutOverrideNone, GitCleanFlags: "-ffdx", GitCheckoutFlags: "--force"}
			checkout := filepath.Join(t.TempDir(), "checkout")
			signedCheckoutExecute(t, r, inherited, checkout, "")
			if tc.skip {
				if _, err := os.Stat(filepath.Join(checkout, ".git")); !os.IsNotExist(err) {
					t.Fatalf("skip created a Git checkout: %v", err)
				}
				return
			}
			if got := signedCheckoutExecutionGit(t, checkout, inherited, "rev-parse", "HEAD"); got != commit {
				t.Fatalf("HEAD=%s, want %s", got, commit)
			}
			if got := signedCheckoutExecutionGit(t, checkout, inherited, "rev-list", "--count", "HEAD"); got != "2" {
				t.Fatalf("history depth=%s, want 2", got)
			}
			if _, err := os.Stat(filepath.Join(checkout, "included", "content")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(checkout, "excluded", "content")); !os.IsNotExist(err) {
				t.Fatalf("excluded path present: %v", err)
			}
		})
	}
}

func TestSignedCheckoutExecutionBackendSecrets(t *testing.T) {
	commit, inherited := signedCheckoutExecutionRepository(t)
	key, keys := checkoutTestKey(t, "HS256")
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"accept-outer", "acquire-outer", "acquire-http"} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disabled=%t", name, disabled), func(t *testing.T) {
				data, err := os.ReadFile("testdata/signed-checkout/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				var fixture api.Job
				if err := json.Unmarshal(data, &fixture); err != nil {
					t.Fatal(err)
				}
				// Commit is build metadata, not part of the signed step. Leave the signed
				// repository, checkout configuration, and secrets unchanged.
				fixture.Env["BUILDKITE_COMMIT"] = commit
				fixture.ID = "local-job"
				fixture.SecretsDisabled = disabled
				if !disabled {
					// Secret fetching must replace an unsigned destination value.
					fixture.Env["BUILDKITE_GIT_SSH_KEY"] = "unsigned-shadow"
				}
				r := controlPlaneTestRunner(t, fixture.Env, AgentConfiguration{CommandEval: true, CheckoutOverrideMode: envutil.CheckoutOverrideNone, GitCleanFlags: "-ffdx", GitCheckoutFlags: "--force"})
				r.conf.Job = &fixture
				r.signedJobEnv = maps.Clone(fixture.Env)
				if err := r.verifyJob(t.Context(), keys); err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				requests := map[string]int{}
				values := map[string]string{"DEPLOY_KEY": "synthetic-local-private-key", "EXPLICIT_SECRET": "synthetic-local-token", "INHERITED": "synthetic-inherited-token"}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method != "GET" || req.URL.Path != "/jobs/local-job/secrets" || req.Header.Get("Authorization") != "Token local-token" {
						t.Errorf("unexpected API request: %s %s auth=%q", req.Method, req.URL, req.Header.Get("Authorization"))
						http.Error(w, "unexpected request", http.StatusBadRequest)
						return
					}
					key := req.URL.Query().Get("key")
					value, ok := values[key]
					if !ok {
						t.Errorf("unexpected secret %q", key)
						http.NotFound(w, req)
						return
					}
					mu.Lock()
					requests[key]++
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(api.Secret{Key: key, Value: value}); err != nil {
						t.Error(err)
					}
				}))
				defer server.Close()
				r.apiClient = api.NewClient(logger.Discard, api.Config{Endpoint: server.URL, Token: "local-token"})
				checkout := filepath.Join(t.TempDir(), "checkout")
				probe := `test "$BUILDKITE_GIT_SSH_KEY" = synthetic-local-private-key && test "$TOKEN" = synthetic-local-token && test "$INHERITED" = synthetic-inherited-token`
				if disabled {
					probe = `test "${BUILDKITE_GIT_SSH_KEY+x}" != x && test "${TOKEN+x}" != x && test "${INHERITED+x}" != x`
				}
				output := signedCheckoutExecute(t, r, inherited, checkout, probe)
				keyDirs, err := filepath.Glob(filepath.Join(filepath.Dir(checkout), ".buildkite-ssh-key-*"))
				if err != nil || len(keyDirs) != 0 {
					t.Fatalf("SSH key directories left after checkout: %v (%v)", keyDirs, err)
				}
				if got := signedCheckoutExecutionGit(t, checkout, inherited, "rev-parse", "HEAD"); got != commit {
					t.Fatalf("HEAD=%s, want %s", got, commit)
				}
				mu.Lock()
				defer mu.Unlock()
				for key, value := range values {
					want := 1
					if disabled {
						want = 0
					}
					if requests[key] != want {
						t.Errorf("%s requests=%d, want %d", key, requests[key], want)
					}
					if strings.Contains(output, value) {
						t.Errorf("secret %s leaked into executor output", key)
					}
				}
				if !disabled && (!strings.Contains(output, "BUILDKITE_GIT_SSH_KEY") || !strings.Contains(output, "TOKEN")) {
					t.Fatalf("missing secret environment mapping in executor output:\n%s", output)
				}
				// Local transport exercises secret fetch and SSH-key preparation, not SSH
				// authentication against a remote host.
			})
		}
	}
}
