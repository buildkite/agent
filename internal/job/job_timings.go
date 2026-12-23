package job

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/agent/v4/version"
)

// TimingInstructions adds the local handoff path to the agent's protected instructions.
// Older bootstraps ignore the path and continue reporting directly.
type TimingInstructions struct {
	api.JobTimingInstructions
	ReportPath string `json:"report_path,omitempty"`
}

// startJobTimings records operations without enabling customer tracing. The
// returned function sends one best-effort report after the pre-exit hooks.
func (e *Executor) startJobTimings(ctx context.Context) (func(), context.Context) {
	if e.NoJobTimings || e.JobTimings == "" {
		return noopStopper, ctx
	}
	var instructions TimingInstructions
	if err := json.Unmarshal([]byte(e.JobTimings), &instructions); err != nil {
		e.shell.Warningf("Ignoring invalid job timing instructions")
		return noopStopper, ctx
	}
	recorder, ctx := tracetools.NewJobTimingRecorder(ctx, instructions.JobTimingInstructions)
	if recorder == nil {
		return noopStopper, ctx
	}
	e.jobTimingPluginIndices = instructions.PluginIndices
	if instructions.ReportPath != "" {
		// Open before hooks run so later path changes cannot redirect the write.
		_ = os.Unsetenv("BUILDKITE_JOB_TIMINGS")
		file, err := os.OpenFile(instructions.ReportPath, os.O_WRONLY, 0)
		if err == nil {
			return func() {
				e.writeJobTimings(ctx, file, recorder)
			}, ctx
		}
	}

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

func (e *Executor) writeJobTimings(ctx context.Context, file *os.File, recorder *tracetools.JobTimingRecorder) {
	defer func() { _ = file.Close() }()
	report := e.timingReport(ctx, recorder)
	if report == nil {
		return
	}
	if err := json.NewEncoder(file).Encode(report); err != nil && e.Debug {
		e.shell.Warningf("Could not write job timings")
	}
}

func (e *Executor) timingReport(ctx context.Context, recorder *tracetools.JobTimingRecorder) *api.JobTimingReport {
	if ctx.Err() != nil || e.shell.Env.GetString("BUILDKITE_JOB_CANCELLED", "") == "true" {
		return nil
	}
	return recorder.Report()
}

func (e *Executor) reportJobTimings(ctx context.Context, client *api.Client, recorder *tracetools.JobTimingRecorder) {
	report := e.timingReport(ctx, recorder)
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
