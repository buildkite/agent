package cache

import (
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"golang.org/x/sys/unix"
)

// Run in a subprocess with private user/mount namespaces: no mounts escape the
// test, and the Go test process never changes its own thread's mount namespace.
func TestCacheBindMounts(t *testing.T) {
	if os.Getenv("BUILDKITE_TEST_CACHE_MOUNT_NAMESPACE") != "1" {
		if out, err := exec.Command("unshare", "-Urnm", "true").CombinedOutput(); err != nil {
			t.Skipf("requires unshare and user/mount namespaces: %v: %s", err, out)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("unshare", "-Urnm", exe, "-test.run=^TestCacheBindMounts$", "-test.v")
		cmd.Env = append(os.Environ(), "BUILDKITE_TEST_CACHE_MOUNT_NAMESPACE=1")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatalf("bind-mount subprocess: %v", err)
		}
		return
	}

	base := t.TempDir()
	source := filepath.Join(base, "source")
	target := filepath.Join(base, "mount with spaces")
	storage := filepath.Join(base, "storage")
	for _, dir := range []string{source, target, storage} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(target, 0); err != nil {
			t.Error(err)
		}
	})

	// Exercise mount detection through a symlinked parent, not just its literal
	// mountinfo spelling. Source and target also share a filesystem device ID.
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	configuredTarget := filepath.Join(alias, filepath.Base(target))
	c := &client{
		api: newMockAPIClient("local_file"), registry: "~", dir: workDir(t), format: "zip",
		bucketURL: (&url.URL{Scheme: "file", Path: storage}).String(),
		caches: []configuration.Cache{{
			Name: "mounted", TargetPaths: []string{configuredTarget},
			CacheKey: []configuration.KeyPart{{Source: configuration.SourceLiteral, Arg: "mount-test"}},
		}},
	}
	want := "saved dependency contents"
	if err := os.WriteFile(filepath.Join(source, "dependency"), []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Save(t.Context(), "mounted"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "dependency"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "stale"), []byte("remove me"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.WriteFile(outside, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(source, "stale-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0o555); err != nil {
		t.Fatal(err)
	}
	result, err := c.Restore(t.Context(), "mounted")
	if err != nil || !result.CacheRestored {
		t.Fatalf("Restore: restored=%v, err=%v", result.CacheRestored, err)
	}
	if got, err := os.ReadFile(filepath.Join(source, "dependency")); err != nil || string(got) != want {
		t.Fatalf("restored contents through mount source = %q, %v; want %q", got, err, want)
	}
	if _, err := os.Stat(filepath.Join(source, "stale")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(source, "stale-link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale symlink remains: %v", err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "keep me" {
		t.Fatalf("cleanup followed symlink outside target: %q, %v", got, err)
	}
	if mounted, err := cleanupMount(configuredTarget); err != nil || !mounted {
		t.Fatalf("mount was not preserved: mounted=%v err=%v", mounted, err)
	}
	assertMountUnchanged := func(t *testing.T) {
		t.Helper()
		entries, err := os.ReadDir(source)
		if err != nil || len(entries) != 1 || entries[0].Name() != "dependency" {
			t.Fatalf("mounted target entries = %v, %v; want only dependency", entries, err)
		}
		if got, err := os.ReadFile(filepath.Join(source, "dependency")); err != nil || string(got) != want {
			t.Fatalf("mounted target contents = %q, %v; want %q", got, err, want)
		}
	}
	assertMountUnchanged(t)

	t.Run("extraction failure leaves mounted target untouched", func(t *testing.T) {
		broken := filepath.Join(base, "broken")
		if err := os.Mkdir(broken, 0o755); err != nil {
			t.Fatal(err)
		}
		c.caches[0].TargetPaths = []string{configuredTarget, filepath.Join(broken, "cache")}
		c.caches[0].CacheKey[0].Arg = "extract-failure"
		writeFile(t, filepath.Join(broken, "cache", "file"), "saved")
		if err := os.WriteFile(filepath.Join(source, "dependency"), []byte("other"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Save(t.Context(), "mounted"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(source, "dependency"), []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		// The mounted target extracts first; the second target's parent is
		// then a dangling symlink, so its extraction fails.
		if err := os.RemoveAll(broken); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing", broken); err != nil {
			t.Fatal(err)
		}
		_, err := c.Restore(t.Context(), "mounted")
		if err == nil || errors.Is(err, errRestoreMutatedTargets) {
			t.Fatalf("Restore should fail without changing targets: %v", err)
		}
		assertMountUnchanged(t)
	})

	t.Run("failed swap into mounted target is undone", func(t *testing.T) {
		c.caches[0].TargetPaths = []string{configuredTarget}
		c.caches[0].CacheKey[0].Arg = "swap-failure"
		if err := os.WriteFile(filepath.Join(source, "dependency"), []byte("other"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Save(t.Context(), "mounted"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(source, "dependency"), []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		// Fail moving the new contents in, after the old ones were moved aside.
		t.Cleanup(func() { rename = os.Rename })
		rename = func(from, to string) error {
			if to == filepath.Join(configuredTarget, "dependency") && strings.Contains(from, stagingPrefix+"new-") {
				return &os.LinkError{Op: "rename", Old: from, New: to, Err: unix.EIO}
			}
			return os.Rename(from, to)
		}
		_, err := c.Restore(t.Context(), "mounted")
		if err == nil || errors.Is(err, errRestoreMutatedTargets) || !strings.Contains(err.Error(), "left unchanged") {
			t.Fatalf("Restore should undo the failed swap: %v", err)
		}
		assertMountUnchanged(t)
	})
	t.Run("symlink saved where a mount point is restored", func(t *testing.T) {
		linkTarget := filepath.Join(base, "link-then-mount")
		referent := filepath.Join(base, "referent")
		if err := os.WriteFile(referent, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(referent, linkTarget); err != nil {
			t.Fatal(err)
		}
		c.caches[0].TargetPaths = []string{linkTarget}
		c.caches[0].CacheKey[0].Arg = "symlink-then-mount"
		if _, err := c.Save(t.Context(), "mounted"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(linkTarget); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(linkTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mount(source, linkTarget, "", unix.MS_BIND, ""); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := unix.Unmount(linkTarget, 0); err != nil {
				t.Error(err)
			}
		}()
		_, err := c.Restore(t.Context(), "mounted")
		if err == nil || errors.Is(err, errRestoreMutatedTargets) || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Restore should refuse a symlink for a mount point without changing it: %v", err)
		}
		if info, err := os.Stat(referent); err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("symlink referent outside the target changed: %v, %v", info, err)
		}
		assertMountUnchanged(t)
	})
	c.caches[0].TargetPaths = []string{configuredTarget}

	t.Run("protected mount remains protected", func(t *testing.T) {
		t.Chdir(target)
		if err := cleanPath(t.Context(), target, workDir(t)); err == nil || !strings.Contains(err.Error(), "protected directory") {
			t.Fatalf("cleanPath should protect mounted cwd: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(source, "dependency")); err != nil || string(got) != want {
			t.Fatalf("protected contents changed: %q, %v", got, err)
		}
	})

	t.Run("nested mount rejected before any target is changed", func(t *testing.T) {
		first := filepath.Join(base, "first")
		nested := filepath.Join(target, "nested")
		for _, dir := range []string{first, nested} {
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		marker := filepath.Join(first, "keep")
		if err := os.WriteFile(marker, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.caches[0].TargetPaths = []string{first, configuredTarget}
		c.caches[0].CacheKey[0].Arg = "nested-test"
		if _, err := c.Save(t.Context(), "mounted"); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mount(storage, nested, "", unix.MS_BIND, ""); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := unix.Unmount(nested, 0); err != nil {
				t.Error(err)
			}
		}()
		if err := os.Chmod(source, 0o555); err != nil {
			t.Fatal(err)
		}
		_, err := c.Restore(t.Context(), "mounted")
		if err == nil || !strings.Contains(err.Error(), "nested mount") {
			t.Fatalf("Restore should reject nested mount: %v", err)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != "untouched" {
			t.Fatalf("earlier target changed: %q, %v", got, err)
		}
		if info, err := os.Stat(source); err != nil || info.Mode().Perm() != 0o555 {
			t.Fatalf("mounted target permissions changed: %v, %v", info, err)
		}
	})
}
