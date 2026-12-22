package job

import (
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// MatchesAllowedPatterns permits any value when no patterns are configured.
func MatchesAllowedPatterns(patterns []*regexp.Regexp, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pattern := range patterns {
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}

// RepositoryAllowed rejects paths that can resolve to a different repository
// after the allowlist check. Match the supplied URL so agent-managed Git
// credential rewrites of SSH URLs still work with the operator's patterns.
func RepositoryAllowed(patterns []*regexp.Regexp, repository string) bool {
	if len(patterns) == 0 {
		return true
	}

	return validRepositoryPath(repository) && MatchesAllowedPatterns(patterns, repository)
}

func validRepositoryPath(repository string) bool {
	prefix, rest, hasColon := strings.Cut(repository, ":")
	switch {
	case !hasColon || strings.ContainsAny(prefix, `/\`):
		// Local path: a colon after a slash is part of the filename.
		return !containsPathTraversal(repository)
	case prefix == "git@github.com":
		// Managed Git credentials rewrite this SSH form to HTTPS before fetch.
		return validHTTPRepository("https://github.com/" + rest)
	case strings.EqualFold(prefix, "http"), strings.EqualFold(prefix, "https"):
		return validHTTPRepository(repository)
	case strings.HasPrefix(rest, "//"):
		// Other URLs, including ssh:// and file://.
		return validEscapedPath(rest)
	default:
		// Git treats percent signs literally after an scp-style host or drive letter.
		return !containsPathTraversal(rest)
	}
}

func validHTTPRepository(repository string) bool {
	u, err := url.Parse(repository)
	if err != nil || u.Host == "" {
		return false
	}

	// A single trailing slash is harmless. Reject other changes Git's HTTP
	// transport could make to the path after the allowlist check.
	p := u.Path
	if len(p) > 1 && p[len(p)-2] != '/' {
		p = strings.TrimSuffix(p, "/")
	}

	return (p == "" || path.Clean(p) == p) && validEscapedPath(p)
}

func validEscapedPath(p string) bool {
	decoded, err := decodePath(p)
	return err == nil && !containsPathTraversal(decoded)
}

// PluginAllowed refuses plugin sources with a ".." path segment before
// matching. The patterns match the source as written, but Git resolves "..",
// so "gitlab.com/acme/../mallory/x" matches `^gitlab\.com/acme/` and fetches
// gitlab.com/mallory/x. The agent and Git's transports can each decode the
// path, so decode until it stops changing to catch "%2e%2e" and "%252e%252e".
// Only exact ".." segments count, so "foo..bar" and "./..." still match.
func PluginAllowed(patterns []*regexp.Regexp, source string) bool {
	if len(patterns) == 0 {
		return true
	}
	// Check only the path: the agent drops a query and the "#version" suffix
	// before fetching, so "trusted/..#v1" would otherwise hide its "..".
	p, _, _ := strings.Cut(source, "#")
	p, _, _ = strings.Cut(p, "?")
	decoded, err := decodePath(p)
	if err != nil {
		return false
	}

	// The agent drops a final ".git" from a plugin's subdirectory, which
	// turns "trusted/...git" into "trusted/..".
	if containsPathTraversal(strings.TrimSuffix(decoded, ".git")) {
		return false
	}

	return MatchesAllowedPatterns(patterns, source)
}

func decodePath(p string) (string, error) {
	for {
		next, err := url.PathUnescape(p)
		if err != nil || next == p {
			return next, err
		}

		p = next
	}
}

// containsPathTraversal reports whether a path contains a ".." segment.
// Callers must percent-decode URL paths before checking.
func containsPathTraversal(p string) bool {
	segments := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	return slices.Contains(segments, "..")
}
