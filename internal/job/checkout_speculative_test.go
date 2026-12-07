package job

import (
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/shell"
)

func TestSpeculativePlanSource(t *testing.T) {
	t.Parallel()

	const mirrorURL = "https://mirror.example/acme/repo.git"
	cloneKit := cloneKitSource{url: "https://origin.cursor.com/acme/repo.git", kind: "canonical"}
	const (
		none         = speculativeSourceNone
		remoteMirror = speculativeSourceRemoteMirror
		viaCloneKit  = speculativeSourceCloneKit
	)

	tests := []struct {
		name string
		plan speculativePlan
		// want is indexed by speculativePath: cold mirror, warm mirror,
		// fresh clone, existing checkout.
		want [4]speculativeSource
	}{
		{
			name: "on-host mirror target with CloneKit",
			plan: speculativePlan{
				remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: mirrorURL},
				cloneKit:     cloneKit,
			},
			want: [4]speculativeSource{viaCloneKit, remoteMirror, none, none},
		},
		{
			name: "on-host mirror target",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: mirrorURL}},
			want: [4]speculativeSource{remoteMirror, remoteMirror, none, none},
		},
		{
			name: "CloneKit only",
			plan: speculativePlan{skipReason: remoteMirrorSkipNoURL, cloneKit: cloneKit},
			want: [4]speculativeSource{viaCloneKit, none, none, none},
		},
		{
			name: "fresh clone target",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteFreshClone, url: mirrorURL}},
			want: [4]speculativeSource{none, none, remoteMirror, none},
		},
		{
			name: "existing checkout target",
			plan: speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteExistingCheckout, url: mirrorURL}},
			want: [4]speculativeSource{none, none, none, remoteMirror},
		},
		{
			name: "ineligible",
			plan: speculativePlan{skipReason: remoteMirrorSkipNoURL},
			want: [4]speculativeSource{none, none, none, none},
		},
	}
	paths := []speculativePath{
		speculativePathColdMirror,
		speculativePathWarmMirror,
		speculativePathFreshClone,
		speculativePathExistingCheckout,
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, path := range paths {
				if got := tc.plan.source(path); got != tc.want[path] {
					t.Errorf("source(%d) = %d, want %d", path, got, tc.want[path])
				}
				if got := newSpeculativeAttempt(tc.plan).source(path); got != tc.want[path] {
					t.Errorf("attempt source(%d) = %d, want %d", path, got, tc.want[path])
				}
				var nilAttempt *speculativeAttempt
				if got := nilAttempt.source(path); got != none {
					t.Errorf("nil attempt source(%d) = %d, want none", path, got)
				}
			}
		})
	}
}

func TestNewSpeculativeAttempt(t *testing.T) {
	t.Parallel()

	target := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteFreshClone, url: "https://mirror.example/acme/repo.git"}}
	if got := newSpeculativeAttempt(target); got.result != (remoteMirrorResult{}) || got.skipReason() != remoteMirrorSkipNone {
		t.Errorf("with target = %+v, want not reached without skip reason", got)
	}

	// The plan keeps the skip reason; a site's reason replaces it.
	ineligible := newSpeculativeAttempt(speculativePlan{skipReason: remoteMirrorSkipNoURL})
	if want := (remoteMirrorResult{outcome: remoteMirrorOutcomeSkipped}); ineligible.result != want {
		t.Errorf("ineligible result = %+v, want %+v", ineligible.result, want)
	}
	if got := ineligible.skipReason(); got != remoteMirrorSkipNoURL {
		t.Errorf("ineligible skipReason() = %q, want %q", got, remoteMirrorSkipNoURL)
	}
	ineligible.result.skipReason = remoteMirrorSkipCloneKit
	if got := ineligible.skipReason(); got != remoteMirrorSkipCloneKit {
		t.Errorf("skipReason() after site skip = %q, want %q", got, remoteMirrorSkipCloneKit)
	}

	var nilAttempt *speculativeAttempt
	if nilAttempt.hit() {
		t.Error("nil attempt hit() = true")
	}
	if got := nilAttempt.skipReason(); got != remoteMirrorSkipNone {
		t.Errorf("nil attempt skipReason() = %q, want none", got)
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

	plan := mustNewGitCheckoutAttempt(t, e).resolveSpeculativePlan(ctx, 0, remoteMirrorSource{url: mirrorURL})
	cloneKit := cloneKitSource{url: mirrorURL, kind: "remote-mirror"}
	want := speculativePlan{
		remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: mirrorURL},
		cloneKit:     cloneKit,
	}
	if plan != want {
		t.Fatalf("resolveSpeculativePlan() = %+v, want %+v", plan, want)
	}
	if got := newSpeculativeAttempt(plan).result; got != (remoteMirrorResult{}) {
		t.Errorf("newSpeculativeAttempt().result = %+v, want not reached", got)
	}
}
