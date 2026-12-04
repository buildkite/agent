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
		// pinnedCommit is the SHA commit verification pinned, if any.
		pinnedCommit string

		wantKind       refspecKind
		wantRef        string   // custom refspec or GitHub pull request ref
		wantHeadRefs   []string // only for branch and commit kinds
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
			wantRef:        "+refs/heads/main:refs/remotes/origin/main",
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
			wantRef:        "refs/pull/123/merge",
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
			wantRef:        "refs/pull/123/merge",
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
			wantRef:        "refs/pull/123/head",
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
			wantRef:        "refs/pull/123/head",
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
			name: "branch build with HEAD and pinned commit",
			config: ExecutorConfig{
				Commit:           "HEAD",
				Branch:           "main",
				PullRequest:      "false",
				PipelineProvider: "github",
			},
			pinnedCommit:   sha,
			wantKind:       refspecBranch,
			wantHeadRefs:   []string{"refs/heads/main", "main"},
			wantMirrorRefs: []string{sha},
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

			a.pinnedCommit = test.pinnedCommit
			plan := a.planFetch()

			if plan.kind != test.wantKind {
				t.Errorf("plan.kind = %q, want %q", plan.kind, test.wantKind)
			}
			if plan.ref != test.wantRef {
				t.Errorf("plan.ref = %q, want %q", plan.ref, test.wantRef)
			}
			if diff := cmp.Diff(test.wantHeadRefs, plan.headRefs); diff != "" {
				t.Errorf("plan.headRefs diff (-want +got):\n%s", diff)
			}

			// The mirror is asked for the checkout commit, which may be pinned.
			if diff := cmp.Diff(test.wantMirrorRefs, plan.revisionRefs(a.checkoutCommit())); diff != "" {
				t.Errorf("plan.revisionRefs(%q) diff (-want +got):\n%s", a.checkoutCommit(), diff)
			}
		})
	}
}
