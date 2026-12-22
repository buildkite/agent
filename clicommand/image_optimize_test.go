package clicommand

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestImageOptimize(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("image optimize only runs on Linux")
	}
	const (
		repo     = "nscr.io/example/team/agent"
		tagged   = repo + ":build-123"
		digest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pinned   = repo + "@" + digest
		lookup   = "registry describe " + tagged + " --output json\n"
		optimize = "base-image optimize --image_ref " + pinned
		fakeNsc  = `#!/bin/sh
echo "$@" >> "$NSC_CALLS"
if [ "$1" = registry ]; then
  echo "{\"image\":{\"digest\":\"$NSC_DIGEST\"}}"
  exit 0
fi
echo 'Optimization: BAKING'
echo "Optimization: $NSC_STATUS"
if [ "$NSC_STATUS" = FAILED ]; then echo 'baking failed' >&2; exit 1; fi
`
	)
	for _, test := range []struct {
		name         string
		args         []string
		selfHosted   bool
		badDigest    bool
		status       string
		wantCalls    string
		wantErr      string
		wantProgress string
	}{
		{name: "tag and publish", args: []string{tagged, "--push-tag", "ready"}, status: "DONE", wantCalls: lookup + optimize + " --push_tag ready\n", wantProgress: "Optimization: BAKING"},
		{name: "already pinned", args: []string{pinned}, status: "DONE", wantCalls: optimize + "\n"},
		{name: "failed", args: []string{pinned}, status: "FAILED", wantCalls: optimize + "\n", wantErr: "optimizing image", wantProgress: "baking failed"},
		{name: "early EOF", args: []string{pinned}, status: "BAKING", wantCalls: optimize + "\n", wantErr: "without confirming success"},
		{name: "invalid registry digest", args: []string{tagged}, badDigest: true, wantCalls: lookup, wantErr: "SHA-256"},
		{name: "self-hosted", args: []string{tagged}, selfHosted: true, wantErr: "only available on Linux"},
		{name: "extra argument", args: []string{tagged, pinned}, wantErr: "exactly one"},
		{name: "other registry", args: []string{"example.com/team/base:latest"}, wantErr: "internal container registry"},
		{name: "invalid push tag", args: []string{tagged, "--push-tag", "other:tag"}, wantErr: "invalid --push-tag"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "nsc"), []byte(fakeNsc), 0o755); err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(dir, "calls")
			t.Setenv("PATH", dir)
			t.Setenv("NSC_CALLS", calls)
			t.Setenv("NSC_STATUS", test.status)
			t.Setenv("NSC_DIGEST", digest)
			if test.badDigest {
				t.Setenv("NSC_DIGEST", "sha256:abc")
			}
			t.Setenv("BUILDKITE_COMPUTE_TYPE", "hosted")
			if test.selfHosted {
				t.Setenv("BUILDKITE_COMPUTE_TYPE", "self-hosted")
			}
			stdout, stderr := captureFile(t, &os.Stdout), captureFile(t, &os.Stderr)
			cmd := *ImageOptimizeCommand
			app := &cli.Command{Commands: []*cli.Command{&cmd}}
			err := app.Run(t.Context(), append([]string{"image", "optimize"}, test.args...))
			wantOut := pinned + "\n"
			if test.wantErr != "" {
				wantOut = ""
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("error = %v, want %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := stdout(); got != wantOut {
				t.Errorf("stdout = %q, want %q", got, wantOut)
			}
			if got := stderr(); !strings.Contains(got, test.wantProgress) {
				t.Errorf("stderr = %q, want it to contain %q", got, test.wantProgress)
			}
			if got, _ := os.ReadFile(calls); string(got) != test.wantCalls {
				t.Errorf("nsc calls = %q, want %q", got, test.wantCalls)
			}
		})
	}
}
