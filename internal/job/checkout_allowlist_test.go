package job

import (
	"regexp"
	"strings"
	"testing"
)

func TestValidateRepositoryAllowedForCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		patterns   []string
		repository string
		wantErr    bool
	}{
		{name: "no allowlist", repository: "https://any.example/repo.git"},
		{name: "no allowlist allows parent", repository: "../repo.git"},
		{name: "local path", patterns: []string{`^/srv/team/`}, repository: "/srv/team/../outside.git", wantErr: true},
		{name: "relative path with literal percent", patterns: []string{`^\./team/`}, repository: "./team/100%..ok.git/"},
		{name: "Windows path", patterns: []string{`^C:\\team\\`}, repository: `C:\team\..\outside.git`, wantErr: true},
		{name: "file URL", patterns: []string{`^file:///srv/team/`}, repository: "file:///srv/team/../outside.git", wantErr: true},
		{name: "encoded separator", patterns: []string{`^file:///srv/team/`}, repository: "file:///srv/team/x%2f..%2f../outside.git", wantErr: true},
		{name: "SSH URL", patterns: []string{`^ssh://git@host/team/`}, repository: "ssh://git@host/team/../outside.git", wantErr: true},
		{name: "double encoded SSH path", patterns: []string{`^ssh://git@host/team/`}, repository: "ssh://git@host/team/%252e%252e/outside.git", wantErr: true},
		{name: "SSH with port", patterns: []string{`^ssh://git@host:2222/team/`}, repository: "ssh://git@host:2222/team/foo..bar.git"},
		{name: "scp path", patterns: []string{`^git@host:team/`}, repository: "git@host:team/../outside.git", wantErr: true},
		{name: "scp leading parent", patterns: []string{`^git@host:`}, repository: "git@host:../outside.git", wantErr: true},
		{name: "scp relative path", patterns: []string{`^git@host:team/`}, repository: "git@host:team/repo.git"},
		{name: "empty repository without allowlist"},
		{name: "matches second pattern", patterns: []string{`^git@github\.com:org/`, `^https://github\.com/org/`}, repository: "https://github.com/org/repo.git"},
		{name: "managed SSH URL remains allowed", patterns: []string{`^git@github\.com:org/`}, repository: "git@github.com:org/repo.git"},
		{name: "managed SSH rewrite escapes allowed path", patterns: []string{`^git@github\.com:org/`}, repository: "git@github.com:org/../outside.git", wantErr: true},
		{name: "encoded managed SSH rewrite escapes allowed path", patterns: []string{`^git@github\.com:org/`}, repository: "git@github.com:org/%2e%2e/outside.git", wantErr: true},
		{name: "ordinary trailing slash remains allowed", patterns: []string{`^https://github\.com/org/`}, repository: "https://github.com/org/repo.git/"},
		{name: "HTTP root path remains allowed", patterns: []string{`^https://github\.com/$`}, repository: "https://github.com/"},
		{name: "dot segment escapes allowed path", patterns: []string{`^https://github\.com/org/`}, repository: "https://github.com/org/../outside.git", wantErr: true},
		{name: "encoded dot segment escapes allowed path", patterns: []string{`^https://github\.com/org/`}, repository: "https://github.com/org/%2e%2e/outside.git", wantErr: true},
		{name: "encoded slash escapes allowed path", patterns: []string{`^https://github\.com/org/`}, repository: "https://github.com/org/%2f../outside.git", wantErr: true},
		{name: "repeated slash changes HTTP path", patterns: []string{`^https://github\.com/org/`}, repository: "https://github.com/org//outside.git", wantErr: true},
		{name: "repeated slash at root changes HTTP path", patterns: []string{`^https://github\.com//`}, repository: "https://github.com//", wantErr: true},
		{name: "disallowed", patterns: []string{`^https://github\.com/org/`}, repository: "https://other.example/repo.git", wantErr: true},
		{name: "empty repository with allowlist", patterns: []string{`^https://github\.com/org/`}, wantErr: true},
		{name: "redacts rejected URL credentials", patterns: []string{`^https://github\.com/org/`}, repository: "https://user:secret@other.example/repo.git", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Executor{}
			for _, pattern := range tc.patterns {
				e.AllowedRepositories = append(e.AllowedRepositories, regexp.MustCompile(pattern))
			}
			err := e.validateRepositoryAllowedForCheckout(tc.repository)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateRepositoryAllowedForCheckout() = %v, wantErr %t", err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("rejection leaked URL credentials: %v", err)
			}
		})
	}
}

func TestMatchesAllowedPatterns(t *testing.T) {
	t.Parallel()
	bkTarget := "github.com/buildkite/test"
	bkTargetRE := regexp.MustCompile(`^github\.com/buildkite/.*`)
	ghTargetRE := regexp.MustCompile(`^github\.com/nope/.*`)

	tests := []struct {
		name           string
		allowedTargets []*regexp.Regexp
		pipelineTarget string
		wantAllowed    bool
	}{
		{
			name:           "no allowlist",
			allowedTargets: []*regexp.Regexp{},
			pipelineTarget: bkTarget,
			wantAllowed:    true,
		}, {
			name:           "no match",
			allowedTargets: []*regexp.Regexp{ghTargetRE},
			pipelineTarget: bkTarget,
		}, {
			name:           "matches second pattern",
			allowedTargets: []*regexp.Regexp{ghTargetRE, bkTargetRE},
			pipelineTarget: bkTarget,
			wantAllowed:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchesAllowedPatterns(tc.allowedTargets, tc.pipelineTarget); got != tc.wantAllowed {
				t.Errorf("MatchesAllowedPatterns() = %t, want %t", got, tc.wantAllowed)
			}
		})
	}
}

func TestPluginAllowed(t *testing.T) {
	t.Parallel()
	acme := []string{`^gitlab\.com/acme/`}
	for _, tc := range []struct {
		name     string
		patterns []string
		source   string
		want     bool
	}{
		{name: "no allowlist allows dot segment", source: "gitlab.com/acme/../mallory/x", want: true},
		{name: "matches", patterns: acme, source: "gitlab.com/acme/x", want: true},
		{name: "no match", patterns: acme, source: "gitlab.com/mallory/x"},
		{name: "dot segment escapes allowed path", patterns: acme, source: "gitlab.com/acme/../mallory/x"},
		{name: "trailing dot segment", patterns: acme, source: "gitlab.com/acme/x/.."},
		{name: "encoded dot segment", patterns: acme, source: "gitlab.com/acme/%2e%2E/mallory/x"},
		{name: "double-encoded dot segment in SSH URL", patterns: []string{`^ssh://git@plugins\.example/acme/`}, source: "ssh://git@plugins.example/acme/%252e%252e/mallory/x.git#v1"},
		{name: "trailing dot segment before version", patterns: acme, source: "gitlab.com/acme/x/..#v1"},
		{name: "trailing dot segment before query", patterns: []string{`^https://gitlab\.com/acme/`}, source: "https://gitlab.com/acme/x/..?a=b#v1"},
		{name: "dot segment hidden by .git suffix", patterns: acme, source: "gitlab.com/acme/x/...git#v1"},
		{name: "name ending in .git", patterns: acme, source: "gitlab.com/acme/x/foo..git#v1", want: true},
		{name: "encoded slash around dot segment", patterns: acme, source: "gitlab.com/acme/x%2f..%2fmallory"},
		{name: "backslash dot segment", patterns: acme, source: `gitlab.com/acme\..\mallory\x`},
		{name: "dot segment in URL", patterns: []string{`^https://gitlab\.com/acme/`}, source: "https://gitlab.com/acme/../mallory/x.git#v1"},
		{name: "invalid percent-encoding", patterns: acme, source: "gitlab.com/acme/%zz"},
		{name: "dots inside a name", patterns: acme, source: "gitlab.com/acme/foo..bar#v1..2", want: true},
		{name: "single dot segment", patterns: acme, source: "gitlab.com/acme/./x", want: true},
		{name: "vendored plugin", patterns: []string{`^\./`}, source: "./.buildkite/plugins/...", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var patterns []*regexp.Regexp
			for _, pattern := range tc.patterns {
				patterns = append(patterns, regexp.MustCompile(pattern))
			}
			if got := PluginAllowed(patterns, tc.source); got != tc.want {
				t.Errorf("PluginAllowed(%q, %q) = %t, want %t", tc.patterns, tc.source, got, tc.want)
			}
		})
	}
}
