package job

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/net/http/httpproxy"
)

// acceleratorCloneKitSeedRef keeps the seed's tip in a seeded checkout. Git
// fetches tell the server what they already have only through refs, so
// without it every later fetch would download the seed's history again.
const acceleratorCloneKitSeedRef = "refs/buildkite-agent/clonekit/seed"

// acceleratorCloneKitTimeout limits downloading and verifying the seed. It
// is longer than origin CloneKit's limit because the seed replaces a whole
// clone (about a minute for nodejs/node), and a timeout wastes all of it.
var acceleratorCloneKitTimeout = 2 * time.Minute

// cloneKitSeedOutcome is how a fresh clone used the accelerator's CloneKit
// seed.
type cloneKitSeedOutcome string

const (
	// cloneKitSeedHit means the seed held the build commit, so no Git fetch
	// ran.
	cloneKitSeedHit cloneKitSeedOutcome = "hit"
	// cloneKitSeedBehind means the seed lacked the build commit, so only that
	// commit was fetched from the accelerator.
	cloneKitSeedBehind cloneKitSeedOutcome = "behind"
	// cloneKitSeedMiss means the accelerator has no seed for the repository.
	cloneKitSeedMiss    cloneKitSeedOutcome = "miss"
	cloneKitSeedError   cloneKitSeedOutcome = "error"
	cloneKitSeedTimeout cloneKitSeedOutcome = "timeout"
	// cloneKitSeedSkipped means the plan allowed a seed but the checkout
	// didn't use one.
	cloneKitSeedSkipped cloneKitSeedOutcome = "skipped"
)

// cloneKitSeedStagingDir is where the seed for checkoutPath is built: beside
// the checkout, so its packs move in by rename, and at a fixed path, so a
// seed left by a killed job is removed by the next one.
func cloneKitSeedStagingDir(checkoutPath string) string {
	checkoutPath = filepath.Clean(checkoutPath)
	sum := sha256.Sum256([]byte(checkoutPath))
	return filepath.Join(filepath.Dir(checkoutPath), ".buildkite-clonekit-"+hex.EncodeToString(sum[:8]))
}

// seedFromAccelerator prepares an empty fresh checkout from the accelerator's
// CloneKit seed instead of cloning, then fetches the build commit from the
// accelerator only if the seed lacks it. The checkout gets canonical origin
// but no branches or tags. It reports whether it prepared the checkout; if
// not, the caller clones from the accelerator as usual. On an accelerator
// miss the checkout is kept, and the job's fetch gets the commit from
// canonical.
func (w checkoutWorkdir) seedFromAccelerator(
	ctx context.Context,
	speculative *speculativeAttempt,
	sparse sparseCheckout,
	mirrorDir string,
	gitCloneFlags []string,
) (bool, error) {
	if !speculative.plan.seed {
		return false, nil
	}
	result := &speculative.result
	// Seeding runs no git clone, so it can't honour clone flags other than
	// output, and a seed holds every blob, which a sparse checkout's filter
	// would otherwise skip. An on-host mirror would be bypassed, and git
	// clone refuses a directory that isn't empty.
	entries, err := os.ReadDir(w.shell.Getwd())
	if sparse.active() || mirrorDir != "" || err != nil || len(entries) != 0 ||
		(len(gitCloneFlags) != 0 && !slices.Equal(gitCloneFlags, []string{"-v"})) {
		result.seed = cloneKitSeedSkipped
		return false, nil
	}

	started := time.Now()
	target := speculative.plan.remoteMirror
	staging := cloneKitSeedStagingDir(w.checkoutPath)
	removeStaging := func() {
		if err := os.RemoveAll(staging); err != nil {
			w.shell.Warningf("Could not remove Git accelerator CloneKit staging %q: %v", staging, err)
		}
	}
	removeStaging()
	defer removeStaging()

	tip, outcome, err := acceleratorCloneKitSeed(ctx, w.shell, w.tracingBackend, target, result, staging)
	result.seed = outcome
	if err != nil {
		return false, err
	}
	if tip == "" {
		return false, nil
	}

	if err := w.installCloneKitSeed(ctx, staging, tip); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, errors.Join(ctxErr, w.directory.remove(w.shell, w.checkoutPath))
		}
		result.seed = cloneKitSeedError
		w.shell.Warningf("Could not install the Git accelerator CloneKit seed; cloning instead: %v", err)
		if err := w.directory.remove(w.shell, w.checkoutPath); err != nil {
			return false, err
		}
		return false, w.directory.create(w.shell, w.checkoutPath)
	}

	if hasGitCommit(ctx, w.shell, ".git", w.commit) {
		result.seed = cloneKitSeedHit
		result.outcome = remoteMirrorOutcomeHit
	} else {
		result.seed = cloneKitSeedBehind
		w.shell.Commentf("Fetch commit from Git accelerator")
		if _, err := fetchCommitFromRemoteMirror(ctx, w.shell, w.commit, target, result, ".git", nil, w.commit); err != nil {
			return false, errors.Join(err, w.directory.remove(w.shell, w.checkoutPath))
		}
	}
	result.duration = time.Since(started)
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, w.directory.remove(w.shell, w.checkoutPath))
	}
	return true, nil
}

// installCloneKitSeed turns the empty checkout into a repository holding the
// seed's packs, a ref to the seed's tip, and canonical origin. It keeps the
// accelerator's pack indexes rather than rebuilding them with index-pack,
// which would hash every object but erase most of the time the seed saves, so
// the checkout trusts the accelerator for object contents (see EXPERIMENTS.md).
func (w checkoutWorkdir) installCloneKitSeed(ctx context.Context, staging, tip string) error {
	if err := cloneKitGit(ctx, w.shell, "init", "--object-format=sha1"); err != nil {
		return err
	}
	from := filepath.Join(staging, "objects", "pack")
	to := filepath.Join(w.shell.Getwd(), ".git", "objects", "pack")
	files, err := os.ReadDir(from)
	if err != nil {
		return errors.New("reading seed packs failed")
	}
	for _, file := range files {
		if err := os.Rename(filepath.Join(from, file.Name()), filepath.Join(to, file.Name())); err != nil {
			return errors.New("moving seed packs failed")
		}
	}
	if err := cloneKitGit(ctx, w.shell, "update-ref", acceleratorCloneKitSeedRef, tip); err != nil {
		return err
	}
	return cloneKitGit(ctx, w.shell, "remote", "add", "origin", w.repository)
}

// acceleratorCloneKitSeed builds a verified seed of the accelerator's
// CloneKit snapshot of target's repository in staging, and returns its tip
// commit, or no tip and why. It doesn't depend on where the seed is used. It
// returns an error only when ctx is cancelled. The caller owns staging.
func acceleratorCloneKitSeed(
	parent context.Context,
	sh *shell.Shell,
	tracingBackend string,
	target remoteMirrorTarget,
	result *remoteMirrorResult,
	staging string,
) (string, cloneKitSeedOutcome, error) {
	span, ctx := tracetools.StartSpanFromContext(parent, "git-accelerator-clonekit", tracingBackend)
	ctx, cancel := context.WithTimeout(ctx, acceleratorCloneKitTimeout)
	defer cancel()
	started := time.Now()
	stage, outcome := "credentials", cloneKitSeedError
	built := false
	defer func() {
		// Whether a built seed held the commit is reported with the remote
		// mirror's outcome, so only a seed that wasn't built is logged here.
		spanOutcome := string(outcome)
		if built {
			spanOutcome = "built"
		} else {
			sh.Commentf("Git accelerator CloneKit: %s (%s); cloning instead", outcome, stage)
		}
		span.SetAttributes(
			attribute.String("outcome", spanOutcome),
			attribute.String("stage", stage),
			attribute.Float64("duration_seconds", time.Since(started).Seconds()),
		)
		tracetools.FinishWithError(span, nil)
	}()

	header, credentials := target.accelerator.authorization(ctx, sh)
	result.credentials = credentials

	tip, err := func() (string, error) {
		stage = "client"
		client, err := acceleratorHTTPClient(ctx, sh, target.url)
		if err != nil {
			return "", err
		}
		defer client.CloseIdleConnections()
		stage = "manifest"
		t := time.Now()
		m, err := fetchCloneKitManifest(ctx, client, target.url+"/clone-kit", func(req *http.Request) {
			if value, ok := strings.CutPrefix(header, "Authorization: "); ok {
				req.Header.Set("Authorization", value)
			}
		})
		span.SetAttributes(attribute.Float64("manifest_seconds", time.Since(t).Seconds()))
		if err != nil {
			return "", err
		}
		// File URLs carry their own token, and only the accelerator's host
		// is trusted to serve them.
		for _, file := range m.Files {
			if !sameHTTPSOrigin(file.URL, target.url) {
				return "", errors.New("seed file not on the accelerator")
			}
		}
		stage, err = prepareCloneKitSeed(ctx, sh, client, m, staging)
		return m.TipCommit, err
	}()

	switch {
	case parent.Err() != nil:
		return "", outcome, parent.Err()
	case ctx.Err() != nil:
		outcome = cloneKitSeedTimeout
	case errors.Is(err, errCloneKitMiss):
		outcome = cloneKitSeedMiss
	case err == nil:
		// The checkout decides hit or behind once it has the seed.
		built, outcome = true, cloneKitSeedHit
		return tip, outcome, nil
	}
	return "", outcome, nil
}

// sameHTTPSOrigin reports whether two HTTPS URLs have the same host and port.
func sameHTTPSOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Scheme != "https" || ub.Scheme != "https" {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return "443"
	}
	return strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}

// acceleratorHTTPClient returns a client for the accelerator at mirrorURL
// that trusts the CA file and uses the proxy Git would use for it, and
// doesn't follow redirects. Turning off TLS verification isn't honoured.
func acceleratorHTTPClient(ctx context.Context, sh *shell.Shell, mirrorURL string) (*http.Client, error) {
	transport := &http.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}

	// As in Git, the environment variable overrides the config.
	caFile, _ := sh.Env.Get("GIT_SSL_CAINFO")
	if caFile == "" {
		caFile, _ = gitConfigForURL(ctx, sh, mirrorURL, "--type=path", "--get-urlmatch", "http.sslcainfo")
	}
	if caFile != "" {
		if !filepath.IsAbs(caFile) {
			caFile = filepath.Join(sh.Getwd(), caFile)
		}
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("reading Git's CA file failed")
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("git's CA file has no certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	transport.Proxy = acceleratorProxy(ctx, sh, mirrorURL)

	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// acceleratorProxy chooses a proxy as Git does: http.proxy for the URL, else
// the job's proxy environment variables, with no_proxy applied to both. An
// empty http.proxy turns the proxy off.
func acceleratorProxy(ctx context.Context, sh *shell.Shell, mirrorURL string) func(*http.Request) (*url.URL, error) {
	getenv := func(names ...string) string {
		for _, name := range names {
			if value, _ := sh.Env.Get(name); value != "" {
				return value
			}
		}
		return ""
	}
	proxy, configured := gitConfigForURL(ctx, sh, mirrorURL, "--get-urlmatch", "http.proxy")
	if configured && proxy == "" {
		return nil
	}
	if !configured {
		proxy = getenv("https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY")
	}
	proxyForURL := (&httpproxy.Config{
		HTTPSProxy: proxy,
		NoProxy:    getenv("no_proxy", "NO_PROXY"),
	}).ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		return proxyForURL(req.URL)
	}
}

// gitConfigForURL reads one Git config value that applies to rawURL, and
// reports whether it is set.
func gitConfigForURL(ctx context.Context, sh *shell.Shell, rawURL string, args ...string) (string, bool) {
	args = append(append([]string{"config"}, args...), rawURL)
	out, err := sh.Command("git", args...).RunAndCaptureStdout(ctx, shell.AlwaysHidePrompt(), shell.ShowStderr(false))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}
