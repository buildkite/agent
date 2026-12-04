package job

import "context"

// remoteMirrorTarget is the remote mirror chosen for one site.
type remoteMirrorTarget struct {
	site remoteMirrorSite
	url  string
}

// speculativePlan records, once per attempt, the remote mirror target and
// CloneKit source the attempt is eligible to use, and why the remote mirror
// was skipped if it was. Sites still decide at run time whether to use them.
type speculativePlan struct {
	// remoteMirror.site is remoteMirrorSiteNone when the remote mirror is
	// ineligible.
	remoteMirror remoteMirrorTarget
	skipReason   remoteMirrorSkipReason
	// cloneKit may seed a cold on-host mirror. It is zero when ineligible,
	// and never grants a remote-mirror hit or bypasses canonical commit
	// fetching.
	cloneKit cloneKitSource
}

func (a *gitCheckoutAttempt) resolveSpeculativePlan(ctx context.Context, previousAttempts int, remoteMirrorURL string) speculativePlan {
	target, skipReason := a.remoteMirrorEligibility(previousAttempts, remoteMirrorURL)
	return speculativePlan{
		remoteMirror: target,
		skipReason:   skipReason,
		cloneKit:     a.originCloneKitSource(ctx, previousAttempts, remoteMirrorURL),
	}
}

// at returns the remote mirror target if it was chosen for site.
func (p speculativePlan) at(site remoteMirrorSite) (remoteMirrorTarget, bool) {
	if site == remoteMirrorSiteNone || p.remoteMirror.site != site {
		return remoteMirrorTarget{}, false
	}
	return p.remoteMirror, true
}

// remoteMirrorAttempt derives the mutable per-attempt state the sites and
// telemetry use from the plan.
func (p speculativePlan) remoteMirrorAttempt() remoteMirrorAttempt {
	attempt := newRemoteMirrorAttempt(p.remoteMirror, p.skipReason)
	attempt.cloneKit = p.cloneKit
	return attempt
}

func newRemoteMirrorAttempt(target remoteMirrorTarget, skipReason remoteMirrorSkipReason) remoteMirrorAttempt {
	if target.site == remoteMirrorSiteNone {
		return remoteMirrorAttempt{outcome: remoteMirrorOutcomeSkipped, skipReason: skipReason}
	}
	return remoteMirrorAttempt{site: target.site, url: target.url}
}
