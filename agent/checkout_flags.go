package agent

import (
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/shellwords"
)

// limitedCheckoutFlags accepts a complete request or none of it. Only the
// operator's flags use shell syntax. Append only exact filter literals and
// canonical depth arguments.
func limitedCheckoutFlags(operator, request string) (string, bool) {
	args := strings.FieldsFunc(request, func(r rune) bool { return r == ' ' || r == '\t' })
	if len(args) == 0 {
		return "", false
	}
	// Match the checkout executor's parsing, including quoted operator flags.
	flags, err := shellwords.Split(operator)
	if err != nil || slices.Contains(flags, "--") {
		return "", false
	}
	// Git intersects filters. tree:0 already excludes blobs, so a blob:none
	// in the same job request adds nothing. Operator flags stay separate.
	treeless := slices.Contains(args, "--filter=tree:0")
	for _, arg := range args {
		if treeless && arg == "--filter=blob:none" {
			continue
		}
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
		for i, flag := range flags {
			if !strings.HasPrefix(flag, "--") {
				continue
			}
			if flag == approved || (i+1 < len(flags) && flag+"="+flags[i+1] == approved) {
				present = true
				continue
			}
			// Git also accepts abbreviated long options and separate values.
			name, _, _ := strings.Cut(flag, "=")
			for _, conflict := range conflicts {
				if strings.HasPrefix(conflict, name) {
					return "", false
				}
			}
		}
		if !present {
			if operator != "" {
				operator += " "
			}
			operator += approved
			flags = append(flags, approved)
		}
	}
	return operator, true
}
