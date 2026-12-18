package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/buildkite/agent/v4/api"
)

// UploadProvider streams the archive in URL order. The registry completes
// multipart uploads using the corresponding ETags, including their quotes.
func UploadProvider(ctx context.Context, path string, size int64, entry api.CacheEntryCreateResp) (*TransferInfo, []string, error) {
	start := time.Now()
	partSize := size
	if entry.Multipart {
		partSize = entry.PartSize
	}
	if partSize <= 0 || int64(len(entry.UploadInstructions)) != 1+(size-1)/partSize {
		return nil, nil, errors.New("invalid storage provider upload instructions")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close() //nolint:errcheck

	var etags []string
	for i, url := range entry.UploadInstructions {
		offset := int64(i) * partSize
		n := min(partSize, size-offset)
		resp, err := providerRequest(ctx, http.MethodPut, url, io.NewSectionReader(f, offset, n), n)
		if err != nil {
			return nil, nil, fmt.Errorf("upload part %d: %w", i+1, err)
		}
		_ = resp.Body.Close()
		if entry.Multipart {
			etag := resp.Header.Get("ETag")
			if etag == "" {
				return nil, nil, fmt.Errorf("upload part %d: missing ETag", i+1)
			}
			etags = append(etags, etag)
		}
	}
	duration := time.Since(start)
	return &TransferInfo{
		BytesTransferred: size,
		Duration:         duration,
		TransferSpeed:    calculateTransferSpeedMBps(size, duration),
		PartCount:        len(etags),
		Concurrency:      1,
	}, etags, nil
}

// DownloadProvider retrieves the assembled object, even for multipart uploads.
func DownloadProvider(ctx context.Context, path string, entry api.CacheEntryRetrieveResp) (*TransferInfo, error) {
	start := time.Now()
	if entry.Multipart || len(entry.DownloadInstructions) != 1 || len(entry.Blobs) != 1 {
		return nil, errors.New("invalid storage provider download instructions")
	}
	resp, err := providerRequest(ctx, http.MethodGet, entry.DownloadInstructions[0], nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("storage provider download interrupted after %d bytes", n)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	duration := time.Since(start)
	return &TransferInfo{
		BytesTransferred: n,
		Duration:         duration,
		TransferSpeed:    calculateTransferSpeedMBps(n, duration),
		Concurrency:      1,
	}, nil
}

// Use a bare transport: no agent credentials, redirects or HTTP dumps.
// Request errors and provider responses can both contain the signed URL.
func providerRequest(ctx context.Context, method, url string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return nil, errors.New("invalid storage provider URL")
	}
	req.ContentLength = size
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("storage provider %s request failed", method)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		if method == http.MethodGet && resp.StatusCode == http.StatusNotFound {
			return nil, ErrBlobNotFound
		}
		return nil, fmt.Errorf("storage provider %s returned HTTP %d", method, resp.StatusCode)
	}
	return resp, nil
}
