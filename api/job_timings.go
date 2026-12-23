package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// JobTimingInstructions enables bounded timing reports for an accepted job.
type JobTimingInstructions struct {
	AttributeKeys     []string             `json:"attribute_keys,omitempty"`
	MaxOperations     int                  `json:"max_operations"`
	MaxSizeBytes      int                  `json:"max_size_bytes"`
	PluginIndices     []int                `json:"plugin_indices"`
	CompletionTimings CompletionTimingFlag `json:"completion_timings,omitempty"`
}

// CompletionTimingFlag ignores unexpected values without rejecting the job.
type CompletionTimingFlag bool

func (f *CompletionTimingFlag) UnmarshalJSON(data []byte) error {
	*f = string(data) == "true"
	return nil
}

// JobCompletionTimings measures cleanup before the first finish request.
type JobCompletionTimings struct {
	StartedAt      time.Time `json:"started_at"`
	DurationUS     int64     `json:"duration_us"`
	LogFlushUS     int64     `json:"log_flush_us"`
	TimingWaitUS   *int64    `json:"timing_wait_us,omitempty"`
	TimingUploadUS *int64    `json:"timing_upload_us,omitempty"`
}

// JobCompletionOffsets records operation starts in microseconds from the start of cleanup.
type JobCompletionOffsets struct {
	LogFlush     int64  `json:"log_flush"`
	TimingUpload *int64 `json:"timing_upload,omitempty"`
	TimingWait   *int64 `json:"timing_wait,omitempty"`
}

// Bounded caps the server's limits at the agent's maximum report size and operation count.
func (i JobTimingInstructions) Bounded() JobTimingInstructions {
	i.MaxOperations = min(i.MaxOperations, 128)
	i.MaxSizeBytes = min(i.MaxSizeBytes, 64*1024)
	return i
}

// JobTimingReport describes the operations recorded during one bootstrap run.
type JobTimingReport struct {
	StartedAt         time.Time            `json:"started_at"`
	DurationUS        int64                `json:"duration_us"`
	DroppedOperations int                  `json:"dropped_operations"`
	Operations        []JobTimingOperation `json:"operations"`
}

// Fits checks the size of the outgoing request, which can differ from the file on disk.
func (r *JobTimingReport) Fits(limits JobTimingInstructions) bool {
	if len(r.Operations) == 0 || len(r.Operations) > limits.MaxOperations {
		return false
	}
	count := len(r.Operations)
	for _, op := range r.Operations {
		count += len(op.Phases)
	}
	if count > limits.MaxOperations || (count > len(r.Operations) && !slices.Contains(limits.AttributeKeys, "command.phase")) {
		return false
	}
	body, err := json.Marshal(r)
	// The API client's JSON encoder appends a newline.
	return err == nil && len(body)+1 <= limits.MaxSizeBytes
}

// JobTimingOperation contains timing, outcome and any requested diagnostics.
type JobTimingOperation struct {
	Name          string            `json:"name"`
	Parent        *int              `json:"parent"`
	OffsetUS      int64             `json:"offset_us"`
	DurationUS    int64             `json:"duration_us"`
	Outcome       string            `json:"outcome"`
	Hook          *JobTimingHook    `json:"hook,omitempty"`
	Attributes    map[string]any    `json:"attributes,omitempty"`
	ProgramStatus []JobTimingStatus `json:"program_status,omitempty"`
	Phases        []CommandPhase    `json:"phases,omitempty"`
}

// CommandPhase describes one completed command relative to the bootstrap start.
type CommandPhase struct {
	Name       string `json:"name"`
	OffsetUS   int64  `json:"offset_us"`
	DurationUS int64  `json:"duration_us"`
	Outcome    string `json:"outcome"`
	BookmarkID string `json:"bookmark_id,omitempty"`
}

// JobTimingStatus locates a program status change relative to the report start.
type JobTimingStatus struct {
	OffsetUS int64  `json:"offset_us"`
	State    string `json:"state"`
	ID       string `json:"id,omitempty"`
	App      string `json:"app,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Progress *int   `json:"progress,omitempty"`
	Message  string `json:"message,omitempty"`
}

// JobTimingHook identifies a hook and, when known, its configured plugin position.
type JobTimingHook struct {
	Name        string `json:"name"`
	Scope       string `json:"scope"`
	PluginIndex *int   `json:"plugin_index,omitempty"`
}

// MarshalJSON includes plugin_index only for plugin hooks, using null when unknown.
func (h JobTimingHook) MarshalJSON() ([]byte, error) {
	fields := map[string]any{"name": h.Name, "scope": h.Scope}
	if h.Scope == "plugin" {
		fields["plugin_index"] = h.PluginIndex
	}
	return json.Marshal(fields)
}

// ReportJobTimings makes one uncompressed request using the current job's token.
func (c *Client) ReportJobTimings(ctx context.Context, id string, report *JobTimingReport) (*Response, error) {
	path := fmt.Sprintf("jobs/%s/timings", railsPathEscape(id))
	req, err := c.newRequest(ctx, "POST", path, report)
	if err != nil {
		return nil, err
	}
	return c.doRequest(req, nil)
}
