package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/cache/configuration"
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
)

// mockCacheClient is a mock implementation of the CacheClient interface for testing
type mockCacheClient struct {
	saveFunc    func(ctx context.Context, cacheID string) (SaveResult, error)
	restoreFunc func(ctx context.Context, cacheID string) (RestoreResult, error)
	listFunc    func() []configuration.Cache
}

func (m *mockCacheClient) Save(ctx context.Context, cacheID string) (SaveResult, error) {
	if m.saveFunc != nil {
		return m.saveFunc(ctx, cacheID)
	}
	return SaveResult{}, nil
}

func (m *mockCacheClient) Restore(ctx context.Context, cacheID string) (RestoreResult, error) {
	if m.restoreFunc != nil {
		return m.restoreFunc(ctx, cacheID)
	}
	return RestoreResult{}, nil
}

func (m *mockCacheClient) ListCaches() []configuration.Cache {
	if m.listFunc != nil {
		return m.listFunc()
	}
	return nil
}

// Test helpers

func createTempCacheConfig(t *testing.T, content string) string {
	t.Helper()
	tmpDir := t.TempDir()
	configFile := filepath.Join(tmpDir, "cache.yml")
	err := os.WriteFile(configFile, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("os.WriteFile(%q, []byte(content), %d) error = %v, want nil", configFile, 0o600, err)
	}
	return configFile
}

// Tests for saveWithClient

func TestSaveWithClient_CacheEntryCreated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			return SaveResult{
				CacheEntryCreated: true,
				Key:               "test-key-v1",
				TotalDuration:     5200 * time.Millisecond,
				Archive: ArchiveMetrics{
					Size:             1024,
					WrittenBytes:     2560,
					WrittenEntries:   10,
					CompressionRatio: 2.5,
					Duration:         2100 * time.Millisecond,
				},
				Transfer: &TransferMetrics{
					Backend:       "s3",
					TransferSpeed: 5.5,
					Duration:      2800 * time.Millisecond,
					PartCount:     2,
					Concurrency:   4,
				},
			}, nil
		},
	}

	var output bytes.Buffer
	l := logger.NewConsoleLogger(logger.NewTextPrinter(&output), nil)
	err := saveWithClient(ctx, l, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(ctx, l, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
	got := output.String()
	for _, want := range []string{"Cache saved", "total_duration=5.2s", "archive_duration=2.1s", "transfer_duration=2.8s", "backend=s3"} {
		if !strings.Contains(got, want) {
			t.Errorf("save output = %q, want %q", got, want)
		}
	}
}

// An entry created without an upload has no Transfer; logging it must not
// dereference the nil pointer.
func TestSaveWithClient_UploadSkipped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			return SaveResult{
				CacheEntryCreated: true,
				UploadSkipped:     true,
				Key:               "test-key-v1",
				TotalDuration:     1900 * time.Millisecond,
				Archive: ArchiveMetrics{
					Size:           1024,
					WrittenBytes:   4096,
					WrittenEntries: 42,
					Duration:       1600 * time.Millisecond,
				},
			}, nil
		},
	}

	var output bytes.Buffer
	l := logger.NewConsoleLogger(logger.NewTextPrinter(&output), nil)
	err := saveWithClient(ctx, l, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(ctx, l, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
	got := output.String()
	for _, want := range []string{"upload skipped", "total_duration=1.9s", "archive_duration=1.6s", "written_entries=42"} {
		if !strings.Contains(got, want) {
			t.Errorf("upload-skipped output = %q, want %q", got, want)
		}
	}
}

func TestSaveWithClient_CacheAlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			return SaveResult{
				CacheEntryCreated: false,
				Key:               "test-key-v1",
			}, nil
		},
	}

	err := saveWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
}

func TestSaveWithClient_MultipleCaches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	callCount := 0
	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			callCount++
			return SaveResult{
				CacheEntryCreated: true,
				Key:               fmt.Sprintf("key-%s", cacheID),
				Archive: ArchiveMetrics{
					Size:             100,
					WrittenBytes:     100,
					WrittenEntries:   1,
					CompressionRatio: 1.0,
				},
				Transfer: &TransferMetrics{
					TransferSpeed: 1.0,
				},
			}, nil
		},
	}

	err := saveWithClient(ctx, logger.Discard, mock, []string{"cache1", "cache2", "cache3"}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{\"cache1\", \"cache2\", \"cache3\"}, %d) error = %v, want nil", 1, err)
	}
	if got, want := callCount, 3; got != want {
		t.Fatalf("Expected Save to be called 3 times")
	}
}

func TestSaveWithClient_Error(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	expectedErr := errors.New("save failed")
	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			return SaveResult{}, expectedErr
		},
	}

	// failOnError=true: a save failure is fatal and propagates.
	err := saveWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, true)
	if err == nil {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want non-nil error", 1, err)
	}
	if want := "failed to save cache"; !strings.Contains(err.Error(), want) {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want error containing %q", 1, err, want)
	}
	if want := "save failed"; !strings.Contains(err.Error(), want) {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want error containing %q", 1, err, want)
	}
}

func TestSaveWithClient_EmptyCacheIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			t.Fatalf("Save should not be called with empty cache IDs")
			return SaveResult{}, nil
		},
	}

	err := saveWithClient(ctx, logger.Discard, mock, []string{}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(ctx, logger.Discard, mock, []string{}, %d) error = %v, want nil", 1, err)
	}
}

// Tests for restoreWithClient

func TestRestoreWithClient_CacheHit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			return RestoreResult{
				CacheHit:      true,
				CacheRestored: true,
				FallbackUsed:  false,
				Key:           "test-key-v1",
				Archive: ArchiveMetrics{
					Size:             1024,
					WrittenBytes:     1024,
					WrittenEntries:   10,
					CompressionRatio: 2.5,
				},
				Transfer: TransferMetrics{
					TransferSpeed: 5.5,
				},
			}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
}

func TestRestoreWithClient_FallbackUsed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			return RestoreResult{
				CacheHit:      false,
				CacheRestored: true,
				FallbackUsed:  true,
				Key:           "test-key-fallback",
				Archive: ArchiveMetrics{
					Size:             512,
					WrittenBytes:     512,
					WrittenEntries:   5,
					CompressionRatio: 2.0,
				},
				Transfer: TransferMetrics{
					TransferSpeed: 3.5,
				},
			}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
}

func TestRestoreWithClient_CacheMiss(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			return RestoreResult{
				CacheHit:      false,
				CacheRestored: false,
				FallbackUsed:  false,
				Key:           "test-key-v1",
			}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want nil", 1, err)
	}
}

func TestRestoreWithClient_MultipleCaches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	callCount := 0
	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			callCount++
			return RestoreResult{
				CacheHit:      true,
				CacheRestored: true,
				Key:           fmt.Sprintf("key-%s", cacheID),
			}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1", "cache2", "cache3"}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\", \"cache2\", \"cache3\"}, %d) error = %v, want nil", 1, err)
	}
	if got, want := callCount, 3; got != want {
		t.Fatalf("Expected Restore to be called 3 times")
	}
}

func TestRestoreWithClient_Error(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	expectedErr := errors.New("restore failed")
	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			return RestoreResult{}, expectedErr
		},
	}

	// failOnError=true: a restore failure is fatal and propagates.
	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, true)
	if err == nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want non-nil error", 1, err)
	}
	if want := "failed to restore cache"; !strings.Contains(err.Error(), want) {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want error containing %q", 1, err, want)
	}
	if want := "restore failed"; !strings.Contains(err.Error(), want) {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{\"cache1\"}, %d) error = %v, want error containing %q", 1, err, want)
	}
}

func TestRestoreWithClient_EmptyCacheIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			t.Fatalf("Restore should not be called with empty cache IDs")
			return RestoreResult{}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(ctx, logger.Discard, mock, []string{}, %d) error = %v, want nil", 1, err)
	}
}

// Fail-open behaviour (the default): a save/restore failure is logged and
// skipped rather than failing the whole batch.

func TestSaveWithClient_FailOpenSkipsError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	callCount := 0
	mock := &mockCacheClient{
		saveFunc: func(ctx context.Context, cacheID string) (SaveResult, error) {
			callCount++
			if cacheID == "cache2" {
				return SaveResult{}, errors.New("save failed")
			}
			return SaveResult{CacheEntryCreated: false, Key: cacheID}, nil
		},
	}

	err := saveWithClient(ctx, logger.Discard, mock, []string{"cache1", "cache2", "cache3"}, 1, false)
	if err != nil {
		t.Fatalf("saveWithClient(..., failOnError=false) error = %v, want nil (failure should be skipped)", err)
	}
	if got, want := callCount, 3; got != want {
		t.Fatalf("Save call count = %d, want %d (all caches processed despite one failing)", got, want)
	}
}

func TestRestoreWithClient_FailOpenSkipsError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	callCount := 0
	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			callCount++
			if cacheID == "cache2" {
				return RestoreResult{}, errors.New("restore failed")
			}
			return RestoreResult{Key: cacheID}, nil
		},
	}

	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1", "cache2", "cache3"}, 1, false)
	if err != nil {
		t.Fatalf("restoreWithClient(..., failOnError=false) error = %v, want nil (failure should be skipped)", err)
	}
	if got, want := callCount, 3; got != want {
		t.Fatalf("Restore call count = %d, want %d (all caches processed despite one failing)", got, want)
	}
}

func TestRestoreWithClient_MutatedTargetsErrorIsFatal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mock := &mockCacheClient{
		restoreFunc: func(ctx context.Context, cacheID string) (RestoreResult, error) {
			return RestoreResult{}, errors.Join(errRestoreMutatedTargets, errors.New("failed to extract cache"))
		},
	}

	// Even fail-open, a restore that already mutated target paths must fail the
	// build rather than run against a partial workspace.
	err := restoreWithClient(ctx, logger.Discard, mock, []string{"cache1"}, 1, false)
	if err == nil {
		t.Fatalf("restoreWithClient(..., failOnError=false) with a mutated-targets error = nil, want non-nil (must stay fatal)")
	}
	if !errors.Is(err, errRestoreMutatedTargets) {
		t.Fatalf("restoreWithClient error = %v, want wrapped errRestoreMutatedTargets", err)
	}
}

// Tests for newClient

func TestNewClient_InvalidCacheIDs(t *testing.T) {
	t.Parallel()

	config := `caches:
  - name: cache1
    cache_key:
      - test-key-1
    target_paths:
      - path1
  - name: cache2
    cache_key:
      - test-key-2
    target_paths:
      - path2
`
	configFile := createTempCacheConfig(t, config)

	cfg := Config{
		CacheConfigFile: configFile,
		Names:           []string{"cache1", "invalid1", "cache2", "invalid2"},
		BucketURL:       "s3://test-bucket",
	}

	_, _, err := newClient(logger.Discard, nil, cfg)
	if err == nil {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want non-nil error", err)
	}
	if want := "cache names not found in configuration"; !strings.Contains(err.Error(), want) {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want error containing %q", err, want)
	}
	if want := "invalid1"; !strings.Contains(err.Error(), want) {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want error containing %q", err, want)
	}
	if want := "invalid2"; !strings.Contains(err.Error(), want) {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want error containing %q", err, want)
	}
}

func TestNewClient_ValidCacheIDs(t *testing.T) {
	t.Parallel()

	config := `caches:
  - name: cache1
    cache_key:
      - test-key-1
    target_paths:
      - path1
  - name: cache2
    cache_key:
      - test-key-2
    target_paths:
      - path2
`
	configFile := createTempCacheConfig(t, config)

	cfg := Config{
		CacheConfigFile: configFile,
		Names:           []string{"cache1", "cache2"},
		BucketURL:       "s3://test-bucket",
	}

	client, cacheIDs, err := newClient(logger.Discard, nil, cfg)
	if err != nil {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want nil", err)
	}
	if got := client; got == nil {
		t.Fatalf("newClient(logger.Discard, nil, cfg) = %v, want non-nil value", got)
	}
	if diff := cmp.Diff(cacheIDs, []string{"cache1", "cache2"}); diff != "" {
		t.Fatalf("newClient(logger.Discard, nil, cfg) diff (-got +want):\n%s", diff)
	}
}

func TestNewClient_AllCaches(t *testing.T) {
	t.Parallel()

	config := `caches:
  - name: cache1
    cache_key:
      - test-key-1
    target_paths:
      - path1
  - name: cache2
    cache_key:
      - test-key-2
    target_paths:
      - path2
`
	configFile := createTempCacheConfig(t, config)

	cfg := Config{
		CacheConfigFile: configFile,
		Names:           []string{},
		BucketURL:       "s3://test-bucket",
	}

	client, cacheIDs, err := newClient(logger.Discard, nil, cfg)
	if err != nil {
		t.Fatalf("newClient(logger.Discard, nil, cfg) error = %v, want nil", err)
	}
	if got := client; got == nil {
		t.Fatalf("newClient(logger.Discard, nil, cfg) = %v, want non-nil value", got)
	}
	if diff := cmp.Diff(slices.Sorted(slices.Values(cacheIDs)), slices.Sorted(slices.Values([]string{"cache1", "cache2"}))); diff != "" {
		t.Fatalf("newClient(logger.Discard, nil, cfg) sorted diff (-got +want):\n%s", diff)
	}
}

func TestSaveAndRestoreCaches(t *testing.T) {
	t.Chdir(t.TempDir()) // Relative targets must not resolve against the process working directory.
	reg := &fakeRegistry{entries: map[string]api.CacheEntryRetrieveResp{}, pending: map[string]api.CacheEntryRetrieveResp{}}
	server := httptest.NewServer(reg)
	t.Cleanup(server.Close)
	apiClient := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL, Token: "token"})
	storage := "/" + strings.TrimPrefix(filepath.ToSlash(t.TempDir()), "/")
	literal := func(arg string, fallbackLimit bool) configuration.KeyPart {
		return configuration.KeyPart{Source: configuration.SourceLiteral, Arg: arg, FallbackLimit: fallbackLimit}
	}
	build := configuration.Cache{Name: "build", CacheKey: []configuration.KeyPart{literal("repo", true), literal("day-2", false)}, TargetPaths: []string{"out"}}
	cfg := func(dir string) Config {
		return Config{Registry: "test", BucketURL: (&url.URL{Scheme: "file", Path: storage}).String(), Dir: dir}
	}

	saveDir := t.TempDir()
	writeFile(t, filepath.Join(saveDir, "out", "file"), "saved")
	saved, err := Save(t.Context(), apiClient, cfg(saveDir), []configuration.Cache{build})
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if len(saved) != 1 || !saved[0].CacheEntryCreated {
		t.Fatalf("Save() = %+v, want one created entry", saved)
	}
	// Saves never replace an existing entry.
	writeFile(t, filepath.Join(saveDir, "out", "file"), "changed")
	if again, err := Save(t.Context(), apiClient, cfg(saveDir), []configuration.Cache{build}); err != nil || len(again) != 1 || again[0].CacheEntryCreated {
		t.Fatalf("second Save() = %+v, %v; want the existing entry kept", again, err)
	}

	// A later key that the registry resolves to the saved entry through its fallback.
	later := build
	later.Name = "later"
	later.CacheKey = []configuration.KeyPart{literal("repo", true), literal("day-3", false)}
	entry := reg.entries[fakeAddr(build.TargetPaths, []api.CacheKeyPart{{Value: "repo", Mandatory: true}, {Value: "day-2"}})]
	entry.Fallback = true
	reg.entries[fakeAddr(later.TargetPaths, []api.CacheKeyPart{{Value: "repo", Mandatory: true}, {Value: "day-3"}})] = entry
	missing := configuration.Cache{Name: "missing", CacheKey: []configuration.KeyPart{literal("other", false)}, TargetPaths: []string{"other"}}

	restoreDir := t.TempDir()
	restored, err := Restore(t.Context(), apiClient, cfg(restoreDir), []configuration.Cache{build, later, missing})
	if err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	got := make([]string, len(restored))
	for i, r := range restored {
		got[i] = fmt.Sprintf("restored=%t hit=%t fallback=%t key=%s", r.CacheRestored, r.CacheHit, r.FallbackUsed, r.Key)
	}
	want := []string{
		"restored=true hit=true fallback=false key=repo-day-2",
		"restored=true hit=false fallback=true key=repo-day-2",
		"restored=false hit=false fallback=false key=other",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("Restore() results diff (-got +want):\n%s", diff)
	}
	if got := readFile(t, filepath.Join(restoreDir, "out", "file")); got != "saved" {
		t.Errorf("restored out/file = %q, want %q", got, "saved")
	}
	if _, err := os.Stat("out"); !os.IsNotExist(err) {
		t.Errorf("os.Stat(%q) in the process working directory error = %v, want not exist", "out", err)
	}
}

func TestRestoreCachesRejectsInvalidCaches(t *testing.T) {
	build := configuration.Cache{
		Name:        "build",
		CacheKey:    []configuration.KeyPart{{Source: configuration.SourceLiteral, Arg: "key"}},
		TargetPaths: []string{"out"},
	}
	fromEnv := build
	fromEnv.CacheKey = []configuration.KeyPart{{Source: configuration.SourceEnv, Arg: "HOME"}}
	templated := build
	templated.TargetPaths = []string{"${HOME}/out"}
	for name, caches := range map[string][]configuration.Cache{
		"templated target":     {templated},
		"non-literal key part": {fromEnv},
		"duplicate name":       {build, build},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Restore(t.Context(), nil, Config{Dir: t.TempDir()}, caches); !errors.Is(err, ErrInvalidConfiguration) {
				t.Errorf("Restore() error = %v, want ErrInvalidConfiguration", err)
			}
		})
	}
}
