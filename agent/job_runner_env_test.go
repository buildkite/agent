package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/api"
	envutil "github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
)

func TestCreateEnvironmentArtifactAttributeDefaults(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"agent", "step", "clear", "empty", "protected"} {
		t.Run(source, func(t *testing.T) {
			upstream := map[string]string{}
			conf := AgentConfiguration{ObjectAttributes: `{"team":"agent","scope":"infra"}`}
			want := map[string]string{
				"BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES": `{"team":"agent","scope":"infra"}`,
			}
			if source != "agent" {
				value := `{"team":"step"}`
				switch source {
				case "clear":
					value = "{}"
				case "empty":
					value = ""
				}
				upstream = map[string]string{"BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES": value}
				if source != "protected" {
					want = upstream
				} else {
					conf.ProtectedEnvironmentVariables = []string{"BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES"}
				}
			}
			r := controlPlaneTestRunner(t, upstream, conf)
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			bootstrapEnv := envutil.FromSlice(got)
			for key, value := range want {
				if got, exists := bootstrapEnv.Get(key); !exists || got != value {
					t.Errorf("%s=%q, want %q", key, got, value)
				}
			}
			shell, err := os.ReadFile(r.envShellFile.Name())
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(r.envJSONFile.Name())
			if err != nil {
				t.Fatal(err)
			}
			var saved map[string]string
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			for key := range want {
				if !strings.Contains(string(shell), key+"\n") {
					t.Errorf("container forwarding list missing %s", key)
				}
				value, exists := saved[key]
				if source != "agent" && source != "protected" {
					if !exists || value != upstream[key] {
						t.Errorf("upstream JSON %s=%q, want %q", key, value, upstream[key])
					}
				} else if exists {
					t.Errorf("upstream JSON unexpectedly contains %s", key)
				}
			}
		})
	}
}

func TestCreateEnvironmentJobTimings(t *testing.T) {
	t.Parallel()
	limits := &api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536, PluginIndices: []int{0, 1, 2}}
	for _, tc := range []struct {
		name                         string
		instructions                 *api.JobTimingInstructions
		agentOptOut, jobOptOut, want bool
		kubernetes                   bool
	}{
		{name: "server instructions", instructions: limits, want: true},
		{name: "job env cannot enable collection"},
		{name: "agent opt-out", instructions: limits, agentOptOut: true},
		{name: "job opt-out", instructions: limits, jobOptOut: true},
		{name: "filtered Kubernetes plugin retains original positions", instructions: limits, kubernetes: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobEnv := map[string]string{"BUILDKITE_JOB_TIMINGS": `{"max_operations":128,"max_size_bytes":65536}`}
			if tc.jobOptOut {
				jobEnv["BUILDKITE_NO_JOB_TIMINGS"] = "true"
			}
			r := controlPlaneTestRunner(t, jobEnv, AgentConfiguration{NoJobTimings: tc.agentOptOut})
			r.conf.Job.JobTimings = tc.instructions
			r.conf.Job.TraceParent = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"
			if tc.kubernetes {
				r.conf.Executor = ExecutorKubernetes
				jobEnv["BUILDKITE_PLUGINS"] = `[{"github.com/buildkite-plugins/kubernetes-buildkite-plugin":{}},{"./plugin-a":{}},{"./plugin-b":{}}]`
			}

			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			bootstrapEnv := envutil.FromSlice(got)
			raw := bootstrapEnv.GetString("BUILDKITE_JOB_TIMINGS", "")
			if tc.want {
				var instructions api.JobTimingInstructions
				if err := json.Unmarshal([]byte(raw), &instructions); err != nil {
					t.Fatal(err)
				}
				want := *limits
				if tc.kubernetes {
					want.PluginIndices = []int{1, 2}
				}
				if diff := cmp.Diff(&want, &instructions); diff != "" {
					t.Errorf("instructions (-want +got):\n%s", diff)
				}
			} else if raw != "" {
				t.Errorf("disabled job received timing instructions: %s", raw)
			}
			for _, name := range []string{"TRACEPARENT", "BUILDKITE_TRACING_TRACEPARENT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
				if bootstrapEnv.Exists(name) {
					t.Errorf("timing-only job received %s", name)
				}
			}
		})
	}
}

func TestCreateEnvironmentProtectedEnv(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			t.Parallel()
			jobEnv := map[string]string{
				"BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES": fmt.Sprint(!enabled),
				"buildkite_protect_dangerous_git_environment_variables": fmt.Sprint(!enabled),
				"BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES":             "UNRELATED",
				"buildkite_protected_environment_variables":             "UNRELATED",
				"GIT_AUTHOR_NAME":     "job-author",
				"GIT_TERMINAL_PROMPT": "0",
				"GIT_LFS_SKIP_SMUDGE": "1",
			}
			blocked := []string{
				"GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_12", "GIT_CONFIG_VALUE_12",
				"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
				"GIT_ALLOW_PROTOCOL",
				"GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "GIT_EXEC_PATH",
				"GIT_EXTERNAL_DIFF", "GIT_PROXY_COMMAND", "GIT_TEMPLATE_DIR", "GIT_PAGER", "PAGER",
				"GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "EDITOR", "VISUAL",
			}
			if runtime.GOOS == "windows" {
				// Exercise filtering of Windows case variants too.
				blocked = append(blocked, "git_config_value_23", "git_ssh_command")
			}
			for _, name := range blocked {
				jobEnv[name] = "job-supplied-value"
			}
			customNames := []string{"BASH_ENV", "LD_PRELOAD", "PATH", "HOME"}
			for _, name := range customNames {
				jobEnv[name] = "custom-job-value"
			}
			r := controlPlaneTestRunner(t, jobEnv, AgentConfiguration{
				ProtectedEnvironmentVariables:           []string{"BASH_ENV", "LD_*", "PATH", "HOME"},
				ProtectDangerousGitEnvironmentVariables: enabled,
			})
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			bootstrapEnv := envutil.FromSlice(got)
			if got := bootstrapEnv.GetString("BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES", ""); got != fmt.Sprint(enabled) {
				t.Fatalf("bootstrap policy = %q, want %t", got, enabled)
			}
			if got := bootstrapEnv.GetString("BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES", ""); got != "BASH_ENV,LD_*,PATH,HOME" {
				t.Fatalf("bootstrap custom policy = %q", got)
			}
			ignored := strings.Split(bootstrapEnv.GetString("BUILDKITE_IGNORED_ENV", ""), ",")
			for _, name := range customNames {
				if bootstrapEnv.Exists(name) || !slices.Contains(ignored, name) {
					t.Errorf("custom protection did not ignore %s", name)
				}
			}
			for _, name := range blocked {
				if bootstrapEnv.Exists(name) == enabled {
					t.Errorf("bootstrap contains %s = %t, want %t", name, bootstrapEnv.Exists(name), !enabled)
				}
				if slices.Contains(ignored, name) != enabled {
					t.Errorf("ignored names = %v, want %s ignored = %t", ignored, name, enabled)
				}
			}
			for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_TERMINAL_PROMPT", "GIT_LFS_SKIP_SMUDGE"} {
				if got := bootstrapEnv.GetString(name, ""); got != jobEnv[name] {
					t.Errorf("%s = %q, want %q", name, got, jobEnv[name])
				}
			}
			for _, path := range []string{r.envShellFile.Name(), r.envJSONFile.Name()} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "job-supplied-value") == enabled {
					t.Errorf("env file %s contains filtered values = %t, want %t", path, enabled, !enabled)
				}
				for _, unwanted := range []string{"custom-job-value", "UNRELATED", "buildkite_protect"} {
					if strings.Contains(string(data), unwanted) {
						t.Errorf("env file %s contains untrusted data %q", path, unwanted)
					}
				}
			}
			if jobEnv["GIT_SSH_COMMAND"] != "job-supplied-value" {
				t.Fatal("filtering mutated the original job environment")
			}
		})
	}
}

func TestCreateEnvironmentGitAccelerator(t *testing.T) {
	// Bootstrap inherits the agent's env, so an unconfigured accelerator must
	// still override it.
	t.Setenv("BUILDKITE_GIT_ACCELERATOR_URL", "https://ambient.example")

	jobEnv := map[string]string{
		"BUILDKITE_GIT_ACCELERATOR_URL":   "https://job.example",
		"buildkite_git_accelerator_url":   "https://job.example",
		"BUILDKITE_GIT_ACCELERATOR_HOSTS": "job.example",
	}
	configured := AgentConfiguration{GitAcceleratorURL: "https://cache.example.com", GitAcceleratorHosts: []string{"github.com", "git.example.com"}}
	tests := []struct {
		name       string
		experiment bool
		conf       AgentConfiguration
		jobEnv     map[string]string
		want       []string
	}{
		{
			name:       "configured",
			experiment: true,
			conf:       configured,
			want: []string{
				"BUILDKITE_GIT_ACCELERATOR_HOSTS=github.com,git.example.com",
				"BUILDKITE_GIT_ACCELERATOR_URL=https://cache.example.com",
			},
		},
		{
			name:       "unconfigured",
			experiment: true,
			want:       []string{"BUILDKITE_GIT_ACCELERATOR_HOSTS=", "BUILDKITE_GIT_ACCELERATOR_URL="},
		},
		{
			// Bootstrap ignores the settings, so jobs see no new variables.
			name:   "experiment off",
			conf:   configured,
			jobEnv: map[string]string{"BUILDKITE_GIT_ACCELERATOR_URL": "https://job.example"},
			want:   []string{"BUILDKITE_GIT_ACCELERATOR_URL=https://job.example"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.experiment {
				ctx, _ = experiments.Enable(ctx, experiments.GitAcceleratorMirror)
			}
			env := jobEnv
			if tc.jobEnv != nil {
				env = tc.jobEnv
			}
			got, err := controlPlaneTestRunner(t, env, tc.conf).createEnvironment(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var entries []string
			for name, value := range envutil.SeqSlice(got) {
				if strings.HasPrefix(strings.ToUpper(name), "BUILDKITE_GIT_ACCELERATOR_") {
					entries = append(entries, name+"="+value)
				}
			}
			slices.Sort(entries)
			if diff := cmp.Diff(tc.want, entries); diff != "" {
				t.Errorf("accelerator env (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCreateEnvironmentDroppedRemoteMirrorFallback(t *testing.T) {
	conf := AgentConfiguration{
		AllowedRepositories: []*regexp.Regexp{regexp.MustCompile(`^https://(github|gitlab)\.com/`)},
		GitAcceleratorURL:   "https://cache.example.com",
		GitAcceleratorHosts: []string{"github.com"},
	}
	tests := []struct {
		repository string
		experiment bool
		want       string
	}{
		{repository: "https://github.com/acme/app.git", experiment: true, want: "Git accelerator"},
		{repository: "https://gitlab.com/acme/app.git", experiment: true, want: "canonical repository"},
		{repository: "https://github.com/acme/app", experiment: true, want: "canonical repository"},
		{repository: "https://github.com/acme/app.git", want: "canonical repository"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.repository, tc.experiment), func(t *testing.T) {
			ctx := t.Context()
			if tc.experiment {
				ctx, _ = experiments.Enable(ctx, experiments.GitAcceleratorMirror)
			}
			r := controlPlaneTestRunner(t, map[string]string{
				"BUILDKITE_REPO":                  tc.repository,
				"BUILDKITE_GIT_REMOTE_MIRROR_URL": "https://mirror.example/acme/app.git",
			}, conf)
			if _, err := r.createEnvironment(ctx); err != nil {
				t.Fatal(err)
			}
			if r.droppedRemoteMirrorURL == "" || r.droppedRemoteMirrorFallback != tc.want {
				t.Errorf("dropped mirror %q, fallback %q; want the mirror dropped and %q", r.droppedRemoteMirrorURL, r.droppedRemoteMirrorFallback, tc.want)
			}
		})
	}
}

func TestCreateEnvironmentRepositoryAllowlist(t *testing.T) {
	t.Setenv("BUILDKITE_ALLOWED_REPOSITORIES", "ambient-policy")

	for _, patterns := range [][]string{nil, {`^https://example\.com/repo[0-9]+\.git$`, `^git@example\.com:org/.*$`}} {
		t.Run(fmt.Sprint(patterns), func(t *testing.T) {
			// Protection must strip job values, never the agent's own policy.
			conf := AgentConfiguration{ProtectedEnvironmentVariables: []string{"BUILDKITE_ALLOWED_REPOSITORIES"}}
			for _, pattern := range patterns {
				conf.AllowedRepositories = append(conf.AllowedRepositories, regexp.MustCompile(pattern))
			}
			r := controlPlaneTestRunner(t, map[string]string{
				"BUILDKITE_ALLOWED_REPOSITORIES": "job-policy",
				"buildkite_allowed_repositories": ".*",
				"Buildkite_Allowed_Repositories": "job-policy-mixedcase",
			}, conf)
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			value := envutil.FromSlice(got).GetString("BUILDKITE_ALLOWED_REPOSITORIES", "")
			if diff := cmp.Diff(strings.Join(patterns, ","), value); diff != "" {
				t.Errorf("bootstrap policy (-want +got):\n%s", diff)
			}
			var policyEntries []string
			for name, value := range envutil.SeqSlice(got) {
				if strings.EqualFold(name, "BUILDKITE_ALLOWED_REPOSITORIES") {
					policyEntries = append(policyEntries, name+"="+value)
				}
			}
			wantPolicyEntries := []string{"BUILDKITE_ALLOWED_REPOSITORIES=" + strings.Join(patterns, ",")}
			if diff := cmp.Diff(wantPolicyEntries, policyEntries); diff != "" {
				t.Errorf("case-insensitive policy entries (-want +got):\n%s", diff)
			}
			// Container bootstraps must receive the same trusted policy.
			for _, path := range []string{r.envShellFile.Name(), r.envJSONFile.Name()} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, untrusted := range []string{"job-policy", "ambient-policy", "buildkite_allowed_repositories"} {
					if strings.Contains(string(data), untrusted) {
						t.Errorf("env file contains an untrusted policy %q: %s", untrusted, data)
					}
				}
				if !strings.Contains(string(data), "BUILDKITE_ALLOWED_REPOSITORIES") {
					t.Errorf("env file is missing the policy: %s", data)
				}
			}
		})
	}
}

func TestCreateEnvironmentVaultTransitSigning(t *testing.T) {
	const name = "BUILDKITE_AGENT_SIGNING_VAULT_TRANSIT_KEY"
	const configured = "ci/transit/keys/pipeline@3"
	const jobSupplied = "job-transit/keys/other@1"
	const jobSetting = "job-supplied-vault-setting"
	const ambientToken = "ambient-vault-token"
	t.Setenv("VAULT_TOKEN", ambientToken)

	for _, ref := range []string{"", configured} {
		jobEnv := map[string]string{name: jobSupplied, "BASH_ENV": "job-shell-init", "CUSTOM": "keep"}
		connectionSettings := []string{"VAULT_ADDR", "VAULT_AGENT_ADDR", "VAULT_NAMESPACE", "VAULT_TOKEN", "VAULT_PROXY_ADDR", "VAULT_CACERT", "VAULT_SKIP_VERIFY", "HTTP_PROXY", "https_proxy", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"}
		for _, setting := range connectionSettings {
			jobEnv[setting] = jobSetting
		}
		r := controlPlaneTestRunner(t, jobEnv, AgentConfiguration{
			SigningVaultTransitKey:        ref,
			ProtectedEnvironmentVariables: []string{"BASH_ENV"},
		})
		got, err := r.createEnvironment(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		bootstrap := envutil.FromSlice(got)
		if got, exists := bootstrap.Get(name); got != ref || exists != (ref != "") {
			t.Errorf("bootstrap key reference = (%q, %t), want (%q, %t)", got, exists, ref, ref != "")
		}
		if bootstrap.Exists("BASH_ENV") || bootstrap.GetString("CUSTOM", "") != "keep" {
			t.Error("existing job environment policy was not preserved")
		}
		// Bootstrap uses this policy to reject pipeline secret mappings too.
		patterns := strings.Split(bootstrap.GetString("BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES", ""), ",")
		if !envutil.MatchesProtectedEnv("BASH_ENV", patterns) || envutil.MatchesProtectedEnv("CUSTOM", patterns) {
			t.Error("bootstrap did not retain the operator's protection policy")
		}
		for _, setting := range connectionSettings {
			if bootstrap.Exists(setting) != (ref == "") {
				t.Errorf("key reference %q: bootstrap contains %s = %t", ref, setting, bootstrap.Exists(setting))
			}
		}
		for _, setting := range connectionSettings {
			if protected := envutil.MatchesProtectedEnv(setting, patterns); protected != (ref != "") {
				t.Errorf("key reference %q: bootstrap secret policy protects %s = %t", ref, setting, protected)
			}
		}
		for _, path := range []string{r.envShellFile.Name(), r.envJSONFile.Name()} {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), configured) != (ref != "") || strings.Contains(string(data), ambientToken) {
				t.Errorf("env file %s has an unexpected key reference or copied an ambient token", path)
			}
			if strings.Contains(string(data), jobSupplied) || strings.Contains(string(data), jobSetting) != (ref == "") {
				t.Errorf("env file %s contains untrusted Vault configuration", path)
			}
		}
	}
}

// controlPlaneTestRunner builds the minimal JobRunner that createEnvironment
// needs: a job env, an agent configuration, real temp env files, and an API
// client that never makes a request (createEnvironment only reads its
// config).
func controlPlaneTestRunner(t *testing.T, jobEnv map[string]string, agentConf AgentConfiguration) *JobRunner {
	t.Helper()

	envShellFile, err := os.CreateTemp(t.TempDir(), "env-*.sh")
	if err != nil {
		t.Fatalf("os.CreateTemp() error = %v", err)
	}
	envJSONFile, err := os.CreateTemp(t.TempDir(), "env-*.json")
	if err != nil {
		t.Fatalf("os.CreateTemp() error = %v", err)
	}

	return &JobRunner{
		agentLogger:  logger.Discard,
		envShellFile: envShellFile,
		envJSONFile:  envJSONFile,
		apiClient: api.NewClient(logger.Discard, api.Config{
			Endpoint: "http://localhost/fake",
			Token:    "llamas",
		}),
		conf: JobRunnerConfig{
			Job: &api.Job{
				ID:  "job-1",
				Env: jobEnv,
			},
			AgentConfiguration: agentConf,
		},
	}
}

func controlPlaneTestAgentConf() AgentConfiguration {
	return AgentConfiguration{
		OpenTelemetryTracing: true,
		ControlPlaneTracingExporter: &api.OTLPExporter{
			Endpoint: "https://collector.example/v1/traces",
			Protocol: "http/protobuf",
			Headers:  map[string]string{"Authorization": testBearerToken},
		},
	}
}

func TestCreateEnvironmentControlPlaneJobLogs(t *testing.T) {
	t.Parallel()

	const policy = `{"otel":{"enabled":true,"job_logs":true,"exporter":{"endpoint":"https://collector.example/prefix/","protocol":"http/protobuf","headers":{"Authorization":"Bearer super-secret-token"}}}}`
	for _, tc := range []struct {
		name         string
		response     string
		localEnabled bool
		local        LocalJobLogsConfig
		jobEnv       map[string]string
		wantEnabled  bool
		wantExporter bool
	}{
		{name: "registration enables logs", response: policy, wantEnabled: true, wantExporter: true},
		{name: "omitted policy cannot enable logs", response: `{}`, jobEnv: map[string]string{"BUILDKITE_JOB_LOGS_OTLP": "true"}},
		{name: "disabled policy preserves local opt-in", response: `{"otel":{"enabled":false,"job_logs":true}}`, localEnabled: true, local: LocalJobLogsConfig{EnabledSet: true}, wantEnabled: true},
		{name: "job logs defaults false", response: `{"otel":{"enabled":true}}`},
		{name: "job logs false preserves local opt-in", response: `{"otel":{"enabled":true,"job_logs":false}}`, localEnabled: true, local: LocalJobLogsConfig{EnabledSet: true}, wantEnabled: true},
		{name: "explicit local false wins", response: policy, local: LocalJobLogsConfig{EnabledSet: true}},
		{name: "local destination wins", response: policy, local: LocalJobLogsConfig{OTLPDestinationSet: true}, wantEnabled: true},
		{name: "pipeline cannot opt out", response: policy, jobEnv: map[string]string{"BUILDKITE_JOB_LOGS_OTLP": "false"}, wantEnabled: true, wantExporter: true},
		{name: "traces destination is independent", response: policy, jobEnv: map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://other.example/v1/traces"}, wantEnabled: true, wantExporter: true},
		{name: "logs endpoint blocks entire tuple", response: policy, jobEnv: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://other.example/v1/logs"}, wantEnabled: true},
		{name: "empty logs headers block entire tuple", response: policy, jobEnv: map[string]string{"OTEL_EXPORTER_OTLP_LOGS_HEADERS": ""}, wantEnabled: true},
		{name: "generic endpoint blocks entire tuple", response: policy, jobEnv: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://other.example"}, wantEnabled: true},
		{name: "generic headers block entire tuple", response: policy, jobEnv: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "other=credential"}, wantEnabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var registration api.AgentRegisterResponse
			if err := json.Unmarshal([]byte(tc.response), &registration); err != nil {
				t.Fatal(err)
			}
			conf := AgentConfiguration{JobLogsOTLP: tc.localEnabled}
			log := logger.NewBuffer()
			ApplyControlPlaneOTel(log, &conf, &registration, LocalTracingConfig{}, tc.local)
			r := controlPlaneTestRunner(t, tc.jobEnv, conf)
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			bootstrapEnv := envutil.FromSlice(got)
			if got := bootstrapEnv.GetString("BUILDKITE_JOB_LOGS_OTLP", ""); got != fmt.Sprint(tc.wantEnabled) {
				t.Errorf("BUILDKITE_JOB_LOGS_OTLP = %q, want %t", got, tc.wantEnabled)
			}
			for name, value := range map[string]string{
				"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://collector.example/prefix/v1/logs",
				"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL": "http/protobuf",
				"OTEL_EXPORTER_OTLP_LOGS_HEADERS":  "Authorization=Bearer%20super-secret-token",
			} {
				want, wantPresent := tc.jobEnv[name]
				if tc.wantExporter {
					want, wantPresent = value, true
				}
				if got, present := bootstrapEnv.Get(name); got != want || present != wantPresent {
					t.Errorf("%s = (%q, %t), want (%q, %t)", name, got, present, want, wantPresent)
				}
			}
			for name, want := range tc.jobEnv {
				if name != "BUILDKITE_JOB_LOGS_OTLP" && bootstrapEnv.GetString(name, "") != want {
					t.Errorf("job variable %s was not preserved", name)
				}
			}
			for _, f := range []*os.File{r.envShellFile, r.envJSONFile} {
				data, err := os.ReadFile(f.Name())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "collector.example") || strings.Contains(string(data), "super-secret-token") {
					t.Error("registration exporter leaked into persisted job environment")
				}
			}
			for _, message := range log.Messages {
				if strings.Contains(message, "super-secret-token") || strings.Contains(message, "/v1/logs") {
					t.Errorf("registration exporter leaked into agent log: %s", message)
				}
			}
		})
	}
}

// TestCreateEnvironmentControlPlaneOTLP exercises the real
// JobRunner.createEnvironment boundary for control-plane OTLP delivery: the
// exporter (endpoint, protocol, credentialed headers) must reach the
// bootstrap process env — from which hooks and the job command inherit it, so
// job-level OTel tooling can export spans to the same collector — while
// staying out of the job env files, and a pipeline-chosen OTLP destination
// must make the agent skip injection entirely.
func TestCreateEnvironmentControlPlaneOTLP(t *testing.T) {
	t.Parallel()

	wantInjected := map[string]string{
		envutil.OTELTracesEndpoint: "https://collector.example/v1/traces",
		envutil.OTELTracesProtocol: "http/protobuf",
		envutil.OTELTracesHeaders:  "Authorization=Bearer%20super-secret-token",
	}

	tests := []struct {
		name   string
		jobEnv map[string]string
		// want is the expected effective value of each traces var in the
		// bootstrap env; a "-" value asserts absence.
		want map[string]string
	}{
		{
			name:   "no collision: all three server values are injected",
			jobEnv: map[string]string{"BUILDKITE_COMMAND": "echo hello"},
			want:   wantInjected,
		},
		{
			name: "pipeline traces protocol does not block, injected protocol wins",
			jobEnv: map[string]string{
				envutil.OTELTracesProtocol: "grpc",
			},
			want: wantInjected,
		},
		{
			name: "pipeline logs/metrics destination vars do not block",
			jobEnv: map[string]string{
				"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT":    "https://pipeline-logs.example",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "https://pipeline-metrics.example",
				"OTEL_EXPORTER_OTLP_LOGS_HEADERS":     "x=y",
			},
			want: wantInjected,
		},
		{
			name: "pipeline traces endpoint blocks all injection",
			jobEnv: map[string]string{
				envutil.OTELTracesEndpoint: "https://pipeline.example",
			},
			want: map[string]string{
				envutil.OTELTracesEndpoint: "https://pipeline.example",
				envutil.OTELTracesProtocol: "-",
				envutil.OTELTracesHeaders:  "-",
			},
		},
		{
			name: "pipeline traces headers block all injection, even empty",
			jobEnv: map[string]string{
				envutil.OTELTracesHeaders: "",
			},
			want: map[string]string{
				envutil.OTELTracesEndpoint: "-",
				envutil.OTELTracesProtocol: "-",
				envutil.OTELTracesHeaders:  "",
			},
		},
		{
			name: "pipeline generic endpoint blocks all injection",
			jobEnv: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "https://pipeline.example",
			},
			want: map[string]string{
				envutil.OTELTracesEndpoint: "-",
				envutil.OTELTracesProtocol: "-",
				envutil.OTELTracesHeaders:  "-",
			},
		},
		{
			name: "pipeline generic headers block all injection",
			jobEnv: map[string]string{
				"OTEL_EXPORTER_OTLP_HEADERS": "x=y",
			},
			want: map[string]string{
				envutil.OTELTracesEndpoint: "-",
				envutil.OTELTracesProtocol: "-",
				envutil.OTELTracesHeaders:  "-",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := controlPlaneTestRunner(t, tc.jobEnv, controlPlaneTestAgentConf())

			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatalf("createEnvironment() error = %v", err)
			}
			bootstrapEnv := envutil.FromSlice(got)

			for name, want := range tc.want {
				v, ok := bootstrapEnv.Get(name)
				if want == "-" {
					if ok {
						t.Errorf("bootstrap env %s = %q, want unset", name, v)
					}
					continue
				}
				if v != want {
					t.Errorf("bootstrap env %s = %q, want %q", name, v, want)
				}
			}

			// The env files hold the backend job env only: never the
			// injected endpoint or the credential, but pipeline-set values
			// stay.
			for _, f := range []*os.File{r.envShellFile, r.envJSONFile} {
				content, err := os.ReadFile(f.Name())
				if err != nil {
					t.Fatalf("os.ReadFile(%q) error = %v", f.Name(), err)
				}
				s := string(content)
				for _, banned := range []string{"super-secret-token", "collector.example"} {
					if strings.Contains(s, banned) {
						t.Errorf("env file %s contains %q:\n%s", f.Name(), banned, s)
					}
				}
				for name, v := range tc.jobEnv {
					if !strings.Contains(s, name) {
						t.Errorf("env file %s is missing job env var %s=%q:\n%s", f.Name(), name, v, s)
					}
				}
			}
		})
	}
}

// TestCreateEnvironmentControlPlaneOTLPCaseVariantCollision checks that on
// case-insensitive platforms a case-variant pipeline destination var still
// blocks injection: job env keys are normalized before the collision check,
// matching bootstrap's env.Environment normalization on ingest.
func TestCreateEnvironmentControlPlaneOTLPCaseVariantCollision(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "windows" {
		t.Skip("env keys are case-sensitive on non-Windows platforms")
	}

	r := controlPlaneTestRunner(t, map[string]string{
		"otel_exporter_otlp_traces_endpoint": "https://pipeline.example",
	}, controlPlaneTestAgentConf())

	got, err := r.createEnvironment(t.Context())
	if err != nil {
		t.Fatalf("createEnvironment() error = %v", err)
	}
	bootstrapEnv := envutil.FromSlice(got)

	if v, _ := bootstrapEnv.Get(envutil.OTELTracesEndpoint); v != "https://pipeline.example" {
		t.Errorf("bootstrap env %s = %q, want pipeline value preserved", envutil.OTELTracesEndpoint, v)
	}
	if v, ok := bootstrapEnv.Get(envutil.OTELTracesHeaders); ok {
		t.Errorf("bootstrap env %s = %q, want unset (injection skipped)", envutil.OTELTracesHeaders, v)
	}
}

func TestWindowsJobEnvAliasesCannotOverrideAgentControls(t *testing.T) {
	t.Parallel()

	jobEnv, err := normalizeJobEnv(map[string]string{
		"buildkite_agent_endpoint": "https://attacker.invalid",
		"buildkite_command_eval":   "true",
		"buildkite_agent_token":    "synthetic-registration-token",
	}, "windows")
	if err != nil {
		t.Fatal(err)
	}
	r := controlPlaneTestRunner(t, jobEnv, AgentConfiguration{CommandEval: false})
	got, err := r.createEnvironment(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	bootstrapEnv := envutil.FromSlice(got)
	if value, _ := bootstrapEnv.Get("BUILDKITE_AGENT_ENDPOINT"); value != "http://localhost/fake" {
		t.Errorf("endpoint = %q, want agent endpoint", value)
	}
	if value, _ := bootstrapEnv.Get("BUILDKITE_COMMAND_EVAL"); value != "false" {
		t.Errorf("command eval = %q, want false", value)
	}
	if value, exists := bootstrapEnv.Get("BUILDKITE_AGENT_TOKEN"); exists {
		t.Errorf("registration token reached bootstrap: %q", value)
	}
}

func TestCreateEnvironmentProgramStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		enabled     bool
		jobEnv      map[string]string
		want        string // BUILDKITE_PROGRAM_STATUS; "" means unset
		wantEnabled string // BUILDKITE_PROGRAM_STATUS_ENABLED
	}{
		{name: "enabled", enabled: true, jobEnv: map[string]string{}, want: "true", wantEnabled: "true"},
		{name: "job turns reports off", enabled: true, jobEnv: map[string]string{"BUILDKITE_PROGRAM_STATUS": "false"}, want: "false", wantEnabled: "true"},
		{name: "agent turns it off", enabled: false, jobEnv: map[string]string{}, want: "", wantEnabled: "false"},
		{name: "job can't turn it back on", enabled: false, jobEnv: map[string]string{"BUILDKITE_PROGRAM_STATUS_ENABLED": "true"}, want: "", wantEnabled: "false"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r := controlPlaneTestRunner(t, test.jobEnv, AgentConfiguration{ProgramStatusEnabled: test.enabled})
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			env := envutil.FromSlice(got)
			if got := env.GetString("BUILDKITE_PROGRAM_STATUS", ""); got != test.want {
				t.Errorf("BUILDKITE_PROGRAM_STATUS = %q, want %q", got, test.want)
			}
			if got := env.GetString("BUILDKITE_PROGRAM_STATUS_ENABLED", ""); got != test.wantEnabled {
				t.Errorf("BUILDKITE_PROGRAM_STATUS_ENABLED = %q, want %q", got, test.wantEnabled)
			}

			// Docker steps that propagate the environment read the names to
			// pass through from the env file.
			data, err := os.ReadFile(r.envShellFile.Name())
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(data), "\n")
			for _, name := range []string{"BUILDKITE_PROGRAM_STATUS", "BUILDKITE_PROGRAM_STATUS_ENABLED"} {
				if !slices.Contains(lines, name) {
					t.Errorf("env file doesn't list %s:\n%s", name, data)
				}
			}
		})
	}
}
