package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func TestJobRequestsSignedCheckoutCapability(t *testing.T) {
	for _, action := range []string{"accept", "acquire"} {
		t.Run(action, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "PUT" || r.URL.Path != "/jobs/job-id/"+action {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				if got := r.Header.Get("X-Buildkite-Signed-Checkout"); got != "1" {
					t.Errorf("capability=%q, want 1", got)
				}
				if action == "acquire" && r.Header.Get("X-Buildkite-Lock-Acquire-Job") != "1" {
					t.Error("lost existing acquire header")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"job-id","inherited_secrets":[{"key":"INHERITED","environment_variable":"TOKEN"}]}`))
			}))
			defer server.Close()
			client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL})
			var job *api.Job
			var err error
			if action == "accept" {
				job, _, err = client.AcceptJob(t.Context(), "job-id")
			} else {
				job, _, err = client.AcquireJob(t.Context(), "job-id", api.Header{Name: "X-Buildkite-Lock-Acquire-Job", Value: "1"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(job.InheritedSecrets) != 1 || job.InheritedSecrets[0].Key != "INHERITED" {
				t.Fatalf("inherited secrets not decoded: %v", job.InheritedSecrets)
			}
		})
	}
}
