package job

import (
	"context"
	"encoding/json"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/agent/v4/version"
)

// startJobTimings records operations without enabling customer tracing. The
// returned function sends one best-effort report after the pre-exit hooks.
func (e *Executor) startJobTimings(ctx context.Context) (func(), context.Context) {
	if e.NoJobTimings || e.JobTimings == "" {
		return noopStopper, ctx
	}
	var instructions api.JobTimingInstructions
	if err := json.Unmarshal([]byte(e.JobTimings), &instructions); err != nil {
		e.shell.Warningf("Ignoring invalid job timing instructions")
		return noopStopper, ctx
	}
	recorder, ctx := tracetools.NewJobTimingRecorder(ctx, instructions)
	if recorder == nil {
		return noopStopper, ctx
	}
	e.jobTimingPluginIndices = instructions.PluginIndices
	// Capture the destination and job token before hooks can change the environment.
	client := api.NewClient(logger.Discard, api.Config{
		Endpoint:     e.shell.Env.GetString("BUILDKITE_AGENT_ENDPOINT", ""),
		Token:        e.shell.Env.GetString("BUILDKITE_AGENT_ACCESS_TOKEN", ""),
		DisableHTTP2: e.shell.Env.GetBool("BUILDKITE_NO_HTTP2", false),
		UserAgent:    version.UserAgent(),
	})
	return func() {
		e.reportJobTimings(ctx, client, recorder)
	}, ctx
}

func (e *Executor) reportJobTimings(ctx context.Context, client *api.Client, recorder *tracetools.JobTimingRecorder) {
	if ctx.Err() != nil || e.shell.Env.GetString("BUILDKITE_JOB_CANCELLED", "") == "true" {
		return
	}
	report := recorder.Report()
	if report == nil {
		return
	}

	// Match automatic job-error delivery: a two-second deadline, no retries,
	// and no effect on the exit status when reporting fails.
	reportCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := client.ReportJobTimings(reportCtx, e.JobID, report); err != nil && e.Debug {
		// Upstream bodies and transport errors can contain sensitive data.
		e.shell.Warningf("Could not report job timings")
	}
}
