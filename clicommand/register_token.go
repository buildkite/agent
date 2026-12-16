package clicommand

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// The agent registration token is a long-lived secret, so we try to avoid
// leaving it anywhere another process on the same host could read it. If it's
// passed via the command line or environment, it's visible in
// /proc/PID/cmdline (world-readable) and /proc/PID/environ (readable by any
// process running as the same user - which jobs typically are) for the
// lifetime of the agent, because those reflect the state at exec time.
//
// To mitigate this, "agent start" supports two indirect token references in
// addition to a plain token value:
//
//   - file://PATH: read the token from the file at PATH.
//   - fd://N: read the token from (inherited) file descriptor N.
//
// On Unix, when a plaintext token is detected in the command line or
// environment, the agent re-execs itself with the token passed over a pipe as
// fd://N instead (see reexecToScrubToken), which replaces the
// exec-time cmdline and environ with token-free versions.

const registrationTokenEnvVar = "BUILDKITE_AGENT_TOKEN"

// maxTokenFileSize is a sanity limit when reading tokens from files or file
// descriptors.
const maxTokenFileSize = 64 * 1024

// isIndirectToken reports whether the token value is a reference to a token
// (file:// or fd://) rather than the token itself.
func isIndirectToken(token string) bool {
	return strings.HasPrefix(token, "file://") || strings.HasPrefix(token, "fd://")
}

// resolveToken resolves fd:// and file:// token references into
// the actual token. Plain token values are returned unchanged.
func resolveToken(token string) (string, error) {
	switch {
	case strings.HasPrefix(token, "fd://"):
		fd, err := strconv.ParseUint(strings.TrimPrefix(token, "fd://"), 10, 31)
		if err != nil {
			return "", fmt.Errorf("invalid token file descriptor %q: %w", token, err)
		}

		f := os.NewFile(uintptr(fd), "buildkite-agent-token")
		if f == nil {
			return "", fmt.Errorf("invalid token file descriptor %q", token)
		}
		defer f.Close() //nolint:errcheck // File is only read.

		b, err := io.ReadAll(io.LimitReader(f, maxTokenFileSize))
		if err != nil {
			return "", fmt.Errorf("couldn't read token from file descriptor %d: %w", fd, err)
		}

		return strings.TrimSpace(string(b)), nil

	case strings.HasPrefix(token, "file://"):
		path := strings.TrimPrefix(token, "file://")

		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("couldn't read token from file: %w", err)
		}

		return strings.TrimSpace(string(b)), nil

	default:
		return token, nil
	}
}

// tokenFromArgs scans command line arguments for the given flag (-flag/--flag,
// space- or =-separated) and returns its value. If the flag appears multiple
// times, the last value wins, matching flag parsing behaviour.
func tokenFromArgs(args []string, flag string) (token string, found bool) {
	shortFlag := "-" + flag
	longFlag := "--" + flag
	shortEq := shortFlag + "="
	longEq := longFlag + "="

	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == shortFlag || arg == longFlag:
			if i+1 < len(args) {
				token, found = args[i+1], true
				i++
			}
		case strings.HasPrefix(arg, shortEq):
			token, found = strings.TrimPrefix(arg, shortEq), true
		case strings.HasPrefix(arg, longEq):
			token, found = strings.TrimPrefix(arg, longEq), true
		}
	}
	return token, found
}

// replaceTokenInArgs returns a copy of args with the value of every matching
// flag replaced with the given replacement.
func replaceTokenInArgs(args []string, flag, replacement string) []string {
	shortFlag := "-" + flag
	longFlag := "--" + flag
	shortEq := shortFlag + "="
	longEq := longFlag + "="

	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == shortFlag || arg == longFlag:
			out = append(out, arg)
			if i+1 < len(args) {
				out = append(out, replacement)
				i++
			}
		case strings.HasPrefix(arg, shortEq):
			out = append(out, shortEq+replacement)
		case strings.HasPrefix(arg, longEq):
			out = append(out, longEq+replacement)
		default:
			out = append(out, arg)
		}
	}
	return out
}

// scrubTokenFromEnviron returns a copy of environ (in "KEY=value" form) with
// any entries for envVar removed.
func scrubTokenFromEnviron(environ []string, envVar string) []string {
	prefix := envVar + "="
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
