package job

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestFetchRefDerivation pins how a build's config derives what it fetches:
// the refspec kind, the GitHub pull request ref, the Commit=HEAD build refs and
// the refs the on-host mirror resolves for its LFS prefetch.
func TestFetchRefDerivation(t *testing.T) {
	t.Parallel()

	const (
		repo = "https://github.com/buildkite/agent.git"
		sha  = "4f9c1d2e8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d"
	)

	tests := []struct {
		name   string
		config ExecutorConfig

		wantKind       refspecKind
		wantPRRefspec  string // only checked for GitHub pull request kinds
		wantHeadRefs   []string
		wantMirrorRefs []string
	}{
		{
			name: "custom refspec",
			config: ExecutorConfig{
				RefSpec:          "+refs/heads/main:refs/remotes/origin/main",
				Commit:           "HEAD",
				Branch:           "main",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecCustom,
			wantHeadRefs:   []string{"refs/heads/main", "main"},
			wantMirrorRefs: []string{"refs/heads/main"},
		},
		{
			name: "github pull request merge ref with HEAD",
			config: ExecutorConfig{
				Commit:                       "HEAD",
				Branch:                       "feature/login",
				PullRequest:                  "123",
				PullRequestUsingMergeRefspec: true,
				PipelineProvider:             "github",
			},
			wantKind:       refspecGithubPRMerge,
			wantPRRefspec:  "refs/pull/123/merge",
			wantHeadRefs:   []string{"refs/heads/feature/login", "feature/login"},
			wantMirrorRefs: []string{"refs/pull/123/merge"},
		},
		{
			name: "github pull request merge ref with commit",
			config: ExecutorConfig{
				Commit:                       sha,
				Branch:                       "feature/login",
				PullRequest:                  "123",
				PullRequestUsingMergeRefspec: true,
				PipelineProvider:             "github",
			},
			wantKind:       refspecGithubPRMerge,
			wantPRRefspec:  "refs/pull/123/merge",
			wantHeadRefs:   []string{"refs/heads/feature/login", "feature/login"},
			wantMirrorRefs: []string{sha},
		},
		{
			name: "github pull request head ref with HEAD",
			config: ExecutorConfig{
				Commit:           "HEAD",
				Branch:           "feature/login",
				PullRequest:      "123",
				PipelineProvider: "github",
			},
			wantKind:       refspecGithubPRHead,
			wantPRRefspec:  "refs/pull/123/head",
			wantHeadRefs:   []string{"refs/heads/feature/login", "feature/login"},
			wantMirrorRefs: []string{"refs/pull/123/head"},
		},
		{
			name: "github pull request head ref with commit",
			config: ExecutorConfig{
				Commit:           sha,
				Branch:           "feature/login",
				PullRequest:      "123",
				PipelineProvider: "github",
			},
			wantKind:       refspecGithubPRHead,
			wantPRRefspec:  "refs/pull/123/head",
			wantHeadRefs:   []string{"refs/heads/feature/login", "feature/login"},
			wantMirrorRefs: []string{sha},
		},
		{
			name: "pull request on non-github provider",
			config: ExecutorConfig{
				Commit:                       sha,
				Branch:                       "feature/login",
				PullRequest:                  "123",
				PullRequestUsingMergeRefspec: true,
				PipelineProvider:             "bitbucket",
			},
			wantKind:       refspecCommit,
			wantHeadRefs:   []string{"refs/heads/feature/login", "feature/login"},
			wantMirrorRefs: []string{sha},
		},
		{
			name: "branch build with HEAD",
			config: ExecutorConfig{
				Commit:           "HEAD",
				Branch:           "main",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecBranch,
			wantHeadRefs:   []string{"refs/heads/main", "main"},
			wantMirrorRefs: []string{"refs/heads/main", "main"},
		},
		{
			name: "tag build with HEAD",
			config: ExecutorConfig{
				Commit:           "HEAD",
				Branch:           "v1.2.3",
				Tag:              "v1.2.3",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecBranch,
			wantHeadRefs:   []string{"refs/tags/v1.2.3"},
			wantMirrorRefs: []string{"refs/tags/v1.2.3"},
		},
		{
			name: "HEAD with empty branch",
			config: ExecutorConfig{
				Commit:           "HEAD",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecBranch,
			wantHeadRefs:   []string{""},
			wantMirrorRefs: []string{""},
		},
		{
			name: "commit build",
			config: ExecutorConfig{
				Commit:           sha,
				Branch:           "main",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecCommit,
			wantHeadRefs:   []string{"refs/heads/main", "main"},
			wantMirrorRefs: []string{sha},
		},
		{
			name: "commit build with tag",
			config: ExecutorConfig{
				Commit:           sha,
				Branch:           "v1.2.3",
				Tag:              "v1.2.3",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			wantKind:       refspecCommit,
			wantHeadRefs:   []string{"refs/tags/v1.2.3"},
			wantMirrorRefs: []string{sha},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			test.config.Repository = repo
			a := &gitCheckoutAttempt{ExecutorConfig: test.config}

			kind := a.refspecKind()
			if kind != test.wantKind {
				t.Errorf("a.refspecKind() = %q, want %q", kind, test.wantKind)
			}
			if kind == refspecGithubPRMerge || kind == refspecGithubPRHead {
				if got := a.githubPRRefspec(); got != test.wantPRRefspec {
					t.Errorf("a.githubPRRefspec() = %q, want %q", got, test.wantPRRefspec)
				}
			}
			if diff := cmp.Diff(test.wantHeadRefs, a.headBuildRefs()); diff != "" {
				t.Errorf("a.headBuildRefs() diff (-want +got):\n%s", diff)
			}

			// Built the same way getOrUpdateMirrorDir builds the main repo's
			// request, which can't be called here without a mirror store and git.
			req := mirrorRequest{
				repository: repo,
				mainRepo:   true,
				commit:     a.checkoutCommit(),
				branch:     a.Branch,
				refKind:    a.refspecKind(),
			}
			switch req.refKind {
			case refspecCustom:
				req.refspec = a.RefSpec
			case refspecGithubPRHead, refspecGithubPRMerge:
				req.refspec = a.githubPRRefspec()
			default:
				req.headRefs = a.headBuildRefs()
			}
			if diff := cmp.Diff(test.wantMirrorRefs, req.lfsRefs()); diff != "" {
				t.Errorf("mirrorRequest.lfsRefs() diff (-want +got):\n%s", diff)
			}
		})
	}
}
