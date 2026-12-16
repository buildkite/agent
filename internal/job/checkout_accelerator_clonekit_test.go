package job

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/shell"
)

// cloneKitSeedFilesForTest packs canonical's history like a CloneKit export.
// Without the build branch, the seed holds only main, which the build commit
// is one commit ahead of.
func cloneKitSeedFilesForTest(t *testing.T, canonicalURL string, withBuildBranch bool) (string, map[string][]byte, map[string]string) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "seed.git")
	runGitForMirrorTest(t, "", "clone", "--mirror", canonicalURL, repo)
	if !withBuildBranch {
		runGitForMirrorTest(t, "", "--git-dir", repo, "update-ref", "-d", "refs/heads/feature-branch")
	}
	runGitForMirrorTest(t, "", "--git-dir", repo, "-c", "pack.writeReverseIndex=true", "repack", "-ad")
	tip := "main"
	if withBuildBranch {
		tip = "feature-branch"
	}
	data, paths := make(map[string][]byte), make(map[string]string)
	entries, err := os.ReadDir(filepath.Join(repo, "objects", "pack"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := strings.TrimPrefix(filepath.Ext(entry.Name()), ".")
		if name != "pack" && name != "idx" && name != "rev" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(repo, "objects", "pack", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		data[name], paths[name] = b, "objects/pack/"+entry.Name()
	}
	return gitOutputForMirrorTest(t, repo, "rev-parse", tip), data, paths
}

func TestPrepareCheckoutWorkdirGitAcceleratorCloneKit(t *testing.T) {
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
	fullTip, fullSeed, fullPaths := cloneKitSeedFilesForTest(t, canonical.RepoURL("canonical"), true)
	behindTip, behindSeed, behindPaths := cloneKitSeedFilesForTest(t, canonical.RepoURL("canonical"), false)

	const password = "s3cret-accelerator-token"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:"+password))
	tests := []struct {
		name        string
		behind      bool // serve a seed without the build commit
		manifest    int  // the manifest's status, or 0 for 200
		corrupt     bool // serve a pack that fails verification
		otherHost   bool // serve file URLs from another origin
		cloneFlags  []string
		wantSeed    cloneKitSeedOutcome
		wantSeeded  bool // the checkout was built from the seed, not cloned
		wantGitRPCs bool // the checkout fetched from the accelerator
	}{
		{name: "seed holds the commit", wantSeed: cloneKitSeedHit, wantSeeded: true},
		{name: "seed is behind", behind: true, wantSeed: cloneKitSeedBehind, wantSeeded: true, wantGitRPCs: true},
		{name: "no seed", manifest: http.StatusNotFound, wantSeed: cloneKitSeedMiss, wantGitRPCs: true},
		{name: "corrupt seed", corrupt: true, wantSeed: cloneKitSeedError, wantGitRPCs: true},
		{name: "seed on another host", otherHost: true, wantSeed: cloneKitSeedError, wantGitRPCs: true},
		{name: "custom clone flags", cloneFlags: []string{"-v", "--no-tags"}, wantSeed: cloneKitSeedSkipped, wantGitRPCs: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tip, seed, paths := fullTip, fullSeed, fullPaths
			if tc.behind {
				tip, seed, paths = behindTip, behindSeed, behindPaths
			}

			var mu sync.Mutex
			var manifestAuth, fileAuth []string
			gitRPCs, otherRequests := 0, 0
			// Another origin, which the accelerator's CA also trusts.
			other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				otherRequests++
			}))
			t.Cleanup(other.Close)
			var accelerator *httptest.Server
			accelerator = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/clone-kit"):
					manifestAuth = append(manifestAuth, r.Header.Get("Authorization"))
					if tc.manifest != 0 {
						http.Error(w, http.StatusText(tc.manifest), tc.manifest)
						return
					}
					m := validCloneKitManifest()
					m.TipCommit, m.PackChunks, m.Files = tip, nil, nil
					host := accelerator.URL
					if tc.otherHost {
						host = other.URL
					}
					for _, name := range []string{"pack", "idx", "rev"} {
						m.Files = append(m.Files, cloneKitFile{
							Name: name, Path: paths[name], Size: int64(len(seed[name])),
							SHA256: cloneKitTestDigest(string(seed[name])), URL: host + "/files/" + name + "?token=file-token",
						})
					}
					_ = json.NewEncoder(w).Encode(m)
				case strings.HasPrefix(r.URL.Path, "/files/"):
					fileAuth = append(fileAuth, r.Header.Get("Authorization"))
					b := []byte(string(seed[strings.TrimPrefix(r.URL.Path, "/files/")]))
					if tc.corrupt && strings.HasSuffix(r.URL.Path, "/pack") {
						b[len(b)/2] ^= 1
					}
					_, _ = w.Write(b)
				default:
					gitRPCs++
					proxy.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(accelerator.Close)

			w, plan := newFreshCloneRemoteMirrorWorkdir(t, canonical.RepoURL("canonical"), accelerator.URL+"/mirror.git", commit)
			plan.remoteMirror.accelerator = &gitAccelerator{canonicalURL: "https://github.com/org/repo.git"}
			plan.seed = true

			// Git and the seed's HTTP requests both trust the accelerator's
			// private CA through Git's config, and the job's helper answers
			// for the canonical repository.
			dir := t.TempDir()
			caFile := filepath.Join(dir, "ca.pem")
			if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: accelerator.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			helperLog := filepath.Join(dir, "helper.log")
			config := "[credential]\n\thelper = \"!f() { cat >> '" + filepath.ToSlash(helperLog) + "'; echo username=user; echo password=" + password + "; }; f\"\n" +
				"[http \"" + accelerator.URL + "/\"]\n\tsslCAInfo = " + filepath.ToSlash(caFile) + "\n"
			globalConfig := filepath.Join(dir, "gitconfig")
			if err := os.WriteFile(globalConfig, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			w.shell.Env.Set("GIT_CONFIG_GLOBAL", globalConfig)
			w.shell.Env.Set("GIT_CONFIG_NOSYSTEM", "1")

			flags := tc.cloneFlags
			if flags == nil {
				flags = []string{"-v"}
			}
			speculative := &speculativeAttempt{plan: plan}
			if err := w.prepare(t.Context(), speculative, sparseCheckout{}, "", flags, false); err != nil {
				t.Fatalf("prepare() error = %v", err)
			}

			got := speculative.result
			if got.seed != tc.wantSeed || got.outcome != remoteMirrorOutcomeHit {
				t.Errorf("result seed = %q, outcome = %v, want %q, hit", got.seed, got.outcome, tc.wantSeed)
			}
			checkout := w.shell.Getwd()
			if !hasGitCommit(t.Context(), w.shell, ".git", commit) {
				t.Error("checkout is missing the build commit")
			}
			assertGitConfigForRemoteMirrorTest(t, checkout, "remote.origin.url", w.repository)
			if _, err := os.Stat(cloneKitSeedStagingDir(w.checkoutPath)); !os.IsNotExist(err) {
				t.Errorf("seed staging remains: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if (gitRPCs > 0) != tc.wantGitRPCs {
				t.Errorf("Git requests to the accelerator = %d, want any: %t", gitRPCs, tc.wantGitRPCs)
			}
			if tc.wantSeed == cloneKitSeedSkipped {
				if len(manifestAuth) != 0 {
					t.Error("a skipped seed fetched the manifest")
				}
			} else {
				for _, auth := range manifestAuth {
					if auth != wantAuth {
						t.Errorf("manifest Authorization = %q, want %q", auth, wantAuth)
					}
				}
			}
			for _, auth := range fileAuth {
				if auth != "" {
					t.Error("seed file request carried the repository credential")
				}
			}
			if otherRequests != 0 {
				t.Error("downloaded seed files from another origin")
			}
			if tc.wantSeed != cloneKitSeedSkipped {
				// The seed and the accelerator fetch share one lookup.
				asked, err := os.ReadFile(helperLog)
				if err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(string(asked), "protocol=https"); n != 1 {
					t.Errorf("credential helper was asked %d times, want once", n)
				}
			}

			if !tc.wantSeeded {
				return
			}
			// A seeded checkout keeps only the seed ref, which later fetches
			// need, and a normal fetch refspec.
			if refs := gitOutputForRemoteCheckoutTest(t, checkout, "for-each-ref", "--format=%(refname) %(objectname)"); refs != acceleratorCloneKitSeedRef+" "+tip {
				t.Errorf("refs = %q, want only %s at %s", refs, acceleratorCloneKitSeedRef, tip)
			}
			assertGitConfigForRemoteMirrorTest(t, checkout, "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
			if _, err := os.Stat(filepath.Join(checkout, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
				t.Error("seeded checkout borrows objects through alternates")
			}
			gitOutputForRemoteCheckoutTest(t, checkout, "fsck", "--connectivity-only", "--no-dangling", commit)
		})
	}
}

func TestResolveSpeculativePlanGitAcceleratorCloneKit(t *testing.T) {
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
	source := remoteMirrorSource{
		url:         "https://cache.example.com/github.com/org/repo.git",
		accelerator: &gitAccelerator{canonicalURL: e.Repository},
	}
	ctx, _ := experiments.Enable(t.Context(), experiments.GitAcceleratorCloneKit)

	if plan := attempt.resolveSpeculativePlan(t.Context(), 0, source); plan.seed {
		t.Error("seed allowed without the experiment")
	}
	if plan := attempt.resolveSpeculativePlan(ctx, 0, remoteMirrorSource{url: source.url}); plan.seed {
		t.Error("seed allowed for a backend remote mirror")
	}
	if plan := attempt.resolveSpeculativePlan(ctx, 0, source); !plan.seed {
		t.Error("seed not allowed for the accelerator")
	}
}

func TestAcceleratorProxy(t *testing.T) {
	t.Parallel()

	const mirrorURL = "https://cache.example.com/github.com/org/repo.git"
	tests := []struct {
		name   string
		config string
		env    map[string]string
		want   string // the proxy URL, or "" for none
	}{
		{name: "no proxy"},
		{name: "environment", env: map[string]string{"HTTPS_PROXY": "http://env-proxy:3128"}, want: "http://env-proxy:3128"},
		{
			name:   "Git config overrides the environment",
			config: "[http]\n\tproxy = config-proxy:8080\n",
			env:    map[string]string{"https_proxy": "http://env-proxy:3128"},
			want:   "http://config-proxy:8080",
		},
		{
			name:   "URL-specific Git config",
			config: "[http \"https://cache.example.com/\"]\n\tproxy = http://cache-proxy:8080\n[http]\n\tproxy = http://other-proxy:8080\n",
			want:   "http://cache-proxy:8080",
		},
		{
			name:   "empty Git config turns the proxy off",
			config: "[http]\n\tproxy = \n",
			env:    map[string]string{"HTTPS_PROXY": "http://env-proxy:3128"},
		},
		{
			name: "no_proxy",
			env:  map[string]string{"HTTPS_PROXY": "http://env-proxy:3128", "NO_PROXY": ".example.com"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sh := shell.NewTestShell(t)
			for _, name := range []string{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY"} {
				sh.Env.Remove(name)
			}
			for k, v := range tc.env {
				sh.Env.Set(k, v)
			}
			globalConfig := filepath.Join(t.TempDir(), "gitconfig")
			if err := os.WriteFile(globalConfig, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			sh.Env.Set("GIT_CONFIG_GLOBAL", globalConfig)
			sh.Env.Set("GIT_CONFIG_NOSYSTEM", "1")

			got := ""
			if proxy := acceleratorProxy(t.Context(), sh, mirrorURL); proxy != nil {
				req, err := http.NewRequest(http.MethodGet, mirrorURL+"/clone-kit", nil)
				if err != nil {
					t.Fatal(err)
				}
				u, err := proxy(req)
				if err != nil {
					t.Fatal(err)
				}
				if u != nil {
					got = u.String()
				}
			}
			if got != tc.want {
				t.Errorf("proxy = %q, want %q", got, tc.want)
			}
		})
	}
}
