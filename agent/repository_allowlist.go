package agent

import (
	"errors"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Git can resolve a matching prefix outside the allowed directory. Check the
// path first, but match the original repository against the operator's patterns.
func validateRepository(patterns []*regexp.Regexp, repository string) error {
	if len(patterns) > 0 && !validRepositoryPath(repository) {
		return errors.New("invalid repository path")
	}

	return validateJobValue(patterns, repository)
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
	// The agent and Git's transports can each decode the path.
	for {
		next, err := url.PathUnescape(p)
		if err != nil {
			return false
		}

		if next == p {
			return !containsPathTraversal(p)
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
