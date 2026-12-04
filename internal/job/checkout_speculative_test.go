package job

import (
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/shell"
)

func TestSpeculativePlanAccessors(t *testing.T) {
	t.Parallel()

	const mirrorURL = "https://mirror.example/acme/repo.git"
	cloneKit := cloneKitSource{url: "https://origin.cursor.com/acme/repo.git", kind: "canonical"}
	onHost := remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: mirrorURL}
	existing := remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: mirrorURL}
	fresh := remoteMirrorTarget{site: remoteMirrorSiteFreshClone, url: mirrorURL}

	tests := []struct {
		name       string
		plan       speculativePlan
		wantAt     map[remoteMirrorSite]remoteMirrorTarget // sites absent here must return false
		wantResult remoteMirrorResult                      // initialRemoteMirrorResult
	}{
		{
			name:       "on-host mirror target",
			plan:       speculativePlan{remoteMirror: onHost},
			wantAt:     map[remoteMirrorSite]remoteMirrorTarget{remoteMirrorSiteOnHostMirror: onHost},
			wantResult: remoteMirrorResult{},
		},
		{
			name:       "fresh clone target",
			plan:       speculativePlan{remoteMirror: fresh},
			wantAt:     map[remoteMirrorSite]remoteMirrorTarget{remoteMirrorSiteFreshClone: fresh},
			wantResult: remoteMirrorResult{},
		},
		{
			name:       "existing checkout target",
			plan:       speculativePlan{remoteMirror: existing},
			wantAt:     map[remoteMirrorSite]remoteMirrorTarget{remoteMirrorSiteExistingCheckout: existing},
			wantResult: remoteMirrorResult{},
		},
		{
			name:   "ineligible mirror with CloneKit",
			plan:   speculativePlan{skipReason: remoteMirrorSkipNoURL, cloneKit: cloneKit},
			wantAt: map[remoteMirrorSite]remoteMirrorTarget{},
			wantResult: remoteMirrorResult{
				outcome:    remoteMirrorOutcomeSkipped,
				skipReason: remoteMirrorSkipNoURL,
			},
		},
	}
	sites := []remoteMirrorSite{remoteMirrorSiteNone, remoteMirrorSiteOnHostMirror, remoteMirrorSiteExistingCheckout, remoteMirrorSiteFreshClone}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, site := range sites {
				want, wantOK := tc.wantAt[site]
				got, ok := tc.plan.at(site)
				if got != want || ok != wantOK {
					t.Errorf("at(%v) = %+v, %t; want %+v, %t", site, got, ok, want, wantOK)
				}
			}
			if got := tc.plan.initialRemoteMirrorResult(); got != tc.wantResult {
				t.Errorf("initialRemoteMirrorResult() = %+v, want %+v", got, tc.wantResult)
			}
		})
	}
}

func TestResolveSpeculativePlanOnHostMirrorWithCloneKit(t *testing.T) {
	t.Parallel()

	ctx, _ := experiments.Enable(t.Context(), experiments.OriginCloneKit)
	const mirrorURL = "https://origin.cursor.com/acme/repo.git"
	sh, err := shell.New(shell.WithEnv(env.New()))
	if err != nil {
		t.Fatal(err)
	}
	e := &Executor{
		ExecutorConfig: ExecutorConfig{
			Repository:          "git@github.com:acme/repo.git",
			Commit:              strings.Repeat("a", 40),
			Branch:              "main",
			PullRequest:         "false",
			GitMirrorsPath:      t.TempDir(),
			GitCloneMirrorFlags: "-v",
		},
		canonicalRepository: "git@github.com:acme/repo.git",
		shell:               sh,
	}

	plan := mustNewGitCheckoutAttempt(t, e).resolveSpeculativePlan(ctx, 0, mirrorURL)
	cloneKit := cloneKitSource{url: mirrorURL, kind: "remote-mirror"}
	want := speculativePlan{
		remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: mirrorURL},
		cloneKit:     cloneKit,
	}
	if plan != want {
		t.Fatalf("resolveSpeculativePlan() = %+v, want %+v", plan, want)
	}
	if got := plan.initialRemoteMirrorResult(); got != (remoteMirrorResult{}) {
		t.Errorf("initialRemoteMirrorResult() = %+v, want not reached", got)
	}
}
