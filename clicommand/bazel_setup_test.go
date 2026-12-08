package clicommand

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestBazelSetup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bazel setup only runs on Linux")
	}

	// The stand-in records its arguments, prints a secret to stdout like
	// nsc's configuration summary might, and fails when asked to.
	const fakeNsc = `#!/bin/sh
echo "$@" > "$NSC_ARGS_FILE"
echo "secret-token"
if [ -n "$NSC_FAIL" ]; then echo "permission denied" >&2; exit 1; fi
`

	for _, test := range []struct {
		name        string
		args        []string
		computeType string
		noNsc       bool
		nscFails    bool
		wantErr     string
		wantStderr  string
	}{
		{name: "hosted", computeType: "hosted"},
		{name: "self-hosted", computeType: "self-hosted", wantErr: "only available on Linux Buildkite hosted agents"},
		{name: "nsc missing", computeType: "hosted", noNsc: true, wantErr: "Docker plugin"},
		{name: "empty path", args: []string{"--bazelrc", ""}, computeType: "hosted", wantErr: "must be a file path"},
		{name: "positional argument", args: []string{"extra"}, computeType: "hosted", wantErr: "positional arguments"},
		{name: "nsc fails", computeType: "hosted", nscFails: true, wantErr: "setting up Bazel remote execution", wantStderr: "permission denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			binDir, dir := t.TempDir(), t.TempDir()
			if !test.noNsc {
				if err := os.WriteFile(filepath.Join(binDir, "nsc"), []byte(fakeNsc), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			argsFile := filepath.Join(dir, "args")
			t.Setenv("PATH", binDir)
			t.Setenv("NSC_ARGS_FILE", argsFile)
			t.Setenv("BUILDKITE_COMPUTE_TYPE", test.computeType)
			if test.nscFails {
				t.Setenv("NSC_FAIL", "1")
			}
			stdout, stderr := captureFile(t, &os.Stdout), captureFile(t, &os.Stderr)

			rc := filepath.Join(dir, "my config.bazelrc")
			cmd := *BazelSetupCommand
			app := &cli.Command{Commands: []*cli.Command{&cmd}}
			args := test.args
			if len(args) == 0 || args[0] != "--bazelrc" {
				args = append([]string{"--bazelrc", rc}, args...)
			}
			err := app.Run(t.Context(), append([]string{"buildkite-agent", "setup"}, args...))

			if test.wantErr == "" && err != nil {
				t.Fatalf("bazel setup error = %v, want nil", err)
			}
			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("bazel setup error = %v, want it to contain %q", err, test.wantErr)
			}

			nscArgs, readErr := os.ReadFile(argsFile)
			if test.wantErr != "" && !test.nscFails {
				if readErr == nil {
					t.Errorf("nsc ran with %q, want it not to run", nscArgs)
				}
				return
			}
			if want := "bazel setup --bazelrc=" + rc + "\n"; string(nscArgs) != want {
				t.Errorf("nsc arguments = %q, want %q", nscArgs, want)
			}
			if out := stdout(); strings.Contains(out, "secret-token") {
				t.Errorf("stdout = %q, want nsc's stdout hidden", out)
			}
			if errOut := stderr(); !strings.Contains(errOut, test.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", errOut, test.wantStderr)
			}
		})
	}
}

// captureFile points *f at a temporary file for the rest of the test and
// returns a function that reads what was written to it.
func captureFile(t *testing.T, f **os.File) func() string {
	t.Helper()
	tmp, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	orig := *f
	*f = tmp
	t.Cleanup(func() {
		*f = orig
		_ = tmp.Close()
	})
	return func() string {
		data, err := os.ReadFile(tmp.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}
