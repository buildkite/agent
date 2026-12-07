package job

import (
	"context"
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/shell"
)

var (
	// gitAcceleratorRepositoryPath matches git-accelerator's repository
	// grammar: unescaped segments ending in .git.
	gitAcceleratorRepositoryPath = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+\.git$`)
	gitAcceleratorHostLabel      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

	gitAcceleratorCredentialTimeout = 10 * time.Second
)

// gitAccelerator is the operator's Git accelerator, chosen as the job's
// remote mirror.
type gitAccelerator struct {
	// canonicalURL is the HTTPS form of the build repository. Git asks
	// credential helpers for it, and the accelerator fetches it upstream.
	canonicalURL string
	// redact registers secrets with the job log redactor.
	redact func(...string)

	// The first credential lookup's result, reused by every later request so
	// a checkout asks the job's credential helper once.
	lookedUp    bool
	header      string
	credentials remoteMirrorCredentials
}

// ValidateGitAcceleratorConfig requires an HTTPS origin without a path and at
// least one exact upstream hostname.
func ValidateGitAcceleratorConfig(rawURL string, hosts []string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" || strings.Contains(rawURL, "#") {
		return errors.New("--git-accelerator-url must be an HTTPS origin with an optional port")
	}
	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return errors.New("--git-accelerator-url has an invalid port")
		}
	}
	if len(hosts) == 0 {
		return errors.New("--git-accelerator-hosts is required with --git-accelerator-url")
	}
	for _, host := range hosts {
		if !validGitAcceleratorHost(host) {
			return errors.New("--git-accelerator-hosts requires exact DNS hostnames")
		}
	}
	return nil
}

func validGitAcceleratorHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !gitAcceleratorHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// gitAcceleratorSource chooses the Git accelerator as the job's remote mirror
// when it serves the build repository.
func (e *Executor) gitAcceleratorSource() remoteMirrorSource {
	mirrorURL, canonicalURL, skip := gitAcceleratorRepositoryURL(
		e.GitAcceleratorURL, e.GitAcceleratorHosts, e.Repository, e.useRepositoryProviderGitCredentials(),
	)
	if mirrorURL == "" {
		return remoteMirrorSource{skipReason: skip}
	}
	return remoteMirrorSource{
		url:         mirrorURL,
		accelerator: &gitAccelerator{canonicalURL: canonicalURL, redact: e.redactors.Add},
	}
}

// GitAcceleratorMapsRepository reports whether checkout would fetch
// repository through the Git accelerator. managedCredentials is whether the
// job uses Buildkite-managed Git credentials.
func GitAcceleratorMapsRepository(acceleratorURL string, hosts []string, repository string, managedCredentials bool) bool {
	mirrorURL, _, _ := gitAcceleratorRepositoryURL(acceleratorURL, hosts, repository, managedCredentials)
	return mirrorURL != ""
}

// gitAcceleratorRepositoryURL maps repository to its accelerator URL, such as
// https://github.com/org/repo.git to <accelerator>/github.com/org/repo.git.
// It returns no URL and no reason for repositories on hosts the accelerator
// doesn't serve, and accelerator-unsupported-url for listed hosts whose URL
// doesn't fit the accelerator's grammar. sshRewrite maps the git@github.com:
// form, which managed credentials rewrite to HTTPS.
func gitAcceleratorRepositoryURL(acceleratorURL string, hosts []string, repository string, sshRewrite bool) (mirrorURL, canonicalURL string, skip remoteMirrorSkipReason) {
	if rest, ok := strings.CutPrefix(repository, "git@github.com:"); ok && sshRewrite {
		repository = "https://github.com/" + rest
	}
	u, err := url.Parse(repository)
	if err != nil || u.Scheme != "https" || !slices.ContainsFunc(hosts, func(host string) bool {
		return strings.EqualFold(host, u.Hostname())
	}) {
		return "", "", remoteMirrorSkipNone
	}
	if u.Host != u.Hostname() || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.ContainsAny(repository, "%#") || !gitAcceleratorRepositoryPath.MatchString(u.Path) {
		return "", "", remoteMirrorSkipAcceleratorUnsupportedURL
	}
	for segment := range strings.SplitSeq(strings.TrimSuffix(u.Path, ".git")[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", "", remoteMirrorSkipAcceleratorUnsupportedURL
		}
	}
	mirrorURL = strings.TrimSuffix(acceleratorURL, "/") + "/" + strings.ToLower(u.Host) + u.Path
	return mirrorURL, "https://" + u.Host + u.Path, remoteMirrorSkipNone
}

// gitFlags returns the Git flags and extra environment for one command that
// contacts the accelerator at mirrorURL. The command doesn't use the job's
// credential helpers or extra headers, and fails rather than prompting, so a
// 401 falls back to canonical straight away. When Git has a credential for
// the canonical repository, the accelerator receives it in a header and
// forwards it upstream.
func (g *gitAccelerator) gitFlags(ctx context.Context, sh *shell.Shell, mirrorURL string, result *remoteMirrorResult) ([]string, *env.Environment) {
	flags := []string{
		"-c", "credential.helper=",
		"-c", "http.extraHeader=",
		// A URL-specific header outranks the generic reset above.
		"-c", "http." + mirrorURL + ".extraHeader=",
		"-c", "http.followRedirects=false",
		"-c", "protocol.version=2",
	}
	extraEnv := noPromptGitEnv()
	header, credentials := g.authorization(ctx, sh)
	result.credentials = credentials
	if header != "" {
		// Pass the header through the environment, never in argv.
		extraEnv.Set("BUILDKITE_GIT_ACCELERATOR_AUTHORIZATION", header)
		flags = append(flags, "--config-env=http."+mirrorURL+".extraHeader=BUILDKITE_GIT_ACCELERATOR_AUTHORIZATION")
	}
	return flags, extraEnv
}

// noPromptGitEnv stops Git from asking anyone for a credential. An empty
// GIT_ASKPASS also skips core.askPass and SSH_ASKPASS.
func noPromptGitEnv() *env.Environment {
	return env.FromSlice([]string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS="})
}

// authorization asks Git for the canonical repository's credential, as the
// job's own fetch would, and returns it as a Basic Authorization header.
// For jobs with managed credentials, the agent's credential helper answers.
// Only the first call asks: each answer from the agent's helper is a newly
// minted token.
func (g *gitAccelerator) authorization(ctx context.Context, sh *shell.Shell) (string, remoteMirrorCredentials) {
	if !g.lookedUp {
		g.header, g.credentials = g.lookUpAuthorization(ctx, sh)
		// A cancelled checkout ends without using the answer.
		g.lookedUp = ctx.Err() == nil
	}
	return g.header, g.credentials
}

func (g *gitAccelerator) lookUpAuthorization(ctx context.Context, sh *shell.Shell) (string, remoteMirrorCredentials) {
	u, err := url.Parse(g.canonicalURL)
	if err != nil {
		return "", remoteMirrorCredentialsNone
	}
	input := "protocol=https\nhost=" + u.Host + "\npath=" + strings.TrimPrefix(u.Path, "/") + "\n\n"
	fillCtx, cancel := context.WithTimeout(ctx, gitAcceleratorCredentialTimeout)
	defer cancel()
	output, err := sh.CloneWithStdin(strings.NewReader(input)).Command("git", "credential", "fill").RunAndCaptureStdout(
		fillCtx,
		shell.AlwaysHidePrompt(),
		shell.ShowStderr(false),
		shell.WithExtraEnv(noPromptGitEnv()),
	)
	if err != nil {
		if ctx.Err() == nil && errors.Is(fillCtx.Err(), context.DeadlineExceeded) {
			return "", remoteMirrorCredentialsTimeout
		}
		return "", remoteMirrorCredentialsNone
	}
	var username, password string
	for line := range strings.SplitSeq(output, "\n") {
		if v, ok := strings.CutPrefix(line, "username="); ok {
			username = v
		}
		if v, ok := strings.CutPrefix(line, "password="); ok {
			password = v
		}
	}
	// The agent's credential helper answers fail/fail when Buildkite
	// refuses. Basic authentication can't carry a colon in the username.
	if username == "" || password == "" || (username == "fail" && password == "fail") ||
		strings.Contains(username, ":") || strings.ContainsAny(username+password, "\r\x00") {
		return "", remoteMirrorCredentialsNone
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	if g.redact != nil {
		g.redact(password, encoded)
	}
	return "Authorization: Basic " + encoded, remoteMirrorCredentialsSent
}
