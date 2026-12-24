package tracetools

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/buildkite/agent/v4/api"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// JobTimingRecorder collects bounded operation timings independently of OTel sampling.
// It only keeps requested diagnostics from known instrumentation points.
type JobTimingRecorder struct {
	mu          sync.Mutex
	startedAt   time.Time
	limits      api.JobTimingInstructions
	operations  []api.JobTimingOperation
	dropped     int
	phaseCount  int
	phaseStarts map[string]int
	statusOrder []int // Operation indices in event order, including ties within a microsecond.
}

type jobTimingKey struct{}

type jobTimingContext struct {
	recorder *JobTimingRecorder
	parent   *int
	current  *jobTimingSpan
}

// NewJobTimingRecorder attaches a recording window to ctx. Invalid limits disable recording.
func NewJobTimingRecorder(ctx context.Context, limits api.JobTimingInstructions) (*JobTimingRecorder, context.Context) {
	if limits.MaxOperations <= 0 || limits.MaxSizeBytes <= 0 {
		return nil, ctx
	}
	r := &JobTimingRecorder{startedAt: time.Now(), limits: limits.Bounded()}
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
	remaining := r.limits.MaxOperations - len(report.Operations)
	for i := range report.Operations {
		operation := &report.Operations[i]
		operation.Attributes = maps.Clone(operation.Attributes)
		operation.ProgramStatus = slices.Clone(operation.ProgramStatus)
		operation.Phases = slices.Clone(operation.Phases[:min(remaining, len(operation.Phases))])
		remaining -= len(operation.Phases)
		for j, phase := range operation.Phases {
			if index, ok := r.phaseStarts[phase.BookmarkID]; !ok || index != i {
				operation.Phases[j].BookmarkID = ""
			}
		}
		if operation.DurationUS < 0 {
			operation.DurationUS = report.DurationUS - operation.OffsetUS
		}
	}
	if len(report.Operations) == 0 {
		return nil
	}
	fits := func() bool {
		return report.Fits(r.limits)
	}
	if fits() {
		return report
	}

	// Preserve native operation timings first, measured phases second,
	// then log links and optional diagnostics.
	if len(r.statusOrder) > 0 {
		for _, op := range report.Operations {
			for i := range op.ProgramStatus {
				op.ProgramStatus[i].Message = ""
			}
		}
		if fits() {
			return report
		}
	}
	if len(r.limits.AttributeKeys) > 0 {
		for _, op := range report.Operations {
			for key := range op.Attributes {
				if key != "buildkite.program_status.id" {
					delete(op.Attributes, key)
				}
			}
		}
		if fits() {
			return report
		}
		if len(r.statusOrder) > 0 && r.trimBookmarks(report.Operations, fits) {
			return report
		}
		for i := range report.Operations {
			report.Operations[i].Attributes = nil
		}
		if fits() {
			return report
		}
	}
	for _, op := range report.Operations {
		for i := range op.Phases {
			op.Phases[i].BookmarkID = ""
		}
	}
	if r.phaseCount > 0 && fits() {
		return report
	}
	for i := range slices.Backward(report.Operations) {
		op := &report.Operations[i]
		for len(op.Phases) > 0 {
			op.Phases = op.Phases[:len(op.Phases)-1]
			if fits() {
				return report
			}
		}
	}
	for len(report.Operations) > 1 {
		report.Operations = report.Operations[:len(report.Operations)-1]
		report.DroppedOperations++
		if fits() {
			return report
		}
	}
	return nil
}

func (r *JobTimingRecorder) trimBookmarks(operations []api.JobTimingOperation, fits func() bool) bool {
	for _, op := range operations {
		for i := range op.ProgramStatus {
			event := &op.ProgramStatus[i]
			event.App, event.Kind, event.Progress = "", "", nil
		}
	}
	if fits() {
		return true
	}
	for _, index := range slices.Backward(r.statusOrder) {
		op := &operations[index]
		op.ProgramStatus = op.ProgramStatus[:len(op.ProgramStatus)-1]
		if fits() {
			return true
		}
	}
	return false
}

func recordJobTiming(ctx context.Context, span trace.Span, name string, hook *api.JobTimingHook) (trace.Span, context.Context) {
	binding, ok := ctx.Value(jobTimingKey{}).(jobTimingContext)
	if !ok {
		return span, ctx
	}
	r := binding.recorder
	// A skipped child may still have recorded descendants, but its diagnostics
	// must not be attributed to their nearest recorded ancestor.
	binding.current = nil
	if !r.operationAllowed(name) {
		return span, context.WithValue(ctx, jobTimingKey{}, binding)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.operations) >= r.limits.MaxOperations {
		r.dropped++
		return span, context.WithValue(ctx, jobTimingKey{}, binding)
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
	binding.current = &jobTimingSpan{Span: span, recorder: r, index: index}
	binding.parent = &index
	return binding.current, context.WithValue(ctx, jobTimingKey{}, binding)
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

func (r *JobTimingRecorder) operationAllowed(name string) bool {
	switch name {
	case "git-accelerator-clonekit":
		// Older servers reject reports containing unknown operation names.
		return slices.Contains(r.limits.AttributeKeys, name)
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
