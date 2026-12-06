package configuration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestExpandCacheConfiguration_Templates(t *testing.T) {
	t.Parallel()

	path := writeTempCacheFile(t, `caches:
  - name: deps
    template: node-yarn
  - name: gems
    template: ruby
    target_paths:
      - vendor/gems
  - name: npm
    template: node-npm
    cache_key:
      - npm-v2
  - name: plain
    cache_key:
      - plain
    target_paths:
      - out
`)
	caches, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile(%q) error = %v, want nil", path, err)
	}

	got, err := ExpandCacheConfiguration(caches)
	if err != nil {
		t.Fatalf("ExpandCacheConfiguration(caches) error = %v, want nil", err)
	}

	want := []Cache{
		{
			Name:     "deps",
			Template: "node-yarn",
			CacheKey: []KeyPart{
				{Source: SourceLiteral, Arg: "deps"},
				{Source: SourceAgent, Arg: "os"},
				{Source: SourceAgent, Arg: "arch", FallbackLimit: true},
				{Source: SourceChecksum, Patterns: []string{"yarn.lock"}},
			},
			TargetPaths: []string{"node_modules"},
		},
		{
			Name:     "gems",
			Template: "ruby",
			CacheKey: []KeyPart{
				{Source: SourceLiteral, Arg: "gems"},
				{Source: SourceAgent, Arg: "os"},
				{Source: SourceAgent, Arg: "arch", FallbackLimit: true},
				{Source: SourceChecksum, Patterns: []string{"Gemfile.lock"}},
			},
			TargetPaths: []string{"vendor/gems"},
		},
		{
			Name:        "npm",
			Template:    "node-npm",
			CacheKey:    []KeyPart{{Source: SourceLiteral, Arg: "npm-v2"}},
			TargetPaths: []string{"node_modules"},
		},
		{
			Name:        "plain",
			CacheKey:    []KeyPart{{Source: SourceLiteral, Arg: "plain"}},
			TargetPaths: []string{"out"},
		},
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("ExpandCacheConfiguration(caches) diff (-got +want):\n%s", diff)
	}
}

func TestExpandCacheConfiguration_UnknownTemplate(t *testing.T) {
	t.Parallel()

	_, err := ExpandCacheConfiguration([]Cache{{Name: "deps", Template: "node-pnpm"}})
	if err == nil {
		t.Fatalf("ExpandCacheConfiguration(node-pnpm) error = nil, want non-nil error")
	}
	for _, want := range []string{`unknown template "node-pnpm"`, "node-yarn"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ExpandCacheConfiguration(node-pnpm) error = %v, want error containing %q", err, want)
		}
	}
}

// Every built-in template must produce a valid cache whose key resolves in a
// checkout containing the files it hashes.
func TestExpandCacheConfiguration_BuiltInTemplatesResolve(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"yarn.lock", "package-lock.json", "Gemfile.lock", "go.mod", "cmd/main.go", "mise.toml"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("os.MkdirAll(%q) error = %v, want nil", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) error = %v, want nil", path, err)
		}
	}
	t.Chdir(dir)

	templates := []string{"node-yarn", "node-npm", "ruby", "go-build", "go-test", "go-lint", "mise"}
	for _, template := range templates {
		t.Run(template, func(t *testing.T) {
			caches, err := ExpandCacheConfiguration([]Cache{{Name: "example", Template: template}})
			if err != nil {
				t.Fatalf("ExpandCacheConfiguration(%s) error = %v, want nil", template, err)
			}
			if err := caches[0].Validate(); err != nil {
				t.Fatalf("Validate() error = %v, want nil", err)
			}
			key, err := ResolveCacheKey(caches[0].CacheKey, map[string]string{})
			if err != nil {
				t.Fatalf("ResolveCacheKey(%s) error = %v, want nil", template, err)
			}
			if got, want := key[0].Value, "example"; got != want {
				t.Errorf("ResolveCacheKey(%s)[0].Value = %q, want %q (the cache name)", template, got, want)
			}
		})
	}
}
