package job

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/shell"
)

func TestIsIncompleteMirror(t *testing.T) {
	t.Run("healthy mirror", func(t *testing.T) {
		canonical := newOnHostMirrorHTTPRepo(t, "canonical")
		mirrorDir := filepath.Join(t.TempDir(), "healthy.git")
		cloneOnHostMirrorToPath(t, canonical.RepoURL("canonical"), mirrorDir)

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false for healthy mirror")
		}
	})

	t.Run("non-existent directory", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "missing.git")

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false for non-existent path")
		}
	})

	t.Run("regular file is not treated as incomplete mirror directory", func(t *testing.T) {
		mirrorFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(mirrorFile, []byte("gitdir: /somewhere\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorFile)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false for regular file")
		}
	})

	t.Run("empty directory", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "empty.git")
		if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if !incomplete {
			t.Error("isIncompleteMirror() = false, want true for empty directory")
		}
	})

	t.Run("non-empty directory without HEAD", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "partial.git")
		for _, sub := range []string{"hooks", "objects", "refs"} {
			if err := os.MkdirAll(filepath.Join(mirrorDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if !incomplete {
			t.Error("isIncompleteMirror() = false, want true for partial directory without HEAD")
		}
	})

	t.Run("directory with HEAD only and no config", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "head-only.git")
		if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mirrorDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if !incomplete {
			t.Error("isIncompleteMirror() = false, want true for HEAD-only directory without remote.origin.url")
		}
	})

	t.Run("bare init without remote.origin.url", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "bare-no-origin.git")
		runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err != nil {
			t.Fatalf("isIncompleteMirror() error = %v, want nil", err)
		}
		if !incomplete {
			t.Error("isIncompleteMirror() = false, want true for bare repo without remote.origin.url")
		}
	})

	t.Run("HEAD is a directory", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "head-dir.git")
		if err := os.MkdirAll(filepath.Join(mirrorDir, "HEAD"), 0o755); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err == nil {
			t.Fatal("isIncompleteMirror() error = nil, want error when HEAD is a directory")
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false on error")
		}
	})

	t.Run("cancelled context returns error and not incomplete", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "empty.git")
		if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(ctx, sh, mirrorDir)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("isIncompleteMirror() error = %v, want context.Canceled", err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false when context is cancelled")
		}
	})

	t.Run("missing git executable returns error and not incomplete", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "bare.git")
		runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)

		sh := shell.NewTestShell(t, shell.WithEnv(env.FromSlice([]string{"PATH=" + t.TempDir()})))
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err == nil {
			t.Fatal("isIncompleteMirror() error = nil, want error when git is missing from PATH")
		}
		if !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("isIncompleteMirror() error = %v, want exec.ErrNotFound", err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false when git cannot be executed")
		}
	})

	t.Run("git exit 128 from broken config syntax returns error and not incomplete", func(t *testing.T) {
		mirrorDir := filepath.Join(t.TempDir(), "corrupt-config.git")
		runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)
		if err := os.WriteFile(filepath.Join(mirrorDir, "config"), []byte("[remote \"origin\"\n\turl = https://example.com/repo.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t)
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err == nil {
			t.Fatal("isIncompleteMirror() error = nil, want error on git exit 128")
		}
		if shell.ExitCode(err) != 128 {
			t.Errorf("shell.ExitCode(err) = %d, want 128 (err = %v)", shell.ExitCode(err), err)
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false on git exit 128")
		}
	})

	t.Run("git killed by signal returns error and not incomplete", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX signals not supported on Windows")
		}

		mirrorDir := filepath.Join(t.TempDir(), "bare.git")
		runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)

		fakeBin := t.TempDir()
		fakeGit := filepath.Join(fakeBin, "git")
		if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\nkill -9 $$\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		sh := shell.NewTestShell(t, shell.WithEnv(env.FromSlice([]string{"PATH=" + fakeBin})))
		incomplete, err := isIncompleteMirror(t.Context(), sh, mirrorDir)
		if err == nil {
			t.Fatal("isIncompleteMirror() error = nil, want error when git is killed by signal")
		}
		if incomplete {
			t.Error("isIncompleteMirror() = true, want false when git is killed by signal")
		}
	})
}

func TestMirrorStoreRecoversFromIncompleteMirrorDir(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, mirrorDir string)
	}{
		{
			name: "empty directory",
			setup: func(t *testing.T, mirrorDir string) {
				t.Helper()
				if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "partial directory without HEAD",
			setup: func(t *testing.T, mirrorDir string) {
				t.Helper()
				for _, sub := range []string{"hooks", "objects", "refs"} {
					if err := os.MkdirAll(filepath.Join(mirrorDir, sub), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "directory with HEAD but missing remote.origin.url",
			setup: func(t *testing.T, mirrorDir string) {
				t.Helper()
				runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			canonical := newOnHostMirrorHTTPRepo(t, "canonical")
			commit, _, err := canonical.PushBranch("canonical", "feature-branch")
			if err != nil {
				t.Fatal(err)
			}

			e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), commit)
			e.BuildPath = t.TempDir()
			e.CheckoutAttempts = 1
			var logs bytes.Buffer
			sh, err := shell.New(
				shell.WithEnv(e.shell.Env),
				shell.WithLogger(shell.NewWriterLogger(&logs, false, nil)),
			)
			if err != nil {
				t.Fatal(err)
			}
			e.shell = sh

			mirrorDir := expectedOnHostMirrorDir(e)
			tc.setup(t, mirrorDir)

			gotDir, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(t.Context(), e.Repository, nil)
			if err != nil {
				t.Fatalf("getOrUpdateMirrorDir() error = %v", err)
			}
			if gotDir != mirrorDir {
				t.Errorf("mirrorDir = %q, want %q", gotDir, mirrorDir)
			}
			if got, want := gitOutputForMirrorTest(t, mirrorDir, "config", "--get", "remote.origin.url"), e.Repository; got != want {
				t.Errorf("remote.origin.url = %q, want %q", got, want)
			}
			if got, want := gitOutputForMirrorTest(t, mirrorDir, "rev-parse", commit), commit; got != want {
				t.Errorf("mirror commit = %q, want %q", got, want)
			}
			if _, err := os.Stat(remoteMirrorStagingDir(mirrorDir)); !os.IsNotExist(err) {
				t.Errorf("staging dir remains after recovery: %v", err)
			}
			if !strings.Contains(logs.String(), "incomplete") {
				t.Errorf("logs did not warn about incomplete mirror:\n%s", logs.String())
			}

			// Verify a reference checkout from the recovered mirror succeeds.
			checkout := filepath.Join(t.TempDir(), "checkout")
			runGitForMirrorTest(t, "", "clone", "--reference", mirrorDir, e.Repository, checkout)
			runGitForMirrorTest(t, checkout, "checkout", "--force", commit)
			if got := gitOutputForMirrorTest(t, filepath.Join(checkout, ".git"), "rev-parse", "HEAD"); got != commit {
				t.Errorf("checkout HEAD = %q, want %q", got, commit)
			}
		})
	}
}

func TestMirrorStoreDirectCloneStagesAtomically(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}

	e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), commit)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(e.GitMirrorsPath, os.ModeSetgid|0o775); err != nil {
			t.Fatal(err)
		}
	}
	var commandLog [][]string
	e.shell = shell.NewTestShell(t, shell.WithCommandLog(&commandLog))

	mirrorDir := expectedOnHostMirrorDir(e)
	stagingDir := remoteMirrorStagingDir(mirrorDir)

	// Simulate an interrupted direct clone that left a stale staging directory behind.
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "interrupted-direct-clone"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	gotDir, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(t.Context(), e.Repository, nil)
	if err != nil {
		t.Fatalf("getOrUpdateMirrorDir() error = %v", err)
	}
	if gotDir != mirrorDir {
		t.Errorf("mirrorDir = %q, want %q", gotDir, mirrorDir)
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Errorf("staging dir remains after publication: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "interrupted-direct-clone")); !os.IsNotExist(err) {
		t.Errorf("stale staging artifact leaked into published mirror: %v", err)
	}
	if got, want := gitOutputForMirrorTest(t, mirrorDir, "config", "--get", "remote.origin.url"), e.Repository; got != want {
		t.Errorf("remote.origin.url = %q, want %q", got, want)
	}
	if got, want := gitOutputForMirrorTest(t, mirrorDir, "rev-parse", commit), commit; got != want {
		t.Errorf("mirror commit = %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(mirrorDir)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := info.Mode().Perm(), os.FileMode(0o777&^osutil.Umask); got != want {
			t.Errorf("mirror mode = %o, want %o", got, want)
		}
		// macOS inherits the parent directory's group without propagating the setgid bit.
		if runtime.GOOS != "darwin" && info.Mode()&os.ModeSetgid == 0 {
			t.Errorf("mirror mode = %v, want setgid preserved", info.Mode())
		}
	}

	// Confirm git clone --mirror targeted stagingDir rather than mirrorDir directly.
	var sawStagedClone bool
	for _, cmd := range commandLog {
		if slices.Contains(cmd, "clone") && slices.Contains(cmd, "--mirror") {
			if cmd[len(cmd)-1] != stagingDir {
				t.Errorf("git clone --mirror target = %q, want staging dir %q", cmd[len(cmd)-1], stagingDir)
			}
			sawStagedClone = true
		}
	}
	if !sawStagedClone {
		t.Errorf("expected git clone --mirror command in log, got %v", commandLog)
	}
}

func TestMirrorStoreDirectCloneFailureLeavesNoMirrorOrStaging(t *testing.T) {
	e := newOnHostMirrorExecutor(t, "http://127.0.0.1:1/nonexistent.git", "")
	mirrorDir := expectedOnHostMirrorDir(e)
	stagingDir := remoteMirrorStagingDir(mirrorDir)

	_, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(t.Context(), e.Repository, nil)
	if err == nil {
		t.Fatal("getOrUpdateMirrorDir() error = nil, want clone failure")
	}
	if _, statErr := os.Stat(mirrorDir); !os.IsNotExist(statErr) {
		t.Errorf("mirrorDir exists after failed direct clone: %v", statErr)
	}
	if _, statErr := os.Stat(stagingDir); !os.IsNotExist(statErr) {
		t.Errorf("stagingDir remains after failed direct clone: %v", statErr)
	}
}

func TestMirrorStoreHealthyMirrorIsNotRemovedAndUpdatesNormally(t *testing.T) {
	canonical := newOnHostMirrorHTTPRepo(t, "canonical")
	e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), "")
	mirrorDir := expectedOnHostMirrorDir(e)
	cloneOnHostMirrorToPath(t, e.Repository, mirrorDir)

	// Place a sentinel file inside the healthy mirror to prove it is updated
	// in place rather than deleted and re-cloned.
	sentinel := filepath.Join(mirrorDir, "healthy-sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	commit, _, err := canonical.PushBranch("canonical", "feature-branch")
	if err != nil {
		t.Fatal(err)
	}
	e.Commit = commit

	var logs bytes.Buffer
	sh, err := shell.New(
		shell.WithEnv(e.shell.Env),
		shell.WithLogger(shell.NewWriterLogger(&logs, false, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}
	e.shell = sh

	gotDir, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(t.Context(), e.Repository, nil)
	if err != nil {
		t.Fatalf("getOrUpdateMirrorDir() error = %v", err)
	}
	if gotDir != mirrorDir {
		t.Errorf("mirrorDir = %q, want %q", gotDir, mirrorDir)
	}
	if !osutil.FileExists(sentinel) {
		t.Error("healthy mirror was removed and re-cloned instead of updated in place")
	}
	if got, want := gitOutputForMirrorTest(t, mirrorDir, "rev-parse", commit), commit; got != want {
		t.Errorf("mirror commit = %q, want %q", got, want)
	}
	if strings.Contains(logs.String(), "incomplete") {
		t.Errorf("healthy mirror unexpectedly triggered incomplete-mirror warning:\n%s", logs.String())
	}
}

func TestMirrorStoreInspectionErrorsPreserveMirrorDir(t *testing.T) {
	t.Run("cancelled context preserves mirrorDir", func(t *testing.T) {
		canonical := newOnHostMirrorHTTPRepo(t, "canonical")
		e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), "")
		mirrorDir := expectedOnHostMirrorDir(e)
		if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(mirrorDir, "keep-me")
		if err := os.WriteFile(sentinel, []byte("preserve"), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(ctx, e.Repository, nil)
		if err == nil {
			t.Fatal("getOrUpdateMirrorDir() error = nil, want cancellation error")
		}
		if !osutil.FileExists(sentinel) {
			t.Error("mirrorDir was removed despite cancelled context")
		}
	})

	t.Run("git config exit 128 preserves mirrorDir", func(t *testing.T) {
		canonical := newOnHostMirrorHTTPRepo(t, "canonical")
		e := newOnHostMirrorExecutor(t, canonical.RepoURL("canonical"), "")
		mirrorDir := expectedOnHostMirrorDir(e)
		runGitForMirrorTest(t, "", "init", "--bare", mirrorDir)
		// Corrupt config syntax triggers git exit 128 rather than exit 1.
		if err := os.WriteFile(filepath.Join(mirrorDir, "config"), []byte("[remote \"origin\"\n\turl = broken\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(mirrorDir, "keep-me")
		if err := os.WriteFile(sentinel, []byte("preserve"), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := mustNewGitCheckoutAttempt(t, e).getOrUpdateMirrorDir(t.Context(), e.Repository, nil)
		if err == nil {
			t.Fatal("getOrUpdateMirrorDir() error = nil, want config error")
		}
		if !osutil.FileExists(sentinel) {
			t.Error("mirrorDir was removed despite non-1 git exit error")
		}
	})
}
