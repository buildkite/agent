package api

import (
	"context"
	"fmt"
	"time"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/roko"
)

// Job represents a Buildkite Agent API Job
type Job struct {
	ID       string               `json:"id"`
	Endpoint string               `json:"endpoint"`
	State    string               `json:"state"`
	Env      map[string]string    `json:"env"`
	Step     pipeline.CommandStep `json:"step"`

	// SignatureEnv holds original pipeline env values before checkout derivation.
	SignatureEnv map[string]string `json:"signature_env,omitempty"`

	// InheritedSecrets contains execution-only secrets below signed step inputs.
	InheritedSecrets pipeline.Secrets `json:"inherited_secrets,omitempty"`

	// SecretsDisabled suppresses execution secrets without changing signed inputs.
	SecretsDisabled bool `json:"secrets_disabled,omitempty"`

	Image                 string                     `json:"image,omitempty"`
	MatrixPermutation     pipeline.MatrixPermutation `json:"matrix_permutation"`
	ChunksMaxSizeBytes    uint64                     `json:"chunks_max_size_bytes"`
	ChunksIntervalSeconds int                        `json:"chunks_interval_seconds"`
	LogMaxSizeBytes       uint64                     `json:"log_max_size_bytes"`
	Token                 string                     `json:"token"`
	ExitStatus            string                     `json:"exit_status"`
	Signal                string                     `json:"signal"`
	SignalReason          string                     `json:"signal_reason"`
	StartedAt             string                     `json:"started_at"`
	FinishedAt            string                     `json:"finished_at"`
	RunnableAt            string                     `json:"runnable_at"`
	ChunksFailedCount     int                        `json:"chunks_failed_count"`
	TraceParent           string                     `json:"traceparent"`
	TraceState            string                     `json:"tracestate"`
	Priority              int                        `json:"priority"`
	Warnings              []Warning                  `json:"warnings,omitempty"`
	JobTimings            *JobTimingInstructions     `json:"job_timings,omitempty"`
	// Only the runner can supply measurements for the finish request.
	CompletionTimings   *JobCompletionTimings `json:"-"`
	CompletionOffsetsUS *JobCompletionOffsets `json:"-"`
}

// JobURL returns the URL that deep-links to a specific job on its build page,
// e.g. "https://buildkite.com/org/pipeline/builds/42#0190abcd-...".
func JobURL(buildURL, jobID string) string {
	return fmt.Sprintf("%s#%s", buildURL, jobID)
}

// URL returns the URL that deep-links to this job on its build page.
func (j *Job) URL() string {
	return JobURL(j.Env["BUILDKITE_BUILD_URL"], j.ID)
}

type JobState struct {
	State string `json:"state,omitempty"`
}

type jobStartRequest struct {
	StartedAt string `json:"started_at,omitempty"`
}

type JobFinishRequest struct {
	ExitStatus              string                `json:"exit_status,omitempty"`
	Signal                  string                `json:"signal,omitempty"`
	SignalReason            string                `json:"signal_reason,omitempty"`
	FinishedAt              string                `json:"finished_at,omitempty"`
	ChunksFailedCount       int                   `json:"chunks_failed_count"`
	IgnoreAgentInDispatches *bool                 `json:"ignore_agent_in_dispatches,omitempty"`
	CompletionTimings       *JobCompletionTimings `json:"completion_timings,omitempty"`
	CompletionOffsetsUS     *JobCompletionOffsets `json:"completion_offsets_us,omitempty"`
}

// GetJobState returns the state of a given job
func (c *Client) GetJobState(ctx context.Context, id string) (*JobState, *Response, error) {
	u := fmt.Sprintf("jobs/%s", railsPathEscape(id))

	req, err := c.newRequest(ctx, "GET", u, nil)
	if err != nil {
		return nil, nil, err
	}

	s := new(JobState)
	resp, err := c.doRequest(req, s)
	if err != nil {
		return nil, resp, err
	}

	return s, resp, err
}

// Acquires a job using its ID
func (c *Client) AcquireJob(ctx context.Context, id string, headers ...Header) (*Job, *Response, error) {
	u := fmt.Sprintf("jobs/%s/acquire", railsPathEscape(id))

	// Request the original signed inputs only when this client can execute them.
	headers = append(headers, Header{Name: "X-Buildkite-Signed-Checkout", Value: "1"})
	req, err := c.newRequest(ctx, "PUT", u, nil, headers...)
	if err != nil {
		return nil, nil, err
	}

	j := new(Job)
	resp, err := c.doRequest(req, j)
	if err != nil {
		return nil, resp, err
	}

	return j, resp, err
}

// AcceptJob accepts the passed in job. Returns the job with its finalized set of
// environment variables (when a job is accepted, the agents environment is
// applied to the job)
func (c *Client) AcceptJob(ctx context.Context, jobID string) (*Job, *Response, error) {
	u := fmt.Sprintf("jobs/%s/accept", railsPathEscape(jobID))

	req, err := c.newRequest(ctx, "PUT", u, nil, Header{Name: "X-Buildkite-Signed-Checkout", Value: "1"})
	if err != nil {
		return nil, nil, err
	}

	j := new(Job)
	resp, err := c.doRequest(req, j)
	if err != nil {
		return nil, resp, err
	}

	return j, resp, err
}

// StartJob starts the passed in job
func (c *Client) StartJob(ctx context.Context, job *Job) (*Response, error) {
	u := fmt.Sprintf("jobs/%s/start", railsPathEscape(job.ID))

	req, err := c.newRequest(ctx, "PUT", u, &jobStartRequest{
		StartedAt: job.StartedAt,
	})
	if err != nil {
		return nil, err
	}

	return c.doRequest(req, nil)
}

// FinishJob finishes the passed in job
func (c *Client) FinishJob(ctx context.Context, job *Job, ignoreAgentInDispatches *bool) (*Response, error) {
	u := fmt.Sprintf("jobs/%s/finish", railsPathEscape(job.ID))

	req, err := c.newRequest(ctx, "PUT", u, &JobFinishRequest{
		FinishedAt:              job.FinishedAt,
		ExitStatus:              job.ExitStatus,
		Signal:                  job.Signal,
		SignalReason:            job.SignalReason,
		ChunksFailedCount:       job.ChunksFailedCount,
		IgnoreAgentInDispatches: ignoreAgentInDispatches,
		CompletionTimings:       job.CompletionTimings,
		CompletionOffsetsUS:     job.CompletionOffsetsUS,
	})
	if err != nil {
		return nil, err
	}

	return c.doRequest(req, nil)
}

// JobPromiseFailureRequest declares a promised (early) exit-status failure for
// a job. ExitStatus must be a non-zero integer; the server rejects zero,
// non-integer, and out-of-range values.
type JobPromiseFailureRequest struct {
	ExitStatus int    `json:"exit_status"`
	Reason     string `json:"reason,omitempty"`
}

// PromiseFailure declares a promised (early) exit-status failure for a job,
// allowing the build-failing cascade to begin before the job finishes. The job
// itself keeps running and finishes normally. On success the endpoint responds
// with 204 No Content and no body.
func (c *Client) PromiseFailure(ctx context.Context, id string, req *JobPromiseFailureRequest) (*Response, error) {
	u := fmt.Sprintf("jobs/%s/promise_failure", railsPathEscape(id))

	r, err := c.newRequest(ctx, "PUT", u, req)
	if err != nil {
		return nil, err
	}

	return c.doRequest(r, nil)
}

// PromiseFailureWithRetry declares a promised failure for the job, retrying
// transient errors with the agent's standard backoff. It returns the HTTP
// status of the most recent response (0 if none was received, e.g. a network
// error) and an error describing any failure. Retry attempts are logged via
// warnf.
func (c *Client) PromiseFailureWithRetry(ctx context.Context, id string, req *JobPromiseFailureRequest, warnf func(string, ...any)) (int, error) {
	r := roko.NewRetrier(
		roko.WithMaxAttempts(10),
		roko.WithStrategy(roko.ExponentialSubsecond(2*time.Second)),
	)
	warn := func(format string, v ...any) {
		warnf("Couldn't declare promised failure for job %s: "+format, append([]any{id}, v...)...)
	}
	_, resp, err := Retry(ctx, r, warn, func(ctx context.Context) (struct{}, *Response, error) {
		resp, err := c.PromiseFailure(ctx, id, req)
		return struct{}{}, resp, err
	})
	var statusCode int
	if resp != nil {
		statusCode = resp.StatusCode
	}
	return statusCode, err
}

// JobUpdateResponse is the response from updating a job
type JobUpdateResponse struct {
	ID string `json:"id"`
}

// UpdateJob updates mutable attributes on a job
func (c *Client) UpdateJob(ctx context.Context, id string, attrs map[string]string) (*JobUpdateResponse, *Response, error) {
	u := fmt.Sprintf("jobs/%s", railsPathEscape(id))

	req, err := c.newRequest(ctx, "PUT", u, attrs)
	if err != nil {
		return nil, nil, err
	}

	j := new(JobUpdateResponse)
	resp, err := c.doRequest(req, j)
	if err != nil {
		return nil, resp, err
	}

	return j, resp, err
}
