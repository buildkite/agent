package store

import (
	"time"
)

const (
	// local file store type
	LocalFileStore = "local_file"
	// agent-managed store type (cache v2): the agent manages the blob store
	// itself via BUILDKITE_AGENT_CACHE_STORE_URL
	AgentManaged = "agent_managed"
	// StorageProvider uses signed URLs supplied by the registry.
	StorageProvider = "storage_provider"
)

type TransferInfo struct {
	BytesTransferred int64
	TransferSpeed    float64 // in MB/s
	RequestID        string
	Duration         time.Duration
	PartCount        int // number of parts used in multipart transfer (0 if not multipart)
	Concurrency      int // number of concurrent uploads/downloads used
}

func IsValidStore(storeType string) bool {
	switch storeType {
	case LocalFileStore, AgentManaged, StorageProvider:
		return true
	default:
		return false
	}
}

// calculateTransferSpeedMBps calculates transfer speed in MB/s (decimal megabytes)
// using the formula: bytes / duration_in_seconds / 1,000,000
func calculateTransferSpeedMBps(bytes int64, duration time.Duration) float64 {
	return float64(bytes) / duration.Seconds() / 1000 / 1000
}
