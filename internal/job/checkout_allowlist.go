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
	urlToCheck := repository
	if strings.HasPrefix(repository, "git@github.com:") {
		// Managed Git credentials rewrite this SSH form to HTTPS before fetch.
		urlToCheck = "https://github.com/" + strings.TrimPrefix(repository, "git@github.com:")
	}
	scheme, _, hasScheme := strings.Cut(urlToCheck, ":")
	if hasScheme && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) {
		u, err := url.Parse(urlToCheck)
		if err != nil {
			return false
		}
		// Path is percent-decoded, so this also catches encoded dot segments
		// and separators. A trailing slash on a repository URL is harmless.
		p := u.Path
		if len(p) > 1 && p[len(p)-2] != '/' {
			p = strings.TrimSuffix(p, "/")
		}
		if u.Host == "" || (p != "" && path.Clean(p) != p) {
			return false
		}
	}
	return MatchesAllowedPatterns(patterns, repository)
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
	decoded, _, _ := strings.Cut(source, "#")
	decoded, _, _ = strings.Cut(decoded, "?")
	for {
		next, err := url.PathUnescape(decoded)
		if err != nil {
			return false
		}
		if next == decoded {
			break
		}
		decoded = next
	}
	// The agent drops a final ".git" from a plugin's subdirectory, which
	// turns "trusted/...git" into "trusted/..".
	decoded = strings.TrimSuffix(decoded, ".git")
	segments := strings.FieldsFunc(decoded, func(r rune) bool { return r == '/' || r == '\\' })
	if slices.Contains(segments, "..") {
		return false
	}
	return MatchesAllowedPatterns(patterns, source)
}
