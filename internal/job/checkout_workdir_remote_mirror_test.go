package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/shellwords"
)

func TestPrepareCheckoutWorkdirBypassedMirrorDissociatesStaleAlternate(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	w, _ := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), "", commit)
	mirrorDir := filepath.Join(t.TempDir(), "mirror.git")
	cloneOnHostMirrorToPath(t, w.repository, mirrorDir)

	checkout := w.checkoutPath
	runGitForMirrorTest(t, "", "clone", "--reference", mirrorDir, "--", w.repository, checkout)
	alternates := filepath.Join(checkout, ".git", "objects", "info", "alternates")
	if !osutil.FileExists(alternates) {
		t.Fatal("reference checkout has no alternates file")
	}
	w.mirrorsEnabled = true
	w.mirrorMode = "reference"

	// A lock timeout bypasses the mirror: mirrorDir is empty while
	// GitMirrorsPath remains configured.
	plan := speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteOnHostMirror, url: "https://127.0.0.1:1/mirror.git"}}
	speculative := &speculativeAttempt{plan: plan, result: remoteMirrorResult{outcome: remoteMirrorOutcomeTimeout}}
	if err := w.prepare(
		t.Context(), speculative, sparseCheckout{}, "", nil, false,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}

	if osutil.FileExists(alternates) {
		t.Fatal("bypassed mirror remains reachable through a stale alternate")
	}
	if !hasGitCommit(t.Context(), w.shell, filepath.Join(checkout, ".git"), commit) {
		t.Fatal("dissociation lost objects the checkout depends on")
	}
}

func TestPrepareCheckoutWorkdirRemoteMirrorHitSkipsCanonicalFetch(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	canonical.Close()

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeHit {
		t.Errorf("outcome = %q, want hit", result.outcome)
	}
	assertGitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url", w.repository)
	fetchPreparedWorkdirSource(t, w, speculative)
}

func TestPrepareCheckoutWorkdirKeepsLaggingMirrorClone(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeMiss {
		t.Errorf("outcome = %q, want miss", result.outcome)
	}
	if _, err := os.Stat(filepath.Join(w.shell.Getwd(), ".git")); err != nil {
		t.Errorf("useful lagging mirror clone was discarded: %v", err)
	}
	fetchPreparedWorkdirSource(t, w, speculative)
	if !hasGitCommit(t.Context(), w.shell, ".git", commit) {
		t.Error("canonical delta fetch did not add requested commit")
	}
}

func TestPrepareCheckoutWorkdirReclonesLaggingShallowMirror(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	if err := canonical.SetDefaultBranch("canonical", "main"); err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.SetDefaultBranch("mirror", "main"); err != nil {
		t.Fatal(err)
	}

	source := filepath.Join(t.TempDir(), "source")
	runGitForMirrorTest(t, "", "clone", canonical.RepoURL("canonical"), source)
	if err := os.WriteFile(filepath.Join(source, "second.txt"), []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "add", "second.txt")
	runGitForMirrorTest(t, source, "commit", "-m", "Advance main")
	runGitForMirrorTest(t, source, "push", "origin", "main")
	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")

	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	if err := w.prepare(
		t.Context(),
		speculative,
		sparseCheckout{},
		"",
		[]string{"--dept=1"},
		false,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeMiss {
		t.Fatalf("outcome = %q, want lag miss", result.outcome)
	}
	fetchPreparedWorkdirSource(t, w, speculative)

	control := filepath.Join(t.TempDir(), "canonical-control")
	runGitForMirrorTest(t, "", "clone", "--depth=1", canonical.RepoURL("canonical"), control)
	gotShallow := readRemoteMirrorTestFile(t, filepath.Join(w.shell.Getwd(), ".git", "shallow"))
	wantShallow := readRemoteMirrorTestFile(t, filepath.Join(control, ".git", "shallow"))
	if gotShallow != wantShallow {
		t.Errorf("shallow boundary = %q, want canonical boundary %q", gotShallow, wantShallow)
	}
	gotCount := gitOutputForRemoteCheckoutTest(t, w.shell.Getwd(), "rev-list", "--count", commit)
	wantCount := gitOutputForRemoteCheckoutTest(t, control, "rev-list", "--count", commit)
	if gotCount != wantCount {
		t.Errorf("reachable commit count = %s, want canonical shallow count %s", gotCount, wantCount)
	}
}

func TestPrepareCheckoutWorkdirReclonesShallowReferenceFalseHit(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	if err := canonical.SetDefaultBranch("canonical", "main"); err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.SetDefaultBranch("mirror", "main"); err != nil {
		t.Fatal(err)
	}

	source := filepath.Join(t.TempDir(), "source")
	runGitForMirrorTest(t, "", "clone", canonical.RepoURL("canonical"), source)
	if err := os.WriteFile(filepath.Join(source, "second.txt"), []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "add", "second.txt")
	runGitForMirrorTest(t, source, "commit", "-m", "Advance main")
	runGitForMirrorTest(t, source, "push", "origin", "main")
	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")

	reference := filepath.Join(t.TempDir(), "reference.git")
	cloneOnHostMirrorToPath(t, canonical.RepoURL("canonical"), reference)
	flags := []string{"--depth=1", "--reference", reference}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", flags, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeMiss {
		t.Fatalf("outcome = %q, want ambiguous shallow reference treated as miss", result.outcome)
	}
	fetchPreparedWorkdirSource(t, w, speculative)

	control := filepath.Join(t.TempDir(), "canonical-control")
	runGitForMirrorTest(t, "", "clone", "--depth=1", "--reference", reference, canonical.RepoURL("canonical"), control)
	gotShallow := readRemoteMirrorTestFile(t, filepath.Join(w.shell.Getwd(), ".git", "shallow"))
	wantShallow := readRemoteMirrorTestFile(t, filepath.Join(control, ".git", "shallow"))
	if gotShallow != wantShallow {
		t.Errorf("shallow boundary = %q, want canonical boundary %q", gotShallow, wantShallow)
	}
}

func TestPrepareCheckoutWorkdirReclonesShallowAmbientAlternateFalseHit(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	if err := canonical.SetDefaultBranch("canonical", "main"); err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.SetDefaultBranch("mirror", "main"); err != nil {
		t.Fatal(err)
	}

	source := filepath.Join(t.TempDir(), "source")
	runGitForMirrorTest(t, "", "clone", canonical.RepoURL("canonical"), source)
	if err := os.WriteFile(filepath.Join(source, "second.txt"), []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "add", "second.txt")
	runGitForMirrorTest(t, source, "commit", "-m", "Advance main")
	runGitForMirrorTest(t, source, "push", "origin", "main")
	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")

	reference := filepath.Join(t.TempDir(), "reference.git")
	cloneOnHostMirrorToPath(t, canonical.RepoURL("canonical"), reference)
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	w.shell.Env.Set("GIT_ALTERNATE_OBJECT_DIRECTORIES", filepath.Join(reference, "objects"))
	if err := w.prepare(
		t.Context(),
		speculative,
		sparseCheckout{},
		"",
		[]string{"--depth=1"},
		false,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeMiss {
		t.Fatalf("outcome = %q, want ambient alternate shallow hit treated as miss", result.outcome)
	}
	fetchPreparedWorkdirSource(t, w, speculative)

	control := filepath.Join(t.TempDir(), "canonical-control")
	runGitForMirrorTest(t, "", "clone", "--depth=1", canonical.RepoURL("canonical"), control)
	gotShallow := readRemoteMirrorTestFile(t, filepath.Join(w.shell.Getwd(), ".git", "shallow"))
	wantShallow := readRemoteMirrorTestFile(t, filepath.Join(control, ".git", "shallow"))
	if gotShallow != wantShallow {
		t.Errorf("shallow boundary = %q, want canonical boundary %q", gotShallow, wantShallow)
	}
}

func TestPrepareCheckoutWorkdirRecursiveSubmodulesUseCanonical(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirrorURL := "https://mirror.example/repo.git"
	w, _ := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirrorURL, commit)
	e := New(ExecutorConfig{
		Repository:    w.repository,
		Commit:        commit,
		Branch:        "feature-branch",
		PullRequest:   "false",
		GitCloneFlags: "--recurse-submodules",
	})
	e.shell = w.shell
	speculative := newSpeculativeAttempt(mustNewGitCheckoutAttempt(t, e).resolveSpeculativePlan(t.Context(), 0, remoteMirrorSource{url: mirrorURL}))

	if err := w.prepare(
		t.Context(),
		speculative,
		sparseCheckout{},
		"",
		[]string{"--recurse-submodules"},
		false,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if speculative.result.outcome != remoteMirrorOutcomeSkipped || speculative.skipReason() != remoteMirrorSkipRecursiveSubmodules {
		t.Errorf("result = (%q, %q), want skipped recursive-submodules", speculative.result.outcome, speculative.skipReason())
	}
	assertGitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url", w.repository)
}

func TestPrepareCheckoutWorkdirHidesRemoteURLPromptInDebug(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	logs := &bytes.Buffer{}
	commandOutput := &process.Buffer{}
	debugShell, err := shell.New(
		shell.WithDebug(true),
		shell.WithEnv(w.shell.Env),
		shell.WithLogger(shell.NewWriterLogger(logs, false, nil)),
		shell.WithStdout(commandOutput),
		shell.WithWD(w.shell.Getwd()),
	)
	if err != nil {
		t.Fatal(err)
	}
	w.shell = debugShell

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", nil, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if strings.Contains(logs.String(), plan.remoteMirror.url) {
		t.Errorf("debug job log contains remote mirror URL prompt: %q", logs.String())
	}
}

func TestPrepareCheckoutWorkdirRemoteMirrorFailureFallsBack(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), "http://127.0.0.1:1/mirror.git", commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeError {
		t.Errorf("outcome = %q, want error", result.outcome)
	}
	assertGitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url", w.repository)
	if !hasGitCommit(t.Context(), w.shell, ".git", commit) {
		t.Error("canonical fallback clone does not contain requested commit")
	}
}

func TestPrepareCheckoutWorkdirRemoteMirrorTimeoutFallsBack(t *testing.T) {
	oldLowSpeedTime := remoteMirrorLowSpeedTime
	remoteMirrorLowSpeedTime = 1
	t.Cleanup(func() { remoteMirrorLowSpeedTime = oldLowSpeedTime })

	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	t.Cleanup(stalled.Close)
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), stalled.URL+"/mirror.git", commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeTimeout {
		t.Errorf("outcome = %q, want timeout", result.outcome)
	}
	assertGitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url", w.repository)
}

func TestPrepareCheckoutWorkdirAllowsDelayedFirstByteBelowStallGuard(t *testing.T) {
	oldLowSpeedTime := remoteMirrorLowSpeedTime
	remoteMirrorLowSpeedTime = 1
	t.Cleanup(func() { remoteMirrorLowSpeedTime = oldLowSpeedTime })

	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	target, err := url.Parse(mirror.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	delayed := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		time.Sleep(100 * time.Millisecond)
		proxy.ServeHTTP(rw, req)
	}))
	t.Cleanup(delayed.Close)
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), delayed.URL+"/mirror.git", commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeHit {
		t.Errorf("outcome = %q, want hit below low-speed time", result.outcome)
	}
}

func TestPrepareCheckoutWorkdirRemoteMirrorCancellationDoesNotFallback(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	requested := make(chan struct{})
	var requestedOnce sync.Once
	hung := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		requestedOnce.Do(func() { close(requested) })
		<-req.Context().Done()
	}))
	t.Cleanup(hung.Close)
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), hung.URL+"/mirror.git", commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-requested:
			cancel()
		case <-ctx.Done():
		}
	}()
	err = w.prepare(ctx, speculative, sparseCheckout{}, "", []string{"-v"}, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("prepareCheckoutWorkdir() error = %v, want context.Canceled", err)
	}
	if result.outcome != remoteMirrorOutcomeNotReached {
		t.Errorf("outcome = %q, want not reached", result.outcome)
	}
	if _, err := os.Stat(filepath.Join(w.shell.Getwd(), ".git")); !os.IsNotExist(err) {
		t.Error("cancelled mirror clone started canonical fallback")
	}
}

func TestPrepareCheckoutWorkdirPartialCloneUsesCanonicalAfterMirrorRemoval(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	if err := canonical.ConfigureRepository("canonical", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	if err := canonical.ConfigureRepository("canonical", "uploadpack.allowAnySHA1InWant", "true"); err != nil {
		t.Fatal(err)
	}
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.ConfigureRepository("mirror", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}

	if err := w.prepare(
		t.Context(),
		speculative,
		sparseCheckout{},
		"",
		[]string{"-v", "--filter=blob:none"},
		true,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	mirror.Close()
	runGitForMirrorTest(t, w.shell.Getwd(), "checkout", "--force", commit)
	if got := readRemoteMirrorTestFile(t, filepath.Join(w.shell.Getwd(), "newfile.txt")); got != "This is a new file." {
		t.Errorf("materialised file = %q, want canonical lazy fetch", got)
	}
}

func TestPrepareCheckoutWorkdirSparseCloneKeepsBloblessShape(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.ConfigureRepository("mirror", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	sparse := sparseCheckout{paths: []string{"src/"}, mode: SparseCheckoutModeCone}

	if err := w.prepare(t.Context(), speculative, sparse, "", []string{"-v"}, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeHit {
		t.Fatalf("outcome = %q, want hit", result.outcome)
	}

	control := filepath.Join(t.TempDir(), "canonical-sparse")
	runGitForMirrorTest(t, "", "clone", "--sparse", "--filter=blob:none", canonical.RepoURL("canonical"), control)
	for _, key := range []string{
		"core.sparseCheckout",
		"core.sparseCheckoutCone",
		"remote.origin.partialclonefilter",
	} {
		got := gitConfigForRemoteMirrorTest(t, w.shell.Getwd(), key)
		want := gitConfigForRemoteMirrorTest(t, control, key)
		if got != want {
			t.Errorf("%s = %q, want canonical sparse clone value %q", key, got, want)
		}
	}
}

func TestPrepareCheckoutWorkdirUnsupportedFilterSilentlyTransfersAllObjects(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result

	if err := w.prepare(
		t.Context(),
		speculative,
		sparseCheckout{},
		"",
		[]string{"--filter=blob:none"},
		true,
	); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeHit {
		t.Fatalf("outcome = %q, want hit despite unsupported filter", result.outcome)
	}
	missing := gitOutputForRemoteCheckoutTest(t, w.shell.Getwd(), "rev-list", "--objects", "--all", "--missing=print")
	for _, line := range strings.Split(missing, "\n") {
		if strings.HasPrefix(line, "?") {
			t.Fatalf("unsupported filter left a missing object %q; want silent full transfer", line)
		}
	}
}

func newFreshCloneRemoteMirrorWorkdir(
	t *testing.T,
	canonicalURL, mirrorURL, commit string,
) (checkoutWorkdir, speculativePlan) {
	t.Helper()
	w := checkoutWorkdir{
		shell:        shell.NewTestShell(t, shell.WithSignalGracePeriod(10*time.Millisecond)),
		directory:    new(checkoutDirectory),
		checkoutPath: t.TempDir(),
		repository:   canonicalURL,
		commit:       commit,
	}
	if err := w.directory.create(w.shell, w.checkoutPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.directory.closeRoot() })
	return w, speculativePlan{remoteMirror: remoteMirrorTarget{site: remoteMirrorSiteFreshClone, url: mirrorURL}}
}

func fetchPreparedWorkdirSource(t *testing.T, w checkoutWorkdir, speculative *speculativeAttempt) {
	t.Helper()
	e := New(ExecutorConfig{
		Repository:    w.repository,
		Commit:        w.commit,
		Branch:        "feature-branch",
		PullRequest:   "false",
		GitFetchFlags: "-v --prune",
	})
	e.shell = w.shell
	if err := mustNewGitCheckoutAttempt(t, e).fetchSource(t.Context(), false, speculative); err != nil {
		t.Fatalf("fetchSource() after worktree preparation: %v", err)
	}
}

func TestPrepareCheckoutWorkdirPreservesCloneConfig(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	if err := mirror.ConfigureRepository("mirror", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatal(err)
	}
	referenceMirror := filepath.Join(t.TempDir(), "reference.git")
	cloneOnHostMirrorToPath(t, canonical.RepoURL("canonical"), referenceMirror)

	tests := []struct {
		name         string
		flags        []string
		referenceDir string
		mirrorMode   string
	}{
		{name: "depth", flags: []string{"--depth=1"}},
		{name: "filter", flags: []string{"--filter=blob:none"}},
		{name: "single branch", flags: []string{"--single-branch"}},
		{name: "no tags", flags: []string{"--no-tags"}},
		{name: "reference", referenceDir: referenceMirror, mirrorMode: "reference"},
		{name: "dissociate", referenceDir: referenceMirror, mirrorMode: "dissociate"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
			speculative := &speculativeAttempt{plan: plan}
			result := &speculative.result
			w.mirrorMode = tc.mirrorMode
			if err := w.prepare(t.Context(), speculative, sparseCheckout{}, tc.referenceDir, tc.flags, hasPartialFilterFlags(tc.flags)); err != nil {
				t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
			}
			if result.outcome != remoteMirrorOutcomeHit && result.outcome != remoteMirrorOutcomeMiss {
				t.Fatalf("outcome = %q, want successful mirror clone (hit or lag miss)", result.outcome)
			}
			if got := gitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url"); got != canonical.RepoURL("canonical") {
				t.Errorf("origin = %q, want canonical", got)
			}

			control := filepath.Join(t.TempDir(), "canonical-control")
			cloneArgs := append([]string{"clone"}, tc.flags...)
			if tc.referenceDir != "" {
				cloneArgs = append(cloneArgs, "--reference", tc.referenceDir)
				if tc.mirrorMode == "dissociate" {
					cloneArgs = append(cloneArgs, "--dissociate")
				}
			}
			cloneArgs = append(cloneArgs, canonical.RepoURL("canonical"), control)
			runGitForMirrorTest(t, "", cloneArgs...)
			for _, key := range []string{
				"remote.origin.fetch",
				"remote.origin.tagOpt",
				"remote.origin.promisor",
				"remote.origin.partialclonefilter",
			} {
				got := gitConfigForRemoteMirrorTest(t, w.shell.Getwd(), key)
				want := gitConfigForRemoteMirrorTest(t, control, key)
				if got != want {
					t.Errorf("%s = %q, want canonical clone value %q", key, got, want)
				}
			}
			gotShallow := gitOutputForRemoteCheckoutTest(t, w.shell.Getwd(), "rev-parse", "--is-shallow-repository")
			wantShallow := gitOutputForRemoteCheckoutTest(t, control, "rev-parse", "--is-shallow-repository")
			if gotShallow != wantShallow {
				t.Errorf("shallow repository = %q, want canonical clone value %q", gotShallow, wantShallow)
			}
			gotAlternates := osutil.FileExists(filepath.Join(w.shell.Getwd(), ".git", "objects", "info", "alternates"))
			wantAlternates := osutil.FileExists(filepath.Join(control, ".git", "objects", "info", "alternates"))
			if gotAlternates != wantAlternates {
				t.Errorf("alternates present = %t, want canonical clone value %t", gotAlternates, wantAlternates)
			}
		})
	}
}

func TestPrepareCheckoutWorkdirRequiredSmudgeFailureFallsBackToCanonical(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test smudge shim is POSIX-only")
	}

	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	source := filepath.Join(t.TempDir(), "source")
	runGitForMirrorTest(t, "", "clone", canonical.RepoURL("canonical"), source)
	runGitForMirrorTest(t, source, "checkout", "-B", "main", "origin/main")
	if err := os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.bin filter=testfilter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "asset.bin"), []byte("pointer-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "add", ".gitattributes", "asset.bin")
	runGitForMirrorTest(t, source, "commit", "-m", "Add filtered asset")
	runGitForMirrorTest(t, source, "push", "origin", "HEAD:refs/heads/main")
	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")

	state := filepath.Join(t.TempDir(), "smudge-attempted")
	script := filepath.Join(t.TempDir(), "smudge")
	body := "#!/bin/sh\nif [ ! -e " + shellwords.Quote(state) + " ]; then : > " + shellwords.Quote(state) + "; exit 1; fi\ncat\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), mirror.RepoURL("mirror"), commit)
	speculative := &speculativeAttempt{plan: plan}
	result := &speculative.result
	flags := []string{
		"--branch=main",
		"--config", "filter.testfilter.smudge=" + script,
		"--config", "filter.testfilter.required=true",
	}

	if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", flags, false); err != nil {
		t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
	}
	if result.outcome != remoteMirrorOutcomeError {
		t.Errorf("outcome = %q, want mirror clone error", result.outcome)
	}
	if got := readRemoteMirrorTestFile(t, filepath.Join(w.shell.Getwd(), "asset.bin")); got != "pointer-content" {
		t.Errorf("asset content = %q, want canonical fallback to materialise it", got)
	}
}

func TestPrepareCheckoutWorkdirGitLFSBehavior(t *testing.T) {
	if err := exec.Command("git", "lfs", "version").Run(); err != nil {
		t.Skip("git-lfs is not installed")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "0")
	runGitForMirrorTest(t, "", "lfs", "install", "--skip-repo")
	t.Setenv("GIT_AUTHOR_NAME", "Buildkite Agent")
	t.Setenv("GIT_AUTHOR_EMAIL", "agent@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Buildkite Agent")
	t.Setenv("GIT_COMMITTER_EMAIL", "agent@example.com")

	canonical := filepath.Join(t.TempDir(), "canonical.git")
	runGitForMirrorTest(t, "", "init", "--bare", canonical)
	source := filepath.Join(t.TempDir(), "source")
	runGitForMirrorTest(t, "", "init", "--initial-branch=main", source)
	runGitForMirrorTest(t, source, "lfs", "install", "--local")
	runGitForMirrorTest(t, source, "lfs", "track", "*.bin")
	asset := bytes.Repeat([]byte("lfs-content-"), 10_000)
	if err := os.WriteFile(filepath.Join(source, "asset.bin"), asset, 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "add", ".gitattributes", "asset.bin")
	runGitForMirrorTest(t, source, "commit", "-m", "Add LFS asset")
	runGitForMirrorTest(t, source, "remote", "add", "origin", canonical)
	runGitForMirrorTest(t, source, "push", "origin", "main")
	runGitForMirrorTest(t, source, "lfs", "push", "origin", "--all")
	runGitForMirrorTest(t, "", "--git-dir", canonical, "symbolic-ref", "HEAD", "refs/heads/main")
	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")

	mirror := copyOnHostMirrorHTTPRepo(t, canonical, "mirror")
	if err := mirror.SetDefaultBranch("mirror", "main"); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(t.TempDir(), "canonical-control")
	runGitForMirrorTest(t, "", "clone", canonical, control)
	controlInfo, err := os.Stat(filepath.Join(control, "asset.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := controlInfo.Size(), int64(len(asset)); got != want {
		t.Fatalf("canonical control asset size = %d, want %d", got, want)
	}

	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical, mirror.RepoURL("mirror"), commit)
			speculative := &speculativeAttempt{plan: plan}
			result := &speculative.result
			w.shell.Env.Set("HOME", home)
			w.shell.Env.Set("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
			w.shell.Env.Set("GIT_CONFIG_COUNT", "3")
			w.shell.Env.Set("GIT_CONFIG_KEY_0", "filter.lfs.smudge")
			w.shell.Env.Set("GIT_CONFIG_VALUE_0", "git-lfs smudge -- %f")
			w.shell.Env.Set("GIT_CONFIG_KEY_1", "filter.lfs.process")
			w.shell.Env.Set("GIT_CONFIG_VALUE_1", "git-lfs filter-process")
			w.shell.Env.Set("GIT_CONFIG_KEY_2", "filter.lfs.required")
			w.shell.Env.Set("GIT_CONFIG_VALUE_2", "true")
			if enabled {
				// This is existing executor behavior, not a mirror-specific
				// workaround. The later LFS phase materialises from canonical.
				w.shell.Env.Set("GIT_LFS_SKIP_SMUDGE", "1")
			}

			if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", nil, false); err != nil {
				t.Fatalf("prepareCheckoutWorkdir() error = %v", err)
			}
			if enabled {
				if result.outcome != remoteMirrorOutcomeHit {
					t.Errorf("outcome = %q, want hit with existing skip-smudge behavior", result.outcome)
				}
				if err := gitLFSFetchCheckout(t.Context(), gitLFSFetchCheckoutArgs{Shell: w.shell}); err != nil {
					t.Fatalf("gitLFSFetchCheckout() error = %v", err)
				}
			} else if result.outcome != remoteMirrorOutcomeError {
				t.Errorf("outcome = %q, want loud mirror LFS error and canonical fallback", result.outcome)
			}

			info, err := os.Stat(filepath.Join(w.shell.Getwd(), "asset.bin"))
			if err != nil {
				t.Fatal(err)
			}
			wantSize := int64(len(asset))
			if got := info.Size(); got != wantSize {
				t.Errorf("asset size = %d, want %d (enabled=%t)", got, wantSize, enabled)
			}
		})
	}
}
