package job

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/google/go-cmp/cmp"
)

func TestValidateGitAcceleratorConfig(t *testing.T) {
	t.Parallel()

	hosts := []string{"github.com"}
	tests := []struct {
		url     string
		hosts   []string
		wantErr bool
	}{
		{url: "https://cache.example.com", hosts: hosts},
		{url: "https://cache.example.com/", hosts: hosts},
		{url: "https://cache.example.com:8443", hosts: hosts},
		{url: "", hosts: hosts, wantErr: true},
		{url: "http://cache.example.com", hosts: hosts, wantErr: true},
		{url: "https://cache.example.com/prefix", hosts: hosts, wantErr: true},
		{url: "https://user@cache.example.com", hosts: hosts, wantErr: true},
		{url: "https://cache.example.com?x=1", hosts: hosts, wantErr: true},
		{url: "https://cache.example.com:0", hosts: hosts, wantErr: true},
		{url: "https://cache.example.com:", hosts: hosts, wantErr: true},
		{url: "https://cache.example.com", wantErr: true},
		{url: "https://cache.example.com", hosts: []string{"*.example.com"}, wantErr: true},
		{url: "https://cache.example.com", hosts: []string{"github.com:443"}, wantErr: true},
		{url: "https://cache.example.com", hosts: []string{"10.0.0.1"}, wantErr: true},
		{url: "https://cache.example.com", hosts: []string{"github.com", ""}, wantErr: true},
	}
	for _, tc := range tests {
		err := ValidateGitAcceleratorConfig(tc.url, tc.hosts)
		if gotErr := err != nil; gotErr != tc.wantErr {
			t.Errorf("ValidateGitAcceleratorConfig(%q, %q) = %v, want error %t", tc.url, tc.hosts, err, tc.wantErr)
		}
	}
}

func TestGitAcceleratorRepositoryURL(t *testing.T) {
	t.Parallel()

	const accelerator = "https://cache.example.com:8443/"
	hosts := []string{"GitHub.com", "git.example.com"}
	tests := []struct {
		repository    string
		sshRewrite    bool
		wantMirror    string
		wantCanonical string
		wantSkip      remoteMirrorSkipReason
	}{
		{
			repository:    "https://github.com/org/repo.git",
			wantMirror:    "https://cache.example.com:8443/github.com/org/repo.git",
			wantCanonical: "https://github.com/org/repo.git",
		},
		{
			// Hosts match without case and are lowercased; paths keep theirs.
			repository:    "https://GITHUB.com/Org/Repo.git",
			wantMirror:    "https://cache.example.com:8443/github.com/Org/Repo.git",
			wantCanonical: "https://GITHUB.com/Org/Repo.git",
		},
		{
			repository:    "https://git.example.com/group/sub/repo.git",
			wantMirror:    "https://cache.example.com:8443/git.example.com/group/sub/repo.git",
			wantCanonical: "https://git.example.com/group/sub/repo.git",
		},
		{
			// Managed credentials fetch this over HTTPS.
			repository:    "git@github.com:org/repo.git",
			sshRewrite:    true,
			wantMirror:    "https://cache.example.com:8443/github.com/org/repo.git",
			wantCanonical: "https://github.com/org/repo.git",
		},
		// Repositories the accelerator doesn't serve report no reason.
		{repository: "git@github.com:org/repo.git"},
		{repository: "git@git.example.com:org/repo.git", sshRewrite: true},
		{repository: "ssh://git@github.com/org/repo.git", sshRewrite: true},
		{repository: "https://gitlab.com/org/repo.git"},
		{repository: "https://github.com.evil.example/org/repo.git"},
		{repository: "http://github.com/org/repo.git"},
		// Listed hosts whose URL doesn't fit the accelerator's grammar.
		{repository: "https://github.com/org/repo", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com:443/org/repo.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://token@github.com/org/repo.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org/re%70o.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org/../repo.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org/./repo.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org//repo.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/.git", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org/repo.git?x=1", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
		{repository: "https://github.com/org/repo.git#main", wantSkip: remoteMirrorSkipAcceleratorUnsupportedURL},
	}
	for _, tc := range tests {
		mirror, canonical, skip := gitAcceleratorRepositoryURL(accelerator, hosts, tc.repository, tc.sshRewrite)
		if mirror != tc.wantMirror || canonical != tc.wantCanonical || skip != tc.wantSkip {
			t.Errorf("gitAcceleratorRepositoryURL(%q, sshRewrite=%t) = %q, %q, %q, want %q, %q, %q",
				tc.repository, tc.sshRewrite, mirror, canonical, skip, tc.wantMirror, tc.wantCanonical, tc.wantSkip)
		}
	}
}

func TestResolveSpeculativePlanGitAccelerator(t *testing.T) {
	t.Parallel()

	e := New(ExecutorConfig{
		Repository:  "https://github.com/org/repo.git",
		Commit:      "1111111111111111111111111111111111111111",
		Branch:      "main",
		PullRequest: "false",
	})
	e.canonicalRepository = e.Repository
	e.shell = shell.NewTestShell(t)
	attempt := mustNewGitCheckoutAttempt(t, e)

	plan := attempt.resolveSpeculativePlan(t.Context(), 0, remoteMirrorSource{skipReason: remoteMirrorSkipAcceleratorUnsupportedURL})
	if plan.skipReason != remoteMirrorSkipAcceleratorUnsupportedURL {
		t.Errorf("skipReason = %q, want the source's reason over no-url", plan.skipReason)
	}

	// Telemetry reports the accelerator even when no site is eligible.
	accelerator := &gitAccelerator{canonicalURL: e.Repository}
	plan = attempt.resolveSpeculativePlan(t.Context(), 1, remoteMirrorSource{url: "https://cache.example.com/github.com/org/repo.git", accelerator: accelerator})
	if plan.skipReason != remoteMirrorSkipNotFirstAttempt || plan.remoteMirror.accelerator != accelerator {
		t.Errorf("plan = %+v, want a not-first-attempt skip that keeps the accelerator", plan)
	}
}

func TestPrepareCheckoutWorkdirGitAccelerator(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	mirror := copyOnHostMirrorHTTPRepo(t, canonical.RepoURL("canonical"), "mirror")
	mirrorServer, err := url.Parse(mirror.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(mirrorServer)

	const password = "s3cret-accelerator-token"
	encoded := base64.StdEncoding.EncodeToString([]byte("user:" + password))
	tests := []struct {
		name            string
		status          int // the accelerator's reply, or 0 to serve the mirror
		anonymous       bool
		cloneFlags      []string
		wantOutcome     remoteMirrorOutcome
		wantSkipReason  remoteMirrorSkipReason
		wantCredentials remoteMirrorCredentials
		wantRefusal     remoteMirrorRefusal
		wantAuth        string // every request's Authorization header
	}{
		{
			name:            "credential sent",
			wantOutcome:     remoteMirrorOutcomeHit,
			wantCredentials: remoteMirrorCredentialsSent,
			wantAuth:        "Basic " + encoded,
		},
		{
			name:            "anonymous",
			anonymous:       true,
			wantOutcome:     remoteMirrorOutcomeHit,
			wantCredentials: remoteMirrorCredentialsNone,
		},
		{
			// Git must neither prompt nor ask the job's helpers after a 401.
			name:            "credential rejected",
			status:          http.StatusUnauthorized,
			wantOutcome:     remoteMirrorOutcomeError,
			wantCredentials: remoteMirrorCredentialsSent,
			wantRefusal:     remoteMirrorRefusalAuth,
			wantAuth:        "Basic " + encoded,
		},
		{
			name:            "origin forbidden",
			status:          http.StatusForbidden,
			wantOutcome:     remoteMirrorOutcomeError,
			wantCredentials: remoteMirrorCredentialsSent,
			wantRefusal:     remoteMirrorRefusalForbidden,
			wantAuth:        "Basic " + encoded,
		},
		{
			name:           "filtered clone",
			cloneFlags:     []string{"--filter=blob:none"},
			wantOutcome:    remoteMirrorOutcomeSkipped,
			wantSkipReason: remoteMirrorSkipAcceleratorFilter,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotAuth []string
			accelerator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotAuth = append(gotAuth, r.Header.Get("Authorization"))
				mu.Unlock()
				if tc.status != 0 {
					w.Header().Set("WWW-Authenticate", `Basic realm="accelerator"`)
					http.Error(w, http.StatusText(tc.status), tc.status)
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(accelerator.Close)

			w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), accelerator.URL+"/mirror.git", commit)
			var redacted []string
			plan.remoteMirror.accelerator = &gitAccelerator{
				canonicalURL: "https://github.com/org/repo.git",
				redact:       func(needles ...string) { redacted = append(redacted, needles...) },
			}
			// The job's own helper answers for any host and records the
			// requests it was asked.
			dir := t.TempDir()
			globalConfig := filepath.Join(dir, "gitconfig")
			helperLog := filepath.Join(dir, "helper.log")
			// Git reads backslashes in a quoted config value as escapes, and
			// Git's shell on Windows accepts forward slashes.
			config := "[credential]\n\thelper = \"!f() { cat >> '" + filepath.ToSlash(helperLog) + "'; echo username=user; echo password=" + password + "; }; f\"\n"
			if tc.anonymous {
				config = ""
			}
			if err := os.WriteFile(globalConfig, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			w.shell.Env.Set("GIT_CONFIG_GLOBAL", globalConfig)
			w.shell.Env.Set("GIT_CONFIG_NOSYSTEM", "1")

			speculative := &speculativeAttempt{plan: plan}
			if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", append([]string{"-v"}, tc.cloneFlags...), false); err != nil {
				t.Fatalf("prepare() error = %v", err)
			}
			want := remoteMirrorResult{
				outcome:     tc.wantOutcome,
				skipReason:  tc.wantSkipReason,
				credentials: tc.wantCredentials,
				refusal:     tc.wantRefusal,
			}
			got := speculative.result
			got.duration = 0
			if diff := cmp.Diff(want, got, cmp.AllowUnexported(remoteMirrorResult{})); diff != "" {
				t.Errorf("result (-want +got):\n%s", diff)
			}

			mu.Lock()
			defer mu.Unlock()
			if tc.wantOutcome == remoteMirrorOutcomeSkipped {
				if len(gotAuth) != 0 {
					t.Errorf("accelerator received %d requests, want none", len(gotAuth))
				}
			} else if len(gotAuth) == 0 {
				t.Error("accelerator received no requests")
			}
			for _, auth := range gotAuth {
				if auth != tc.wantAuth {
					t.Errorf("Authorization = %q, want %q", auth, tc.wantAuth)
				}
			}
			if tc.wantCredentials == remoteMirrorCredentialsSent {
				for _, needle := range []string{password, encoded} {
					if !slices.Contains(redacted, needle) {
						t.Errorf("redacted = %q, want it to include %q", redacted, needle)
					}
				}
			}
			if !tc.anonymous && tc.wantOutcome != remoteMirrorOutcomeSkipped {
				// Only the agent asks, and only for the canonical repository.
				// Without credential.useHttpPath, Git leaves out the path, as it
				// would for the job's own fetch.
				asked, err := os.ReadFile(helperLog)
				if err != nil {
					t.Fatal(err)
				}
				if want := "protocol=https\nhost=github.com\n"; string(asked) != want {
					t.Errorf("credential helper was asked %q, want only %q", asked, want)
				}
			}
			assertGitConfigForRemoteMirrorTest(t, w.shell.Getwd(), "remote.origin.url", w.repository)
			if !hasGitCommit(t.Context(), w.shell, ".git", commit) {
				t.Error("checkout is missing the build commit")
			}
		})
	}
}
