package cache

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/logger"
	"github.com/dustin/go-humanize"
)

// Config holds the configuration for cache operations.
type Config struct {
	// Registry is the cache registry slug (URL path). "~" selects the cluster default.
	Registry string
	// BucketURL is the URL of the bucket (e.g., s3://bucket-name)
	BucketURL string
	// LocalDir optionally caches verified downloads by digest across restores.
	LocalDir string
	// CacheConfigFile is the path to the cache configuration YAML file
	CacheConfigFile string
	// Dir is the absolute directory relative target paths resolve against: the
	// working directory for the CLI.
	Dir string
	// Names is a list of cache names (if empty, processes all caches)
	Names []string
	// Concurrency is the number of concurrent cache operations
	Concurrency int
	// RestoreDownloadTimeout is a shared allowance for download-active wall time.
	// Zero disables it. Save and exec do not apply this policy.
	RestoreDownloadTimeout time.Duration
	// FailOnError makes a save/restore failure fatal (non-zero exit). When false
	// (the default) a failure is logged and skipped so a cache problem never
	// fails the build — a cache is an optimization, not a build input.
	FailOnError bool
	// Force replaces the entire cache at the same save address, without
	// merging files or bypassing registry access policies, even if an entry
	// already exists there.
	Force bool
	// Redact strips secrets from the command output cache exec saves.
	Redact Redactor
}

// cacheOps is the subset of *client used by saveWithClient and restoreWithClient.
// It exists so the dispatch loops can be tested with a fake.
type cacheOps interface {
	Save(ctx context.Context, cacheID string) (SaveResult, error)
	Restore(ctx context.Context, cacheID string) (RestoreResult, error)
	ListCaches() []configuration.Cache
}

// RunSave saves caches based on the provided configuration and logs results as
// each cache is processed.
func RunSave(ctx context.Context, l logger.Logger, apiClient *api.Client, cfg Config) error {
	c, cacheIDs, err := newClient(l, apiClient, cfg)
	if err != nil {
		return err
	}
	if c == nil {
		l.Infof("No caches defined in the cache configuration file, nothing to save")
		return nil
	}
	return saveWithClient(ctx, l, c, cacheIDs, cfg.Concurrency, cfg.FailOnError)
}

// RunRestore restores caches based on the provided configuration and logs results
// as each cache is processed.
func RunRestore(ctx context.Context, l logger.Logger, apiClient *api.Client, cfg Config) error {
	if cfg.RestoreDownloadTimeout < 0 {
		return fmt.Errorf("cache restore download timeout must not be negative")
	}
	c, cacheIDs, err := newClient(l, apiClient, cfg)
	if err != nil {
		return err
	}
	if c == nil {
		l.Infof("No caches defined in the cache configuration file, nothing to restore")
		return nil
	}
	if cfg.RestoreDownloadTimeout > 0 {
		c.downloadBudget = &downloadBudget{remaining: cfg.RestoreDownloadTimeout}
	}
	c.onProgress = func(cacheID, stage, message string, _, _ int) {
		l.WithFields(
			logger.StringField("cache_id", cacheID),
			logger.StringField("stage", stage),
			logger.StringField("message", message),
		).Debugf("Cache progress")
	}
	return restoreWithClient(ctx, l, c, cacheIDs, cfg.Concurrency, cfg.FailOnError)
}

// Restore restores caches into cfg.Dir in order and returns each one's result.
// Unlike RunRestore, it takes the cache definitions directly, doesn't log, and
// returns any failure whatever cfg.FailOnError says, so the caller decides how
// to report it. A failed restore may have changed its target paths. It stops at
// the first failure, returning the results up to and including that cache's.
func Restore(ctx context.Context, apiClient *api.Client, cfg Config, caches []configuration.Cache) ([]RestoreResult, error) {
	c, err := newLiteralClient(apiClient, cfg, caches)
	if err != nil {
		return nil, err
	}
	results := make([]RestoreResult, 0, len(caches))
	for _, cache := range caches {
		result, err := c.Restore(ctx, cache.Name)
		results = append(results, result)
		if err != nil {
			return results, fmt.Errorf("failed to restore cache %q: %w", cache.Name, err)
		}
	}
	return results, nil
}

// Save saves caches from cfg.Dir in order and returns each one's result, like
// Restore does for restores.
func Save(ctx context.Context, apiClient *api.Client, cfg Config, caches []configuration.Cache) ([]SaveResult, error) {
	c, err := newLiteralClient(apiClient, cfg, caches)
	if err != nil {
		return nil, err
	}
	results := make([]SaveResult, 0, len(caches))
	for _, cache := range caches {
		result, err := c.Save(ctx, cache.Name)
		results = append(results, result)
		if err != nil {
			return results, fmt.Errorf("failed to save cache %q: %w", cache.Name, err)
		}
	}
	return results, nil
}

// newLiteralClient returns a client for caches that reports no progress. Their
// names must be unique, and their keys and targets literal: templates read this
// process's environment and files, which needn't be the caller's.
func newLiteralClient(apiClient *api.Client, cfg Config, caches []configuration.Cache) (*client, error) {
	names := make(map[string]bool, len(caches))
	for _, cache := range caches {
		if names[cache.Name] {
			return nil, fmt.Errorf("%w: cache name %s is used more than once", ErrInvalidConfiguration, cache.Name)
		}
		names[cache.Name] = true
		for _, path := range cache.TargetPaths {
			if strings.Contains(path, "${") {
				return nil, fmt.Errorf("%w: cache %s requires literal target paths", ErrInvalidConfiguration, cache.Name)
			}
		}
		for _, part := range cache.CacheKey {
			if part.Source != configuration.SourceLiteral {
				return nil, fmt.Errorf("%w: cache %s has a %s key part, but only literal key parts are supported", ErrInvalidConfiguration, cache.Name, part.Source)
			}
		}
	}
	c, _, err := newClientWithCaches(logger.Discard, apiClient, cfg, caches)
	if err != nil {
		return nil, err
	}
	c.onProgress = nil
	return c, nil
}

// ListCaches returns all cache definitions configured on the client.
func (c *client) ListCaches() []configuration.Cache {
	return c.caches
}

// restoreWithClient performs the restore operation for the given cache IDs using the provided client.
func restoreWithClient(ctx context.Context, l logger.Logger, c cacheOps, cacheIDs []string, concurrency int, failOnError bool) error {
	if concurrency <= 0 {
		concurrency = runtime.GOMAXPROCS(0)
	}
	workerCount := min(concurrency, len(cacheIDs))

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	cacheIDsCh := make(chan string)
	var wg sync.WaitGroup

	for range workerCount {
		wg.Go(func() {
			for {
				select {
				case cacheID, open := <-cacheIDsCh:
					if !open {
						return
					}

					result, err := c.Restore(wctx, cacheID)
					if err != nil {
						// A restore that failed after cleaning/extracting target paths
						// leaves a partial workspace, which is not equivalent to a cache
						// miss, so it stays fatal even when fail-open.
						if failOnError || errors.Is(err, errRestoreMutatedTargets) {
							l.Warnf("%s", restoreReport(cacheID, result, err))
							cancel(fmt.Errorf("failed to restore cache %q: %w", cacheID, err))
							return
						}
						if wctx.Err() != nil {
							// Batch is being torn down (context cancelled); stop quietly.
							return
						}
						// Fail-open: a restore that failed before touching the target
						// paths is equivalent to a cache miss, so warn and carry on
						// rather than failing the build.
						l.Warnf("%s; continuing without failing the build", restoreReport(cacheID, result, err))
						continue
					}

					l.Infof("%s", restoreReport(cacheID, result, nil))
					if result.CacheRestored {
						l.WithFields(
							logger.StringField("cache_id", cacheID),
							logger.StringField("cache_key", result.Key),
							logger.StringField("fallback_used", fmt.Sprintf("%t", result.FallbackUsed)),
							logger.StringField("total_duration", formatCacheDuration(result.TotalDuration)),
							logger.StringField("transfer_duration", formatCacheDuration(result.Transfer.Duration)),
							logger.StringField("cleanup_duration", formatCacheDuration(result.CleanupDuration)),
							logger.StringField("archive_duration", formatCacheDuration(result.Archive.Duration)),
							logger.StringField("backend", result.Transfer.Backend),
							logger.StringField("archive_size", humanize.Bytes(uint64(result.Archive.Size))),
							logger.StringField("written_bytes", humanize.Bytes(uint64(result.Archive.WrittenBytes))),
							logger.StringField("written_entries", fmt.Sprintf("%d", result.Archive.WrittenEntries)),
							logger.StringField("compression_ratio", fmt.Sprintf("%.2f", result.Archive.CompressionRatio)),
							logger.StringField("transfer_speed", fmt.Sprintf("%.2fMB/s", result.Transfer.TransferSpeed)),
							logger.IntField("part_count", result.Transfer.PartCount),
							logger.IntField("concurrency", result.Transfer.Concurrency),
						).Debugf("Cache restored")
					}

				case <-wctx.Done():
					return
				}
			}
		})
	}

sendLoop:
	for _, cacheID := range cacheIDs {
		select {
		case cacheIDsCh <- cacheID:
		case <-wctx.Done():
			break sendLoop
		}
	}
	close(cacheIDsCh)

	wg.Wait()

	if err := context.Cause(wctx); err != nil {
		return err
	}

	return nil
}

// saveWithClient performs the save operation for the given cache IDs using the provided client.
func saveWithClient(ctx context.Context, l logger.Logger, c cacheOps, cacheIDs []string, concurrency int, failOnError bool) error {
	if concurrency <= 0 {
		concurrency = runtime.GOMAXPROCS(0)
	}
	workerCount := min(concurrency, len(cacheIDs))

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	cacheIDsCh := make(chan string)
	var wg sync.WaitGroup

	for range workerCount {
		wg.Go(func() {
			for {
				select {
				case cacheID, open := <-cacheIDsCh:
					if !open {
						return
					}

					l.Infof("Saving cache: %s", cacheID)
					result, err := c.Save(wctx, cacheID)
					if err != nil {
						if failOnError {
							cancel(fmt.Errorf("failed to save cache %q: %w", cacheID, err))
							return
						}
						if wctx.Err() != nil {
							// Batch is being torn down (context cancelled); stop quietly.
							return
						}
						// Fail-open: the build's work is already done, so a failed save
						// only costs a future cache hit. Warn and carry on rather than
						// failing the build.
						l.WithFields(
							logger.StringField("cache_id", cacheID),
							logger.StringField("error", err.Error()),
						).Warnf("Failed to save cache; continuing without failing the build")
						continue
					}

					logSaveResult(l, cacheID, result)

				case <-wctx.Done():
					return
				}
			}
		})
	}

sendLoop:
	for _, cacheID := range cacheIDs {
		select {
		case cacheIDsCh <- cacheID:
		case <-wctx.Done():
			break sendLoop
		}
	}
	close(cacheIDsCh)

	wg.Wait()

	if err := context.Cause(wctx); err != nil {
		return err
	}

	return nil
}

func logSaveResult(l logger.Logger, cacheID string, result SaveResult) {
	switch {
	case result.UploadSkipped:
		fields := []logger.Field{
			logger.StringField("cache_id", cacheID),
			logger.StringField("cache_key", result.Key),
		}
		if result.TotalDuration > 0 {
			fields = append(fields, logger.StringField("total_duration", formatCacheDuration(result.TotalDuration)))
		}
		if result.Archive.Duration > 0 {
			fields = append(fields, logger.StringField("archive_duration", formatCacheDuration(result.Archive.Duration)))
		}
		fields = append(fields, logger.StringField("archive_size", humanize.Bytes(uint64(result.Archive.Size))))
		if result.Archive.WrittenBytes > 0 {
			fields = append(fields, logger.StringField("written_bytes", humanize.Bytes(uint64(result.Archive.WrittenBytes))))
		}
		if result.Archive.WrittenEntries > 0 {
			fields = append(fields, logger.StringField("written_entries", fmt.Sprintf("%d", result.Archive.WrittenEntries)))
		}
		l.WithFields(fields...).Infof("Cache saved (archive already in store, upload skipped)")
	case result.CacheEntryCreated:
		fields := []logger.Field{
			logger.StringField("cache_id", cacheID),
			logger.StringField("cache_key", result.Key),
		}
		if result.TotalDuration > 0 {
			fields = append(fields, logger.StringField("total_duration", formatCacheDuration(result.TotalDuration)))
		}
		if result.Archive.Duration > 0 {
			fields = append(fields, logger.StringField("archive_duration", formatCacheDuration(result.Archive.Duration)))
		}
		if result.Transfer != nil && result.Transfer.Duration > 0 {
			fields = append(fields, logger.StringField("transfer_duration", formatCacheDuration(result.Transfer.Duration)))
		}
		fields = append(fields,
			logger.StringField("archive_size", humanize.Bytes(uint64(result.Archive.Size))),
			logger.StringField("written_bytes", humanize.Bytes(uint64(result.Archive.WrittenBytes))),
			logger.StringField("written_entries", fmt.Sprintf("%d", result.Archive.WrittenEntries)),
			logger.StringField("compression_ratio", fmt.Sprintf("%.2f", result.Archive.CompressionRatio)),
		)
		if result.Transfer != nil {
			fields = append(fields,
				logger.StringField("transfer_speed", fmt.Sprintf("%.2fMB/s", result.Transfer.TransferSpeed)),
				logger.IntField("part_count", result.Transfer.PartCount),
				logger.IntField("concurrency", result.Transfer.Concurrency),
			)
			if result.Transfer.Backend != "" {
				fields = append(fields, logger.StringField("backend", result.Transfer.Backend))
			}
		}
		l.WithFields(fields...).Infof("Cache saved")
	default:
		fields := []logger.Field{
			logger.StringField("cache_id", cacheID),
			logger.StringField("cache_key", result.Key),
		}
		if result.TotalDuration > 0 {
			fields = append(fields, logger.StringField("total_duration", formatCacheDuration(result.TotalDuration)))
		}
		l.WithFields(fields...).Infof("Cache already exists, not saving")
	}
}
