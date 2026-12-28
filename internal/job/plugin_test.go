package job

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/agent/plugin"
	"github.com/buildkite/agent/v4/internal/shell"
)

func TestCachedPluginWithoutGit(t *testing.T) {
	t.Parallel()
	sh := shell.NewTestShell(t)
	sh.Env.Set("PATH", t.TempDir())
	e := &Executor{shell: sh}
	e.Phases = []string{"plugin", "command"}
	e.PluginsPath = t.TempDir()
	p := &plugin.Plugin{Location: "github.com/example/demo-buildkite-plugin", Version: "v1"}
	id, err := p.Identifier()
	if err != nil {
		t.Fatal(err)
	}
	for _, subdir := range []string{".git", "hooks"} {
		if err := os.MkdirAll(filepath.Join(e.PluginsPath, id, subdir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.checkoutPlugin(t.Context(), p); err != nil {
		t.Fatalf("reusing plugin in command container: %v", err)
	}
}

// writePluginCheckout creates a minimal plugin checkout at dir.
func writePluginCheckout(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{filepath.Join(".git", "HEAD"), filepath.Join("hooks", "environment")} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q) error = %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
			t.Fatalf("os.WriteFile(%q) error = %v", path, err)
		}
	}
}

func TestStagePluginRemoval(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	pluginDir := filepath.Join(parent, "plugin")
	neighbour := filepath.Join(parent, "neighbour")
	writePluginCheckout(t, pluginDir)
	writePluginCheckout(t, neighbour)

	// An earlier removal of this plugin was interrupted.
	leftover := filepath.Join(pluginDir+".removing", "leftover")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q) error = %v", leftover, err)
	}

	staged, err := stagePluginRemoval(pluginDir)
	if err != nil {
		t.Fatalf("stagePluginRemoval(%q) error = %v", pluginDir, err)
	}

	// Before anything is deleted, the whole checkout must be off the path that
	// later jobs reuse.
	if _, err := os.Stat(pluginDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) error = %v, want %v", pluginDir, err, os.ErrNotExist)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("os.Stat(%q) error = %v, want %v", leftover, err, os.ErrNotExist)
	}
	for _, dir := range []string{staged, neighbour} {
		for _, name := range []string{filepath.Join(".git", "HEAD"), filepath.Join("hooks", "environment")} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Errorf("os.Stat(%q) error = %v, want nil", filepath.Join(dir, name), err)
			}
		}
	}
}

func TestRemovePluginCheckout(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	pluginDir := filepath.Join(parent, "plugin")
	writePluginCheckout(t, pluginDir)
	writePluginCheckout(t, pluginDir+".removing")

	e := &Executor{shell: shell.NewTestShell(t)}
	if err := e.removePluginCheckout(pluginDir); err != nil {
		t.Fatalf("e.removePluginCheckout(%q) error = %v", pluginDir, err)
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) error = %v", parent, err)
	}
	if len(entries) != 0 {
		t.Errorf("os.ReadDir(%q) = %v, want no entries", parent, entries)
	}
}

func TestPluginCheckoutRevision(t *testing.T) {
	t.Parallel()

	sha1 := "0123456789abcdef0123456789abcdef01234567"
	sha256 := strings.Repeat("0123456789abcdef", 4)

	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "full SHA-1", version: sha1, want: sha1 + "^{commit}"},
		{name: "full SHA-256", version: sha256, want: sha256 + "^{commit}"},
		{name: "uppercase full SHA-1", version: strings.ToUpper(sha1), want: strings.ToUpper(sha1) + "^{commit}"},
		{name: "39 hex chars", version: sha1[:39], want: sha1[:39]},
		{name: "41 hex chars", version: sha1 + "a", want: sha1 + "a"},
		{name: "short SHA", version: sha1[:7], want: sha1[:7]},
		{name: "40 chars with a non-hex char", version: "g" + sha1[1:], want: "g" + sha1[1:]},
		{name: "tag", version: "v1.2.3", want: "v1.2.3"},
		{name: "branch", version: "main", want: "main"},
		{name: "empty", version: "", want: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := pluginCheckoutRevision(test.version); got != test.want {
				t.Errorf("pluginCheckoutRevision(%q) = %q, want %q", test.version, got, test.want)
			}
		})
	}
}
