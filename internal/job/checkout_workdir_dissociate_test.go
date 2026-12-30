package job

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/internal/osutil"
)

func TestDissociateCheckoutWithMirrorCommitGraph(t *testing.T) {
	root := shortTempDir(t)
	canonical := filepath.Join(root, "canonical.git")
	subCanonical := filepath.Join(root, "sub.git")
	subSource := filepath.Join(root, "sub-src")
	source := filepath.Join(root, "src")

	// Clone from file:// URLs. Given a plain path, Git copies the repository
	// without fetching, and the clone passes even without the fix.
	fileURL := func(path string) string {
		return "file:///" + strings.TrimPrefix(filepath.ToSlash(path), "/")
	}

	runGitForMirrorTest(t, "", "init", "--bare", subCanonical)
	runGitForMirrorTest(t, "", "init", "--initial-branch=main", subSource)
	if err := os.WriteFile(filepath.Join(subSource, "sub.txt"), []byte("sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, subSource, "add", ".")
	runGitForMirrorTest(t, subSource, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "sub initial")
	runGitForMirrorTest(t, subSource, "remote", "add", "origin", subCanonical)
	runGitForMirrorTest(t, subSource, "push", "origin", "main")
	runGitForMirrorTest(t, subCanonical, "symbolic-ref", "HEAD", "refs/heads/main")

	runGitForMirrorTest(t, "", "init", "--bare", canonical)
	runGitForMirrorTest(t, "", "init", "--initial-branch=main", source)
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForMirrorTest(t, source, "-c", "protocol.file.allow=always", "submodule", "add", fileURL(subCanonical), "vendor/sub")
	runGitForMirrorTest(t, source, "add", ".")
	runGitForMirrorTest(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial with submodule")
	runGitForMirrorTest(t, source, "remote", "add", "origin", canonical)
	runGitForMirrorTest(t, source, "push", "origin", "main")
	runGitForMirrorTest(t, canonical, "symbolic-ref", "HEAD", "refs/heads/main")

	commit := gitOutputForRemoteCheckoutTest(t, source, "rev-parse", "HEAD")
	mirrorsDir := filepath.Join(root, "mirrors")

	runJob := func(name string) string {
		t.Helper()
		e := newOnHostMirrorExecutor(t, fileURL(canonical), commit)
		e.GitMirrorsPath = mirrorsDir
		e.Branch = "main"
		e.BuildPath = filepath.Join(root, "build-"+name)
		e.GitMirrorCheckoutMode = "dissociate"
		e.GitCleanFlags = "-ffxdq"
		e.GitSubmodules = true
		e.GitSubmoduleCloneConfig = []string{"protocol.file.allow=always"}
		e.shell.Env.Set("GIT_ALLOW_PROTOCOL", "file")

		checkout := filepath.Join(root, "checkout-"+name)
		e.shell.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH", checkout)
		if err := e.checkoutDir.create(e.shell, checkout); err != nil {
			t.Fatal(err)
		}
		if err := e.defaultCheckoutPhase(t.Context(), 0, remoteMirrorSource{}); err != nil {
			t.Fatalf("defaultCheckoutPhase(%s) error = %v", name, err)
		}
		return checkout
	}

	// Job 1 populates both the main and submodule mirrors.
	_ = runJob("1")

	// Simulate mirror gc / commit-graph generation on every mirror directory.
	entries, err := os.ReadDir(mirrorsDir)
	if err != nil {
		t.Fatal(err)
	}
	graphCount := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		mDir := filepath.Join(mirrorsDir, entry.Name())
		runGitForMirrorTest(t, "", "--git-dir", mDir, "gc")
		runGitForMirrorTest(t, "", "--git-dir", mDir, "commit-graph", "write", "--reachable")
		if osutil.FileExists(filepath.Join(mDir, "objects", "info", "commit-graph")) {
			graphCount++
		}
	}
	if graphCount < 2 {
		t.Fatalf("commit-graph files written = %d, want >= 2 (main + submodule mirrors)", graphCount)
	}

	// Job 2 performs a fresh dissociate clone from the mirrors that now have commit-graph files.
	checkout2 := runJob("2")

	if osutil.FileExists(filepath.Join(checkout2, ".git", "objects", "info", "alternates")) {
		t.Fatalf("expected checkout2 main repo to be dissociated (no alternates file)")
	}
	if got := gitConfigForRemoteMirrorTest(t, checkout2, "core.commitGraph"); got != "" {
		t.Fatalf("core.commitGraph persisted in checkout config = %q, want empty", got)
	}
	if !osutil.FileExists(filepath.Join(checkout2, "vendor", "sub", "sub.txt")) {
		t.Fatalf("expected submodule file vendor/sub/sub.txt to exist in checkout2")
	}
}
