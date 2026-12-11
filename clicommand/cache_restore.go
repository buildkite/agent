package clicommand

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
)

const cacheRestoreHelpDescription = `Usage:

    buildkite-agent cache restore [options]

Description:

Restores files from the cache for the current job based on the cache configuration
defined in your cache config file (defaults to .buildkite/cache.yml or
.buildkite/cache.yaml).

The cache configuration file defines which files or directories should be restored
and their associated cache key. An entry is restored when its target_paths
(an order-insensitive set) and the mandatory parts of its cache_key match. By
default every key part is mandatory; mark a part with fallback_limit: true to make
every part after it optional.

Restore replaces the contents of target_paths; it does not merge with existing
files. Use job-private target directories. Sharing a remote cache entry between
jobs is fine, but restoring into a local directory that another job or process
is using can delete its files. If a local target must be shared, coordinate
exclusive access for the entire time the cache is in use, not only during restore.

Cleanup is not transactional. If cleanup fails, extraction for that cache does
not start, but target paths may already have been modified. These failures remain
fatal even when --cache-fail-on-error is false.

--download-timeout (or BUILDKITE_CACHE_RESTORE_DOWNLOAD_TIMEOUT) sets one shared
download allowance for all selected caches. The default is off; an explicit flag
overrides the environment. Zero disables the timeout.
Time counts only while at least one archive download is active; concurrent
downloads count once, and time between downloads does not use the allowance.
For example, --download-timeout 10m allows 10m of download-active time, not 10m
per cache. Key calculation, registry lookup, archive verification, target cleanup,
extraction and confirmation are not limited by this setting.
On download timeout, active downloads stop and temporary files are removed;
existing targets and remote caches are left untouched. Completed downloads can
still be verified and extracted. The timeout is a miss by default, or an error
with --cache-fail-on-error. Stopping writers and removing temporary files may
take additional time. Job cancellation still applies throughout restore.

Example:

    $ buildkite-agent cache restore

This will restore all caches defined in the cache configuration file.
You can also restore specific caches by providing their names:

    $ buildkite-agent cache restore --name "node"

With --save-on-success, the job saves the same caches with the same options
once the command and its post-command hooks succeed, as if
buildkite-agent cache save ran from the directory restore ran in. A plugin
then needs no post-command hook to save its caches. This uses the Job API.

    $ buildkite-agent cache restore --name "node" --save-on-success

The cache is retrieved from BUILDKITE_AGENT_CACHE_STORE_URL (or --cache-store-url),
downloaded directly using the agent's ambient credentials. The registry is
selected by BUILDKITE_AGENT_CACHE_REGISTRY (or --registry); '~' selects the
cluster default.

Configuration File Format:

The cache configuration file should be in YAML format. cache_key is an ordered
list of parts; each part is a literal string or one of { agent: os },
{ agent: arch }, { checksum: <file> }, or { env: <VAR> }. A checksum part also
accepts an array of file paths and glob patterns (*, **, ?), expanded relative
to the working directory and hashed together into one digest. Any one part may
also set fallback_limit: true to make every part after it optional for fallback
matching (the marked part itself stays mandatory). In the example below an exact
match is preferred, but if the lockfile changed, an entry matching node + os + arch
is still restored, as the fallback is specified on arch, making node + os + arch mandatory, 
but making checksum optional:

    caches:
      - name: node
        cache_key:
          - node
          - { agent: os }
          - { agent: arch, fallback_limit: true }
          - { checksum: package-lock.json }
        target_paths:
          - node_modules

Cache Restoration Results:

The command groups restore results by cache, showing each attempted key and scope
in registry search order, including misses, policy denials and the selected hit.
Denied attempts include the matched rule name when available. Successful restores
identify the selected key and scope and whether the match was exact or a fallback.
An incomplete search is distinguished from a miss. Older registries may not
provide search diagnostics.`

type CacheRestoreConfig struct {
	GlobalConfig
	APIConfig
	CacheConfig
	DownloadTimeout time.Duration `cli:"download-timeout"`
	SaveOnSuccess   bool          `cli:"save-on-success"`
}

var CacheRestoreCommand = &cli.Command{
	Name:        "restore",
	Usage:       "Restores files from the cache",
	Description: cacheRestoreHelpDescription,
	Flags: slices.Concat(globalFlags(), apiFlags(), cacheFlags(), []cli.Flag{
		&cli.DurationFlag{
			Name:    "download-timeout",
			Usage:   "Shared download-active time limit across selected caches (Go duration; 0 disables)",
			Sources: cli.EnvVars("BUILDKITE_CACHE_RESTORE_DOWNLOAD_TIMEOUT"),
		},
		&cli.BoolFlag{
			Name:  "save-on-success",
			Usage: "Save the same caches after the command, if it succeeds",
		},
	}),
	Action: func(ctx context.Context, c *cli.Command) error {
		// Let downloads join their writers and remove temporary files when the
		// job is stopped, rather than exiting in the middle of a transfer.
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func(ctx context.Context) {
			<-ctx.Done()
			// Restore default handling so another signal can terminate stuck I/O.
			stop()
		}(ctx)
		ctx, cfg, l, _, done := setupLoggerAndConfig[CacheRestoreConfig](ctx, c)
		defer done()
		ctx, span := otel.Tracer("buildkite-agent").Start(ctx, "cache-restore")
		defer span.End()

		// Emit a Buildkite group header as raw job-log output so the cache
		// output is collapsed into its own de-emphasised group.
		fmt.Println("~~~ :package: Restoring cache...")

		apiCfg := loadAPIClientConfig(cfg, "AgentAccessToken")
		apiClient := api.NewClient(l, apiCfg)

		cacheConfigFile, err := resolveCacheConfigFile(cfg.CacheConfigFile)
		if err != nil {
			return err
		}

		if cfg.SaveOnSuccess {
			if err := registerSaveOnSuccess(ctx, cfg, cacheConfigFile); err != nil {
				if cfg.FailOnError {
					return err
				}
				l.Warnf("%v; continuing without failing the build", err)
			}
		}

		// Build cache configuration
		cacheCfg := cache.Config{
			Registry:               cfg.Registry,
			BucketURL:              cfg.BucketURL,
			CacheConfigFile:        cacheConfigFile,
			Names:                  cfg.Names,
			FailOnError:            cfg.FailOnError,
			Concurrency:            cfg.Concurrency,
			RestoreDownloadTimeout: cfg.DownloadTimeout,
		}

		// Perform cache restore (logging happens inside)
		if err := cache.RunRestore(ctx, l, apiClient, cacheCfg); err != nil {
			summary := fmt.Sprintf("Failed to restore %s from registry %q", cacheNames(cfg.Names), cfg.Registry)
			captureAgentError(ctx, l, "buildkite.cache_restore_failed", jobapi.CapturedErrorMessage(summary+": "+storageErrorText(err),
				jobapi.CapturedErrorMessage(summary+".", "Failed to restore caches.")))
			return err
		}
		return nil
	},
}

// registerSaveOnSuccess asks the job executor to save the caches this restore
// selected, with the same options, after the command if it succeeds.
func registerSaveOnSuccess(ctx context.Context, cfg CacheRestoreConfig, cacheConfigFile string) error {
	dir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("couldn't register caches to save on success: %w", err)
	}
	// Relative to dir, which the executor saves from.
	args := []string{
		"--cache-config-file", cacheConfigFile,
		"--registry", cfg.Registry,
		"--concurrency", strconv.Itoa(cfg.Concurrency),
	}
	if cfg.BucketURL != "" {
		args = append(args, "--cache-store-url", cfg.BucketURL)
	}
	// Forward false too, so it overrides BUILDKITE_AGENT_CACHE_FAIL_ON_ERROR in the job environment.
	args = append(args, "--cache-fail-on-error="+strconv.FormatBool(cfg.FailOnError))
	for _, name := range cfg.Names {
		args = append(args, "--name", name)
	}

	// The save runs in the job's environment, which lacks variables set only
	// for this command (e.g. CACHE_VERSION=v1 buildkite-agent cache restore),
	// so pass the values of every variable the selected caches read.
	caches, err := configuration.LoadFile(cacheConfigFile)
	if err != nil {
		return fmt.Errorf("couldn't register caches to save on success: %w", err)
	}
	env := make(map[string]string)
	for _, c := range caches {
		if len(cfg.Names) > 0 && !slices.Contains(cfg.Names, c.Name) {
			continue
		}
		for _, name := range c.EnvNames() {
			if value, ok := os.LookupEnv(name); ok {
				env[name] = value
			}
		}
	}

	client, err := jobapi.NewDefaultClient(ctx)
	if err == nil {
		err = client.CacheSaveCreate(ctx, dir, args, env)
	}
	if err != nil {
		return fmt.Errorf("couldn't register caches to save on success through the Job API: %w", err)
	}
	return nil
}
