// Package cache saves and restores cache archives via the Buildkite cache API.
//
// The CLI entry points are RunSave and RunRestore in cache.go; Save and Restore
// there serve callers with their own cache definitions. Internally they build
// a client (a configured handle bundling the API client, storage bucket and
// the expanded cache definitions) and dispatch Save/Restore per cache ID.
package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/roko"
)

// cacheAPI is the subset of *api.Client that the cache package depends on.
// It exists so integration tests can substitute a fake.
//
// TODO: drop this interface and let `api` field hold *api.Client directly.
// The integration test's mockAPIClient should be replaced with an httptest
// server returning canned responses — this repo prefers real HTTP servers
// over hand-rolled mocks.
type cacheAPI interface {
	CacheRegistry(ctx context.Context, registry string) (api.CacheRegistryResp, *api.Response, error)
	CacheEntryPeekExists(ctx context.Context, registry string, req api.CacheEntryPeekReq) (api.CacheEntryPeekResp, bool, *api.Response, error)
	CacheEntryCreate(ctx context.Context, registry string, req api.CacheEntryCreateReq) (api.CacheEntryCreateResp, *api.Response, error)
	CacheEntryCommit(ctx context.Context, registry string, req api.CacheEntryCommitReq) (api.CacheEntryCommitResp, *api.Response, error)
	CacheEntryRetrieve(ctx context.Context, registry string, req api.CacheEntryRetrieveReq) (api.CacheEntryRetrieveResp, bool, *api.Response, error)
	CacheEntryExpire(ctx context.Context, registry string, req api.CacheEntryExpireReq) (api.CacheEntryExpireResp, *api.Response, error)
	CacheEntryConfirm(ctx context.Context, registry string, req api.CacheEntryConfirmReq) (api.CacheEntryConfirmResp, *api.Response, error)
}

// newRetrier returns the retrier for cache API calls. Cache operations block a
// job, so they retry quickly and give up after about 3.4 seconds.
func newRetrier() *roko.Retrier {
	return roko.NewRetrier(
		roko.WithMaxAttempts(5),
		roko.WithStrategy(roko.ExponentialSubsecond(500*time.Millisecond)),
		roko.WithJitter(),
	)
}

// slogWarnf returns an api.Retry warnf that logs msg with the formatted
// error and retrier state.
func slogWarnf(msg string) func(string, ...any) {
	return func(format string, v ...any) {
		slog.Warn(msg, "err", fmt.Sprintf(format, v...))
	}
}

// Sentinel errors for common scenarios.
var (
	// ErrCacheNotFound is returned when a requested cache ID doesn't exist in
	// the loaded configuration.
	ErrCacheNotFound = errors.New("cache not found")

	// ErrInvalidConfiguration is returned when configuration validation fails
	// while building a client.
	ErrInvalidConfiguration = errors.New("invalid configuration")
)

// client is a configured handle for cache Save and Restore operations.
//
// It is not a network connection; it just bundles the API client, storage
// bucket and the expanded, validated cache definitions used by every call.
// Safe for concurrent use; honours context cancellation.
type client struct {
	api       cacheAPI
	bucketURL string
	format    string
	platform  string
	registry  string
	force     bool
	// dir is the absolute directory relative target paths resolve against.
	dir        string
	caches     []configuration.Cache
	onProgress ProgressCallback
	// Set only by RunRestore; exec and save retain their own policies.
	downloadBudget *downloadBudget
}

// newClient builds a client from apiClient and cfg: loads and expands the
// cache configuration file, validates every cache definition, and returns the
// client together with the cache names to operate on (filtered by cfg.Names if
// non-empty).
//
// Returns (nil, nil, nil) when the configuration file has no caches.
// Returns ErrInvalidConfiguration (wrapped) on expansion or validation failure.
func newClient(l logger.Logger, apiClient cacheAPI, cfg Config) (*client, []string, error) {
	caches, err := configuration.LoadFile(cfg.CacheConfigFile)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load cache configuration: %w", err)
	}
	if len(caches) == 0 {
		return nil, nil, nil
	}
	return newClientWithCaches(l, apiClient, cfg, caches)
}

// newClientWithCaches is newClient for cache definitions the caller already has.
func newClientWithCaches(l logger.Logger, apiClient cacheAPI, cfg Config, caches []configuration.Cache) (*client, []string, error) {
	expanded, err := configuration.ExpandCacheConfiguration(caches)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: failed to expand cache configuration: %w", ErrInvalidConfiguration, err)
	}
	for _, c := range expanded {
		if err := c.Validate(); err != nil {
			return nil, nil, fmt.Errorf("%w: cache validation failed for name %s: %w", ErrInvalidConfiguration, c.Name, err)
		}
	}

	// Registry slug comes from BUILDKITE_AGENT_CACHE_REGISTRY; "~" selects the
	// cluster default when unset.
	registry := cfg.Registry
	if registry == "" {
		registry = "~"
	}

	c := &client{
		api:       apiClient,
		bucketURL: cfg.BucketURL,
		format:    "zip",
		platform:  fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		registry:  registry,
		force:     cfg.Force,
		dir:       cfg.Dir,
		caches:    expanded,
		onProgress: func(cacheID, stage, message string, _, _ int) {
			l.WithFields(
				logger.StringField("cache_id", cacheID),
				logger.StringField("stage", stage),
				logger.StringField("message", message),
			).Infof("Cache progress")
		},
	}

	names, err := c.resolveCacheNames(cfg.Names)
	if err != nil {
		return nil, nil, err
	}
	return c, names, nil
}

// resolveCacheNames returns requested if non-empty (after validating every name
// exists), otherwise returns every cache name configured on the client.
func (c *client) resolveCacheNames(requested []string) ([]string, error) {
	if len(requested) == 0 {
		names := make([]string, 0, len(c.caches))
		for _, cc := range c.caches {
			names = append(names, cc.Name)
		}
		return names, nil
	}

	known := make(map[string]bool, len(c.caches))
	for _, cc := range c.caches {
		known[cc.Name] = true
	}
	var invalid []string
	for _, name := range requested {
		if !known[name] {
			invalid = append(invalid, name)
		}
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("cache names not found in configuration: %s", strings.Join(invalid, ", "))
	}
	return requested, nil
}

// callProgress safely invokes the progress callback if set, recovering from
// panics in caller-supplied callbacks.
func (c *client) callProgress(cacheID, stage, message string, current, total int) {
	if c.onProgress == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	c.onProgress(cacheID, stage, message, current, total)
}

// findCache returns the cache definition with the given name, or ErrCacheNotFound.
func (c *client) findCache(name string) (*configuration.Cache, error) {
	for i := range c.caches {
		if c.caches[i].Name == name {
			return &c.caches[i], nil
		}
	}
	return nil, ErrCacheNotFound
}

// resolveCacheKey resolves the structured cache_key to the flat wire shape the
// backend expects, reading the live environment/filesystem (nil env = OS env).
// It fails with configuration.ErrUnsetVariable, meaning the cache should be
// skipped, if a target path needs an unset variable.
func (c *client) resolveCacheKey(cacheConfig *configuration.Cache) ([]api.CacheKeyPart, error) {
	for _, path := range cacheConfig.TargetPaths {
		if _, err := configuration.ExpandEnv(path, nil); err != nil {
			return nil, fmt.Errorf("target_paths: %w", err)
		}
	}
	return configuration.ResolveCacheKey(cacheConfig.CacheKey, nil)
}

// skipReason explains why a cache was skipped instead of saved or restored.
func skipReason(err error) string {
	return "Cache skipped: " + err.Error()
}

// ProgressCallback is invoked during Save and Restore to report progress.
//
// Implementations must be thread-safe; the callback may be called from
// multiple goroutines. See save.go and restore.go for the stage values.
type ProgressCallback func(cacheID, stage, message string, current, total int)

// SaveResult contains detailed information about a cache save operation.
type SaveResult struct {
	// CacheEntryCreated indicates whether a new cache entry was created.
	// false means the cache already existed and no upload occurred.
	// When false, Transfer will be nil since no upload was performed.
	CacheEntryCreated bool

	// UploadSkipped indicates the entry was created without uploading, because
	// the store already held a blob with the archive's digest and size.
	UploadSkipped bool

	// Key is the actual cache key that was used (after template expansion).
	Key string

	// SkipReason explains why the cache was skipped without saving, such as a
	// target path needing an unset environment variable.
	SkipReason string

	// UploadID is the unique identifier for this upload (if created).
	// Empty if CacheEntryCreated is false.
	UploadID string

	// Archive contains information about the archive that was built.
	Archive ArchiveMetrics

	// Transfer contains information about the upload (if performed).
	// Nil if CacheEntryCreated is false (cache already existed) or
	// UploadSkipped is true (blob already stored).
	Transfer *TransferMetrics

	// TotalDuration is the end-to-end duration of the save operation.
	TotalDuration time.Duration
}

// RestoreResult contains detailed information about a cache restore operation.
type RestoreResult struct {
	// CacheHit indicates whether the exact cache key was found.
	CacheHit bool

	// CacheRestored indicates whether any cache was restored (including fallbacks).
	CacheRestored bool

	// Key is the resolved key, or the selected stored key when an entry matched.
	// Parts are joined with hyphens for display; API addresses retain their parts.
	Key         string
	Scopes      map[string]string
	Diagnostics *api.CacheRestoreDiagnostics
	// NotRestoredReason explains a registry hit whose archive could not be restored.
	NotRestoredReason string

	// FallbackUsed indicates whether a fallback key was used.
	FallbackUsed bool

	// Archive contains information about the archive that was extracted.
	Archive ArchiveMetrics

	// Transfer contains information about the download operation.
	Transfer TransferMetrics

	// ExpiresAt indicates when this cache entry will expire.
	ExpiresAt time.Time

	// TotalDuration is the end-to-end duration of the restore operation.
	TotalDuration time.Duration
}

// ArchiveMetrics contains metrics about archive build and extraction operations.
type ArchiveMetrics struct {
	// Size is the total size of the archive file in bytes (compressed).
	Size int64

	// WrittenBytes is the uncompressed size of all files in bytes.
	WrittenBytes int64

	// WrittenEntries is the number of files/directories in the archive.
	WrittenEntries int64

	// CompressionRatio is WrittenBytes / Size.
	CompressionRatio float64

	// Sha256Sum is the SHA-256 hash of the archive file (save only).
	Sha256Sum string

	// Duration is how long the archive build or extraction took.
	Duration time.Duration

	// Paths are the filesystem paths that were archived or extracted.
	Paths []string
}

// TransferMetrics contains metrics about upload and download operations.
type TransferMetrics struct {
	// BytesTransferred is the number of bytes uploaded or downloaded.
	BytesTransferred int64

	// TransferSpeed is the transfer rate in MB/s.
	TransferSpeed float64

	// Duration is how long the transfer took.
	Duration time.Duration

	// RequestID is the provider-specific request identifier for debugging.
	RequestID string

	// PartCount is the number of parts used in multipart transfer (0 if not multipart).
	PartCount int

	// Concurrency is the number of concurrent uploads/downloads used.
	Concurrency int
}
