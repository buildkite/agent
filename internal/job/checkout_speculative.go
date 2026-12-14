package job

import (
	"context"

	"github.com/buildkite/agent/v4/internal/experiments"
)

// remoteMirrorTarget is the remote mirror chosen for one site.
type remoteMirrorTarget struct {
	site remoteMirrorSite
	url  string
	// accelerator is set when url is the Git accelerator's, even when no
	// site is eligible, so telemetry reports the source.
	accelerator *gitAccelerator
}

// speculativeSource is an optional object source tried before canonical Git.
type speculativeSource uint8

const (
	speculativeSourceNone speculativeSource = iota
	speculativeSourceRemoteMirror
	speculativeSourceCloneKit
)

// speculativePath is a point in the checkout that may use a speculative
// source.
type speculativePath uint8

const (
	// speculativePathColdMirror creates a missing on-host mirror.
	speculativePathColdMirror speculativePath = iota
	// speculativePathWarmMirror updates an existing on-host mirror.
	speculativePathWarmMirror
	// speculativePathFreshClone clones the checkout without an on-host mirror.
	speculativePathFreshClone
	// speculativePathExistingCheckout fetches into a reused checkout.
	speculativePathExistingCheckout
)

// speculativePlan records, once per attempt, the remote mirror target and
// CloneKit source the attempt is eligible to use, and why the remote mirror
// was skipped if it was. source decides which of them each path uses.
type speculativePlan struct {
	// remoteMirror.site is remoteMirrorSiteNone when the remote mirror is
	// ineligible. Telemetry reports its site and URL even when CloneKit
	// replaces it.
	remoteMirror remoteMirrorTarget
	skipReason   remoteMirrorSkipReason
	// cloneKit may seed a cold on-host mirror. It is zero when ineligible,
	// and never grants a remote-mirror hit or bypasses canonical commit
	// fetching.
	cloneKit cloneKitSource
	// seed is set when the Git accelerator is the remote mirror and the
	// git-accelerator-clonekit experiment is on, so a fresh clone that uses
	// the accelerator may start from its CloneKit seed. It never makes a
	// second speculative source: a failed seed falls back to the accelerator.
	seed bool
}

func (a *gitCheckoutAttempt) resolveSpeculativePlan(ctx context.Context, previousAttempts int, source remoteMirrorSource) speculativePlan {
	checkoutExists := a.checkoutAlreadyExists()
	target, skipReason := a.remoteMirrorEligibility(previousAttempts, source.url, checkoutExists)
	target.accelerator = source.accelerator
	if skipReason == remoteMirrorSkipNoURL && source.skipReason != remoteMirrorSkipNone {
		skipReason = source.skipReason
	}
	// Origin CloneKit only ever uses a backend-provided mirror URL.
	cloneKitMirrorURL := source.url
	if source.accelerator != nil {
		cloneKitMirrorURL = ""
	}
	return speculativePlan{
		remoteMirror: target,
		skipReason:   skipReason,
		cloneKit:     a.originCloneKitSource(ctx, previousAttempts, cloneKitMirrorURL, checkoutExists),
		seed:         source.accelerator != nil && experiments.IsEnabled(ctx, experiments.GitAcceleratorCloneKit),
	}
}

// source returns the one speculative source path may try. Canonical Git is
// always the fallback, so a path never tries a second speculative source.
func (p speculativePlan) source(path speculativePath) speculativeSource {
	site := p.remoteMirror.site
	switch path {
	case speculativePathColdMirror:
		if p.cloneKit.url != "" {
			return speculativeSourceCloneKit
		}
		if site == remoteMirrorSiteOnHostMirror {
			return speculativeSourceRemoteMirror
		}
	case speculativePathWarmMirror:
		if site == remoteMirrorSiteOnHostMirror {
			return speculativeSourceRemoteMirror
		}
	case speculativePathFreshClone:
		if site == remoteMirrorSiteFreshClone {
			return speculativeSourceRemoteMirror
		}
	case speculativePathExistingCheckout:
		if site == remoteMirrorSiteExistingCheckout {
			return speculativeSourceRemoteMirror
		}
	}
	return speculativeSourceNone
}

// speculativeAttempt is the plan for one checkout attempt and what its
// remote mirror site learned at run time. A nil attempt, as for submodule
// mirrors, never speculates.
//
// Each path runs at most once per attempt, and the paths that can use the
// remote mirror are exclusive: fresh clone and existing checkout have their
// own sites, a mirror is either cold or warm, and a lock timeout returns
// before either. So at most one path ever tries the remote mirror.
type speculativeAttempt struct {
	plan   speculativePlan
	result remoteMirrorResult
}

// newSpeculativeAttempt starts plan's attempt: skipped when there is no
// remote mirror target, else not reached.
func newSpeculativeAttempt(plan speculativePlan) *speculativeAttempt {
	s := &speculativeAttempt{plan: plan}
	if plan.remoteMirror.site == remoteMirrorSiteNone {
		s.result.outcome = remoteMirrorOutcomeSkipped
	}
	return s
}

func (s *speculativeAttempt) source(path speculativePath) speculativeSource {
	if s == nil {
		return speculativeSourceNone
	}
	return s.plan.source(path)
}

// hit reports whether the remote mirror supplied the build commit.
func (s *speculativeAttempt) hit() bool {
	return s != nil && s.result.outcome == remoteMirrorOutcomeHit
}

// lockTimeoutFailsOpen reports whether a mirror lock timeout falls back to
// canonical Git: an on-host remote mirror target makes the on-host mirror
// optional for this job, while CloneKit-only plans and submodules stay fatal.
func (s *speculativeAttempt) lockTimeoutFailsOpen() bool {
	return s != nil && s.plan.remoteMirror.site == remoteMirrorSiteOnHostMirror
}

// skipReason is the reason a site recorded at run time, else the plan's.
func (s *speculativeAttempt) skipReason() remoteMirrorSkipReason {
	if s == nil {
		return remoteMirrorSkipNone
	}
	if s.result.skipReason != remoteMirrorSkipNone {
		return s.result.skipReason
	}
	return s.plan.skipReason
}
