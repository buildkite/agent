// Package redact provides functions for determining values to redact.
package redact

import (
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/replacer"
)

// LengthMin is the shortest string length that will be considered a
// potential secret by the environment redactor. e.g. if the redactor is
// configured to filter out environment variables matching *_TOKEN, and
// API_TOKEN is set to "none", this minimum length will prevent the word "none"
// from being redacted from useful log output.
const LengthMin = 6

// Redacted ignores its input and returns "[REDACTED]".
func Redacted([]byte) []byte { return []byte("[REDACTED]") }

// tokenPrefixes are the prefixes of tokens issued by Buildkite. Keep in sync
// with app/models/token_prefixes.rb in the Buildkite codebase.
var tokenPrefixes = []string{
	"bkaa_",  // agent access token
	"bkjat_", // agent job acquisition token
	"bkaj_",  // agent job token
	"bkar_",  // agent registration token
	"bkawi_", // agent workload identity token
	"bkua_",  // API token
	"bkur_",  // OAuth refresh token
	"bktx_",  // token exchange
	"bkcqt_", // cluster queue token
	"bkct_",  // cluster token
	"bkpt_",  // packages temporary token; also deprecated portal token
	"bkrt_",  // packages registry token
	"bktr_",  // pipeline trigger token
	"bkat_",  // pipeline access token
	"bkpat_", // portal token
	"bkps_",  // portal secret
	"bkwi_",  // workload identity token
}

// tokenBody is the set of bytes that can appear in a Buildkite token after
// its prefix: the base64url alphabet, plus '.', which separates the parts of
// tokens that embed an organization ID or are JWTs.
const tokenBody = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_."

const (
	// TokenBodyLengthMin is the shortest token body (the part after the
	// prefix) that is redacted. The shortest tokens Buildkite issues have
	// bodies of 38 bytes or more; this is lower to also catch tokens that have
	// been truncated (e.g. by `ps` cutting off a long command line), while
	// leaving short placeholders like "bkjat_encoded-token" alone.
	TokenBodyLengthMin = 24

	// TokenBodyLengthMax is the longest token body that is redacted as one
	// match. It bounds how much output is held back while a possible token is
	// being matched. Job acquisition tokens are JWTs and the longest tokens
	// Buildkite issues, at several hundred bytes.
	TokenBodyLengthMax = 2048
)

// TokenPrefixes returns replacer prefixes that match anything that looks like
// a Buildkite-issued token: one of the known token prefixes followed by a
// body of base64url characters (plus '.') that is at least TokenBodyLengthMin
// long. Unlike needles, these match tokens whose values are not known in
// advance, such as the job acquisition token in the agent's command line.
func TokenPrefixes() []replacer.Prefix {
	prefixes := make([]replacer.Prefix, 0, len(tokenPrefixes))
	for _, p := range tokenPrefixes {
		prefixes = append(prefixes, replacer.Prefix{
			Prefix:  p,
			Body:    tokenBody,
			MinBody: TokenBodyLengthMin,
			MaxBody: TokenBodyLengthMax,
		})
	}
	return prefixes
}

// hasScheme matches URLs that begin with a "scheme://" prefix
var hasScheme = regexp.MustCompile(`^[^:]+://`)

// URLCredentials returns rawURL with all URL userinfo masked, since either
// the username or password may contain a token. URLs without userinfo are
// returned unchanged; an unparsable scheme-based URL returns a
// placeholder to avoid leaking a credential it may contain.
func URLCredentials(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		if hasScheme.MatchString(rawURL) {
			// Avoid returning the unparsed as it may contain an embedded
			// credential that we were unable to mask.
			return "(invalid URL)"
		}
		return rawURL
	}
	if u.User == nil {
		return rawURL
	}
	u.User = url.User("xxxxx")
	return u.String()
}

// URL returns rawURL with its userinfo and query masked, for logging a URL
// that may carry credentials, such as the signature in a presigned storage URL.
func URL(rawURL string) string {
	masked := URLCredentials(rawURL)
	u, err := url.Parse(masked)
	if err != nil || u.RawQuery == "" {
		return masked
	}
	u.RawQuery = string(Redacted(nil))
	return u.String()
}

// urlUserinfo matches a URL from its start to the "@" that follows the
// username and password, so only that part is replaced and the host and path
// stay readable.
//
// A password containing "/" makes a URL invalid, but Git still prints it as
// typed, such as "https://user:pa/ss@host". So after "user:", match anything
// up to the last "@" before a space. A URL with a port and a later "@", such as
// "https://example.com:8443/a@b", looks the same and is masked too.
var urlUserinfo = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*:)?//(?:[^\s/<>]*|[^\s/<>@:\[]*:[^\s<>]*)@`)

// URLCredentialsInText masks URL userinfo in diagnostic text, including tokens
// used as usernames. It does not detect secrets in paths, queries or plain text.
func URLCredentialsInText(text string) string {
	return urlUserinfo.ReplaceAllStringFunc(text, func(prefix string) string {
		masked := URLCredentials(prefix)
		if masked != prefix && masked != "(invalid URL)" {
			return masked
		}
		if u, err := url.Parse(prefix); err == nil && u.User != nil {
			return masked // already masked
		}
		// Malformed userinfo can parse as a host, path, query or fragment
		// instead. Mask it, but keep the scheme, so the rest of the URL is still
		// recognized, such as by URLQueriesInText.
		masked = prefix[:strings.Index(prefix, "//")+2] + "xxxxx@"
		if strings.Contains(prefix, "?") {
			// The "@" may have been in a query, as in
			// "https://example.com?email=u@example.net&token=SECRET", so the
			// rest may be query too. Keep a "?" so URLQueriesInText masks it.
			masked += "?"
		}
		return masked
	})
}

// urlQuery matches a URL's query: everything after "?" up to the next space or
// "#". Git prints quotes and brackets inside its own quotes as is, as in
// 'https://host/repo?note="x"&token=SECRET', so they don't end the query.
// Quotes, brackets and punctuation at the very end are left out, since they
// usually belong to the surrounding sentence. An escaped quote (\") from Go's
// quoting stays part of the query.
var urlQuery = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^\s?#]+)\?(?:[^\s#\\]|\\.)*(?:[^\s#"'<>.,;:!?)\]}\\]|\\.)`)

// URLQueriesInText replaces URL query strings in diagnostic text, which can
// carry credentials such as the signature in a presigned storage URL.
func URLQueriesInText(text string) string {
	redacted := string(Redacted(nil))
	return urlQuery.ReplaceAllStringFunc(text, func(match string) string {
		url, query, _ := strings.Cut(match, "?")
		// Skip a query that is already [REDACTED], so masking twice gives the
		// same result.
		if strings.HasPrefix(redacted, query) {
			return match
		}
		return url + "?" + redacted
	})
}

// StringWithTokens masks registered log secrets and Buildkite tokens in job metadata.
func StringWithTokens(input string, needles []string) string {
	var out strings.Builder
	redactor := replacer.New(&out, needles, Redacted)
	redactor.AddPrefixes(TokenPrefixes()...)
	_, _ = io.WriteString(redactor, input)
	_ = redactor.Flush() // strings.Builder cannot fail
	return out.String()
}

// String is a convenience wrapper for redacting small strings.
// This is fine to call repeatedly with many separate strings, but avoid using
// this to redact large streams - it requires buffering the whole input and
// output.
func String(input string, needles []string) string {
	var sb strings.Builder
	// strings.Builder.Write doesn't return an error, so neither should a
	// Replacer that writes to it. If there is a surprise error, that's panic
	// territory.
	repl := New(&sb, needles)
	if _, err := repl.Write([]byte(input)); err != nil {
		panic("Replacer failed to write to strings.Builder?")
	}
	if err := repl.Flush(); err != nil {
		panic("Replacer failed to flush to strings.Builder?")
	}
	return sb.String()
}

// NeedlesFromEnv matches the patterns against [os.Environ]. It returns values
// to redact and the names of env vars with "short" values.
func NeedlesFromEnv(patterns []string) (values, short []string, err error) {
	environ := env.FromSlice(os.Environ()).DumpPairs()
	toRedact, short, err := Vars(patterns, environ)
	if err != nil {
		return nil, nil, fmt.Errorf("finding env vars to redact: %w", err)
	}
	// Make the values unique.
	needles := make(map[string]struct{})
	for _, v := range toRedact {
		needles[v.Value] = struct{}{}
	}
	return slices.Collect(maps.Keys(needles)), short, nil
}

// New returns a replacer configured to write to dst, and redact all needles.
func New(dst io.Writer, needles []string) *replacer.Replacer {
	return replacer.New(dst, AppendGoEscaped(needles), Redacted)
}

// GoEscaped is like [strconv.Quote], but without the surrounding double quotes.
func GoEscaped(s string) string {
	q := strconv.Quote(s)
	return q[1 : len(q)-1]
}

// AppendGoEscaped appends the [GoEscaped] versions of needles, as needed, to
// catch values printed via %q.
func AppendGoEscaped(needles []string) []string {
	for _, n := range needles {
		if n2 := GoEscaped(n); n != n2 {
			needles = append(needles, n2)
		}
	}
	return needles
}

// MatchAny reports if the name matches any of the patterns.
func MatchAny(patterns []string, name string) (matched bool, err error) {
	// Track patterns that couldn't be parsed by path.Match, and report them
	// in a single error.
	var badPatterns []string
	defer func() {
		if len(badPatterns) > 0 {
			slices.Sort(badPatterns)
			err = fmt.Errorf("bad patterns: %q", badPatterns)
		}
	}()

	for _, pattern := range patterns {
		matched, err := path.Match(pattern, name)
		if err != nil {
			badPatterns = append(badPatterns, pattern)
			continue
		}

		if matched {
			return true, nil
		}
	}
	return false, nil
}

// Vars returns the variable names and values to be redacted, given a
// redaction config string and an environment map. It also returned variables
// whose names match the redacted-vars config, but whose values were too short.
func Vars(patterns []string, environment []env.Pair) (matched []env.Pair, short []string, err error) {
	for _, pair := range environment {
		// Does the name match any of the patterns?
		m, err := MatchAny(patterns, pair.Name)
		if err != nil {
			return nil, nil, err
		}
		if !m {
			continue
		}

		// The name matched, now test the length of the value.
		if len(pair.Value) < LengthMin {
			if len(pair.Value) > 0 {
				short = append(short, pair.Name)
			}
			continue
		}

		matched = append(matched, pair)
	}

	return matched, short, nil
}
