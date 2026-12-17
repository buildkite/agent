package clicommand

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/urfave/cli/v3"
)

func TestArtifactDownloadMultipleQueries(t *testing.T) {
	var firstDownloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/builds/my-build/artifacts/search":
			var matches []api.Artifact
			for _, name := range []string{"first.txt", "second.txt"} {
				query := r.URL.Query().Get("query")
				if query == name || query == "*.txt" {
					matches = append(matches, api.Artifact{
						ID: name, Path: name, FileSize: int64(len(name)),
						URL: "http://" + r.Host + "/" + name,
					})
				}
			}
			if err := json.NewEncoder(w).Encode(matches); err != nil {
				t.Errorf("encoding search response: %v", err)
			}
		case "/first.txt", "/second.txt":
			if r.URL.Path == "/first.txt" {
				firstDownloads.Add(1)
			}
			_, _ = fmt.Fprint(w, r.URL.Path[1:])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	dst := t.TempDir()
	cmd := *ArtifactDownloadCommand
	app := &cli.Command{Name: "buildkite-agent", Commands: []*cli.Command{&cmd}}
	err := app.Run(t.Context(), []string{
		"buildkite-agent", "download", "--endpoint", server.URL,
		"--agent-access-token", "job-token", "--build", "my-build", "missing", "first.txt", "*.txt", dst,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		data, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(data) != name {
			t.Errorf("download %s = %q, %v; want %q", name, data, err, name)
		}
	}
	if got := firstDownloads.Load(); got != 1 {
		t.Errorf("first.txt downloaded %d times; want 1", got)
	}
}
