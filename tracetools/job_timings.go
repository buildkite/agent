package tracetools

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/buildkite/agent/v4/api"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// JobTimingRecorder collects bounded operation timings independently of OTel sampling.
// It never retains span attributes, error messages, or customer trace identifiers.
type JobTimingRecorder struct {
	mu         sync.Mutex
	startedAt  time.Time
	limits     api.JobTimingInstructions
	operations []api.JobTimingOperation
	dropped    int
}

type jobTimingKey struct{}

type jobTimingContext struct {
	recorder *JobTimingRecorder
	parent   *int
}

// NewJobTimingRecorder attaches a recording window to ctx. Invalid limits disable recording.
func NewJobTimingRecorder(ctx context.Context, limits api.JobTimingInstructions) (*JobTimingRecorder, context.Context) {
	if limits.MaxOperations <= 0 || limits.MaxSizeBytes <= 0 {
		return nil, ctx
	}
	limits.MaxOperations = min(limits.MaxOperations, 128)
	limits.MaxSizeBytes = min(limits.MaxSizeBytes, 64*1024)
	r := &JobTimingRecorder{startedAt: time.Now(), limits: limits}
	return r, context.WithValue(ctx, jobTimingKey{}, jobTimingContext{recorder: r})
}

// Report returns a start-ordered prefix that fits the API limits, or nil if none fits.
func (r *JobTimingRecorder) Report() *api.JobTimingReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	report := &api.JobTimingReport{
		StartedAt:         r.startedAt.UTC(),
		DurationUS:        time.Since(r.startedAt).Microseconds(),
		DroppedOperations: r.dropped,
		Operations:        slices.Clone(r.operations),
	}
	for i := range report.Operations {
		operation := &report.Operations[i]
		if operation.DurationUS < 0 {
			operation.DurationUS = report.DurationUS - operation.OffsetUS
		}
	}
	for len(report.Operations) > 0 {
		body, err := json.Marshal(report)
		// The API client's JSON encoder also appends a newline.
		if err == nil && len(body)+1 <= r.limits.MaxSizeBytes {
			return report
		}
		report.Operations = report.Operations[:len(report.Operations)-1]
		report.DroppedOperations++
	}
	return nil
}

func recordJobTiming(ctx context.Context, span trace.Span, name string, hook *api.JobTimingHook) (trace.Span, context.Context) {
	binding, ok := ctx.Value(jobTimingKey{}).(jobTimingContext)
	if !ok || !jobTimingOperationAllowed(name) {
		return span, ctx
	}
	r := binding.recorder
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.operations) >= r.limits.MaxOperations {
		r.dropped++
		return span, ctx
	}
	if hook != nil && hook.PluginIndex != nil && !slices.Contains(r.limits.PluginIndices, *hook.PluginIndex) {
		hook.PluginIndex = nil
	}
	index := len(r.operations)
	r.operations = append(r.operations, api.JobTimingOperation{
		Name:       name,
		Parent:     binding.parent,
		Hook:       hook,
		OffsetUS:   time.Since(r.startedAt).Microseconds(),
		DurationUS: -1,
		Outcome:    "failure",
	})
	span = &jobTimingSpan{Span: span, recorder: r, index: index}
	ctx = context.WithValue(ctx, jobTimingKey{}, jobTimingContext{recorder: r, parent: &index})
	return span, ctx
}

// jobTimingSpan observes completion without changing the wrapped customer span.
type jobTimingSpan struct {
	trace.Span
	recorder *JobTimingRecorder
	index    int
	failed   bool
}

func (s *jobTimingSpan) SetStatus(code codes.Code, description string) {
	if code == codes.Error {
		s.recorder.mu.Lock()
		s.failed = true
		s.recorder.mu.Unlock()
	}
	s.Span.SetStatus(code, description)
}

func (s *jobTimingSpan) RecordError(err error, options ...trace.EventOption) {
	if err != nil {
		s.recorder.mu.Lock()
		s.failed = true
		s.recorder.mu.Unlock()
	}
	s.Span.RecordError(err, options...)
}

func (s *jobTimingSpan) End(options ...trace.SpanEndOption) {
	s.recorder.mu.Lock()
	operation := &s.recorder.operations[s.index]
	if operation.DurationUS < 0 {
		// Round the start and end relative to one origin, so child intervals still
		// fit their parents when sub-microsecond timestamps are rounded down.
		operation.DurationUS = time.Since(s.recorder.startedAt).Microseconds() - operation.OffsetUS
		if !s.failed {
			operation.Outcome = "success"
		}
	}
	s.recorder.mu.Unlock()
	s.Span.End(options...)
}

func jobTimingOperationAllowed(name string) bool {
	switch name {
	case "artifact-upload",
		"artifacts",
		"checkout",
		"command",
		"default command hook",
		"environment",
		"git.checkout",
		"git.clean.post",
		"git.clean.pre",
		"git.clone",
		"git.dissociate",
		"git.fetch",
		"git.lfs.fetch",
		"git.lfs.install",
		"git.mirror.clone",
		"git.mirror.fetch",
		"git.mirror.lfs.fetch",
		"git.mirror.lock_wait.clone",
		"git.mirror.lock_wait.update",
		"git.mirror.snapshot",
		"git.mirror.update",
		"git.sparse_checkout",
		"git.submodule.update",
		"git.submodules",
		"git.verify_commit",
		"hook",
		"origin-clonekit",
		"post-artifact",
		"post-command",
		"pre-artifact",
		"pre-command",
		"pre-exit",
		"repo-checkout":
		return true
	default:
		return false
	}
}
