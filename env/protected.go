package env

import (
	"fmt"
	"slices"
	"strings"
)

type protection struct {
	// Some otherwise-protected env vars may be written from within the job
	// being executed, including hooks and plugins.
	mutableFromWithinJob bool
}

// protectedEnv contains environment variables that can only be set by agent
// configuration, by the Buildkite backend as immutable job inputs, or in some
// cases from within the job.
//
// These variables cannot be overwritten by job-level environment variables or
// secrets, but some may still be set in hooks or plugins.
//
// For example, there is no reason for the job env provided by BK to contain
// BUILDKITE_AGENT_ACCESS_TOKEN. There's also no point for it to be modifiable
// by a plugin, hook, or the command, and even if it was modified, the agent
// wouldn't suddenly start using a different token mid-job.
//
// Similarly, BUILDKITE_COMMAND_EVAL must always come from the agent
// configuration, otherwise it would be trivial to bypass. (No-command-eval
// disables plugins, but even if it is changed by a hook, the agent doesn't
// reconfigure no-command-eval based on any changes.)
//
// BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG is applied as `git -c <value>` before
// submodule clones (an injection vector) and has no backend customization, so
// it stays agent-authoritative rather than in checkoutOverrideScope.
//
// The mirror-infra vars (BUILDKITE_GIT_MIRRORS_PATH, _LOCK_TIMEOUT,
// _SKIP_UPDATE, _LFS_CACHE, BUILDKITE_GIT_MIRROR_CHECKOUT_MODE, and
// BUILDKITE_GIT_CLONE_MIRROR_FLAGS) are likewise agent-only: the mirror is shared
// across jobs on the host and the backend has no concept of it. CLONE_MIRROR_FLAGS
// in particular is applied to the shared `git clone --mirror`, so letting a job
// set it would be a cross-job injection vector.
//
// BUILDKITE_GIT_ACCELERATOR_URL and _HOSTS are agent-only for the same reason:
// they choose where the agent sends the repository's Git credential.
//
// BUILDKITE_GIT_REMOTE_MIRROR_URL is a third category: it is supplied by the
// backend but immutable within the job. The executor intentionally snapshots it
// at bootstrap and never refreshes it after hooks.
//
// The actual enforcement of protected env within the agent level (overriding
// job-level env vars based on agent configuration) happens implicitly rather
// than relying on this map - see createEnvironment in agent/job_runner.go.
// (Once upon a time, this map _was_ used for that purpose.)
// Nowadays this map is used in a couple of other places to prevent env var
// changes, primarily to stop plugin/hook authors from shooting themselves in
// the feet (because changing the env var would have no effect, or at worst
// just break the job), and pipeline authors from doing the same with secrets.
//
// Note that this map is probably incomplete, because it was formerly used to
// filter backend-supplied vars, and such vars are still necessary for a job to
// function.
//
// When updating ExecutorConfig in internal/job/config.go, ensure always-
// protected reconfigurable vars set mutableFromWithinJob here, and checkout-
// scoped vars are added to checkoutOverrideScope below.
var protectedEnv = map[string]protection{
	"BUILDKITE_ALLOWED_REPOSITORIES":                        {},
	"BUILDKITE_AGENT_BOOTSTRAP_EXIT_STATUS_FILE":            {},
	"BUILDKITE_AGENT_ACCESS_TOKEN":                          {},
	"BUILDKITE_AGENT_DEBUG":                                 {},
	"BUILDKITE_AGENT_ENDPOINT":                              {},
	"BUILDKITE_AGENT_JOB_TIMEOUT_FILE":                      {},
	"BUILDKITE_AGENT_PID":                                   {},
	"BUILDKITE_AGENT_SIGNING_VAULT_TRANSIT_KEY":             {mutableFromWithinJob: true},
	"BUILDKITE_ARTIFACT_PATHS":                              {mutableFromWithinJob: true},
	"BUILDKITE_ARTIFACT_UPLOAD_DESTINATION":                 {mutableFromWithinJob: true},
	"BUILDKITE_BIN_PATH":                                    {},
	"BUILDKITE_BUILD_PATH":                                  {},
	"BUILDKITE_CHECKOUT_OVERRIDE_MODE":                      {},
	"BUILDKITE_COMMAND_EVAL":                                {},
	"BUILDKITE_CONFIG_PATH":                                 {},
	"BUILDKITE_CONTAINER_COUNT":                             {},
	"BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES": {},
	"BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES":             {},
	"BUILDKITE_GIT_ACCELERATOR_HOSTS":                       {},
	"BUILDKITE_GIT_ACCELERATOR_URL":                         {},
	"BUILDKITE_GIT_CLONE_MIRROR_FLAGS":                      {},
	"BUILDKITE_GIT_MIRRORS_LOCK_TIMEOUT":                    {},
	"BUILDKITE_GIT_MIRRORS_PATH":                            {},
	"BUILDKITE_GIT_MIRRORS_LFS_CACHE":                       {},
	"BUILDKITE_GIT_MIRRORS_SKIP_UPDATE":                     {},
	"BUILDKITE_GIT_MIRROR_CHECKOUT_MODE":                    {},
	"BUILDKITE_GIT_REMOTE_MIRROR_URL":                       {},
	"BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG":                  {},
	"BUILDKITE_HOOKS_PATH":                                  {},
	"BUILDKITE_HOOKS_SHELL":                                 {},
	"BUILDKITE_JOB_CONTEXT_DIR":                             {},
	"BUILDKITE_JOB_TIMINGS":                                 {},
	"BUILDKITE_KUBERNETES_EXEC":                             {},
	"BUILDKITE_LOCAL_HOOKS_ENABLED":                         {},
	"BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH":                  {mutableFromWithinJob: true},
	"BUILDKITE_PLUGINS_ENABLED":                             {},
	"BUILDKITE_PLUGINS_PATH":                                {},
	"BUILDKITE_REFSPEC":                                     {mutableFromWithinJob: true},
	"BUILDKITE_REPO":                                        {mutableFromWithinJob: true},
	"BUILDKITE_SHELL":                                       {},
	"BUILDKITE_SSH_KEYSCAN":                                 {},
}

// checkoutOverrideScope contains checkout-related vars whose write-protection
// depends on the checkout-override mode (see CheckoutOverrideMode). Under
// from-job the job may set them from within-job sources (hooks, plugins,
// and the Job API), overriding agent config, but the backend job env (pipeline/
// step env) and secrets may not; strict locks them against every source; none
// leaves them fully open, including the backend job env and secrets.
// Locking matters because git is riddled with shell injections, so letting a job
// set git flags would otherwise be a way to bypass protections like
// no-command-eval (which is why disabling command-eval forces the mode to
// strict). BUILDKITE_GIT_COMMIT_VERIFICATION ("strict", "fail-closed", "off") and
// BUILDKITE_GIT_FETCH_BASE_BRANCH ("off", "optimistic", "strict") are enums, not
// injection vectors, but the backend exposes them under `checkout:` alongside the
// flag vars, so they're governed by the mode too: only none lets the backend job
// env and secrets select those modes, matching the other checkout settings. Vars here must not also appear in protectedEnv; the two maps are
// disjoint.
var checkoutOverrideScope = map[string]struct{}{
	"BUILDKITE_GIT_CHECKOUT_FLAGS":              {},
	"BUILDKITE_GIT_CHECKOUT_TIMEOUT":            {},
	"BUILDKITE_GIT_CLEAN_FLAGS":                 {},
	"BUILDKITE_GIT_CLONE_FLAGS":                 {},
	"BUILDKITE_GIT_COMMIT_VERIFICATION":         {},
	"BUILDKITE_GIT_FETCH_BASE_BRANCH":           {},
	"BUILDKITE_GIT_FETCH_FLAGS":                 {},
	"BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS": {},
	"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE":        {},
	"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS":       {},
	"BUILDKITE_GIT_SUBMODULES":                  {},
	"BUILDKITE_SKIP_CHECKOUT":                   {},
}

// checkoutJobEnvFromJobFloor lists the checkout-scoped vars whose backend job env
// (pipeline/step checkout config) floor is from-job rather than none: the backend
// may set them under the default mode, and only strict locks them. The
// sparse-checkout paths and mode qualify because they are handed to
// `git sparse-checkout set` as argv after a `--` separator, not word-split into a
// git command line, and the mode is validated against a fixed set of values, so a
// step's checkout.sparse config can't bypass no-command-eval or otherwise escalate
// the way the flag vars can. The flag vars and commit_verification stay at the
// none floor (see IsCheckoutLockedForJobEnv).
// Entries must also appear in checkoutOverrideScope.
var checkoutJobEnvFromJobFloor = map[string]struct{}{
	"BUILDKITE_GIT_SPARSE_CHECKOUT_MODE":  {},
	"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": {},
}

// DangerousGitEnvPatterns returns a fresh copy of the maintained Git preset.
// It covers variables that inject configuration, select executables, or enable
// command-running transports. For example, GIT_SSH_COMMAND selects the command
// Git runs for SSH, and GIT_ALLOW_PROTOCOL can enable the ext transport.
// This is not an exhaustive list of variables that can influence Git.
func DangerousGitEnvPatterns() []string {
	return []string{
		"GIT_CONFIG", "GIT_CONFIG_*", "GIT_ASKPASS", "SSH_ASKPASS", "GIT_SSH", "GIT_SSH_COMMAND",
		"GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_PROXY_COMMAND", "GIT_TEMPLATE_DIR",
		"GIT_PAGER", "PAGER", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "EDITOR", "VISUAL",
		"GIT_ALLOW_PROTOCOL",
	}
}

// Some checkout-related vars are intentionally governed by neither the mode nor
// checkoutOverrideScope. BUILDKITE_GIT_SSH_KEY and BUILDKITE_GIT_LFS_ENABLED are
// in no map at all, so any source may set them in every mode: a job supplying its
// own deploy key or LFS toggle configures its own checkout without escalating the
// agent's privileges, and neither is a shell-flag injection vector. BUILDKITE_REPO
// and BUILDKITE_REFSPEC stay mutableFromWithinJob in protectedEnv, so hooks and
// plugins may set them even under strict, while backend job env and secrets are
// still blocked by IsProtected. The checkout-override mode does not change any of
// this.

// ProtectedEnvPatterns validates the operator's exact names and trailing-*
// prefixes, optionally adding the maintained Git preset. These restrictions
// apply to job env and secret mappings, not inherited env or trusted hooks.
// This is not a sandbox: filesystem contents and other inputs can affect Git.
func ProtectedEnvPatterns(patterns []string, protectGit bool) ([]string, error) {
	for _, pattern := range patterns {
		if pattern == "" || strings.ContainsAny(strings.TrimSuffix(pattern, "*"), "*?[]=,\x00 \t\r\n") {
			return nil, fmt.Errorf("invalid --protected-environment-variables pattern %q: expected an environment variable name or a prefix followed by a single '*'", pattern)
		}
	}
	patterns = slices.Clone(patterns)
	if protectGit {
		patterns = append(patterns, DangerousGitEnvPatterns()...)
	}
	return patterns, nil
}

// MatchesProtectedEnv matches a name against validated ProtectedEnvPatterns.
// Environment variable names are case-insensitive on Windows only.
func MatchesProtectedEnv(name string, patterns []string) bool {
	name = normalizeKeyName(name)
	for _, pattern := range patterns {
		pattern = normalizeKeyName(pattern)
		if prefix, wildcard := strings.CutSuffix(pattern, "*"); wildcard {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if name == pattern {
			return true
		}
	}
	return false
}

// IsProtected reports whether the environment variable is write-protected when
// the write is coming from job-level env or secrets.
func IsProtected(name string) bool {
	_, exists := protectedEnv[normalizeKeyName(name)]
	return exists
}

// IsProtectedFromWithinJob reports whether the environment variable is write-
// protected when the write is coming from within the job (including hooks and
// plugins).
func IsProtectedFromWithinJob(name string) bool {
	prot, exists := protectedEnv[normalizeKeyName(name)]
	if !exists {
		return false
	}
	return !prot.mutableFromWithinJob
}

// IsCheckoutOverrideScoped reports whether the environment variable is a
// checkout-related var whose write-protection depends on the checkout-override
// mode. Whether it's actually locked for a given source is decided by
// IsCheckoutLocked (the job's own config sources) and IsCheckoutLockedForSecrets.
func IsCheckoutOverrideScoped(name string) bool {
	_, exists := checkoutOverrideScope[normalizeKeyName(name)]
	return exists
}

// CheckoutOverrideMode controls how much of the agent's checkout configuration a
// job may override. It applies only to checkoutOverrideScope vars; protectedEnv
// membership is independent of the mode. Its value is the flag/env string.
type CheckoutOverrideMode string

const (
	// CheckoutOverrideLimited is the default. It keeps the from-job locks on raw
	// values, but the runner can add validated depth and filter arguments to
	// the agent's clone and fetch flags.
	CheckoutOverrideLimited CheckoutOverrideMode = "limited"

	// CheckoutOverrideFromJob matches the agent's historical
	// behaviour: the job may configure its own checkout from within-job sources
	// (hooks, plugins, and the Job API), overriding agent config. The backend job
	// env (pipeline/step env) and secrets may not override the checkout flags,
	// which the agent always emits. The submodules/skip-checkout/skip-fetch/timeout
	// toggles are emitted by the agent only on their non-default side, so backend
	// job env can still set those when the agent leaves them at their default, as
	// on main (secrets are blocked from all of them; see IsCheckoutLockedForSecrets).
	// strict closes that toggle gap.
	CheckoutOverrideFromJob CheckoutOverrideMode = "from-job"

	// CheckoutOverrideStrict locks the checkoutOverrideScope vars against every
	// source: pipeline/step env, secrets, hooks, plugins, and the Job API. Vars
	// outside that scope (see the exclusions note on checkoutOverrideScope) are
	// unaffected by the mode.
	CheckoutOverrideStrict CheckoutOverrideMode = "strict"

	// CheckoutOverrideNone lets any source, including secrets, override the
	// checkout-override-scoped vars. Vars that are always agent-authoritative
	// (the mirror-infra vars and SUBMODULE_CLONE_CONFIG in protectedEnv) are
	// unaffected by the mode, so they stay locked even under none.
	CheckoutOverrideNone CheckoutOverrideMode = "none"
)

// CheckoutOverrideModeNames lists the accepted flag/env values, strictest first.
var CheckoutOverrideModeNames = []string{
	string(CheckoutOverrideStrict),
	string(CheckoutOverrideFromJob),
	string(CheckoutOverrideLimited),
	string(CheckoutOverrideNone),
}

func (m CheckoutOverrideMode) String() string {
	return string(m)
}

// IsCloneOrFetchFlags identifies the variables that share the limited Git flag rules.
func IsCloneOrFetchFlags(name string) bool {
	return name == "BUILDKITE_GIT_CLONE_FLAGS" || name == "BUILDKITE_GIT_FETCH_FLAGS"
}

// ParseCheckoutOverrideMode maps a flag/env value to a mode. An empty string
// selects the default (limited).
func ParseCheckoutOverrideMode(s string) (CheckoutOverrideMode, error) {
	if s == "" {
		return CheckoutOverrideLimited, nil
	}
	if !slices.Contains(CheckoutOverrideModeNames, s) {
		return CheckoutOverrideFromJob, fmt.Errorf("invalid checkout-override mode %q, must be one of %v", s, CheckoutOverrideModeNames)
	}
	return CheckoutOverrideMode(s), nil
}

// RestrictedForCommandEval tightens the mode so command-eval can't be bypassed:
// when command-eval is disabled, it returns CheckoutOverrideStrict so no source
// (pipeline/step env, secrets, hooks, plugins, or the Job API) can inject git
// flags that would otherwise circumvent no-command-eval. Otherwise it returns the
// mode unchanged.
func (m CheckoutOverrideMode) RestrictedForCommandEval(commandEvalEnabled bool) CheckoutOverrideMode {
	if !commandEvalEnabled {
		return CheckoutOverrideStrict
	}
	return m
}

// IsCheckoutLocked reports whether a checkout-scoped var is locked against the
// job's within-job configuration sources (hooks, plugins, and the Job API) under
// the given mode. Only strict locks these; all other modes let the job
// configure its own checkout. The backend job env (pipeline/step env) and secrets
// are external sources locked in every mode except none, governed separately (see
// IsCheckoutLockedForSecrets and createEnvironment in agent/job_runner.go); vars
// that aren't checkout-scoped are governed by IsProtected / IsProtectedFromWithinJob.
func IsCheckoutLocked(name string, mode CheckoutOverrideMode) bool {
	if !IsCheckoutOverrideScoped(name) {
		return false
	}
	return mode == CheckoutOverrideStrict
}

// IsCheckoutLockedForSecrets reports whether a checkout-scoped var is locked
// against secret-to-env mappings under the given mode. Secrets are an external
// source, so strict, from-job and limited block them; only none lets a secret set
// checkout config. The backend job env is mostly the same (enforced in
// createEnvironment, agent/job_runner.go), except that under from-job it still
// lets pipeline/step env set the submodules/skip-checkout/skip-fetch/timeout
// toggles on their default side to match historical behaviour, and set the
// sparse-checkout paths and mode outright (see IsCheckoutLockedForJobEnv);
// secrets have no such history, so they stay blocked. Vars that aren't
// checkout-scoped are governed by IsProtected instead.
func IsCheckoutLockedForSecrets(name string, mode CheckoutOverrideMode) bool {
	if !IsCheckoutOverrideScoped(name) {
		return false
	}
	return mode != CheckoutOverrideNone
}

// IsCheckoutLockedForJobEnv reports whether a checkout-scoped var is locked against
// the backend job env (pipeline/step env) under the given mode. Most scoped vars
// follow the secrets rule (locked unless none; see IsCheckoutLockedForSecrets), but
// the vars in checkoutJobEnvFromJobFloor have a from-job floor: the backend job env
// may set them under from-job too, and only strict locks them. Vars that aren't
// checkout-scoped are governed by IsProtected instead.
func IsCheckoutLockedForJobEnv(name string, mode CheckoutOverrideMode) bool {
	if !IsCheckoutOverrideScoped(name) {
		return false
	}
	if _, ok := checkoutJobEnvFromJobFloor[normalizeKeyName(name)]; ok {
		return mode == CheckoutOverrideStrict
	}
	return mode != CheckoutOverrideNone
}
