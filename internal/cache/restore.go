package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/archive"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/internal/cache/store"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// errRestoreMutatedTargets marks a restore failure that happened after the
// target paths were cleaned or extraction had begun, leaving the workspace in a
// partial state. Unlike a pre-mutation failure it is not equivalent to a cache
// miss, so it stays fatal even when cache errors are otherwise fail-open —
// continuing would run the build against half-restored targets.
var errRestoreMutatedTargets = errors.New("cache restore failed after modifying target paths")

// restoreCleanupError preserves the filesystem cause and fatal mutation marker.
// ENOTEMPTY is consistent with a concurrent writer, not proof of one: do not
// retry destructive cleanup or tell the user their original files are intact.
func restoreCleanupError(configured, resolved string, err error) error {
	detail := ""
	if errors.Is(err, syscall.ENOTEMPTY) {
		detail = "; a directory remained non-empty during cleanup, possibly because another process is writing to the target; use a job-private target or ensure exclusive access for the entire time the cache is in use"
	}
	return errors.Join(errRestoreMutatedTargets, fmt.Errorf(
		"failed to clean target_path %q (resolved to %q): %w%s; extraction was not started, but target paths may already have been modified",
		configured, resolved, err, detail))
}

// Restore restores a cache from storage by ID.
//
// The function performs the following workflow:
//  1. Validates the cache configuration
//  2. Checks if the cache exists (tries exact key, then fallback keys)
//  3. Fetches and verifies the archive from the local cache directory or the configured store
//  4. Extracts files to their original paths
//  5. Cleans up temporary files
//
// If no matching cache is found (including fallback keys), the function returns
// early with CacheRestored=false. This is not an error condition.
//
// The operation respects context cancellation and will stop immediately when
// ctx is cancelled, cleaning up any temporary resources (downloaded archives).
//
// Transient API errors (429, 5xx, connection reset/timeout/EOF) on
// CacheEntryRetrieve are retried automatically per api.IsRetryable.
// Non-retryable errors (4xx other than 429) cause the operation to fail
// immediately.
//
// Progress callbacks (if configured) are invoked at each stage with the
// following stages: "validating", "checking_exists", "downloading", "extracting",
// "complete".
//
// Returns RestoreResult with detailed metrics, or an error if the operation failed.
//
// Use RestoreResult.CacheHit to check if the exact key matched, and
// RestoreResult.FallbackUsed to check if a fallback key was used.
//
// Example:
//
//	result, err := cacheClient.Restore(ctx, "node_modules")
//	if err != nil {
//	    log.Fatalf("Cache restore failed: %v", err)
//	}
//	if !result.CacheRestored {
//	    log.Printf("Cache miss for key: %s", result.Key)
//	} else if result.FallbackUsed {
//	    log.Printf("Restored from fallback key: %s", result.Key)
//	} else {
//	    log.Printf("Cache hit: %s (%.2f MB)", result.Key, float64(result.Archive.Size)/(1024*1024))
//	}
func (c *client) Restore(ctx context.Context, cacheID string) (RestoreResult, error) {
	tracer := otel.Tracer("github.com/buildkite/agent/v4/internal/cache")
	ctx, span := tracer.Start(ctx, "Client.Restore")
	defer span.End()

	span.SetAttributes(
		attribute.String("cache.id", cacheID),
		attribute.String("cache.platform", c.platform),
	)

	startTime := time.Now()
	result := RestoreResult{}

	// Find the cache configuration
	cacheConfig, err := c.findCache(cacheID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to find cache configuration")
		return result, err
	}

	cacheKey, err := c.resolveCacheKey(cacheConfig)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to resolve cache key")
		return result, fmt.Errorf("failed to resolve cache key: %w", err)
	}
	result.Key = displayCacheKey(cacheKey)

	ifEmpty := cacheConfig.RestoreMode == configuration.RestoreModeIfEmpty
	if ifEmpty {
		populated, err := firstPopulatedTarget(cacheConfig.TargetPaths, c.dir)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to inspect target path")
			return result, err
		}
		if populated != "" {
			result.NotRestoredReason = fmt.Sprintf("Cache not restored: target_paths %s is not empty (restore_mode: if-empty)", populated)
			span.SetStatus(codes.Ok, "cache not restored (target not empty)")
			return result, nil
		}
	}

	span.SetAttributes(
		attribute.String("cache.id", cacheID),
		attribute.String("cache.registry", c.registry),
		attribute.Int("cache.target_paths_count", len(cacheConfig.TargetPaths)),
		attribute.Int("cache.key_parts_count", len(cacheKey)),
	)

	c.callProgress(cacheID, "validating", "Validating cache configuration", 0, 0)

	c.callProgress(cacheID, "checking_exists", "Checking if cache exists", 0, 0)

	var (
		retrieveResp api.CacheEntryRetrieveResp
		exists       bool
	)

	// Cache restore is latency-sensitive: it runs at the start of a job and
	// blocks forward progress, so transient failures should retry quickly
	// After newRetrier's ~5 attempts (~3.4s wall-clock),
	// treat repeated failures as a cache miss.
	_, _, err = api.Retry(ctx, newRetrier(), slogWarnf("cache retrieve failed, retrying"), func(ctx context.Context) (struct{}, *api.Response, error) {
		var (
			resp *api.Response
			err  error
		)
		retrieveResp, exists, resp, err = c.api.CacheEntryRetrieve(ctx, c.registry, api.CacheEntryRetrieveReq{
			TargetPaths: cacheConfig.TargetPaths,
			CacheKey:    cacheKey,
		})
		return struct{}{}, resp, err
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to retrieve cache")
		return result, fmt.Errorf("failed to retrieve cache: %w", err)
	}
	result.Diagnostics = retrieveResp.RestoreDiagnostics

	if !exists {
		// Cache miss
		result.CacheHit = false
		result.CacheRestored = false
		result.TotalDuration = time.Since(startTime)
		span.SetAttributes(
			attribute.Bool("cache.hit", false),
			attribute.Bool("cache.restored", false),
			attribute.Int64("cache.duration_ms", result.TotalDuration.Milliseconds()),
		)
		span.SetStatus(codes.Ok, "cache miss")
		c.callProgress(cacheID, "complete", "Cache not restored", 0, 0)
		return result, nil
	}

	// Cache found (either exact match or fallback)
	result.FallbackUsed = retrieveResp.Fallback
	result.CacheHit = !retrieveResp.Fallback
	result.ExpiresAt = retrieveResp.ExpiresAt
	result.Key = displayCacheKey(retrieveResp.CacheKey)
	result.Scopes = retrieveResp.Scopes

	span.SetAttributes(
		attribute.Bool("cache.fallback_used", result.FallbackUsed),
		attribute.String("cache.matched_key", result.Key),
	)

	// Validate the cache store configuration (e.g. BUILDKITE_AGENT_CACHE_STORE_URL
	// is set for the S3 store) before attempting a download.
	if err := validateCacheStore(retrieveResp.Store, c.bucketURL); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "invalid cache store configuration")
		return result, fmt.Errorf("invalid cache store configuration: %w", err)
	}

	c.callProgress(cacheID, "downloading", "Downloading cache archive", 0, 0)

	// Download cache
	tmpDir, archiveFile, transferInfo, err := c.downloadCache(ctx, retrieveResp, c.bucketURL)
	if err != nil {
		if errors.Is(err, errDownloadTimeout) {
			result.TotalDuration = time.Since(startTime)
			span.SetAttributes(attribute.Bool("cache.download_timed_out", true))
		}
		if errors.Is(err, store.ErrBlobNotFound) {
			slog.Warn("cache blob missing, treating as miss and invalidating entry",
				"cache_id", cacheID, "err", err)
			invalidated := c.invalidateStaleEntry(ctx, retrieveResp)
			// The blob is gone, so nothing was restored: clear the hit/fallback
			// state set earlier so callers and the span reflect a clean miss.
			result.CacheHit = false
			result.FallbackUsed = false
			result.CacheRestored = false
			result.TotalDuration = time.Since(startTime)
			span.SetAttributes(
				attribute.Bool("cache.hit", false),
				attribute.Bool("cache.restored", false),
				attribute.Bool("cache.invalidated", invalidated),
			)
			span.SetStatus(codes.Ok, "cache miss (missing blob)")
			result.NotRestoredReason = missCompleteMessage("missing blob", invalidated)
			c.callProgress(cacheID, "complete", result.NotRestoredReason, 0, 0)
			return result, nil
		}
		if errors.Is(err, ErrDigestMismatch) {
			// The blob doesn't match its fingerprint. downloadCache verified this
			// before any target folder was touched, so existing files are intact.
			// The blob will never verify, so expire the entry and let the build
			// continue with a clean miss. A subsequent save re-uploads unless the
			// stored blob has the same size as the new archive, in which case save
			// skips the upload and the bad blob stays until it expires (restore
			// never refreshes its retention, as it never verifies).
			slog.Warn("cache blob digest mismatch, treating as miss and invalidating entry",
				"cache_id", cacheID, "err", err)
			invalidated := c.invalidateStaleEntry(ctx, retrieveResp)
			result.CacheHit = false
			result.FallbackUsed = false
			result.CacheRestored = false
			result.TotalDuration = time.Since(startTime)
			span.SetAttributes(
				attribute.Bool("cache.hit", false),
				attribute.Bool("cache.restored", false),
				attribute.Bool("cache.digest_mismatch", true),
				attribute.Bool("cache.invalidated", invalidated),
			)
			span.SetStatus(codes.Ok, "cache miss (digest mismatch)")
			result.NotRestoredReason = missCompleteMessage("blob digest mismatch", invalidated)
			c.callProgress(cacheID, "complete", result.NotRestoredReason, 0, 0)
			return result, nil
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to download cache")
		return result, fmt.Errorf("failed to download cache: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	// Populate transfer metrics
	result.Transfer = TransferMetrics{
		BytesTransferred: transferInfo.BytesTransferred,
		TransferSpeed:    transferInfo.TransferSpeed,
		Duration:         transferInfo.Duration,
		RequestID:        transferInfo.RequestID,
		PartCount:        transferInfo.PartCount,
		Concurrency:      transferInfo.Concurrency,
	}

	// Check the archive is a readable format before touching the filesystem.
	if err := archive.Validate(archiveFile, transferInfo.BytesTransferred); err != nil {
		// A bad cache must never block a build: an unrecognized or otherwise
		// unreadable archive degrades to a miss and invalidates the entry
		// (targets untouched — this runs before cleaning).
		unrecognized := errors.Is(err, archive.ErrUnrecognizedFormat)
		slog.Warn("cache archive failed verification, treating as miss and invalidating entry",
			"cache_id", cacheID, "unrecognized_format", unrecognized, "err", err)
		invalidated := c.invalidateStaleEntry(ctx, retrieveResp)
		result.CacheHit = false
		result.FallbackUsed = false
		result.CacheRestored = false
		result.TotalDuration = time.Since(startTime)
		span.SetAttributes(
			attribute.Bool("cache.hit", false),
			attribute.Bool("cache.restored", false),
			attribute.Bool("cache.unrecognized_format", unrecognized),
			attribute.Bool("cache.invalidated", invalidated),
		)
		span.SetStatus(codes.Ok, "cache miss (archive failed verification)")
		result.NotRestoredReason = missCompleteMessage("archive failed verification", invalidated)
		c.callProgress(cacheID, "complete", result.NotRestoredReason, 0, 0)
		return result, nil
	}

	// Portable anchors (~, .) re-resolve here, so targets that didn't overlap at
	// save can converge (e.g. "~/cache" and "/home/b/cache" when HOME=/home/b).
	// Re-check the resolved paths and soft-fail before touching the filesystem.
	resolvedTargets := make([]string, len(cacheConfig.TargetPaths))
	for i, path := range cacheConfig.TargetPaths {
		resolved, err := archive.ResolveConfigPath(path, c.dir)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to resolve target path")
			return result, fmt.Errorf("failed to resolve target path %q: %w", path, err)
		}
		resolvedTargets[i] = resolved
	}
	if a, b, ok := archive.OverlappingPaths(resolvedTargets); ok {
		slog.Warn("configured cache targets overlap after re-resolving anchors, treating as miss",
			"cache_id", cacheID, "target_a", cacheConfig.TargetPaths[a], "target_b", cacheConfig.TargetPaths[b])
		result.CacheHit = false
		result.FallbackUsed = false
		result.CacheRestored = false
		result.TotalDuration = time.Since(startTime)
		span.SetAttributes(
			attribute.Bool("cache.hit", false),
			attribute.Bool("cache.restored", false),
			attribute.Bool("cache.targets_overlap", true),
		)
		span.SetStatus(codes.Ok, "cache miss (targets overlap at restore)")
		result.NotRestoredReason = "Cache not restored (targets overlap at restore)"
		c.callProgress(cacheID, "complete", result.NotRestoredReason, 0, 0)
		return result, nil
	}

	// Reject unsafe mount layouts for every target before cleaning any of them.
	for _, path := range resolvedTargets {
		if _, err := cleanupMount(path); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to inspect cache target")
			return result, fmt.Errorf("failed to inspect cache target %q: %w", path, err)
		}
	}

	c.callProgress(cacheID, "cleaning", "Cleaning paths", 0, 0)

	cleanupStart := time.Now()

	// An if-empty target had nothing to remove when checked, and removing it now
	// could delete files another job sharing it has since written.
	toClean := cacheConfig.TargetPaths
	if ifEmpty {
		toClean = nil
	}
	for _, path := range toClean {
		// Resolve exactly as save/restore matching does.
		extractedPath, err := archive.ResolveConfigPath(path, c.dir)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to resolve target path")
			return result, errors.Join(errRestoreMutatedTargets, fmt.Errorf("failed to resolve target path %q: %w", path, err))
		}

		slog.Debug("cleaning path", "path", path, "extractedPath", extractedPath)

		if err := cleanPath(ctx, extractedPath, c.dir); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to clean path")
			return result, restoreCleanupError(path, extractedPath, err)
		}
	}

	cleanupMs := time.Since(cleanupStart).Milliseconds()

	c.callProgress(cacheID, "extracting", "Extracting files from cache", 0, int(transferInfo.BytesTransferred))

	// Extract files
	archiveInfo, err := c.extractCache(ctx, archiveFile, transferInfo.BytesTransferred, cacheConfig.TargetPaths)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to extract cache")
		return result, errors.Join(errRestoreMutatedTargets, fmt.Errorf("failed to extract cache: %w", err))
	}

	// Populate archive metrics
	result.Archive = ArchiveMetrics{
		Size:             archiveInfo.Size,
		WrittenBytes:     archiveInfo.WrittenBytes,
		WrittenEntries:   archiveInfo.WrittenEntries,
		CompressionRatio: float64(archiveInfo.WrittenBytes) / float64(archiveInfo.Size),
		Duration:         archiveInfo.Duration,
		Paths:            cacheConfig.TargetPaths,
	}

	result.CacheRestored = true

	// The restore is now fully verified (downloaded, digest-checked, and
	// extracted) — confirm it with the server so retention refreshes off a
	// restore that's actually known to be good.
	stats := &api.CacheStats{
		Backend:           transferInfo.Backend,
		TotalMs:           time.Since(startTime).Milliseconds(),
		ArchiveMs:         archiveInfo.Duration.Milliseconds(),
		TransferMs:        transferInfo.Duration.Milliseconds(),
		CleanupMs:         &cleanupMs,
		CompressedBytes:   archiveInfo.Size,
		UncompressedBytes: archiveInfo.WrittenBytes,
		EntryCount:        archiveInfo.WrittenEntries,
		PartCount:         transferInfo.PartCount,
		Concurrency:       transferInfo.Concurrency,
	}
	confirmed := c.confirmRestoreSucceeded(ctx, retrieveResp, stats)
	result.TotalDuration = time.Since(startTime)

	// Add result attributes to span
	span.SetAttributes(
		attribute.Bool("cache.hit", result.CacheHit),
		attribute.Bool("cache.restored", result.CacheRestored),
		attribute.Bool("cache.confirmed", confirmed),
		attribute.Int64("cache.archive_size_bytes", result.Archive.Size),
		attribute.Int64("cache.written_bytes", result.Archive.WrittenBytes),
		attribute.Int64("cache.written_entries", result.Archive.WrittenEntries),
		attribute.Float64("cache.compression_ratio", result.Archive.CompressionRatio),
		attribute.Int64("cache.transfer_bytes", result.Transfer.BytesTransferred),
		attribute.Float64("cache.transfer_speed_mbps", result.Transfer.TransferSpeed),
		attribute.Int64("cache.duration_ms", result.TotalDuration.Milliseconds()),
	)
	span.SetStatus(codes.Ok, "cache restored successfully")

	c.callProgress(cacheID, "complete", "Cache restored successfully", 0, 0)

	return result, nil
}

func displayCacheKey(key []api.CacheKeyPart) string {
	parts := make([]string, len(key))
	for i, part := range key {
		parts[i] = part.Value
	}
	return strings.Join(parts, "-")
}

// invalidateStaleEntry uses the retrieve response to expire a cache entry whose
// blob is missing or fails digest verification, so a subsequent save recreates it.
// The expire is conditional on the retrieved upload ID, so an entry re-saved
// by another job since the retrieve is left alone.
// Returns whether an entry was actually deleted — a successful (2xx) call can
// still be an idempotent no-op, which must not be reported as invalidated.
func (c *client) invalidateStaleEntry(ctx context.Context, retrieveResp api.CacheEntryRetrieveResp) bool {
	if len(retrieveResp.TargetPaths) == 0 || len(retrieveResp.CacheKey) == 0 {
		slog.Warn("cannot invalidate stale cache entry: retrieve response missing resolved address")
		return false
	}

	req := api.CacheEntryExpireReq{
		TargetPaths: retrieveResp.TargetPaths,
		CacheKey:    retrieveResp.CacheKey,
		Scopes:      retrieveResp.Scopes,
		UploadID:    retrieveResp.UploadID,
	}
	expireResp, _, err := api.Retry(ctx, newRetrier(), slogWarnf("cache entry invalidation failed, retrying"), func(ctx context.Context) (api.CacheEntryExpireResp, *api.Response, error) {
		return c.api.CacheEntryExpire(ctx, c.registry, req)
	})
	if err != nil {
		slog.Warn("cache entry invalidation failed", "registry", c.registry, "err", err)
		return false
	}
	return expireResp.Existed
}

// confirmRestoreTimeout bounds the entire confirmRestoreSucceeded retry loop.
// Confirmation is best-effort and non-essential to a successful restore, so it
// must not be allowed to hold up job startup for anywhere near the API
// client's per-attempt timeout multiplied by roko's max attempts.
//
// A var, not a const, so tests can shrink it to exercise deadline behaviour
// without waiting out the real timeout.
var confirmRestoreTimeout = 5 * time.Second

// confirmRestoreSucceeded tells the server this restore's blob was verified,
// so the registry can safely refresh the entry's retention now rather than
// when retrieve first served it, before the blob was known to be good.
//
// Skipped for a fallback match — mirrors the backend's own (now-removed)
// `unless entry_result.fallback_used?` bump guard: a fallback hit means the
// entry was saved under a shorter key sequence, and refreshing it would
// reset the clock on an entry the caller didn't explicitly target.
//
// Best-effort: never fails the build. The whole retry loop is bounded by
// confirmRestoreTimeout, not just each individual attempt — retrieve's exact-match
// success path (unlike the failure path invalidateStaleEntry handles) runs on
// every cache hit, so a network partition here must not be able to stall an
// otherwise-successful, latency-sensitive restore by using up 5 full client
// timeouts.
func (c *client) confirmRestoreSucceeded(ctx context.Context, retrieveResp api.CacheEntryRetrieveResp, stats *api.CacheStats) bool {
	if retrieveResp.Fallback {
		return false
	}
	if len(retrieveResp.TargetPaths) == 0 || len(retrieveResp.CacheKey) == 0 {
		slog.Warn("cannot confirm cache restore: retrieve response missing resolved address")
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, confirmRestoreTimeout)
	defer cancel()

	req := api.CacheEntryConfirmReq{
		TargetPaths: retrieveResp.TargetPaths,
		CacheKey:    retrieveResp.CacheKey,
		Scopes:      retrieveResp.Scopes,
		UploadID:    retrieveResp.UploadID,
		Stats:       stats,
	}
	_, _, err := api.Retry(ctx, newRetrier(), slogWarnf("cache restore confirmation failed, retrying"), func(ctx context.Context) (api.CacheEntryConfirmResp, *api.Response, error) {
		return c.api.CacheEntryConfirm(ctx, c.registry, req)
	})
	if err != nil {
		slog.Warn("cache restore confirmation failed", "registry", c.registry, "err", err)
		return false
	}
	return true
}

// missCompleteMessage builds the progress text for a stale-entry miss,
// distinguishing an actual deletion from a no-op so callers aren't told an
// entry was invalidated when it wasn't. A no-op usually means another job
// already removed or re-saved the entry; a failed expire logs its own warning.
func missCompleteMessage(reason string, invalidated bool) string {
	if invalidated {
		return fmt.Sprintf("Cache miss (%s, invalidated stale entry)", reason)
	}
	return fmt.Sprintf("Cache miss (%s, entry may already have been removed or replaced by a newer save)", reason)
}

// downloadCache downloads a cache archive from storage
func (c *client) downloadCache(ctx context.Context, retrieveResp api.CacheEntryRetrieveResp, bucketURL string) (tmpDir, archiveFile string, transferInfo *store.TransferInfo, err error) {
	tracer := otel.Tracer("github.com/buildkite/agent/v4/internal/cache")
	ctx, span := tracer.Start(ctx, "Client.downloadCache")
	defer span.End()

	// Content-addressed storage: the object name is the blob digest.
	//
	//Currently, a save always produces a single archive, so an entry has exactly one
	// blob and we download blobs[0]. The blobs field is an array to leave room
	// for content-defined chunking later (one entry → many chunk-blobs)
	if len(retrieveResp.Blobs) == 0 {
		return "", "", nil, fmt.Errorf("cache entry has no blobs to download")
	}
	digest := retrieveResp.Blobs[0].Digest

	span.SetAttributes(
		attribute.String("cache.store_type", retrieveResp.Store),
		attribute.String("cache.object_name", digest.Value),
	)

	// Create blob store
	blobStore, err := store.NewBlobStore(ctx, retrieveResp.Store, bucketURL)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to create blob store")
		return "", "", nil, fmt.Errorf("failed to create blob store: %w", err)
	}

	// Create temporary directory
	tmpDir, err = os.MkdirTemp("", "zstash-restore")
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to create temp directory")
		return "", "", nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	// MkdirTemp gives each download its own directory, so a fixed filename is safe
	// for concurrent restores and keeps API-supplied paths out of the destination.
	archiveFile = filepath.Join(tmpDir, "archive")

	// verifyBlobDigest skips unknown algorithms. Never trust or populate a
	// shared directory with bytes we can't verify against the registry.
	if c.localDir == "" || digest.Algorithm != "sha256" {
		transferInfo, err = c.downloadVerified(ctx, blobStore, digest, archiveFile)
	} else {
		transferInfo, err = c.readThrough(ctx, blobStore, digest, archiveFile)
	}
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		span.RecordError(err)
		if errors.Is(err, errDownloadTimeout) {
			span.SetAttributes(attribute.Bool("cache.download_timed_out", true))
		}
		if errors.Is(err, ErrDigestMismatch) {
			span.SetAttributes(attribute.Bool("cache.digest_mismatch", true))
		}
		span.SetStatus(codes.Error, "cache download or verification failed")
		return "", "", nil, err
	}
	if transferInfo.Backend == "" {
		transferInfo.Backend = store.BackendName(retrieveResp.Store, bucketURL)
	}
	span.SetAttributes(
		attribute.String("cache.backend", transferInfo.Backend),
		attribute.Int64("cache.bytes_transferred", transferInfo.BytesTransferred),
		attribute.Float64("cache.transfer_speed_mbps", transferInfo.TransferSpeed),
		attribute.String("cache.request_id", transferInfo.RequestID),
	)

	// Refresh the remote blob even when the local cache directory served the download.
	maybeRefreshRetention(ctx, blobStore, retrieveResp.Fallback, digest.Value, time.Duration(retrieveResp.RetentionDays)*24*time.Hour)
	span.SetStatus(codes.Ok, "download completed")
	return tmpDir, archiveFile, transferInfo, nil
}

func (c *client) readThrough(ctx context.Context, remote store.Blob, digest api.CacheDigest, dest string) (*store.TransferInfo, error) {
	local, err := store.NewLocalFileBlobDir(c.localDir)
	if err != nil {
		slog.Warn("cannot open local cache, using remote store", "err", err)
		return c.downloadVerified(ctx, remote, digest, dest)
	}
	info, err := c.downloadVerified(ctx, local, digest, dest)
	if err == nil {
		info.Backend = "local"
		return info, nil
	}
	// Cancellation and the shared download deadline apply to both tiers.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errDownloadTimeout) {
		return nil, err
	}
	if !errors.Is(err, store.ErrBlobNotFound) {
		slog.Warn("local cache read failed, using remote store", "object", digest.Value, "err", err)
		if errors.Is(err, ErrDigestMismatch) {
			if err := local.Remove(digest.Value); err != nil {
				slog.Warn("failed to remove corrupt local blob", "err", err)
			}
		}
		// A failed digest check leaves the private download in place.
		_ = os.Remove(dest)
	}
	info, err = c.downloadVerified(ctx, remote, digest, dest)
	if err != nil {
		return nil, err
	}
	if _, err := local.Upload(ctx, dest, digest.Value, 0); err != nil {
		slog.Warn("failed to populate local cache", "object", digest.Value, "err", err)
	}
	return info, nil
}

func (c *client) downloadVerified(ctx context.Context, blobStore store.Blob, digest api.CacheDigest, archiveFile string) (*store.TransferInfo, error) {
	// Only the transfer consumes the shared budget. The stores synchronously
	// join their writers before returning, including on cancellation.
	downloadCtx, release := c.downloadBudget.start(ctx)
	var transferInfo *store.TransferInfo
	err := downloadCtx.Err()
	if err == nil {
		transferInfo, err = blobStore.Download(downloadCtx, digest.Value, archiveFile)
	}
	// A final filesystem write/close can outlast cancellation yet return nil.
	// Check before release, which itself cancels this download-only context.
	if err == nil {
		err = downloadCtx.Err()
	}
	timedOut := errors.Is(context.Cause(downloadCtx), errDownloadTimeout) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
	release()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err() // Job cancellation is never an optional download timeout.
		} else if timedOut {
			err = errDownloadTimeout
			slog.Warn("cache download timed out; existing targets left untouched", "object", digest.Value)
		}
		return nil, fmt.Errorf("failed to download cache: %w", err)
	}
	if err := verifyBlobDigest(ctx, archiveFile, digest); err != nil {
		return nil, err
	}
	return transferInfo, nil
}

// maybeRefreshRetention extends key's retention via blobStore, unless
// fallback is true — a fallback hit means the entry was saved under a
// shorter key sequence, and refreshing it would reset the clock on a blob
// the caller didn't explicitly target (mirrors the backend's
// `unless entry_result.fallback_used?` TTL-bump guard).
func maybeRefreshRetention(ctx context.Context, blobStore store.Blob, fallback bool, key string, retention time.Duration) {
	refresher, ok := blobStore.(store.RetentionRefresher)
	if !ok || fallback {
		return
	}
	refresher.RefreshRetention(ctx, key, retention)
}

// extractCache extracts files from a cache archive
func (c *client) extractCache(ctx context.Context, archiveFile string, archiveSize int64, paths []string) (*archive.ArchiveInfo, error) {
	tracer := otel.Tracer("github.com/buildkite/agent/v4/internal/cache")
	ctx, span := tracer.Start(ctx, "Client.extractCache")
	defer span.End()

	span.SetAttributes(
		attribute.String("cache.archive_file", archiveFile),
		attribute.Int64("cache.archive_size_bytes", archiveSize),
		attribute.Int("cache.paths_count", len(paths)),
	)

	// Open archive file
	archiveFileHandle, err := os.Open(archiveFile)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to open archive file")
		return nil, fmt.Errorf("failed to open archive file: %w", err)
	}
	defer func() { _ = archiveFileHandle.Close() }()

	// Extract files
	archiveInfo, err := archive.ExtractFiles(ctx, archiveFileHandle, archiveSize, paths, c.dir)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to extract archive")
		return nil, fmt.Errorf("failed to extract archive: %w", err)
	}

	span.SetAttributes(
		attribute.Int64("cache.written_bytes", archiveInfo.WrittenBytes),
		attribute.Int64("cache.written_entries", archiveInfo.WrittenEntries),
	)
	span.SetStatus(codes.Ok, "extraction completed")

	return archiveInfo, nil
}

// cleanPath removes a directory tree for a configured cache path, preserving
// Linux mount roots while removing their contents.
// It handles Go module cache directories that have 0555 permissions by
// making them writable before removal. workDir is the job's working
// directory, which it never removes.
func cleanPath(ctx context.Context, dir, workDir string) error {
	if dir == "" {
		return fmt.Errorf("cleanPath: empty directory path")
	}

	clean := filepath.Clean(dir)

	// Cheap lexical guards for degenerate spellings.
	if clean == "." || clean == string(os.PathSeparator) {
		return fmt.Errorf("cleanPath: refusing to remove %q", clean)
	}
	if runtime.GOOS == "windows" {
		if len(clean) == 3 && clean[1] == ':' && clean[2] == '\\' {
			return fmt.Errorf("cleanPath: refusing to remove drive root %q", clean)
		}
		// UNC share root (\\server\share): filepath.Clean leaves it equal to the
		// volume name with no trailing separator, so the drive-root check above
		// misses it — reject it so cleanup never recurses the whole share.
		if vol := filepath.VolumeName(clean); vol != "" && clean == vol {
			return fmt.Errorf("cleanPath: refusing to remove volume root %q", clean)
		}
	}
	mounted := false
	// A final symlink is only unlinked by RemoveAll, so the guards below run only
	// for a real (non-symlink) target; os.Lstat doesn't dereference it.
	if lstat, err := os.Lstat(clean); err == nil && lstat.Mode()&os.ModeSymlink == 0 {
		// Refuse if the target is, or is an ancestor of, a protected dir (cwd,
		// home, root) — removing it would delete that dir too. By file identity,
		// so symlinked parents and case variants count, not just an exact match.
		for _, p := range protectedDirs(workDir) {
			resolved, err := filepath.EvalSymlinks(p)
			if pathContains(lstat, p) || (err == nil && resolved != p && pathContains(lstat, resolved)) {
				return fmt.Errorf("cleanPath: refusing to remove %q (it is or contains protected directory %q)", clean, p)
			}
		}

		// Module cache has 0555 directories; make them writable before removal.
		if lstat.IsDir() {
			var err error
			mounted, err = cleanupMount(clean)
			if err != nil {
				return err
			}
			if err := makeTreeWritable(ctx, clean); err != nil {
				return err
			}
		}
	}

	// Check context again before potentially long RemoveAll
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if mounted {
		root, err := os.OpenRoot(clean)
		if err != nil {
			return fmt.Errorf("cleanPath: open mounted target %q: %w", clean, err)
		}
		defer func() { _ = root.Close() }()
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return fmt.Errorf("cleanPath: read mounted target %q: %w", clean, err)
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := root.RemoveAll(entry.Name()); err != nil {
				return fmt.Errorf("cleanPath: remove contents of mounted target %q: %w", clean, err)
			}
		}
		return nil
	}

	if err := os.RemoveAll(clean); err != nil {
		return fmt.Errorf("cleanPath: failed to remove %q: %w", clean, err)
	}

	return nil
}

// protectedDirs returns directories cleanPath must never remove: the filesystem
// root, the job's working directory, the process working directory, and the
// user's home directory.
func protectedDirs(workDir string) []string {
	dirs := []string{string(os.PathSeparator), workDir}
	if cwd, err := os.Getwd(); err == nil {
		dirs = append(dirs, cwd)
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, home)
	}
	return dirs
}

// pathContains reports whether the file described by info is dir itself or an
// ancestor of it.
func pathContains(info os.FileInfo, dir string) bool {
	for cur := filepath.Clean(dir); ; {
		if ci, err := os.Stat(cur); err == nil && os.SameFile(info, ci) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur { // reached the root
			return false
		}
		cur = parent
	}
}

// makeTreeWritable walks `clean` and chmods every directory to 0755 so that
// the subsequent os.RemoveAll can delete read-only entries (e.g. Go module
// cache). The os.Root handle is closed before returning so that the caller
// can remove `clean` on platforms (Windows) that disallow removing a
// directory with an open handle.
func makeTreeWritable(ctx context.Context, clean string) error {
	root, err := os.OpenRoot(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("cleanPath: open root %q: %w", clean, err)
	}
	defer func() { _ = root.Close() }()

	err = fs.WalkDir(root.FS(), ".", func(relPath string, info fs.DirEntry, walkErr error) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if walkErr != nil {
			slog.Debug("cleanPath: error walking path", "path", relPath, "err", walkErr)
			return nil
		}

		if info.IsDir() {
			if chmodErr := root.Chmod(relPath, 0o755); chmodErr != nil {
				return fmt.Errorf("chmod %q: %w", relPath, chmodErr)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("cleanPath: error preparing %q for removal: %w", clean, err)
	}
	return nil
}

// firstPopulatedTarget returns the first configured target path that exists
// and isn't empty: a non-empty file, or a directory with any entry.
func firstPopulatedTarget(paths []string, dir string) (string, error) {
	for _, path := range paths {
		resolved, err := archive.ResolveConfigPath(path, dir)
		if err != nil {
			return "", fmt.Errorf("failed to resolve target path %q: %w", path, err)
		}
		info, err := os.Stat(resolved)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return "", fmt.Errorf("failed to inspect target path %q: %w", path, err)
		case !info.IsDir():
			if info.Size() > 0 {
				return path, nil
			}
			continue
		}
		dir, err := os.Open(resolved)
		if err != nil {
			return "", fmt.Errorf("failed to inspect target path %q: %w", path, err)
		}
		_, err = dir.Readdirnames(1)
		_ = dir.Close()
		switch {
		case err == nil:
			return path, nil
		case !errors.Is(err, io.EOF):
			return "", fmt.Errorf("failed to inspect target path %q: %w", path, err)
		}
	}
	return "", nil
}
