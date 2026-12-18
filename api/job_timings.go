package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// JobTimingInstructions enables bounded timing reports for an accepted job.
type JobTimingInstructions struct {
	AttributeKeys []string `json:"attribute_keys,omitempty"`
	MaxOperations int      `json:"max_operations"`
	MaxSizeBytes  int      `json:"max_size_bytes"`
	PluginIndices []int    `json:"plugin_indices"`
}

// JobTimingReport describes the operations recorded during one bootstrap run.
type JobTimingReport struct {
	StartedAt         time.Time            `json:"started_at"`
	DurationUS        int64                `json:"duration_us"`
	DroppedOperations int                  `json:"dropped_operations"`
	Operations        []JobTimingOperation `json:"operations"`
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
