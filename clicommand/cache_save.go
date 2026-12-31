package clicommand

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
)

const cacheSaveHelpDescription = `Usage:

    buildkite-agent cache save [options]

Description:

Saves files to the cache for the current build based on the cache configuration
defined in your cache config file (defaults to .buildkite/cache.yml or
.buildkite/cache.yaml).

The cache configuration file defines which files or directories should be cached
and their associated cache key.

Example:

    $ buildkite-agent cache save

This will save all caches defined in the cache configuration file.
You can also save specific caches by providing their names:

    $ buildkite-agent cache save --name "node"

The cache is stored at BUILDKITE_AGENT_CACHE_STORE_URL (or --cache-store-url).
The registry is selected by BUILDKITE_AGENT_CACHE_REGISTRY (or --registry); '~'
selects the cluster's default registry. If an entry already exists at the same
address it is not overwritten unless --force is specified:

    $ buildkite-agent cache save --name "node" --force

Force replaces the entire cache at the same save address, without merging files
or bypassing registry access policies. Concurrent saves are last-write-wins.

Archives are stored under a digest of their contents. If the store already holds
an archive with the same digest and size, the entry is saved without uploading
it again. --force always uploads.

Configuration File Format:

The cache configuration file should be in YAML format. cache_key is an ordered
list of parts; each part is a literal string or one of { agent: os },
{ agent: arch }, { checksum: <file> }, or { env: <VAR> }. A checksum part also
accepts an array of file paths and glob patterns (*, **, ?), expanded relative
to the working directory and hashed together into one digest:

    caches:
      - name: node
        cache_key:
          - node
          - { agent: os }
          - { agent: arch }
          - { checksum: [package-lock.json, "patches/*.patch"] }
        target_paths:
          - node_modules

target_paths can name environment variables as ${VAR}. Entries are addressed
by the paths as written, not as expanded, so a cache saved where GOMODCACHE is
/buildkite/builds/agent-1/go/pkg/mod restores on an agent where it points
somewhere else. An unset or empty variable causes a cache error. By default the
agent warns and continues; with --cache-fail-on-error the command fails.

    caches:
      - name: go_modules
        cache_key:
          - go_modules
          - { checksum: [go.mod, go.sum] }
        target_paths:
          - ${GOMODCACHE}

A $ not followed by { is literal. A ${ that isn't a well-formed ${VAR} is a
configuration error. Checksum patterns are not expanded; they stay relative to
the working directory.`

type CacheSaveConfig struct {
	GlobalConfig
	APIConfig
	CacheConfig
	Force bool `cli:"force"`
}

var CacheSaveCommand = &cli.Command{
	Name:        "save",
	Usage:       "Saves files to the cache",
	Description: cacheSaveHelpDescription,
	Flags: slices.Concat(globalFlags(), apiFlags(), cacheFlags(), []cli.Flag{
		&cli.BoolFlag{
			Name:  "force",
			Usage: "Save even when an entry already exists at the same address",
		},
	}),
	Action: func(ctx context.Context, c *cli.Command) (err error) {
		ctx, cfg, l, _, done := setupLoggerAndConfig[CacheSaveConfig](ctx, c)
		defer done()
		ctx, span := otel.Tracer("buildkite-agent").Start(ctx, "cache-save")
		defer span.End()

		// Emit a Buildkite group header as raw job-log output so the cache
		// output is collapsed into its own de-emphasised group.
		fmt.Println("~~~ :package: Saving cache...")
		// Expand the group on failure so the error is visible, like the
		// bootstrap does for errors in its own de-emphasised groups.
		defer func() {
			if err != nil {
				fmt.Println("^^^ +++")
			}
		}()

		apiCfg := loadAPIClientConfig(cfg, "AgentAccessToken")

		if apiCfg.Token == "" {
			return fmt.Errorf("an API token must be provided to save caches")
		}

		apiClient := api.NewClient(l, apiCfg)

		cacheConfigFile, err := resolveCacheConfigFile(cfg.CacheConfigFile)
		if err != nil {
			return err
		}

		dir, err := os.Getwd()
		if err != nil {
			return err
		}

		// Build cache configuration
		cacheCfg := cache.Config{
			Registry:        cfg.Registry,
			BucketURL:       cfg.BucketURL,
			Dir:             dir,
			CacheConfigFile: cacheConfigFile,
			Names:           cfg.Names,
			Concurrency:     cfg.Concurrency,
			FailOnError:     cfg.FailOnError,
			Force:           cfg.Force,
		}

		// Perform cache save (logging happens inside)
		if err := cache.RunSave(ctx, l, apiClient, cacheCfg); err != nil {
			summary := fmt.Sprintf("Failed to save %s to registry %q", cacheNames(cfg.Names), cfg.Registry)
			captureAgentError(ctx, l, "buildkite.cache_save_failed", jobapi.CapturedErrorMessage(summary+": "+storageErrorText(err),
				jobapi.CapturedErrorMessage(summary+".", "Failed to save caches.")))
			return err
		}
		return nil
	},
}

// cacheNames describes the caches a command was asked to save or restore.
func cacheNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	switch len(names) {
	case 0:
		return "all configured caches"
	case 1:
		return "cache " + quoted[0]
	}
	return "caches " + strings.Join(quoted, ", ")
}
