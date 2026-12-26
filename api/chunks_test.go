package api_test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func TestUploadChunk(t *testing.T) {
	log, err := os.ReadFile("../internal/process/fixtures/npm.sh.raw")
	if err != nil {
		t.Fatal(err)
	}
	sizes := []int{128 << 10, 0, 16, 64, 4096}
	inputs := make(map[string][]byte)
	for i := range 5 {
		for j, size := range sizes {
			start := i*4096 + j*256
			inputs[fmt.Sprint(i*len(sizes)+j)] = log[start : start+size]
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Content-Encoding"); got != "gzip" {
			t.Errorf("Content-Encoding = %q, want gzip", got)
		}
		if got := r.Header.Get("Content-Type"); got != "text/plain" {
			t.Errorf("Content-Type = %q, want text/plain", got)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("X-Compressed-Bytes", fmt.Sprint(len(raw)))
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = z.Close() }()
		data, err := io.ReadAll(z)
		if err != nil {
			t.Error(err)
		}
		seq := r.URL.Query().Get("sequence")
		if want, ok := inputs[seq]; !ok || !bytes.Equal(data, want) {
			t.Errorf("decompressed chunk %s differs from input", seq)
		}
	}))
	t.Cleanup(server.Close)
	client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL})
	upload := func(t *testing.T, i int) {
		t.Helper()
		for j := range sizes {
			seq := uint64(i*len(sizes) + j)
			data := inputs[fmt.Sprint(seq)]
			chunk := &api.Chunk{Sequence: seq, Data: data, Size: uint64(len(data))}
			resp, err := client.UploadChunk(t.Context(), "job", chunk)
			if err != nil {
				t.Fatal(err)
			}
			if want := resp.Header.Get("X-Compressed-Bytes"); chunk.CompressedBytes == 0 || fmt.Sprint(chunk.CompressedBytes) != want {
				t.Errorf("chunk %d: CompressedBytes = %d, want %s", seq, chunk.CompressedBytes, want)
			}
		}
	}
	upload(t, 0)
	for i := 1; i <= 4; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			upload(t, i)
		})
	}
}

type chunkTransport struct{}

func (chunkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() { _ = req.Body.Close() }()
	if _, err := io.Copy(io.Discard, req.Body); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func BenchmarkUploadChunk(b *testing.B) {
	data, err := os.ReadFile("../internal/process/fixtures/npm.sh.raw")
	if err != nil {
		b.Fatal(err)
	}
	l := logger.NewConsoleLogger(logger.NewTextPrinter(io.Discard), func(int) {})
	l.SetLevel(logger.NOTICE)
	client := api.NewClient(l, api.Config{
		Endpoint:   "https://example.invalid",
		HTTPClient: &http.Client{Transport: chunkTransport{}},
	})
	for _, size := range []int{1, 32, 256} {
		b.Run(fmt.Sprintf("%dKiB", size), func(b *testing.B) {
			chunk := &api.Chunk{Data: data[:size<<10], Size: uint64(size << 10)}
			b.SetBytes(int64(len(chunk.Data)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := client.UploadChunk(b.Context(), "job", chunk); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
