package agent

import (
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/shellwords"

	"github.com/buildkite/agent/v4/env"
)

// mergeLimitedOverride rejects backend values without a rule for their variable.
func mergeLimitedOverride(name, agentValue, backendValue string) (string, bool) {
	if env.IsCloneOrFetchFlags(name) {
		return mergeLimitedFlags(agentValue, backendValue)
	}
	return "", false
}

// mergeLimitedFlags appends approved backend flags to the agent flags for
// one operation at a time: git clone or git fetch, never git checkout.
// A false result rejects all backend flags; the caller keeps the original agent flags.
func mergeLimitedFlags(agentFlags, backendFlags string) (string, bool) {
	backendArgs := strings.FieldsFunc(backendFlags, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(backendArgs) == 0 {
		return "", false
	}
	// Only agent flags use shell syntax, matching the checkout executor.
	mergedArgs, err := shellwords.Split(agentFlags)
	if err != nil || slices.Contains(mergedArgs, "--") {
		return "", false
	}
	agentArgCount := len(mergedArgs)
	mergedFlags := agentFlags
	for _, arg := range backendArgs {
		var approved string
		var conflicts []string
		switch {
		case arg == "--filter=blob:none", arg == "--filter=tree:0":
			approved = arg
			conflicts = []string{"--filter", "--no-filter"}
		case strings.HasPrefix(arg, "--depth="):
			// Git stores depth in a signed int.
			depth, err := strconv.ParseUint(strings.TrimPrefix(arg, "--depth="), 10, 31)
			if err != nil || depth == 0 {
				return "", false
			}
			approved = "--depth=" + strconv.FormatUint(depth, 10)
			conflicts = []string{"--depth", "--deepen", "--shallow-since", "--shallow-exclude", "--unshallow", "--bundle-uri"}
		default:
			return "", false
		}

		present := false
		for i, flag := range mergedArgs {
			if !strings.HasPrefix(flag, "--") {
				continue
			}
			if flag == approved || (i+1 < len(mergedArgs) && flag+"="+mergedArgs[i+1] == approved) {
				present = true
				continue
			}
			// Git also accepts abbreviated long options and separate values.
			name, _, _ := strings.Cut(flag, "=")
			// Git can combine backend filters, but an agent filter takes precedence.
			if i >= agentArgCount && name == "--filter" {
				continue
			}
			for _, conflict := range conflicts {
				if strings.HasPrefix(conflict, name) {
					return "", false
				}
			}
		}
		if !present {
			if mergedFlags != "" {
				mergedFlags += " "
			}
			mergedFlags += approved
			mergedArgs = append(mergedArgs, approved)
		}
	}
	return mergedFlags, true
}
