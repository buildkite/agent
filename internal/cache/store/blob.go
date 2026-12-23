package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrBlobNotFound is returned by a Blob's Download or Stat when the requested
// object does not exist in the backing store.
var ErrBlobNotFound = errors.New("blob not found")

// Blob interface defines the operations for blob storage
type Blob interface {
	// Upload uploads a file to blob storage. retention is how long the blob
	// should be kept.
	Upload(ctx context.Context, filePath, key string, retention time.Duration) (*TransferInfo, error)

	// Download downloads a file from blob storage. Before returning, including
	// on cancellation, it must join all destination writers and close their files.
	Download(ctx context.Context, key, destPath string) (*TransferInfo, error)

	// Stat returns the size in bytes of the blob stored under key, without
	// downloading it. Returns an error wrapping ErrBlobNotFound if there is no
	// such blob.
	Stat(ctx context.Context, key string) (int64, error)
}

// RetentionRefresher is implemented by Blob stores that support extending a
// blob's effective retention/TTL on access (NscStore, S3Blob). Optional
// because not every store has a retention concept to refresh (LocalFileBlob
// does not implement it).
type RetentionRefresher interface {
	RefreshRetention(ctx context.Context, key string, retention time.Duration)
}

// BackendName identifies the transfer backend for cache statistics.
func BackendName(store, bucketURL string) string {
	if store == StorageProvider {
		return StorageProvider
	}
	if store == LocalFileStore {
		return "file"
	}
	switch scheme, _, _ := strings.Cut(bucketURL, "://"); scheme {
	case nscScheme, "file":
		return scheme
	default:
		return "s3"
	}
}

func NewBlobStore(ctx context.Context, store, bucketURL string) (Blob, error) {
	switch store {
	case AgentManaged:
		scheme, _, _ := strings.Cut(bucketURL, "://")
		switch scheme {
		case nscScheme:
			return NewNscStore(bucketURL)
		case "file":
			// Supported only for local testing, kept consistent with validateCacheStore.
			return NewLocalFileBlob(ctx, bucketURL)
		default:
			return NewS3Blob(ctx, bucketURL)
		}
	case LocalFileStore:
		return NewLocalFileBlob(ctx, bucketURL)
	default:
		return nil, fmt.Errorf("unsupported store type: %s", store)
	}
}
