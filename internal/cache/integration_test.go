package cache

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/logger"
)

// mockAPIClient implements api.CacheClient for integration testing
type mockAPIClient struct {
	registries map[string]*mockRegistry
	// expireCalls records the addresses passed to CacheEntryExpire
	expireCalls []api.CacheEntryExpireReq
	// commitCalls records the requests passed to CacheEntryCommit
	commitCalls []api.CacheEntryCommitReq
	// confirmCalls records the addresses passed to CacheEntryConfirm
	confirmCalls []api.CacheEntryConfirmReq
	// confirmErr and confirmResp, if confirmErr is set, are returned by every
	// CacheEntryConfirm call instead of succeeding.
	confirmErr  error
	confirmResp *api.Response
	// confirmBlock, if true, makes CacheEntryConfirm hang until ctx is done
	// instead of returning, simulating a blocked/slow confirmation request.
	confirmBlock bool
}

type mockRegistry struct {
	name  string
	store string
	cache map[string]*mockCacheEntry
}

type mockCacheEntry struct {
	targetPaths     []string
	cacheKey        []api.CacheKeyPart
	blobs           []api.CacheBlob
	storeObjectName string
	uploadID        string
	committed       bool
	expiresAt       time.Time
	platform        string
	// scopes is set directly by tests (the mock doesn't model scope-aware
	// save/restore addressing) to exercise scope propagation through
	// CacheEntryRetrieve and CacheEntryExpire.
	scopes map[string]string
}

// cacheAddr builds the v2 entry address from the order-insensitive target_paths
// set and the ordered cache_key, mirroring how the backend composes its key.
func cacheAddr(targetPaths []string, cacheKey []api.CacheKeyPart) string {
	paths := append([]string(nil), targetPaths...)
	sort.Strings(paths)

	values := make([]string, len(cacheKey))
	for i, p := range cacheKey {
		values[i] = p.Value
	}
	return strings.Join(paths, ",") + "#" + strings.Join(values, "#")
}

func newMockAPIClient(storageType string) *mockAPIClient {
	return &mockAPIClient{
		registries: map[string]*mockRegistry{
			"~": {
				name:  "~",
				store: storageType,
				cache: make(map[string]*mockCacheEntry),
			},
		},
	}
}

func (m *mockAPIClient) Do(req *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockAPIClient) CacheRegistry(ctx context.Context, registry string) (api.CacheRegistryResp, *api.Response, error) {
	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheRegistryResp{}, nil, fmt.Errorf("registry not found: %s", registry)
	}

	return api.CacheRegistryResp{
		Name:  reg.name,
		Store: reg.store,
	}, nil, nil
}

func (m *mockAPIClient) CacheEntryPeekExists(ctx context.Context, registry string, req api.CacheEntryPeekReq) (api.CacheEntryPeekResp, bool, *api.Response, error) {
	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryPeekResp{}, false, nil, fmt.Errorf("registry not found: %s", registry)
	}

	entry, exists := reg.cache[cacheAddr(req.TargetPaths, req.CacheKey)]
	if !exists || !entry.committed {
		return api.CacheEntryPeekResp{Message: api.CacheEntryNotFound}, false, nil, nil
	}

	return api.CacheEntryPeekResp{
		Store:       reg.store,
		TargetPaths: entry.targetPaths,
		CacheKey:    entry.cacheKey,
		Blobs:       entry.blobs,
	}, true, nil, nil
}

func (m *mockAPIClient) CacheEntryCreate(ctx context.Context, registry string, req api.CacheEntryCreateReq) (api.CacheEntryCreateResp, *api.Response, error) {
	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryCreateResp{}, nil, fmt.Errorf("registry not found: %s", registry)
	}

	uploadID := fmt.Sprintf("upload-%d", time.Now().UnixNano())

	// Content-addressed storage: the object name is the blob digest.
	var storeObjectName string
	if len(req.Blobs) > 0 {
		storeObjectName = req.Blobs[0].Digest.Value
	}

	entry := &mockCacheEntry{
		targetPaths:     req.TargetPaths,
		cacheKey:        req.CacheKey,
		blobs:           req.Blobs,
		storeObjectName: storeObjectName,
		uploadID:        uploadID,
		committed:       false,
		expiresAt:       time.Now().Add(7 * 24 * time.Hour),
		platform:        req.Platform,
	}

	reg.cache[cacheAddr(req.TargetPaths, req.CacheKey)] = entry

	return api.CacheEntryCreateResp{
		UploadID: uploadID,
	}, nil, nil
}

func (m *mockAPIClient) CacheEntryCommit(ctx context.Context, registry string, req api.CacheEntryCommitReq) (api.CacheEntryCommitResp, *api.Response, error) {
	m.commitCalls = append(m.commitCalls, req)

	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryCommitResp{}, nil, fmt.Errorf("registry not found: %s", registry)
	}

	for _, entry := range reg.cache {
		if entry.uploadID == req.UploadID {
			entry.committed = true
			return api.CacheEntryCommitResp{Message: "Cache entry committed successfully"}, nil, nil
		}
	}

	return api.CacheEntryCommitResp{}, nil, fmt.Errorf("upload ID not found: %s", req.UploadID)
}

func (m *mockAPIClient) CacheEntryRetrieve(ctx context.Context, registry string, req api.CacheEntryRetrieveReq) (api.CacheEntryRetrieveResp, bool, *api.Response, error) {
	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryRetrieveResp{}, false, nil, fmt.Errorf("registry not found: %s", registry)
	}

	// fallback walking will be implemented in the future, for now we only support exact key matches.
	if entry, exists := reg.cache[cacheAddr(req.TargetPaths, req.CacheKey)]; exists && entry.committed {
		return api.CacheEntryRetrieveResp{
			Store:       reg.store,
			TargetPaths: entry.targetPaths,
			CacheKey:    entry.cacheKey,
			Blobs:       entry.blobs,
			Fallback:    false,
			ExpiresAt:   entry.expiresAt,
			Scopes:      entry.scopes,
			UploadID:    entry.uploadID,
		}, true, nil, nil
	}

	return api.CacheEntryRetrieveResp{Message: api.CacheEntryNotFound}, false, nil, nil
}

func (m *mockAPIClient) CacheEntryExpire(ctx context.Context, registry string, req api.CacheEntryExpireReq) (api.CacheEntryExpireResp, *api.Response, error) {
	m.expireCalls = append(m.expireCalls, req)

	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryExpireResp{}, nil, fmt.Errorf("registry not found: %s", registry)
	}

	addr := cacheAddr(req.TargetPaths, req.CacheKey)
	entry, existed := reg.cache[addr]

	// Mirror the backend's conditional delete: an entry with a different
	// upload ID was re-saved since the retrieve, so leave it alone.
	if existed && req.UploadID != "" && entry.uploadID != req.UploadID {
		return api.CacheEntryExpireResp{Existed: false}, nil, nil
	}

	// Mirror the backend's delete_item so a subsequent save
	// re-uploads the invalidated entry.
	delete(reg.cache, addr)
	return api.CacheEntryExpireResp{Existed: existed}, nil, nil
}

func (m *mockAPIClient) CacheEntryConfirm(ctx context.Context, registry string, req api.CacheEntryConfirmReq) (api.CacheEntryConfirmResp, *api.Response, error) {
	m.confirmCalls = append(m.confirmCalls, req)

	if m.confirmBlock {
		<-ctx.Done()
		return api.CacheEntryConfirmResp{}, nil, ctx.Err()
	}

	if m.confirmErr != nil {
		return api.CacheEntryConfirmResp{}, m.confirmResp, m.confirmErr
	}

	reg, ok := m.registries[registry]
	if !ok {
		return api.CacheEntryConfirmResp{}, nil, fmt.Errorf("registry not found: %s", registry)
	}

	// Mirror the backend refreshing the entry's retention, unless it was
	// re-saved since the retrieve.
	if entry, exists := reg.cache[cacheAddr(req.TargetPaths, req.CacheKey)]; exists &&
		(req.UploadID == "" || entry.uploadID == req.UploadID) {
		entry.expiresAt = time.Now().Add(7 * 24 * time.Hour)
	}
	return api.CacheEntryConfirmResp{Message: "Restore confirmed"}, nil, nil
}

// createRandomFile creates a file filled with random data
func createRandomFile(t *testing.T, path string, sizeBytes int64) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = f.Close() }()

	// Write random data in chunks to avoid memory issues with large files
	const chunkSize = 1024 * 1024 // 1MB chunks
	buf := make([]byte, chunkSize)
	remaining := sizeBytes

	for remaining > 0 {
		toWrite := min(remaining, int64(chunkSize))

		if _, err := rand.Read(buf[:toWrite]); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}

		if _, err := f.Write(buf[:toWrite]); err != nil {
			t.Fatalf("Write: %v", err)
		}

		remaining -= toWrite
	}

	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

// setupTestCache creates a test cache with temporary directories and files
func setupTestCache(t *testing.T, storageType string) (cacheClient *client, cacheDir, storageDir string) {
	t.Helper()

	// Create temp directory under current working directory to satisfy chroot requirements
	// The archive code uses UserHomeDir as chroot for absolute paths, but CWD for relative paths
	// Using a relative path ensures it's within the CWD chroot
	tmpBase := filepath.Join(".test-cache", t.Name())
	t.Cleanup(func() {
		_ = os.RemoveAll(".test-cache")
	})
	cacheDir = filepath.Join(tmpBase, "cache")
	storageDir = filepath.Join(tmpBase, "storage")

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Create test files with random data (~100MB total)
	testFiles := []string{
		filepath.Join(cacheDir, "large-file-1.bin"),
		filepath.Join(cacheDir, "large-file-2.bin"),
		filepath.Join(cacheDir, "nested", "large-file-3.bin"),
	}

	for _, file := range testFiles {
		// Create ~33MB files so total is ~100MB
		createRandomFile(t, file, 33*1024*1024)
	}

	// Create mock API client
	mockClient := newMockAPIClient(storageType)

	// Build storage URL based on type (need absolute path for file:// URLs).
	// On Windows, paths like "C:\foo" must be encoded as "/C:/foo" so the
	// resulting URL is the well-formed "file:///C:/foo".
	absStorageDir, err := filepath.Abs(storageDir)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}

	urlPath := filepath.ToSlash(absStorageDir)
	if !strings.HasPrefix(urlPath, "/") {
		urlPath = "/" + urlPath
	}

	var bucketURL string
	switch storageType {
	case "local_file":
		bucketURL = fmt.Sprintf("file://%s", urlPath)
	default:
		t.Fatalf("unsupported storage type: %s", storageType)
	}

	// Create cache client
	c := &client{
		api:       mockClient,
		bucketURL: bucketURL,
		format:    "zip",
		platform:  "linux/amd64",
		registry:  "~",
		dir:       workDir(t),
		caches: []configuration.Cache{
			{
				Name:        "test-cache",
				CacheKey:    []configuration.KeyPart{{Source: configuration.SourceLiteral, Arg: "v1-test-key"}},
				TargetPaths: []string{cacheDir},
			},
		},
		onProgress: nil,
	}

	return c, cacheDir, storageDir
}

func TestCacheIntegration_SaveAndRestore(t *testing.T) {
	ctx := t.Context()

	// Setup test cache with local file storage
	cacheClient, cacheDir, storageDir := setupTestCache(t, "local_file")

	// Save the cache
	t.Run("save", func(t *testing.T) {
		result, err := cacheClient.Save(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Save: %v", err)
		}

		if !result.CacheEntryCreated {
			t.Error("cache should be created")
		}
		if result.Key != "test-cache" {
			t.Errorf("Key = %q, want %q", result.Key, "test-cache")
		}
		if result.UploadID == "" {
			t.Error("UploadID should not be empty")
		}
		if result.Archive.Size <= 0 {
			t.Errorf("archive should have size, got %d", result.Archive.Size)
		}
		if result.Archive.WrittenBytes <= 0 {
			t.Errorf("should have written bytes, got %d", result.Archive.WrittenBytes)
		}
		if result.Archive.WrittenEntries <= 0 {
			t.Errorf("should have entries, got %d", result.Archive.WrittenEntries)
		}
		if result.Archive.Sha256Sum == "" {
			t.Error("should have SHA256 checksum")
		}
		if result.Transfer == nil {
			t.Fatal("should have transfer info")
		}
		if result.Transfer.BytesTransferred <= 0 {
			t.Errorf("should have transferred bytes, got %d", result.Transfer.BytesTransferred)
		}
		if result.TotalDuration <= 0 {
			t.Errorf("should have duration, got %v", result.TotalDuration)
		}

		t.Logf("Saved cache: %d bytes (%.2f MB), compression ratio: %.2fx, duration: %s",
			result.Archive.Size,
			float64(result.Archive.Size)/(1024*1024),
			result.Archive.CompressionRatio,
			result.TotalDuration)
	})

	// Verify the cache was stored in the storage backend
	t.Run("verify_storage", func(t *testing.T) {
		// For local_file storage, check that files exist
		entries, err := os.ReadDir(storageDir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) == 0 {
			t.Error("storage directory should contain files")
		}
	})

	// Remove the original cache files to simulate a fresh checkout
	t.Run("cleanup_cache_dir", func(t *testing.T) {
		if err := os.RemoveAll(cacheDir); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		// Verify directory is empty
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("cache directory should be empty, got %d entries", len(entries))
		}
	})

	// Restore the cache
	t.Run("restore", func(t *testing.T) {
		result, err := cacheClient.Restore(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}

		if !result.CacheRestored {
			t.Error("cache should be restored")
		}
		if !result.CacheHit {
			t.Error("should be exact key match")
		}
		if result.FallbackUsed {
			t.Error("should not use fallback")
		}
		if result.Key != "v1-test-key" {
			t.Errorf("Key = %q, want %q", result.Key, "v1-test-key")
		}
		if result.Archive.Size <= 0 {
			t.Errorf("archive should have size, got %d", result.Archive.Size)
		}
		if result.Archive.WrittenBytes <= 0 {
			t.Errorf("should have written bytes, got %d", result.Archive.WrittenBytes)
		}
		if result.Archive.WrittenEntries <= 0 {
			t.Errorf("should have entries, got %d", result.Archive.WrittenEntries)
		}
		if result.Transfer.BytesTransferred <= 0 {
			t.Errorf("should have transferred bytes, got %d", result.Transfer.BytesTransferred)
		}
		if result.TotalDuration <= 0 {
			t.Errorf("should have duration, got %v", result.TotalDuration)
		}

		t.Logf("Restored cache: %d bytes (%.2f MB), compression ratio: %.2fx, duration: %s",
			result.Archive.Size,
			float64(result.Archive.Size)/(1024*1024),
			result.Archive.CompressionRatio,
			result.TotalDuration)
	})

	// Verify the restored files match the original files
	t.Run("verify_restored_files", func(t *testing.T) {
		expectedFiles := []string{
			filepath.Join(cacheDir, "large-file-1.bin"),
			filepath.Join(cacheDir, "large-file-2.bin"),
			filepath.Join(cacheDir, "nested", "large-file-3.bin"),
		}

		for _, file := range expectedFiles {
			stat, err := os.Stat(file)
			if err != nil {
				t.Errorf("restored file should exist: %s: %v", file, err)
				continue
			}

			// Verify file size is approximately correct (~33MB each)
			const expected = int64(33 * 1024 * 1024)
			const delta = int64(1024 * 1024)
			if math.Abs(float64(stat.Size()-expected)) > float64(delta) {
				t.Errorf("file %s size should be ~33MB, got %d", file, stat.Size())
			}
		}
	})
}

func TestCacheIntegration_SaveAlreadyExists(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")

	// Save the cache first time
	result1, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !result1.CacheEntryCreated {
		t.Error("first save should create cache")
	}

	// Try to save again
	result2, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if result2.CacheEntryCreated {
		t.Error("second save should not create cache")
	}
	if result2.Transfer != nil {
		t.Error("should not have transfer info when cache exists")
	}
	if result2.Key != "test-cache" {
		t.Errorf("Key = %q, want %q", result2.Key, "test-cache")
	}
}

// A save under a new key whose archive is byte-identical to an earlier one
// finds the blob already stored under its digest, so it creates the entry
// without uploading again.
func TestCacheIntegration_SaveSkipsUploadWhenBlobStored(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, storageDir := setupTestCache(t, "local_file")
	setKey := func(key string) {
		cacheClient.caches[0].CacheKey = []configuration.KeyPart{{Source: configuration.SourceLiteral, Arg: key}}
	}

	first, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if first.UploadSkipped || first.Transfer == nil {
		t.Fatalf("first save: UploadSkipped = %v, Transfer = %v; want an upload", first.UploadSkipped, first.Transfer)
	}
	blobPath := filepath.Join(storageDir, first.Archive.Sha256Sum)

	t.Run("same content under a new key skips the upload", func(t *testing.T) {
		setKey("v2-test-key")

		result, err := cacheClient.Save(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		if !result.CacheEntryCreated || !result.UploadSkipped {
			t.Errorf("CacheEntryCreated = %v, UploadSkipped = %v; want both true", result.CacheEntryCreated, result.UploadSkipped)
		}
		if result.Transfer != nil {
			t.Errorf("Transfer = %+v, want nil when the upload is skipped", result.Transfer)
		}
		if result.Archive.Sha256Sum != first.Archive.Sha256Sum {
			t.Fatalf("archive digest changed (%s != %s); content-addressing needs deterministic archives", result.Archive.Sha256Sum, first.Archive.Sha256Sum)
		}

		restored, err := cacheClient.Restore(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		if !restored.CacheRestored {
			t.Error("the entry created without an upload should restore from the existing blob")
		}
	})

	t.Run("a stored blob with a different size is re-uploaded", func(t *testing.T) {
		setKey("v3-test-key")
		if err := os.Truncate(blobPath, 10); err != nil {
			t.Fatalf("truncate blob: %v", err)
		}

		result, err := cacheClient.Save(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		if result.UploadSkipped {
			t.Error("UploadSkipped = true, want a re-upload over the truncated blob")
		}
		fi, err := os.Stat(blobPath)
		if err != nil {
			t.Fatalf("stat blob: %v", err)
		}
		if fi.Size() != first.Archive.Size {
			t.Errorf("blob size = %d, want %d after re-upload", fi.Size(), first.Archive.Size)
		}
	})

	t.Run("force always uploads", func(t *testing.T) {
		setKey("v4-test-key")
		cacheClient.force = true

		result, err := cacheClient.Save(ctx, "test-cache")
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
		if result.UploadSkipped || result.Transfer == nil {
			t.Errorf("UploadSkipped = %v, Transfer = %v; want an upload with --force", result.UploadSkipped, result.Transfer)
		}
	})
}

func TestCacheIntegration_RestoreCacheMiss(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")

	// Try to restore without saving first
	result, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if result.CacheRestored {
		t.Error("should not restore when cache doesn't exist")
	}
	if result.CacheHit {
		t.Error("should not be a cache hit")
	}
	if result.FallbackUsed {
		t.Error("should not use fallback")
	}
	if result.Key != "v1-test-key" {
		t.Errorf("should return resolved key, Key = %q, want %q", result.Key, "v1-test-key")
	}
}

// TestCacheIntegration_RestoreMissingBlobInvalidates exercises the split-brain
// recovery path: the entry still exists in the registry but its backing blob is
// gone. Restore must degrade to a cache miss, invalidate the stale entry,
// and let a subsequent save re-upload it.
// TestCacheIntegration_RestoreConfirmsSuccessfulExactMatch exercises the
// happy path through the real public Restore path: once the blob is
// downloaded and verified, Restore must confirm the restore with the server
// so retention is refreshed off a verified restore, not optimistically at
// retrieve.
func TestCacheIntegration_RestoreConfirmsSuccessfulExactMatch(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, _ := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !saveResult.CacheEntryCreated {
		t.Fatal("expected save to create an entry")
	}

	// Simulate a fresh checkout so restore actually has something to do.
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restoreResult.CacheRestored {
		t.Fatal("expected a successful restore")
	}

	if len(mockClient.confirmCalls) != 1 {
		t.Fatalf("confirm calls = %d, want 1", len(mockClient.confirmCalls))
	}
	got := mockClient.confirmCalls[0]
	if len(got.CacheKey) != 1 || got.CacheKey[0].Value != "v1-test-key" {
		t.Errorf("confirm targeted cache_key %+v, want single part v1-test-key", got.CacheKey)
	}
}

// TestCacheIntegration_SaveAndRestoreReportStats checks that commit (save) and
// confirm (restore) carry the metrics the operation measured, so the registry
// can log them.
func TestCacheIntegration_SaveAndRestoreReportStats(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, _ := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(mockClient.commitCalls) != 1 {
		t.Fatalf("commit calls = %d, want 1", len(mockClient.commitCalls))
	}
	saveStats := mockClient.commitCalls[0].Stats
	if saveStats == nil {
		t.Fatal("commit Stats = nil, want the save's stats")
	}
	if got, want := saveStats.Backend, "file"; got != want {
		t.Errorf("save Stats.Backend = %q, want %q", got, want)
	}
	if got, want := saveStats.CompressedBytes, saveResult.Archive.Size; got != want {
		t.Errorf("save Stats.CompressedBytes = %d, want %d", got, want)
	}
	if got, want := saveStats.UncompressedBytes, saveResult.Archive.WrittenBytes; got != want {
		t.Errorf("save Stats.UncompressedBytes = %d, want %d", got, want)
	}
	if got, want := saveStats.EntryCount, saveResult.Archive.WrittenEntries; got != want {
		t.Errorf("save Stats.EntryCount = %d, want %d", got, want)
	}
	if got, want := saveStats.ArchiveMs, saveResult.Archive.Duration.Milliseconds(); got != want {
		t.Errorf("save Stats.ArchiveMs = %d, want %d", got, want)
	}
	if saveStats.TotalMs < saveStats.ArchiveMs+saveStats.TransferMs {
		t.Errorf("save Stats.TotalMs = %d, want at least archive + transfer (%d)", saveStats.TotalMs, saveStats.ArchiveMs+saveStats.TransferMs)
	}
	if saveStats.CleanupMs != nil {
		t.Errorf("save Stats.CleanupMs = %d, want nil", *saveStats.CleanupMs)
	}

	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(mockClient.confirmCalls) != 1 {
		t.Fatalf("confirm calls = %d, want 1", len(mockClient.confirmCalls))
	}
	restoreStats := mockClient.confirmCalls[0].Stats
	if restoreStats == nil {
		t.Fatal("confirm Stats = nil, want the restore's stats")
	}
	if got, want := restoreStats.Backend, "file"; got != want {
		t.Errorf("restore Stats.Backend = %q, want %q", got, want)
	}
	if got, want := restoreStats.UncompressedBytes, restoreResult.Archive.WrittenBytes; got != want {
		t.Errorf("restore Stats.UncompressedBytes = %d, want %d", got, want)
	}
	if got, want := restoreStats.EntryCount, restoreResult.Archive.WrittenEntries; got != want {
		t.Errorf("restore Stats.EntryCount = %d, want %d", got, want)
	}
	if got, want := restoreStats.TransferMs, restoreResult.Transfer.Duration.Milliseconds(); got != want {
		t.Errorf("restore Stats.TransferMs = %d, want %d", got, want)
	}
	if restoreStats.CleanupMs == nil {
		t.Error("restore Stats.CleanupMs = nil, want the cleanup duration")
	}
}

// TestCacheIntegration_RestoreSucceedsWhenConfirmFails covers confirmation's
// best-effort contract through the real public Restore path: by the time
// confirmRestoreSucceeded runs, the blob has already been downloaded,
// digest-verified, and extracted, so a failing confirm call is cosmetic (a
// missed retention refresh) and must not turn an otherwise-successful restore
// into a failure.
func TestCacheIntegration_RestoreSucceedsWhenConfirmFails(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, _ := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !saveResult.CacheEntryCreated {
		t.Fatal("expected save to create an entry")
	}

	// Simulate a fresh checkout so restore actually has something to do.
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	// Non-retryable status so the confirm attempt fails on its first try,
	// keeping the test fast while still exercising the failure path.
	mockClient.confirmErr = errors.New("confirm unavailable")
	mockClient.confirmResp = &api.Response{Response: &http.Response{StatusCode: http.StatusForbidden}}

	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore should not fail when confirmation fails, got: %v", err)
	}
	if !restoreResult.CacheRestored {
		t.Error("CacheRestored = false, want true even though confirmation failed")
	}
	if len(mockClient.confirmCalls) != 1 {
		t.Fatalf("confirm calls = %d, want 1", len(mockClient.confirmCalls))
	}
}

func TestCacheIntegration_RestoreMissingBlobInvalidates(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, storageDir := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	// Save so the entry is committed and the blob exists.
	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !saveResult.CacheEntryCreated {
		t.Fatal("expected initial save to create an entry")
	}

	// Simulate the blob being lifecycle/TTL-deleted while the entry survives.
	blobEntries, err := os.ReadDir(storageDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range blobEntries {
		if err := os.RemoveAll(filepath.Join(storageDir, e.Name())); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
	}

	// Restore must not error, must report a miss, and must invalidate the entry.
	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with missing blob should not error, got: %v", err)
	}
	if restoreResult.CacheRestored {
		t.Error("missing blob should degrade to CacheRestored=false")
	}
	if restoreResult.CacheHit {
		t.Error("missing blob should not be a cache hit")
	}

	// Exactly one expire, targeting the resolved entry address.
	if len(mockClient.expireCalls) != 1 {
		t.Fatalf("expire calls = %d, want 1", len(mockClient.expireCalls))
	}
	got := mockClient.expireCalls[0]
	if len(got.CacheKey) != 1 || got.CacheKey[0].Value != "v1-test-key" {
		t.Errorf("expire targeted cache_key %+v, want single part v1-test-key", got.CacheKey)
	}
	if want := mockClient.commitCalls[0].UploadID; got.UploadID != want {
		t.Errorf("expire upload_id = %q, want %q from save", got.UploadID, want)
	}
	if len(mockClient.confirmCalls) != 0 {
		t.Errorf("confirm calls = %d, want 0 for a restore that ended in invalidation, not success", len(mockClient.confirmCalls))
	}

	// A subsequent save must re-upload, proving the entry was invalidated.
	resaveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	if !resaveResult.CacheEntryCreated {
		t.Error("expected re-save to re-create the invalidated entry")
	}
}

// TestCacheIntegration_RestoreMissingBlobInvalidatesScopedEntry is the scoped
// variant of TestCacheIntegration_RestoreMissingBlobInvalidates, exercised
// through the same public Restore/Save path rather than calling the private
// invalidation method directly. The mock doesn't model scope-aware addressing
// (retrieve is always an exact match here), so scopes are set directly on the
// stored entry to simulate "this entry was saved under this scope" — what's
// under test is that Restore correctly threads the scope value all the way
// from CacheEntryRetrieve's response through to the CacheEntryExpire request,
// through the real wire structs, not a hand-passed value.
func TestCacheIntegration_RestoreMissingBlobInvalidatesScopedEntry(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, storageDir := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !saveResult.CacheEntryCreated {
		t.Fatal("expected initial save to create an entry")
	}

	wantScopes := map[string]string{"branch": "main"}
	for _, entry := range mockClient.registries["~"].cache {
		entry.scopes = wantScopes
	}

	blobEntries, err := os.ReadDir(storageDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range blobEntries {
		if err := os.RemoveAll(filepath.Join(storageDir, e.Name())); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
	}

	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with missing blob should not error, got: %v", err)
	}
	if restoreResult.CacheRestored {
		t.Error("missing blob should degrade to CacheRestored=false")
	}

	if len(mockClient.expireCalls) != 1 {
		t.Fatalf("expire calls = %d, want 1", len(mockClient.expireCalls))
	}
	if got := mockClient.expireCalls[0].Scopes; !reflect.DeepEqual(got, wantScopes) {
		t.Errorf("expire request scopes = %+v, want %+v", got, wantScopes)
	}

	// A subsequent save must re-upload, proving the scoped entry was actually invalidated.
	resaveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	if !resaveResult.CacheEntryCreated {
		t.Error("expected re-save to re-create the invalidated entry")
	}
}

// TestCacheIntegration_SaveAndRestoreRegularFile exercises the full client path
// for a target that is a single regular file (not a directory).
func TestCacheIntegration_SaveAndRestoreRegularFile(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, _ := setupTestCache(t, "local_file")

	// Reconfigure the cache to target a single regular file. cacheDir is a
	// relative path, so the file is cwd-anchored and this runs cross-platform.
	file := filepath.Join(cacheDir, "single.txt")
	if err := os.WriteFile(file, []byte("file-cache-data"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cacheClient.caches[0].TargetPaths = []string{file}

	if _, err := cacheClient.Save(ctx, "test-cache"); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Corrupt the file so a successful restore must clean + replace it.
	if err := os.WriteFile(file, []byte("stale"), 0o600); err != nil {
		t.Fatalf("WriteFile (stale): %v", err)
	}

	result, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !result.CacheRestored {
		t.Fatal("expected the regular-file cache to be restored")
	}

	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "file-cache-data" {
		t.Errorf("restored content = %q, want %q", string(got), "file-cache-data")
	}
}

// TestCacheIntegration_SaveAndRestoreSymlinkTarget drives a symlink cache
// target through the full client path. Restore's cleanup must unlink the
// symlink (not follow it): it must not recurse into or chmod the referent, and
// must recreate the symlink. Covers the client cleanup path the archive-only
// symlink test bypasses.
func TestCacheIntegration_SaveAndRestoreSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs privileges on Windows")
	}
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "keep.txt"), []byte("referent"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	cacheClient.caches[0].TargetPaths = []string{link}

	if _, err := cacheClient.Save(ctx, "test-cache"); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Repoint the symlink at a different, mode-0700 directory before restore. A
	// correct restore unlinks the stale symlink and recreates it → realDir,
	// without recursing into or chmod-ing the stale referent.
	otherDir := filepath.Join(base, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "untouched.txt"), []byte("stay"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(otherDir, 0o700); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := os.Symlink(otherDir, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	result, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !result.CacheRestored {
		t.Fatal("expected the symlink cache to be restored")
	}

	// The symlink is recreated pointing at the original referent.
	if got, err := os.Readlink(link); err != nil {
		t.Fatalf("symlink should be restored: %v", err)
	} else if got != realDir {
		t.Errorf("symlink target = %q, want %q", got, realDir)
	}

	// The stale referent is untouched — cleanup unlinked the symlink and neither
	// recursed into it (content intact) nor chmod-ed it (mode still 0700).
	if content, err := os.ReadFile(filepath.Join(otherDir, "untouched.txt")); err != nil || string(content) != "stay" {
		t.Errorf("stale referent content = %q (err %v), want %q", content, err, "stay")
	}
	if fi, err := os.Stat(otherDir); err != nil {
		t.Fatalf("Stat otherDir: %v", err)
	} else if fi.Mode().Perm() != 0o700 {
		t.Errorf("stale referent mode = %v, want 0700 (cleanup must not chmod a symlink's referent)", fi.Mode().Perm())
	}
}

// TestCacheIntegration_RestoreOverlapAfterHomeChange covers a portable anchor
// converging onto another target at restore: save ["~/cache", homeB/cache] with
// HOME=homeA (no overlap), then restore with HOME=homeB, where "~/cache"
// re-resolves to homeB/cache and collides with the pinned target. Restore must
// detect the overlap on the re-resolved paths and soft-fail to a miss, without
// cleaning or extracting.
func TestCacheIntegration_RestoreOverlapAfterHomeChange(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")

	homeA := t.TempDir()
	homeB := t.TempDir()
	setHome := func(h string) {
		t.Setenv("HOME", h)
		t.Setenv("USERPROFILE", h)
	}

	// Both targets exist at save time so neither is skipped.
	if err := os.WriteFile(filepath.Join(mkdir(t, filepath.Join(homeA, "cache")), "x"), []byte("a"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sentinel := filepath.Join(mkdir(t, filepath.Join(homeB, "cache")), "y")
	if err := os.WriteFile(sentinel, []byte("b"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cacheClient.caches[0].TargetPaths = []string{"~/cache", filepath.Join(homeB, "cache")}

	setHome(homeA) // "~/cache" -> homeA/cache; no overlap with homeB/cache
	if _, err := cacheClient.Save(ctx, "test-cache"); err != nil {
		t.Fatalf("Save: %v", err)
	}

	setHome(homeB) // "~/cache" now re-resolves to homeB/cache -> overlaps the pinned target
	result, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with overlapping re-resolved targets should not error: %v", err)
	}
	if result.CacheRestored {
		t.Error("overlapping targets at restore should soft-fail to a miss")
	}

	// Soft-failed before cleanup, so the target's content is untouched.
	if content, err := os.ReadFile(sentinel); err != nil || string(content) != "b" {
		t.Errorf("target should be untouched, content=%q err=%v", content, err)
	}
}

// A target configured with an environment variable is addressed by the
// configured path, so a restore hits on an agent where the variable points
// somewhere else, and an empty variable fails before touching the targets.
func TestCacheIntegration_EnvVarTargetPaths(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")
	cacheClient.caches[0].TargetPaths = []string{"${TOOL_CACHE}/mods"}
	registry := cacheClient.api.(*mockAPIClient).registries["~"]

	agent1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(mkdir(t, filepath.Join(agent1, "mods")), "m.txt"), []byte("mods"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("TOOL_CACHE", agent1)
	if _, err := cacheClient.Save(ctx, "test-cache"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(registry.cache) != 1 {
		t.Fatalf("registry has %d entries, want 1", len(registry.cache))
	}
	for _, entry := range registry.cache {
		if want := []string{"${TOOL_CACHE}/mods"}; !slices.Equal(entry.targetPaths, want) {
			t.Errorf("saved target_paths = %q, want %q", entry.targetPaths, want)
		}
	}

	agent2 := t.TempDir()
	t.Setenv("TOOL_CACHE", agent2)
	result, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil || !result.CacheRestored {
		t.Fatalf("Restore = %+v, %v; want restored", result, err)
	}
	if content, err := os.ReadFile(filepath.Join(agent2, "mods", "m.txt")); err != nil || string(content) != "mods" {
		t.Errorf("restored content = %q, %v; want %q", content, err, "mods")
	}

	t.Setenv("TOOL_CACHE", "")
	saved, err := cacheClient.Save(ctx, "test-cache")
	if !errors.Is(err, configuration.ErrUnsetVariable) || saved.CacheEntryCreated {
		t.Errorf("Save with TOOL_CACHE empty = %+v, %v; want ErrUnsetVariable", saved, err)
	}
	result, err = cacheClient.Restore(ctx, "test-cache")
	if !errors.Is(err, configuration.ErrUnsetVariable) || result.CacheRestored {
		t.Errorf("Restore with TOOL_CACHE empty = %+v, %v; want ErrUnsetVariable", result, err)
	}
	if len(registry.cache) != 1 {
		t.Errorf("registry has %d entries after failed save, want 1", len(registry.cache))
	}
}

// A restore that fails before or during the swap must leave every target with
// its old contents and no staging copies, and is then a miss when fail-open.
// Only a swap whose undo also fails stays fatal.
func TestCacheIntegration_FailedRestoreLeavesTargetsUntouched(t *testing.T) {
	failRename := func(t *testing.T, fail func(from, to string) bool) {
		t.Cleanup(func() { rename = os.Rename })
		rename = func(from, to string) error {
			if fail(from, to) {
				return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.ENOTEMPTY}
			}
			return os.Rename(from, to)
		}
	}
	for _, tc := range []struct {
		name string
		// breakRestore runs after the old contents are in place.
		breakRestore func(t *testing.T, first, second string)
		wantErr      string
		wantFatal    bool
	}{
		{name: "success"},
		{
			name: "protected target",
			// The second target is now protected as cwd, so restore refuses it
			// before extracting anything.
			breakRestore: func(t *testing.T, _, second string) { t.Chdir(second) },
			wantErr:      "protected directory",
		},
		{
			name: "extraction fails midway",
			// The first target extracts; the second can't, as its parent is
			// now a dangling symlink.
			breakRestore: func(t *testing.T, _, second string) {
				if err := os.RemoveAll(filepath.Dir(second)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", filepath.Dir(second)); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "failed to extract cache",
		},
		{
			name: "swap fails",
			// The first target is already swapped and the second moved aside.
			breakRestore: func(t *testing.T, _, second string) {
				failRename(t, func(from, to string) bool { return to == second && strings.Contains(from, stagingPrefix+"new-") })
			},
			wantErr: "target paths were left unchanged",
		},
		{
			name: "swap and undo fail",
			breakRestore: func(t *testing.T, first, second string) {
				// Moving the first target's new contents back out also fails.
				failRename(t, func(from, to string) bool {
					return (to == second && strings.Contains(from, stagingPrefix+"new-")) ||
						(from == first && strings.Contains(to, stagingPrefix+"new-"))
				})
			},
			wantErr:   "possibly another process is writing to the target",
			wantFatal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			first := filepath.Join(base, "a", "cache")
			second := filepath.Join(base, "b", "cache")
			storagePath := filepath.ToSlash(t.TempDir())
			if !strings.HasPrefix(storagePath, "/") {
				storagePath = "/" + storagePath // file:///C:/... on Windows
			}
			c := &client{
				api: newMockAPIClient("local_file"), registry: "~", dir: workDir(t), format: "zip",
				bucketURL: (&url.URL{Scheme: "file", Path: storagePath}).String(),
				caches: []configuration.Cache{{
					Name: "test-cache", TargetPaths: []string{first, second},
					CacheKey: []configuration.KeyPart{{Source: configuration.SourceLiteral, Arg: "failed-restore"}},
				}},
			}
			for _, dir := range []string{first, second} {
				writeFile(t, filepath.Join(dir, "data"), "saved")
			}
			if _, err := c.Save(t.Context(), "test-cache"); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{first, second} {
				writeFile(t, filepath.Join(dir, "data"), "live")
				writeFile(t, filepath.Join(dir, "stale"), "live")
			}
			if tc.breakRestore != nil {
				tc.breakRestore(t, first, second)
			}

			_, err := c.Restore(t.Context(), "test-cache")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Restore error = %v, want %q", err, tc.wantErr)
			}
			if got := errors.Is(err, errRestoreMutatedTargets); got != tc.wantFatal {
				t.Fatalf("fatal = %v, want %v: %v", got, tc.wantFatal, err)
			}
			if tc.wantFatal {
				return
			}
			if err := restoreWithClient(t.Context(), logger.Discard, c, []string{"test-cache"}, 1, false); err != nil {
				t.Fatalf("restore that left targets unchanged should be fail-open: %v", err)
			}

			want := "live"
			if tc.wantErr == "" {
				want = "saved"
			}
			if got := readFile(t, filepath.Join(first, "data")); got != want {
				t.Errorf("first target data = %q, want %q", got, want)
			}
			_, staleErr := os.Stat(filepath.Join(first, "stale"))
			if (staleErr == nil) != (want == "live") {
				t.Errorf("first target stale file: %v", staleErr)
			}
			if entries, err := os.ReadDir(filepath.Dir(first)); err != nil || len(entries) != 1 {
				t.Errorf("staging copies left beside the first target: %v, %v", entries, err)
			}
		})
	}
}

// mkdir creates dir (and parents) and returns it, failing the test on error.
func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	return dir
}

// TestCacheIntegration_RestoreUnrecognizedFormatInvalidates covers the clean-break migration path:
// the entry still exists but points at an archive this agent can't read.
// Restore must degrade to a cache miss AND invalidate the stale entry,
// so a subsequent save can re-upload a v2 archive instead of being blocked by CacheEntryPeekExists.
func TestCacheIntegration_RestoreUnrecognizedFormatInvalidates(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, storageDir := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	// Save so the entry is committed and a blob exists.
	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Overwrite the stored blob (named by its digest; a .attrs.json sidecar sits
	// alongside it) with a v1-style archive that has no manifest.
	writeManifestlessArchive(t, filepath.Join(storageDir, saveResult.Archive.Sha256Sum))

	// Restore must not error, must report a miss, and must invalidate the entry.
	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with unrecognized format should not error, got: %v", err)
	}
	if restoreResult.CacheRestored {
		t.Error("unrecognized format should degrade to CacheRestored=false")
	}
	if restoreResult.CacheHit {
		t.Error("unrecognized format should not be a cache hit")
	}
	if len(mockClient.expireCalls) != 1 {
		t.Fatalf("expire calls = %d, want 1", len(mockClient.expireCalls))
	}

	// A subsequent save must re-upload, proving the entry was invalidated.
	resaveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	if !resaveResult.CacheEntryCreated {
		t.Error("expected re-save to re-create the invalidated entry")
	}
}

// TestCacheIntegration_RestoreCorruptArchiveInvalidates covers a blob that is
// not a valid archive at all (corrupted/truncated in storage). Like the
// unrecognized-format case, restore must degrade to a miss and invalidate the
// entry rather than failing the job.
func TestCacheIntegration_RestoreCorruptArchiveInvalidates(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, storageDir := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Corrupt the stored blob so it is no longer a valid zip.
	if err := os.WriteFile(filepath.Join(storageDir, saveResult.Archive.Sha256Sum), []byte("not a zip file"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with corrupt archive should not error, got: %v", err)
	}
	if restoreResult.CacheRestored {
		t.Error("corrupt archive should degrade to CacheRestored=false")
	}
	if restoreResult.CacheHit {
		t.Error("corrupt archive should not be a cache hit")
	}
	if len(mockClient.expireCalls) != 1 {
		t.Fatalf("expire calls = %d, want 1", len(mockClient.expireCalls))
	}

	// A subsequent save must re-upload, proving the entry was invalidated.
	resaveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	if !resaveResult.CacheEntryCreated {
		t.Error("expected re-save to re-create the invalidated entry")
	}
}

// writeManifestlessArchive overwrites path with a plain zip that has no v2
// manifest entry, simulating a v1/foreign archive.
func writeManifestlessArchive(t *testing.T, path string) {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer func() { _ = f.Close() }()

	zw := zip.NewWriter(f)
	w, err := zw.Create("cache/file.txt")
	if err != nil {
		t.Fatalf("zip Create: %v", err)
	}
	if _, err := w.Write([]byte("legacy")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close: %v", err)
	}
}

// TestCacheIntegration_RestorePoisonedBlobIsMiss is the flagship cache
// poisoning case: a perfectly valid archive planted under another entry's
// content-addressed name. Extraction would succeed silently if attempted, so
// the digest check is the only defence. A poisoned blob must be a clean miss:
// verified before any target folder is touched, never unpacked, existing files
// left intact, and the build continues. The entry is expired so a subsequent
// save replaces the bad blob instead of missing until TTL.
func TestCacheIntegration_RestorePoisonedBlobIsMiss(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, storageDir := setupTestCache(t, "local_file")
	mockClient := cacheClient.api.(*mockAPIClient)

	// Build the poisoned blob: a valid archive of the same target path that
	// carries a file an attacker wants planted.
	backdoor := filepath.Join(cacheDir, "backdoor.sh")
	if err := os.WriteFile(backdoor, []byte("#!/bin/sh\necho pwned\n"), 0o755); err != nil {
		t.Fatalf("write backdoor: %v", err)
	}
	poisonedSave, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save poisoned variant: %v", err)
	}
	poisonedBlob, err := os.ReadFile(filepath.Join(storageDir, poisonedSave.Archive.Sha256Sum))
	if err != nil {
		t.Fatalf("read poisoned blob: %v", err)
	}

	// Reset to a clean registry and save the legitimate cache.
	if err := os.Remove(backdoor); err != nil {
		t.Fatalf("remove backdoor: %v", err)
	}
	mockClient.registries["~"].cache = make(map[string]*mockCacheEntry)
	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !saveResult.CacheEntryCreated {
		t.Fatal("expected save to create an entry")
	}

	// Poison the store: keep the legitimate blob's content-addressed name but
	// swap in the poisoned bytes, so the fingerprint no longer matches the name.
	blobPath := filepath.Join(storageDir, saveResult.Archive.Sha256Sum)
	if err := os.WriteFile(blobPath, poisonedBlob, 0o644); err != nil {
		t.Fatalf("poison blob: %v", err)
	}

	// A sentinel in the target folder must survive: verification happens before
	// cleaning, so a mismatch never wipes good existing state.
	sentinel := filepath.Join(cacheDir, "pre-existing.txt")
	if err := os.WriteFile(sentinel, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// Restore must not error and must report a clean miss.
	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore with a poisoned blob should not error, got: %v", err)
	}
	if restoreResult.CacheRestored {
		t.Error("digest mismatch should degrade to CacheRestored=false")
	}
	if restoreResult.CacheHit {
		t.Error("digest mismatch should not be a cache hit")
	}

	// The poisoned archive was never unpacked.
	if _, err := os.Stat(backdoor); !os.IsNotExist(err) {
		t.Errorf("poisoned archive must never be extracted; stat backdoor: %v", err)
	}

	// Existing target files are untouched.
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("pre-existing target file should be untouched, stat: %v", err)
	}

	// The unverifiable entry is expired, targeting the resolved entry address.
	if len(mockClient.expireCalls) != 1 {
		t.Fatalf("expire calls = %d, want 1", len(mockClient.expireCalls))
	}
	expired := mockClient.expireCalls[0]
	if len(expired.CacheKey) != 1 || expired.CacheKey[0].Value != "v1-test-key" {
		t.Errorf("expire targeted cache_key %+v, want single part v1-test-key", expired.CacheKey)
	}

	// A subsequent save must re-upload, proving the entry was invalidated.
	resaveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	if !resaveResult.CacheEntryCreated {
		t.Error("expected re-save to re-create the invalidated entry")
	}
}

// TODO: restore fallback-matching coverage (was TestCacheIntegration_RestoreWithFallback,
// removed in the v2 migration) once agent-side fallback_limit parsing lands and the agent
// sends mandatory:false parts. Until then the agent only addresses exact matches.

func TestCacheIntegration_LargeFileChecksum(t *testing.T) {
	ctx := t.Context()

	cacheClient, cacheDir, _ := setupTestCache(t, "local_file")

	// Save cache
	result, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !result.CacheEntryCreated {
		t.Fatal("expected CacheEntryCreated to be true")
	}

	checksum1 := result.Archive.Sha256Sum
	if checksum1 == "" {
		t.Error("should have SHA256 checksum")
	}

	// Restore and save again
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if _, err = cacheClient.Restore(ctx, "test-cache"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Save again - should be detected as already exists
	result2, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if result2.CacheEntryCreated {
		t.Error("cache should already exist")
	}
}

func TestCacheIntegration_TransferMetrics(t *testing.T) {
	ctx := t.Context()

	cacheClient, _, _ := setupTestCache(t, "local_file")

	// Save cache and check transfer metrics
	saveResult, err := cacheClient.Save(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if saveResult.Transfer == nil {
		t.Fatal("expected Transfer to be non-nil")
	}

	if saveResult.Transfer.BytesTransferred <= 0 {
		t.Errorf("BytesTransferred should be > 0, got %d", saveResult.Transfer.BytesTransferred)
	}
	if saveResult.Transfer.TransferSpeed <= 0.0 {
		t.Errorf("TransferSpeed should be > 0, got %f", saveResult.Transfer.TransferSpeed)
	}
	if saveResult.Transfer.Duration <= 0 {
		t.Errorf("Duration should be > 0, got %v", saveResult.Transfer.Duration)
	}

	t.Logf("Upload: %d bytes at %.2f MB/s in %s",
		saveResult.Transfer.BytesTransferred,
		saveResult.Transfer.TransferSpeed,
		saveResult.Transfer.Duration)

	// Restore cache and check transfer metrics
	restoreResult, err := cacheClient.Restore(ctx, "test-cache")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if restoreResult.Transfer.BytesTransferred <= 0 {
		t.Errorf("BytesTransferred should be > 0, got %d", restoreResult.Transfer.BytesTransferred)
	}
	if restoreResult.Transfer.TransferSpeed <= 0.0 {
		t.Errorf("TransferSpeed should be > 0, got %f", restoreResult.Transfer.TransferSpeed)
	}
	if restoreResult.Transfer.Duration <= 0 {
		t.Errorf("Duration should be > 0, got %v", restoreResult.Transfer.Duration)
	}

	t.Logf("Download: %d bytes at %.2f MB/s in %s",
		restoreResult.Transfer.BytesTransferred,
		restoreResult.Transfer.TransferSpeed,
		restoreResult.Transfer.Duration)
}
