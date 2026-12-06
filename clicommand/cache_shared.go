package clicommand

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"
)

// cacheTemplatesHelp is shared by the cache save and restore help text.
const cacheTemplatesHelp = `A cache can set template instead of writing its own cache_key and target_paths.
The built-in templates are node-yarn, node-npm, ruby, go-build, go-test, go-lint
and mise. A template's cache_key starts with the cache's name, so caches that use
the same template keep separate entries. Setting cache_key or target_paths on the
cache replaces the template's value for that field:

    caches:
      - name: node
        template: node-yarn
      - name: go_test
        template: go-test
      - name: gems
        template: ruby
        target_paths:
          - vendor/gems

The node-yarn, node-npm and ruby templates key on the OS, architecture and
lockfile, and fall back to the newest entry for the same OS and architecture.
The Go templates cache ~/go/pkg/mod and ~/.cache/go-build (go-lint adds
~/.cache/golangci-lint), key on the OS, architecture, GO_CACHE_VERSION and the
checksum of go.mod, go.sum and every .go file, and fall back to the newest entry
for the same GO_CACHE_VERSION. Set GO_CACHE_VERSION to the output of
'go env GOVERSION', and on other platforms point GOMODCACHE, GOCACHE and
GOLANGCI_LINT_CACHE at those paths. The mise template caches ~/.local/share/mise
and keys on the OS, architecture, MISE_VERSION, mise.toml and mise.lock, with
no fallback.`

// CacheConfig includes cache-related shared options for easy inclusion across
// cache command config structs (via embedding).
type CacheConfig struct {
	Names           []string `cli:"name"`
	Registry        string   `cli:"registry"`
	BucketURL       string   `cli:"cache-store-url"`
	CacheConfigFile string   `cli:"cache-config-file"`
	Concurrency     int      `cli:"concurrency"`
	FailOnError     bool     `cli:"cache-fail-on-error"`
}

func cacheFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{
			Name:    "name",
			Value:   []string{},
			Usage:   "Cache name to process (can be specified multiple times; if empty, processes all caches)",
			Sources: cli.EnvVars("BUILDKITE_CACHE_NAMES"),
		},
		&cli.StringFlag{
			Name:    "registry",
			Value:   "~",
			Usage:   "The slug of the cache registry to use; '~' selects the cluster's default registry",
			Sources: cli.EnvVars("BUILDKITE_AGENT_CACHE_REGISTRY"),
		},
		&cli.StringFlag{
			Name:    "cache-store-url",
			Value:   "",
			Usage:   "The URL of the cache store (e.g., s3://bucket-name); uploads/downloads use ambient credentials",
			Sources: cli.EnvVars("BUILDKITE_AGENT_CACHE_STORE_URL"),
		},
		&cli.StringFlag{
			Name:    "cache-config-file",
			Value:   "",
			Usage:   "Path to the cache configuration YAML file (defaults to .buildkite/cache.yml or .buildkite/cache.yaml)",
			Sources: cli.EnvVars("BUILDKITE_CACHE_CONFIG_FILE"),
		},
		&cli.IntFlag{
			Name:    "concurrency",
			Value:   2,
			Usage:   "Number of concurrent cache operations",
			Sources: cli.EnvVars("BUILDKITE_CACHE_CONCURRENCY"),
		},
		&cli.BoolFlag{
			Name:    "cache-fail-on-error",
			Value:   false,
			Usage:   "Fail the command (non-zero exit) when a cache save or restore fails. By default a cache is best-effort: failures are logged and skipped so they never fail the build",
			Sources: cli.EnvVars("BUILDKITE_AGENT_CACHE_FAIL_ON_ERROR"),
		},
	}
}

// defaultCacheConfigPaths lists the candidate cache configuration files, in
// precedence order, used when --cache-config-file is not provided.
var defaultCacheConfigPaths = []string{
	filepath.FromSlash(".buildkite/cache.yml"),
	filepath.FromSlash(".buildkite/cache.yaml"),
}

// resolveCacheConfigFile returns the cache configuration path to load. An
// explicitly provided path is used as-is. Otherwise it searches the default
// locations, returning the one that exists and erroring if more than one, or
// none, are present.
func resolveCacheConfigFile(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}

	var exists []string
	for _, path := range defaultCacheConfigPaths {
		if _, err := os.Stat(path); err == nil {
			exists = append(exists, path)
		}
	}

	switch len(exists) {
	case 0:
		return "", fmt.Errorf("could not find a default cache configuration file; tried %s", strings.Join(defaultCacheConfigPaths, ", "))
	case 1:
		return exists[0], nil
	default:
		return "", fmt.Errorf("found multiple cache configuration files: %s; please keep only 1 configuration file present", strings.Join(exists, ", "))
	}
}
