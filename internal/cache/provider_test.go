package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func TestStorageProvider(t *testing.T) {
	for _, tc := range []struct {
		name             string
		multipart        bool
		failPut, failGet string
	}{
		{name: "single"},
		{name: "multipart", multipart: true},
		{name: "missing etag", multipart: true, failPut: "missing ETag"},
		{name: "denied", failPut: "403"},
		{name: "expired", failGet: "403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFile(t, "cache.yml", "caches:\n  - name: build\n    cache_key: [v1]\n    target_paths: [out]\n")
			writeFile(t, "out/result", "built")
			var mu sync.Mutex
			var archive bytes.Buffer
			var entry api.CacheEntryCreateReq
			var wantTags []string
			var committed, confirmed bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(r.URL.Path, "/blob/") {
					if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "signature=private" {
						t.Error("expected only signed URL authentication")
					}
					if r.Method == "PUT" {
						if tc.failPut == "403" {
							http.Error(w, r.RequestURI, http.StatusForbidden)
							return
						}
						want := entry.Blobs[0].FileSize - int64(archive.Len())
						if tc.multipart {
							want = min(want, 100)
						}
						if r.ContentLength != want {
							t.Errorf("Content-Length = %d, want %d", r.ContentLength, want)
						}
						if _, err := archive.ReadFrom(r.Body); err != nil {
							t.Error(err)
						}
						if tc.failPut == "" {
							w.Header().Set("ETag", fmt.Sprintf(`"%s"`, r.URL.Path))
						}
						return
					}
					if r.Method != "GET" || tc.failGet != "" {
						http.Error(w, r.RequestURI, http.StatusForbidden)
						return
					}
					_, _ = w.Write(archive.Bytes())
					return
				}
				w.Header().Set("Content-Type", "application/json")
				reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				url := "http://" + r.Host + "/blob/"
				switch r.URL.Path {
				case "/cache_registries/test":
					reply(api.CacheRegistryResp{Store: "storage_provider"})
				case "/cache_registries/test/store":
					if err := json.NewDecoder(r.Body).Decode(&entry); err != nil {
						t.Error(err)
						return
					}
					urls := []string{url + "whole?signature=private"}
					if tc.multipart {
						urls = nil
						for offset := int64(0); offset < entry.Blobs[0].FileSize; offset += 100 {
							urls = append(urls, fmt.Sprintf("%s%d?signature=private", url, offset))
							wantTags = append(wantTags, fmt.Sprintf(`"/blob/%d"`, offset))
						}
					}
					reply(api.CacheEntryCreateResp{
						Store: "storage_provider", UploadID: "one",
						Multipart: tc.multipart, PartSize: 100, UploadInstructions: urls,
					})
				case "/cache_registries/test/commit":
					var commit api.CacheEntryCommitReq
					if err := json.NewDecoder(r.Body).Decode(&commit); err != nil {
						t.Error(err)
					}
					if !slices.Equal(commit.ETags, wantTags) || commit.UploadID != "one" || commit.Stats == nil || commit.Stats.Backend != "storage_provider" {
						t.Errorf("unexpected commit: %+v, want tags %v", commit, wantTags)
					}
					committed = true
					reply(struct{}{})
				case "/cache_registries/test/retrieve":
					reply(api.CacheEntryRetrieveResp{
						Store: "storage_provider", TargetPaths: entry.TargetPaths,
						CacheKey: entry.CacheKey, Blobs: entry.Blobs,
						DownloadInstructions: []string{url + "whole?signature=private"},
					})
				case "/cache_registries/test/confirm":
					confirmed = true
					reply(struct{}{})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			log := logger.NewBuffer()
			client := api.NewClient(log, api.Config{Endpoint: server.URL, Token: "token", DebugHTTP: true})
			c, _, err := newClient(log, client, Config{Registry: "test", CacheConfigFile: "cache.yml", Dir: workDir(t), Force: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Save(t.Context(), "build")
			want := "built"
			if tc.failPut == "" {
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, "out/result", "existing")
				_, err = c.Restore(t.Context(), "build")
				if tc.failGet != "" {
					want = "existing"
				}
			}
			if got := readFile(t, "out/result"); got != want {
				t.Errorf("result = %q, want %q", got, want)
			}
			if reason := tc.failPut + tc.failGet; (err != nil) != (reason != "") || !strings.Contains(fmt.Sprint(err), reason) {
				t.Errorf("error = %v, want %q", err, reason)
			}
			if strings.Contains(fmt.Sprint(log.Messages, err), "signature=private") {
				t.Error("signed URL leaked")
			}
			mu.Lock()
			defer mu.Unlock()
			if committed != (tc.failPut == "") || confirmed != (tc.failPut == "" && tc.failGet == "") {
				t.Errorf("committed=%t confirmed=%t", committed, confirmed)
			}
		})
	}
}
