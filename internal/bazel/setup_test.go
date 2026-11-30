package bazel

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSetup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux hosted-agent support")
	}
	const registry = "nscr.io/tenant"
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const image = registry + "/worker" + digest
	const oldRC = "# old configuration\n"
	const providerRC = "build --remote_executor=grpcs://remote.example"
	for _, tc := range []struct {
		name, image, compute, wantErr string
		providerErr                   error
	}{
		{name: "worker image", image: image, compute: "hosted"},
		{name: "no configured image", compute: "hosted", wantErr: "pass --image"},
		{name: "tag", image: registry + "/worker:main", compute: "hosted", wantErr: "pass --image"},
		{name: "malformed digest", image: image + "\nbuild --spawn_strategy=local", compute: "hosted", wantErr: "pass --image"},
		{name: "different tenant", image: registry + "-other/worker" + digest, compute: "hosted", wantErr: "this cluster's internal container registry"},
		{name: "self-hosted", image: image, compute: "self-hosted", wantErr: "only available on Linux Buildkite hosted agents"},
		{name: "missing CLI", image: image, compute: "hosted", providerErr: exec.ErrNotFound, wantErr: "outside any Docker plugin container"},
		{name: "unsupported CLI", image: image, compute: "hosted", providerErr: errors.New("exit status 1"), wantErr: "supports Bazel setup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rc := filepath.Join(dir, "example config.bazelrc")
			if err := os.WriteFile(rc, []byte(oldRC), 0o644); err != nil {
				t.Fatal(err)
			}
			called := false
			err := setup(t.Context(), rc, tc.image, tc.compute, registry, func(_ context.Context, args ...string) error {
				called = true
				if len(args) != 3 || !slices.Equal(args[:2], []string{"bazel", "setup"}) || !strings.HasPrefix(args[2], "--bazelrc=") {
					t.Fatalf("unexpected provider arguments %q", args)
				}
				if err := os.WriteFile(strings.TrimPrefix(args[2], "--bazelrc="), []byte(providerRC), 0o644); err != nil {
					t.Fatal(err)
				}
				return tc.providerErr
			})
			wantRC := oldRC
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				wantRC = providerRC + "\nbuild --remote_default_exec_properties=container-image=" + image + "\n"
				info, err := os.Stat(rc)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != 0o600 {
					t.Errorf("rc mode = %o; want 600", got)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("setup error = %v; want %q", err, tc.wantErr)
			}
			if want := tc.wantErr == "" || tc.providerErr != nil; called != want {
				t.Errorf("provider called = %t; want %t", called, want)
			}
			data, err := os.ReadFile(rc)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != wantRC {
				t.Errorf("rc = %q; want %q", data, wantRC)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Errorf("setup left temporary files: %v, %v", entries, err)
			}
		})
	}
}
