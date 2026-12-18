package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/archive"
	"github.com/buildkite/agent/v4/internal/cache/store"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// Save saves a cache to storage by ID.
//
// The operation respects context cancellation and will stop immediately when
// ctx is cancelled, cleaning up any temporary resources.
//
// Transient API errors (429, 5xx, connection reset/timeout/EOF) on
// CacheEntryPeekExists, CacheRegistry, CacheEntryCreate, and CacheEntryCommit
// are retried automatically per api.IsRetryable. Non-retryable errors
// (4xx other than 429) cause the operation to fail immediately.
//
// Progress callbacks (if configured) are invoked at each stage with the
// following stages: "validating", "checking_exists", "fetching_registry",
// "building_archive", "creating_entry", "uploading", "committing", "complete".
//
// Returns SaveResult with detailed metrics, or an error if the operation failed.
//
// Example:
//
//	result, err := cacheClient.Save(ctx, "node_modules")
//	if err != nil {
//	    log.Fatalf("Cache save failed: %v", err)
//	}
//	if !result.CacheEntryCreated {
//	    log.Printf("Cache already exists for key: %s", result.Key)
//	} else {
//	    log.Printf("Cache saved: %s (%.2f MB)", result.Key, float64(result.Archive.Size)/(1024*1024))
//	}
func (c *client) Save(ctx context.Context, cacheID string) (SaveResult, error) {
	tracer := otel.Tracer("github.com/buildkite/agent/v4/internal/cache")
	ctx, span := tracer.Start(ctx, "Client.Save")
	defer span.End()

	span.SetAttributes(
		attribute.String("cache.id", cacheID),
		attribute.String("cache.platform", c.platform),
		attribute.String("cache.format", c.format),
	)

	startTime := time.Now()
	result := SaveResult{}

	// Find the cache configuration
	cacheConfig, err := c.findCache(cacheID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to find cache configuration")
		return result, err
	}

	result.Key = cacheID

	cacheKey, err := c.resolveCacheKey(cacheConfig)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to resolve cache key")
		return result, fmt.Errorf("failed to resolve cache key: %w", err)
	}

	span.SetAttributes(
		attribute.String("cache.id", cacheID),
		attribute.String("cache.registry", c.registry),
		attribute.Int("cache.target_paths_count", len(cacheConfig.TargetPaths)),
		attribute.Int("cache.key_parts_count", len(cacheKey)),
	)

	c.callProgress(cacheID, "validating", "Validating cache configuration", 0, 0)

	// Validate cache paths exist
	if err := checkPathsExist(cacheConfig.TargetPaths, c.dir); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "invalid cache paths")
		return result, fmt.Errorf("invalid cache paths: %w", err)
	}

	if !c.force {
		c.callProgress(cacheID, "checking_exists", "Checking if cache already exists", 0, 0)

		// Check if cache already exists
		var exists bool
		_, _, err = api.Retry(ctx, newRetrier(), slogWarnf("cache peek failed, retrying"), func(ctx context.Context) (struct{}, *api.Response, error) {
			var (
				resp *api.Response
				err  error
			)
			_, exists, resp, err = c.api.CacheEntryPeekExists(ctx, c.registry, api.CacheEntryPeekReq{
				TargetPaths: cacheConfig.TargetPaths,
				CacheKey:    cacheKey,
			})
			return struct{}{}, resp, err
		})
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to check cache existence")
			return result, fmt.Errorf("failed to check cache existence: %w", err)
		}

		if exists {
			// Cache already exists, no need to upload
			result.CacheEntryCreated = false
			result.TotalDuration = time.Since(startTime)
			span.SetAttributes(
				attribute.Bool("cache.created", false),
				attribute.Bool("cache.already_exists", true),
				attribute.Int64("cache.duration_ms", result.TotalDuration.Milliseconds()),
			)
			span.SetStatus(codes.Ok, "cache already exists")
			c.callProgress(cacheID, "complete", "Cache already exists", 0, 0)
			return result, nil
		}
	}

	c.callProgress(cacheID, "fetching_registry", "Looking up cache registry", 0, 0)

	// Get cache registry information
	registryResp, _, err := api.Retry(ctx, newRetrier(), slogWarnf("cache registry lookup failed, retrying"), func(ctx context.Context) (api.CacheRegistryResp, *api.Response, error) {
		return c.api.CacheRegistry(ctx, c.registry)
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to get cache registry")
		return result, fmt.Errorf("failed to get cache registry: %w", err)
	}

	span.SetAttributes(
		attribute.String("cache.store_type", registryResp.Store),
	)

	// Validate cache store configuration
	if err := validateCacheStore(registryResp.Store, c.bucketURL); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "invalid cache store configuration")
		return result, fmt.Errorf("invalid cache store configuration: %w", err)
	}

	c.callProgress(cacheID, "building_archive", "Building archive", 0, len(cacheConfig.TargetPaths))

	// Build archive
	archiveInfo, err := archive.BuildArchive(ctx, cacheConfig.TargetPaths, cacheID, c.dir)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to build archive")
		return result, fmt.Errorf("failed to build archive: %w", err)
	}
	defer func() {
		_ = os.Remove(archiveInfo.ArchivePath)
	}()

	// Populate archive metrics
	result.Archive = ArchiveMetrics{
		Size:             archiveInfo.Size,
		WrittenBytes:     archiveInfo.WrittenBytes,
		WrittenEntries:   archiveInfo.WrittenEntries,
		CompressionRatio: float64(archiveInfo.WrittenBytes) / float64(archiveInfo.Size),
		Sha256Sum:        archiveInfo.Sha256sum,
		Duration:         archiveInfo.Duration,
		Paths:            cacheConfig.TargetPaths,
	}

	span.SetAttributes(
		attribute.Int64("cache.archive_size_bytes", archiveInfo.Size),
		attribute.Int64("cache.written_bytes", archiveInfo.WrittenBytes),
		attribute.Int64("cache.written_entries", archiveInfo.WrittenEntries),
		attribute.Float64("cache.compression_ratio", result.Archive.CompressionRatio),
		attribute.String("cache.sha256sum", archiveInfo.Sha256sum),
	)

	c.callProgress(cacheID, "creating_entry", "Creating cache entry", 0, 0)

	// Create cache entry.
	// Retry-safe: server generates a fresh upload_uuid per call; orphaned temp
	// rows + presigned URLs self-expire.
	createResp, _, err := api.Retry(ctx, newRetrier(), slogWarnf("cache entry create failed, retrying"), func(ctx context.Context) (api.CacheEntryCreateResp, *api.Response, error) {
		return c.api.CacheEntryCreate(ctx, c.registry, api.CacheEntryCreateReq{
			TargetPaths: cacheConfig.TargetPaths,
			CacheKey:    cacheKey,
			Blobs: []api.CacheBlob{{
				Digest:      api.CacheDigest{Algorithm: "sha256", Value: archiveInfo.Sha256sum},
				FileSize:    archiveInfo.Size,
				Compression: c.format,
			}},
			Platform: c.platform,
		})
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to create cache entry")
		return result, fmt.Errorf("failed to create cache entry: %w", err)
	}

	result.UploadID = createResp.UploadID

	// Content-addressed storage: the object name is the archive's digest, which
	// the agent derives itself (the backend no longer echoes a store object name).
	storeObjectName := archiveInfo.Sha256sum

	span.SetAttributes(
		attribute.String("cache.upload_id", createResp.UploadID),
		attribute.String("cache.object_name", storeObjectName),
	)

	if createResp.Store != "" && createResp.Store != registryResp.Store {
		return result, errors.New("cache store changed during save")
	}
	var blobStore store.Blob
	if registryResp.Store != store.StorageProvider {
		blobStore, err = store.NewBlobStore(ctx, registryResp.Store, c.bucketURL)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to create blob store")
			return result, fmt.Errorf("failed to create blob store: %w", err)
		}

		// Content-addressed storage: a blob already stored under this digest holds
		// these exact bytes, so don't upload it again. Trusting a blob this save
		// didn't write is safe because restore verifies the digest before unpacking.
		// --force always uploads, replacing a suspect blob.
		//
		// A skipped blob's retention is deliberately not refreshed: restore refreshes
		// it only after the digest verifies, so a good blob in use stays alive while
		// a corrupt one ages out instead of being kept alive by every save.
		result.UploadSkipped = !c.force && blobAlreadyStored(ctx, blobStore, storeObjectName, archiveInfo.Size)
	}
	span.SetAttributes(attribute.Bool("cache.upload_skipped", result.UploadSkipped))

	var etags []string
	transferInfo := &store.TransferInfo{}
	if result.UploadSkipped {
		c.callProgress(cacheID, "uploading", "Cache archive already in store, skipping upload", 0, 0)
	} else {
		c.callProgress(cacheID, "uploading", "Uploading cache archive", 0, int(archiveInfo.Size))

		if registryResp.Store == store.StorageProvider {
			transferInfo, etags, err = store.UploadProvider(ctx, archiveInfo.ArchivePath, archiveInfo.Size, createResp)
		} else {
			transferInfo, err = blobStore.Upload(ctx, archiveInfo.ArchivePath, storeObjectName, time.Duration(createResp.RetentionDays)*24*time.Hour)
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "failed to upload cache")
			return result, fmt.Errorf("failed to upload cache: %w", err)
		}

		// Populate transfer metrics
		result.Transfer = &TransferMetrics{
			BytesTransferred: transferInfo.BytesTransferred,
			TransferSpeed:    transferInfo.TransferSpeed,
			Duration:         transferInfo.Duration,
			RequestID:        transferInfo.RequestID,
			PartCount:        transferInfo.PartCount,
			Concurrency:      transferInfo.Concurrency,
		}

		span.SetAttributes(
			attribute.Int64("cache.transfer_bytes", transferInfo.BytesTransferred),
			attribute.Float64("cache.transfer_speed_mbps", transferInfo.TransferSpeed),
			attribute.String("cache.request_id", transferInfo.RequestID),
		)
	}

	c.callProgress(cacheID, "committing", "Committing cache entry", 0, 0)

	stats := &api.CacheStats{
		Backend:           store.BackendName(registryResp.Store, c.bucketURL),
		TotalMs:           time.Since(startTime).Milliseconds(),
		ArchiveMs:         archiveInfo.Duration.Milliseconds(),
		TransferMs:        transferInfo.Duration.Milliseconds(),
		CompressedBytes:   archiveInfo.Size,
		UncompressedBytes: archiveInfo.WrittenBytes,
		EntryCount:        archiveInfo.WrittenEntries,
		PartCount:         transferInfo.PartCount,
		Concurrency:       transferInfo.Concurrency,
	}

	// Commit cache.
	// Retry-safe: server-side put_item is an unconditional overwrite with
	// deterministic content.
	_, _, err = api.Retry(ctx, newRetrier(), slogWarnf("cache entry commit failed, retrying"), func(ctx context.Context) (api.CacheEntryCommitResp, *api.Response, error) {
		return c.api.CacheEntryCommit(ctx, c.registry, api.CacheEntryCommitReq{
			UploadID: createResp.UploadID,
			ETags:    etags,
			Stats:    stats,
		})
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "failed to commit cache")
		return result, fmt.Errorf("failed to commit cache: %w", err)
	}

	result.CacheEntryCreated = true
	result.TotalDuration = time.Since(startTime)

	// Add final result attributes to span
	span.SetAttributes(
		attribute.Bool("cache.created", true),
		attribute.Int64("cache.duration_ms", result.TotalDuration.Milliseconds()),
	)
	span.SetStatus(codes.Ok, "cache saved successfully")

	c.callProgress(cacheID, "complete", "Cache saved successfully", 0, 0)

	return result, nil
}

// blobAlreadyStored reports whether blobStore already holds key with the
// expected size. The size check catches a truncated blob, not a corrupted one.
// Any error means "not stored", so a failed check costs an upload, never a save.
func blobAlreadyStored(ctx context.Context, blobStore store.Blob, key string, size int64) bool {
	got, err := blobStore.Stat(ctx, key)
	switch {
	case errors.Is(err, store.ErrBlobNotFound):
		return false
	case err != nil:
		slog.Warn("cache blob existence check failed, uploading anyway", "key", key, "err", err)
		return false
	case got != size:
		slog.Warn("cache blob already stored with a different size, uploading anyway",
			"key", key, "stored_size", got, "archive_size", size)
		return false
	}
	return true
}

// checkPathsExist validates that all paths exist on the filesystem, with
// relative paths resolved against dir.
func checkPathsExist(paths []string, dir string) error {
	if len(paths) == 0 {
		return fmt.Errorf("no paths provided")
	}

	for _, path := range paths {
		resolved, err := archive.ResolveConfigPath(path, dir)
		if err != nil {
			return err
		}

		// Check if the path exists
		if _, err := os.Stat(resolved); os.IsNotExist(err) {
			return fmt.Errorf("path does not exist: %s", path)
		}
	}

	return nil
}

// validateCacheStore validates the cache store configuration
func validateCacheStore(storeType, bucketURL string) error {
	if !store.IsValidStore(storeType) {
		return fmt.Errorf("unsupported cache store: %s", storeType)
	}

	switch storeType {
	case store.AgentManaged:
		if bucketURL == "" {
			return fmt.Errorf("BUILDKITE_AGENT_CACHE_STORE_URL must be set for the %s cache store", storeType)
		}
		// s3:// for S3, nsc:// for Namespace artifact storage, and file:// for
		// local testing.
		switch scheme, _, _ := strings.Cut(bucketURL, "://"); scheme {
		case "s3", "nsc", "file":
		default:
			return fmt.Errorf("unsupported cache store URL scheme %q for the %s cache store", scheme, storeType)
		}
	}

	return nil
}
