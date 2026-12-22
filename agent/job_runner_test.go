package agent

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/buildkite/agent/v3/api"
	"github.com/buildkite/agent/v3/logger"
)

func TestTruncateEnv(t *testing.T) {
	l := logger.NewBuffer()
	key := "FOO"
	env := map[string]string{key: strings.Repeat("a", 100)}
	limit := 64
	if err := truncateEnv(l, env, key, limit); err != nil {
		t.Fatalf("truncateEnv(logger, %v, %q, %d) = %v", env, key, limit, err)
	}
	if got, want := env["FOO"], "aaaaaaaaaaaaaaaaaaaaaaaaaa[value truncated 100 -> 59 bytes]"; got != want {
		t.Errorf("after truncateEnv(logger, %v, %q, %d): env[%q] = %q, want %q", env, key, limit, key, got, want)
	}
	format := "FOO=%s\000"
	if got, want := len(fmt.Sprintf(format, env["FOO"])), limit; got != want {
		t.Errorf("after truncateEnv(logger, %v, %q, %d): len(fmt.Sprintf(%q, env[%q])) = %d, want %d", env, key, limit, format, key, got, want)
	}
}

func TestValidateJobValue(t *testing.T) {
	bkTarget := "github.com/buildkite/test"
	bkTargetRE := regexp.MustCompile(`^github\.com/buildkite/.*`)
	ghTargetRE := regexp.MustCompile(`^github\.com/nope/.*`)

	tests := []struct {
		name           string
		allowedTargets []*regexp.Regexp
		pipelineTarget string
		wantErr        bool
	}{
		{
			name:           "No error. Allowed targets no configured.",
			allowedTargets: []*regexp.Regexp{},
			pipelineTarget: bkTarget,
		}, {
			name:           "No pipeline target match",
			allowedTargets: []*regexp.Regexp{ghTargetRE},
			pipelineTarget: bkTarget,
			wantErr:        true,
		}, {
			name:           "Pipeline target match",
			allowedTargets: []*regexp.Regexp{ghTargetRE, bkTargetRE},
			pipelineTarget: bkTarget,
		},
	}

	for _, tc := range tests {
		err := validateJobValue(tc.allowedTargets, tc.pipelineTarget)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateJobValue() error = %v, wantErr = %v", err, tc.wantErr)
		}
	}
}

func TestValidateRepository(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pattern    string
		repository string
		wantErr    bool
	}{
		{name: "no allowlist", repository: "../outside.git"},
		{name: "local parent", pattern: `^/srv/team/`, repository: "/srv/team/../outside.git", wantErr: true},
		{name: "local literal percent", pattern: `^\./team/`, repository: "./team/100%ok.git"},
		{name: "Windows parent", pattern: `^C:\\team\\`, repository: `C:\team\..\outside.git`, wantErr: true},
		{name: "file URL with encoded separator", pattern: `^file:///srv/team/`, repository: "file:///srv/team/x%2f..%2foutside.git", wantErr: true},
		{name: "SSH URL with double encoding", pattern: `^ssh://git@host/team/`, repository: "ssh://git@host/team/%252e%252e/outside.git", wantErr: true},
		{name: "SSH URL with port", pattern: `^ssh://git@host:2222/team/`, repository: "ssh://git@host:2222/team/repo.git"},
		{name: "scp parent", pattern: `^git@host:team/`, repository: "git@host:team/../outside.git", wantErr: true},
		{name: "scp relative path", pattern: `^git@host:team/`, repository: "git@host:team/repo.git"},
		{name: "managed GitHub SSH rewrite", pattern: `^git@github\.com:team/`, repository: "git@github.com:team/%2e%2e/outside.git", wantErr: true},
		{name: "managed GitHub SSH path", pattern: `^git@github\.com:team/`, repository: "git@github.com:team/repo.git"},
		{name: "HTTP encoded parent", pattern: `^https://github\.com/team/`, repository: "https://github.com/team/%252e%252e/outside.git", wantErr: true},
		{name: "HTTP repeated separator", pattern: `^https://github\.com/team/`, repository: "https://github.com/team//outside.git", wantErr: true},
		{name: "HTTP trailing slash", pattern: `^https://github\.com/team/`, repository: "https://github.com/team/repo.git/"},
		{name: "pattern still required", pattern: `^https://github\.com/team/`, repository: "https://other.example/repo.git", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patterns []*regexp.Regexp
			if tc.pattern != "" {
				patterns = []*regexp.Regexp{regexp.MustCompile(tc.pattern)}
			}

			if err := validateRepository(patterns, tc.repository); (err != nil) != tc.wantErr {
				t.Errorf("validateRepository(%q) = %v, wantErr %t", tc.repository, err, tc.wantErr)
			}
		})
	}
}

func TestJobTimeoutFilePath(t *testing.T) {
	t.Parallel()

	got := jobTimeoutFilePath("abc123", jobContextDir(JobRunnerConfig{}))
	want := filepath.Join(os.TempDir(), "job-timeout-abc123")
	if got != want {
		t.Errorf("jobTimeoutFilePath(%q, jobContextDir({})) = %q, want %q", "abc123", got, want)
	}

	k8sDir := jobContextDir(JobRunnerConfig{KubernetesExec: true})
	if got, want := jobTimeoutFilePath("abc123", k8sDir), filepath.Join("/workspace", "job-timeout-abc123"); got != want {
		t.Errorf("jobTimeoutFilePath(%q, %q) = %q, want %q", "abc123", k8sDir, got, want)
	}
}

func TestNormalizeJobEnv(t *testing.T) {
	tests := []struct {
		name      string
		goos      string
		input     map[string]string
		want      map[string]string
		wantError bool
	}{
		{"windows_plugin_alias", "windows", map[string]string{"buildkite_plugins": "[]"}, map[string]string{"BUILDKITE_PLUGINS": "[]"}, false},
		{"windows_token_alias", "windows", map[string]string{"buildkite_agent_token": "secret"}, map[string]string{"BUILDKITE_AGENT_TOKEN": "secret"}, false},
		{"windows_collision", "windows", map[string]string{"BUILDKITE_REPO": "safe", "buildkite_repo": "unsafe"}, nil, true},
		{"linux_distinct", "linux", map[string]string{"BUILDKITE_REPO": "safe", "buildkite_repo": "unsafe"}, map[string]string{"BUILDKITE_REPO": "safe", "buildkite_repo": "unsafe"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeJobEnv(tt.input, tt.goos)
			if (err != nil) != tt.wantError {
				t.Fatalf("normalizeJobEnv() error = %v, want error %v", err, tt.wantError)
			}
			if tt.wantError {
				return
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("normalizeJobEnv() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWindowsPluginAliasReachesAllowlist(t *testing.T) {
	jobEnv := map[string]string{
		"buildkite_plugins": `[{"github.com/other/plugin#v1":{}}]`,
	}
	normalized, err := normalizeJobEnv(jobEnv, "windows")
	if err != nil {
		t.Fatal(err)
	}
	job := &api.Job{Env: normalized}
	r := &JobRunner{
		conf: JobRunnerConfig{
			Job: job,
			AgentConfiguration: AgentConfiguration{
				PluginsEnabled: true,
				AllowedPlugins: []*regexp.Regexp{regexp.MustCompile(`^github\.com/buildkite-plugins/`)},
			},
		},
		signedJobEnv: jobEnv,
	}
	if err := r.validateConfigAllowlists(job); err == nil {
		t.Fatal("case-variant plugin escaped the allowlist")
	}
}

func TestJobContextDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		conf JobRunnerConfig
		want string
	}{
		{
			name: "default",
			conf: JobRunnerConfig{},
			want: os.TempDir(),
		},
		{
			name: "explicit_dir",
			conf: JobRunnerConfig{JobContextDir: "/var/lib/buildkite/job"},
			want: "/var/lib/buildkite/job",
		},
		{
			name: "kubernetes_default",
			conf: JobRunnerConfig{KubernetesExec: true},
			want: "/workspace",
		},
		{
			name: "kubernetes_explicit_dir",
			conf: JobRunnerConfig{
				KubernetesExec: true,
				JobContextDir:  "/buildkite-shared",
			},
			want: "/buildkite-shared",
		},
	}

	for _, tc := range tests {
		if got := jobContextDir(tc.conf); got != tc.want {
			t.Errorf("%s: jobContextDir(%+v) = %q, want %q", tc.name, tc.conf, got, tc.want)
		}
	}
}

func TestCancelReasonString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		reason CancelReason
		want   string
	}{
		{CancelReasonJobState, "job cancelled on Buildkite"},
		{CancelReasonAgentStopping, "agent is stopping"},
		{CancelReasonInvalidToken, "access token is invalid"},
		{CancelReasonJobTimeout, "job timed out on Buildkite"},
		{CancelReason(99), "unknown"},
	}

	for _, tc := range tests {
		if got := tc.reason.String(); got != tc.want {
			t.Errorf("CancelReason(%d).String() = %q, want %q", tc.reason, got, tc.want)
		}
	}
}
