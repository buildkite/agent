package job

import (
	"fmt"
	"slices"
	"strings"

	"github.com/buildkite/shellwords"
)

// checkoutGitFlags holds the job's Git flag settings split into arguments.
type checkoutGitFlags struct {
	clone, fetch, checkout, clean []string
}

// parseCheckoutGitFlags splits the Git clone, fetch, checkout and clean flag
// settings. The slices are shared for the attempt and clipped so appends copy.
func parseCheckoutGitFlags(cfg *ExecutorConfig) (checkoutGitFlags, error) {
	var flags checkoutGitFlags
	var err error
	// Flag values can contain credentials. Report the setting and syntax error only.
	if flags.fetch, err = shellwords.Split(cfg.GitFetchFlags); err != nil {
		return checkoutGitFlags{}, fmt.Errorf("splitting --git-fetch-flags: %w", err)
	}
	if flags.clone, err = shellwords.Split(cfg.GitCloneFlags); err != nil {
		return checkoutGitFlags{}, fmt.Errorf("splitting --git-clone-flags: %w", err)
	}
	if flags.checkout, err = shellwords.Split(cfg.GitCheckoutFlags); err != nil {
		return checkoutGitFlags{}, fmt.Errorf("splitting --git-checkout-flags: %w", err)
	}
	if flags.clean, err = shellwords.Split(cfg.GitCleanFlags); err != nil {
		return checkoutGitFlags{}, fmt.Errorf("splitting --git-clean-flags: %w", err)
	}
	flags.fetch = slices.Clip(flags.fetch)
	flags.clone = slices.Clip(flags.clone)
	flags.checkout = slices.Clip(flags.checkout)
	flags.clean = slices.Clip(flags.clean)
	return flags, nil
}

// hasAppendFetchFlags includes long-option abbreviations and combined short
// options such as -va. Stop at short options taking a value so -oextra is not
// mistaken for append.
func hasAppendFetchFlags(flags []string) bool {
	for _, flag := range flags {
		if strings.HasPrefix(flag, "--ap") && strings.HasPrefix("--append", flag) {
			return true
		}
		if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") {
			continue
		}
		for _, option := range flag[1:] {
			if option == 'a' {
				return true
			}
			if option == 'o' || option == 'j' {
				break
			}
		}
	}
	return false
}

// hasPartialFilterFlags returns true if flags contains a filter option,
// including Git's accepted --fi* long-option abbreviations.
func hasPartialFilterFlags(flags []string) bool {
	for i, f := range flags {
		if strings.HasPrefix(f, "--fi") && strings.Contains(f, "=") {
			return true
		}
		if strings.HasPrefix(f, "--fi") && i+1 < len(flags) {
			return true
		}
	}
	return false
}

func hasRefmapFetchFlag(flags []string) bool {
	return slices.ContainsFunc(flags, func(flag string) bool {
		// Git accepts unambiguous long-option abbreviations; on git older
		// than 2.36, --ref abbreviates --refmap.
		return strings.HasPrefix(flag, "--ref")
	})
}

func hasRecursiveSubmoduleCloneFlags(flags []string) bool {
	for _, flag := range flags {
		// Git accepts unambiguous long-option abbreviations. Conservatively
		// keep every positive recursive/remote-submodule spelling canonical;
		// an unrelated invalid --rec* or --rem* flag will then fail on the
		// canonical clone exactly as it would without remote mirrors.
		if strings.HasPrefix(flag, "--rec") || strings.HasPrefix(flag, "--rem") {
			return true
		}
	}
	return false
}

func hasSeparateGitDirCloneFlag(flags []string) bool {
	return slices.ContainsFunc(flags, func(flag string) bool {
		// Git accepts unambiguous long-option abbreviations.
		return strings.HasPrefix(flag, "--sep")
	})
}

func hasNoPartialFilterFlag(flags []string) bool {
	return slices.ContainsFunc(flags, func(flag string) bool {
		return strings.HasPrefix(flag, "--no-fi")
	})
}

// stripShallowFetchFlags removes depth-limiting options from a git-fetch flag
// list. git treats --depth, --deepen, --shallow-since and --shallow-exclude as
// mutually exclusive with the --deepen/--unshallow fetches checkCommitOnBranch
// issues, so those fetches must not inherit them from BUILDKITE_GIT_FETCH_FLAGS.
//
// Both the "--flag=value" and "--flag value" spellings are handled (the latter
// also drops the following value token), as are the unambiguous abbreviations
// git accepts (--dept for --depth, --deep for --deepen, --unsh for --unshallow):
// a token is dropped when one of the mode names begins with it. The exact-name
// check this replaced let --dept=1 slip through and re-break the deepen fetch.
func stripShallowFetchFlags(flags []string) []string {
	valueModes := []string{"depth", "deepen", "shallow-since", "shallow-exclude"}
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		name, isLong := strings.CutPrefix(flags[i], "--")
		name, _, hasValue := strings.Cut(name, "=")
		if !isLong || name == "" {
			out = append(out, flags[i])
			continue
		}
		if strings.HasPrefix("unshallow", name) {
			continue // boolean, no value token to drop
		}
		isValueMode := false
		for _, m := range valueModes {
			if strings.HasPrefix(m, name) {
				isValueMode = true
				break
			}
		}
		if isValueMode {
			if !hasValue {
				i++ // skip the separate value token in the "--flag value" form
			}
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

// stripRefSuppressingFetchFlags removes the git-fetch modes that would leave the
// branch-tip ref unwritten, so rev-parse fails and the check degrades to
// "unavailable" (a pass under strict). None of them belong in the verification
// probe.
func stripRefSuppressingFetchFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		if isRefSuppressingFetchFlag(f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// refSuppressingFetchFlags returns the flags isRefSuppressingFetchFlag matches,
// for callers that report the conflict rather than resolving it.
func refSuppressingFetchFlags(flags []string) []string {
	var out []string
	for _, f := range flags {
		if isRefSuppressingFetchFlag(f) {
			out = append(out, f)
		}
	}
	return out
}

// isRefSuppressingFetchFlag reports whether a git-fetch flag makes the fetch
// skip or redirect the remote-tracking ref update: --dry-run performs no fetch
// and writes no ref, --prefetch rewrites the destination under refs/prefetch/,
// and --negotiate-only fetches no packfile. git still exits zero for all three,
// so a fetch configured with any of them succeeds without the ref landing.
//
// Unambiguous prefixes match too: git accepts --dry for --dry-run and --prefe
// for --prefetch, so a token matches when one of the mode names begins with it.
// Matching tokens keeps callers version-safe, unlike appending the --no-* forms:
// --prefetch (git 2.29) and --negotiate-only (2.32) postdate the oldest git the
// agent runs on, so --no-prefetch/--no-negotiate-only would break fetches there.
// Legitimate flags like --prune and --negotiation-tip are not prefixes of these
// names, so they do not match.
func isRefSuppressingFetchFlag(flag string) bool {
	name, isLong := strings.CutPrefix(flag, "--")
	if !isLong {
		return false
	}
	name, _, _ = strings.Cut(name, "=")
	if name == "" {
		return false
	}
	for _, mode := range []string{"dry-run", "prefetch", "negotiate-only"} {
		if strings.HasPrefix(mode, name) {
			return true
		}
	}
	return false
}

// hasCheckoutWorkersCloneFlag reports whether git clone flags configure
// checkout.workers via -c or --config (including unambiguous abbreviations and
// combined short options such as -vc).
func hasCheckoutWorkersCloneFlag(flags []string) bool {
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if f == "--" {
			return false
		}
		var val string
		switch {
		case strings.HasPrefix(f, "--co"):
			name, after, hasEq := strings.Cut(f, "=")
			if !strings.HasPrefix("--config", name) {
				continue
			}
			if hasEq {
				val = after
			} else if i+1 < len(flags) {
				i++
				val = flags[i]
			}
		case strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "--") && len(f) > 1:
			found := false
			for j := 1; j < len(f); j++ {
				opt := f[j]
				if opt == 'c' {
					if j+1 < len(f) {
						val = f[j+1:]
					} else if i+1 < len(flags) {
						i++
						val = flags[i]
					}
					found = true
					break
				}
				// Stop at short options that take a value so their argument is
				// not mistaken for -c.
				if opt == 'j' || opt == 'o' || opt == 'b' || opt == 'u' {
					if j+1 == len(f) {
						i++
					}
					break
				}
			}
			if !found {
				continue
			}
		default:
			continue
		}
		key, _, _ := strings.Cut(val, "=")
		if strings.EqualFold(key, "checkout.workers") {
			return true
		}
	}
	return false
}

// hasCheckoutWorkersConfigEntry reports whether any key=value Git config entry
// configures checkout.workers.
func hasCheckoutWorkersConfigEntry(entries []string) bool {
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "checkout.workers") {
			return true
		}
	}
	return false
}
