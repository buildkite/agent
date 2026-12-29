package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func newTestCacheClient(t *testing.T, endpoint string) *api.Client {
	t.Helper()
	return api.NewClient(logger.Discard, api.Config{
		Endpoint:  endpoint,
		Token:     "test-token",
		UserAgent: "test-agent",
	})
}

func TestCacheEntryPeekExists_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPost)
		}
		if got, want := r.Header.Get("Authorization"), "Token test-token"; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("User-Agent"), "test-agent"; got != want {
			t.Errorf("User-Agent = %q, want %q", got, want)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(api.CacheEntryPeekResp{Message: "Cache exists"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, exists, _, err := client.CacheEntryPeekExists(t.Context(), "test-slug", api.CacheEntryPeekReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryPeekExists error = %v, want nil", err)
	}
	if !exists {
		t.Error("exists = false, want true")
	}
	if got, want := resp.Message, "Cache exists"; got != want {
		t.Errorf("resp.Message = %q, want %q", got, want)
	}
}

func TestCacheEntryPeekExists_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(api.CacheEntryPeekResp{Message: api.CacheEntryNotFound})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, exists, _, err := client.CacheEntryPeekExists(t.Context(), "test-slug", api.CacheEntryPeekReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "nonexistent-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryPeekExists error = %v, want nil", err)
	}
	if exists {
		t.Error("exists = true, want false")
	}
	if got, want := resp.Message, api.CacheEntryNotFound; got != want {
		t.Errorf("resp.Message = %q, want %q", got, want)
	}
}

func TestCacheEntryPeekExists_WrongContentType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("plain text response"))
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, _, err := client.CacheEntryPeekExists(t.Context(), "test-slug", api.CacheEntryPeekReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err == nil {
		t.Error("CacheEntryPeekExists error = nil, want non-nil for wrong content type")
	}
}

func TestCacheEntryPeekExists_CacheRegistryNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(api.CacheEntryPeekResp{Message: api.CacheRegistryNotFound})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, _, err := client.CacheEntryPeekExists(t.Context(), "test-slug", api.CacheEntryPeekReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err == nil {
		t.Error("CacheEntryPeekExists error = nil, want non-nil for cache registry not found")
	}
}

func TestCacheEntryPeekExists_ContentTypeWithCharset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(api.CacheEntryPeekResp{Message: "Cache exists"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, exists, _, err := client.CacheEntryPeekExists(t.Context(), "test-slug", api.CacheEntryPeekReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryPeekExists error = %v, want nil", err)
	}
	if !exists {
		t.Error("exists = false, want true")
	}
	if got, want := resp.Message, "Cache exists"; got != want {
		t.Errorf("resp.Message = %q, want %q", got, want)
	}
}

func TestCacheEntryCreate_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPut)
		}
		var req api.CacheEntryCreateReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if len(req.CacheKey) != 1 || req.CacheKey[0].Value != "test-key" {
			t.Errorf("req.CacheKey = %+v, want single part with value %q", req.CacheKey, "test-key")
		}
		if len(req.Blobs) != 1 || req.Blobs[0].Digest.Value != "abc123" {
			t.Errorf("req.Blobs = %+v, want single blob with digest %q", req.Blobs, "abc123")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(api.CacheEntryCreateResp{
			UploadID:           "upload-123",
			Multipart:          false,
			UploadInstructions: []string{"curl -X PUT..."},
			Message:            "Created successfully",
		})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, _, err := client.CacheEntryCreate(t.Context(), "test-slug", api.CacheEntryCreateReq{
		TargetPaths: []string{"/path/1", "/path/2"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
		Blobs: []api.CacheBlob{{
			Digest:      api.CacheDigest{Algorithm: "sha256", Value: "abc123"},
			FileSize:    1024,
			Compression: "zstd",
		}},
		Platform: "linux/amd64",
	})
	if err != nil {
		t.Fatalf("CacheEntryCreate error = %v, want nil", err)
	}
	if got, want := resp.UploadID, "upload-123"; got != want {
		t.Errorf("resp.UploadID = %q, want %q", got, want)
	}
	if resp.Multipart {
		t.Error("resp.Multipart = true, want false")
	}
}

func TestCacheEntryRetrieve_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPost)
		}
		var req api.CacheEntryRetrieveReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if len(req.CacheKey) != 1 || req.CacheKey[0].Value != "test-key" {
			t.Errorf("req.CacheKey = %+v, want single part with value %q", req.CacheKey, "test-key")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(api.CacheEntryRetrieveResp{
			TargetPaths:          []string{"node_modules"},
			CacheKey:             []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
			Blobs:                []api.CacheBlob{{Digest: api.CacheDigest{Algorithm: "sha256", Value: "abc123"}, FileSize: 1024, Compression: "zstd"}},
			Fallback:             false,
			ExpiresAt:            time.Now().Add(24 * time.Hour),
			Multipart:            false,
			DownloadInstructions: []string{"curl -X GET..."},
			Message:              "Retrieved successfully",
		})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, found, _, err := client.CacheEntryRetrieve(t.Context(), "test-slug", api.CacheEntryRetrieveReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryRetrieve error = %v, want nil", err)
	}
	if !found {
		t.Error("found = false, want true")
	}
	if len(resp.CacheKey) != 1 || resp.CacheKey[0].Value != "test-key" {
		t.Errorf("resp.CacheKey = %+v, want single part with value %q", resp.CacheKey, "test-key")
	}
	if resp.Fallback {
		t.Error("resp.Fallback = true, want false")
	}
}

func TestCacheEntryRetrieve_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(api.CacheEntryRetrieveResp{Message: api.CacheEntryNotFound})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, found, _, err := client.CacheEntryRetrieve(t.Context(), "test-slug", api.CacheEntryRetrieveReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "nonexistent-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryRetrieve error = %v, want nil", err)
	}
	if found {
		t.Error("found = true, want false")
	}
	if got, want := resp.Message, api.CacheEntryNotFound; got != want {
		t.Errorf("resp.Message = %q, want %q", got, want)
	}
}

func TestCacheEntryCommit_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPut)
		}
		var req api.CacheEntryCommitReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if got, want := req.UploadID, "upload-123"; got != want {
			t.Errorf("req.UploadID = %q, want %q", got, want)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(api.CacheEntryCommitResp{Message: "Committed successfully"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, _, err := client.CacheEntryCommit(t.Context(), "test-slug", api.CacheEntryCommitReq{
		UploadID: "upload-123",
	})
	if err != nil {
		t.Fatalf("CacheEntryCommit error = %v, want nil", err)
	}
	if got, want := resp.Message, "Committed successfully"; got != want {
		t.Errorf("resp.Message = %q, want %q", got, want)
	}
}

func TestCacheEntryCommit_Failure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(api.CacheEntryCommitResp{Message: "Invalid upload ID"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, err := client.CacheEntryCommit(t.Context(), "test-slug", api.CacheEntryCommitReq{
		UploadID: "invalid-upload-id",
	})
	if err == nil {
		t.Error("CacheEntryCommit error = nil, want non-nil for bad request")
	}
}

func TestCacheEntryExpire_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPost)
		}
		if !strings.HasSuffix(r.URL.Path, "/cache_registries/test-slug/expire") {
			t.Errorf("path = %q, want suffix %q", r.URL.Path, "/cache_registries/test-slug/expire")
		}
		var req api.CacheEntryExpireReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if len(req.TargetPaths) != 1 || req.TargetPaths[0] != "node_modules" {
			t.Errorf("req.TargetPaths = %v, want [node_modules]", req.TargetPaths)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "Cache entry expired", "existed": true})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, _, err := client.CacheEntryExpire(t.Context(), "test-slug", api.CacheEntryExpireReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "v1", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryExpire error = %v, want nil", err)
	}
	if !resp.Existed {
		t.Error("resp.Existed = false, want true")
	}
}

// A 2xx response reporting existed: false is an idempotent no-op, not an
// error — callers must be able to tell the two apart rather than assuming
// every successful call deleted something.
func TestCacheEntryExpire_ExistedFalseIsNotAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "Cache entry expired", "existed": false})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	resp, _, err := client.CacheEntryExpire(t.Context(), "test-slug", api.CacheEntryExpireReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "v1", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryExpire error = %v, want nil", err)
	}
	if resp.Existed {
		t.Error("resp.Existed = true, want false for an idempotent no-op")
	}
}

// A non-2xx status (e.g. a missing /expire route during backend rollout, or a
// CacheRegistryNotFound) must surface as an error rather than be swallowed as a
// successful idempotent miss.
func TestCacheEntryExpire_NonSuccessIsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, err := client.CacheEntryExpire(t.Context(), "test-slug", api.CacheEntryExpireReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "v1", Mandatory: true}},
	})
	if err == nil {
		t.Error("CacheEntryExpire error = nil, want non-nil for non-2xx status")
	}
}

// TestCacheEntryRetrieveAndExpire_ScopesRoundTripThroughWire proves Scopes
// survives real JSON encoding/decoding across both endpoints — not just
// struct-to-struct assignment in Go — mirroring what invalidateStaleEntry does:
// take the scopes retrieve resolved and echo them back on expire verbatim.
func TestCacheEntryRetrieveAndExpire_ScopesRoundTripThroughWire(t *testing.T) {
	wantScopes := map[string]string{"branch": "main"}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/retrieve"):
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(api.CacheEntryRetrieveResp{
				TargetPaths: []string{"node_modules"},
				CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
				Blobs:       []api.CacheBlob{{Digest: api.CacheDigest{Algorithm: "sha256", Value: "abc123"}, FileSize: 1024}},
				ExpiresAt:   time.Now().Add(24 * time.Hour),
				Scopes:      wantScopes,
			})
		case strings.HasSuffix(r.URL.Path, "/expire"):
			var req api.CacheEntryExpireReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode expire request body: %v", err)
			}
			if got := req.Scopes; !reflect.DeepEqual(got, wantScopes) {
				t.Errorf("expire request scopes = %+v, want %+v", got, wantScopes)
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Cache entry expired", "existed": true})
		default:
			t.Fatalf("unexpected request path: %s", r.URL.Path)
		}
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	retrieveResp, found, _, err := client.CacheEntryRetrieve(t.Context(), "test-slug", api.CacheEntryRetrieveReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "test-key", Mandatory: true}},
	})
	if err != nil {
		t.Fatalf("CacheEntryRetrieve error = %v, want nil", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if got := retrieveResp.Scopes; !reflect.DeepEqual(got, wantScopes) {
		t.Fatalf("retrieve response scopes = %+v, want %+v", got, wantScopes)
	}

	expireResp, _, err := client.CacheEntryExpire(t.Context(), "test-slug", api.CacheEntryExpireReq{
		TargetPaths: retrieveResp.TargetPaths,
		CacheKey:    retrieveResp.CacheKey,
		Scopes:      retrieveResp.Scopes,
	})
	if err != nil {
		t.Fatalf("CacheEntryExpire error = %v, want nil", err)
	}
	if !expireResp.Existed {
		t.Error("expireResp.Existed = false, want true")
	}
}

func TestCacheEntryConfirm_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want %q", r.Method, http.MethodPost)
		}
		if !strings.HasSuffix(r.URL.Path, "/cache_registries/test-slug/confirm") {
			t.Errorf("path = %q, want suffix %q", r.URL.Path, "/cache_registries/test-slug/confirm")
		}
		var req api.CacheEntryConfirmReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if len(req.TargetPaths) != 1 || req.TargetPaths[0] != "node_modules" {
			t.Errorf("req.TargetPaths = %v, want [node_modules]", req.TargetPaths)
		}
		if !req.Fallback {
			t.Errorf("req.Fallback = false, want true")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "Restore confirmed"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, err := client.CacheEntryConfirm(t.Context(), "test-slug", api.CacheEntryConfirmReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "v1", Mandatory: true}},
		Fallback:    true,
	})
	if err != nil {
		t.Fatalf("CacheEntryConfirm error = %v, want nil", err)
	}
}

// A non-2xx status must surface as an error rather than be swallowed as a
// successful confirmation.
func TestCacheEntryConfirm_NonSuccessIsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
	}))
	defer server.Close()

	client := newTestCacheClient(t, server.URL)

	_, _, err := client.CacheEntryConfirm(t.Context(), "test-slug", api.CacheEntryConfirmReq{
		TargetPaths: []string{"node_modules"},
		CacheKey:    []api.CacheKeyPart{{Value: "v1", Mandatory: true}},
	})
	if err == nil {
		t.Error("CacheEntryConfirm error = nil, want non-nil for non-2xx status")
	}
}

// The backend allowlists these exact keys, so a rename here silently drops
// the stat from its logs.
func TestCacheStats_JSON(t *testing.T) {
	cleanupMs := int64(7)
	got, err := json.Marshal(api.CacheEntryCommitReq{
		UploadID: "upload-123",
		Stats: &api.CacheStats{
			Backend: "s3", TotalMs: 1, ArchiveMs: 2, TransferMs: 3, CleanupMs: &cleanupMs,
			CompressedBytes: 4, UncompressedBytes: 5, EntryCount: 6, PartCount: 8, Concurrency: 9,
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	want := `{"upload_id":"upload-123","stats":{"backend":"s3","total_ms":1,"archive_ms":2,"transfer_ms":3,"cleanup_ms":7,"compressed_bytes":4,"uncompressed_bytes":5,"entry_count":6,"part_count":8,"concurrency":9}}`
	if string(got) != want {
		t.Errorf("json.Marshal = %s\nwant %s", got, want)
	}

	got, err = json.Marshal(api.CacheEntryCommitReq{UploadID: "upload-123"})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if want := `{"upload_id":"upload-123"}`; string(got) != want {
		t.Errorf("json.Marshal without stats = %s, want %s", got, want)
	}
}
