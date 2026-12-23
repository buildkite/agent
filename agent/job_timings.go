package agent

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/shellwords"
)

// The upload can overlap log flushing. Only read upload and uploadOffset after timings.Wait.
type completionTimings struct {
	startedAt                                time.Time
	logFlush                                 time.Duration
	wait, upload                             *time.Duration
	logFlushOffset, waitOffset, uploadOffset time.Duration
}

func (c *completionTimings) start() {
	if c != nil {
		c.startedAt = time.Now()
	}
}

func (c *completionTimings) report(now time.Time) (*api.JobCompletionTimings, *api.JobCompletionOffsets) {
	if c == nil || c.startedAt.IsZero() {
		return nil, nil
	}
	duration := now.Sub(c.startedAt)
	if duration < 0 || duration > time.Hour || c.logFlush < 0 || c.logFlush > time.Hour {
		return nil, nil
	}
	optionalUS := func(d *time.Duration) *int64 {
		if d == nil || *d < 0 || *d > time.Hour {
			return nil
		}
		return new(d.Microseconds())
	}
	timings := &api.JobCompletionTimings{
		StartedAt:      c.startedAt.UTC(),
		DurationUS:     duration.Microseconds(),
		LogFlushUS:     c.logFlush.Microseconds(),
		TimingWaitUS:   optionalUS(c.wait),
		TimingUploadUS: optionalUS(c.upload),
	}
	offsets := &api.JobCompletionOffsets{LogFlush: c.logFlushOffset.Microseconds()}
	if timings.TimingWaitUS != nil {
		offsets.TimingWait = new(c.waitOffset.Microseconds())
	}
	if timings.TimingUploadUS != nil {
		offsets.TimingUpload = new(c.uploadOffset.Microseconds())
	}
	return timings, offsets
}

// Limit the handoff to the default Unix bootstrap. Other executors may run in separate containers.
func (r *JobRunner) prepareTimingFile(ctx context.Context, env map[string]string, instructions *api.JobTimingInstructions) {
	if runtime.GOOS == "windows" || (r.conf.Executor != "" && r.conf.Executor != ExecutorExec) {
		return
	}
	if r.conf.AgentConfiguration.BootstrapScript != shellwords.Quote(self.Path(ctx))+" bootstrap" {
		return
	}
	if r.conf.Job.Token == "" || r.apiClient.Config().DebugHTTP {
		return
	}
	if instructions.MaxOperations <= 0 || instructions.MaxSizeBytes <= 0 {
		return
	}

	// Bootstrap starts in the build directory, which may differ from the agent's working directory.
	dir, err := filepath.Abs(jobContextDir(r.conf))
	if err != nil {
		return
	}
	file, err := os.CreateTemp(dir, "job-timings-*")
	if err != nil {
		return // Bootstrap can still report directly.
	}
	r.timingFile = file
	data, err := json.Marshal(job.TimingInstructions{JobTimingInstructions: *instructions, ReportPath: file.Name()})
	if err == nil {
		env["BUILDKITE_JOB_TIMINGS"] = string(data)
	}
}

func (r *JobRunner) removeTimingFile() {
	if r.timingFile == nil {
		return
	}
	if err := r.timingFile.Close(); err != nil {
		r.agentLogger.Warnf("[JobRunner] Error closing job timing file: %s", err)
	}
	if err := os.Remove(r.timingFile.Name()); err != nil && !os.IsNotExist(err) {
		r.agentLogger.Warnf("[JobRunner] Error cleaning up job timing file: %s", err)
	}
	r.timingFile = nil
}

func (r *JobRunner) uploadTimings(ctx context.Context) {
	if ctx.Err() != nil || r.cancelled.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// Read the original file, even if the path changed while the job ran.
	report := readTimingReport(r.timingFile, *r.conf.Job.JobTimings)
	if report == nil {
		return
	}
	started := time.Now()
	_, err := r.apiClient.ReportJobTimings(ctx, r.conf.Job.ID, report)
	if r.completion != nil {
		r.completion.upload = new(time.Since(started))
		r.completion.uploadOffset = started.Sub(r.completion.startedAt)
	}
	if err != nil {
		r.agentLogger.Debugf("Could not report job timings")
	}
}

func readTimingReport(src io.Reader, instructions api.JobTimingInstructions) *api.JobTimingReport {
	limits := instructions.Bounded()
	data, err := io.ReadAll(io.LimitReader(src, int64(limits.MaxSizeBytes)+1))
	if err != nil || len(data) > limits.MaxSizeBytes {
		return nil
	}
	var report api.JobTimingReport
	if json.Unmarshal(data, &report) != nil || !report.Fits(limits) {
		return nil
	}
	return &report
}
