package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func TestCompletionTimingInstructions(t *testing.T) {
	t.Parallel()
	for _, value := range []string{`true`, `false`, `null`, `"true"`, `1`, `{}`, `[true]`} {
		var job api.Job
		if err := json.Unmarshal([]byte(`{"job_timings":{"max_operations":42,"completion_timings":`+value+`}}`), &job); err != nil {
			t.Fatal(err)
		}
		if job.JobTimings == nil || job.JobTimings.MaxOperations != 42 || bool(job.JobTimings.CompletionTimings) != (value == "true") {
			t.Errorf("completion_timings=%s decoded as %+v", value, job.JobTimings)
		}
	}
}

func TestReportJobTimings(t *testing.T) {
	t.Parallel()
	for _, status := range []int{202, 400, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "POST" || r.URL.Path != "/v3/jobs/job-id/timings" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Token job-token" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Content-Encoding") != "" {
					t.Errorf("unexpected headers: %v", r.Header)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				operations, ok := body["operations"].([]any)
				if !ok || len(operations) != 1 || body["started_at"] != "2026-12-06T12:00:00Z" {
					t.Errorf("unexpected report: %#v", body)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(status)
			}))
			defer server.Close()
			client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL + "/v3", Token: "job-token"})
			report := &api.JobTimingReport{
				StartedAt:  time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
				DurationUS: 100,
				Operations: []api.JobTimingOperation{{Name: "command", OffsetUS: 10, DurationUS: 80, Outcome: "success"}},
			}

			resp, err := client.ReportJobTimings(t.Context(), "job-id", report)

			if (err != nil) != (status != http.StatusAccepted) || resp == nil || resp.StatusCode != status || calls != 1 {
				t.Errorf("response = %v, error = %v, calls = %d", resp, err, calls)
			}
		})
	}
}

func TestJobTimingHookJSON(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scope string
		want  string
	}{
		{scope: "agent", want: `{"name":"command","scope":"agent"}`},
		{scope: "repository", want: `{"name":"command","scope":"repository"}`},
		{scope: "plugin", want: `{"name":"command","plugin_index":null,"scope":"plugin"}`},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			got, err := json.Marshal(api.JobTimingHook{Name: "command", Scope: tc.scope})
			if err != nil || string(got) != tc.want {
				t.Errorf("hook JSON = %s, %v; want %s", got, err, tc.want)
			}
		})
	}
}
