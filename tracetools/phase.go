package tracetools

import (
	"context"
	"slices"
	"time"

	"github.com/buildkite/agent/v4/api"
)

// Count starts even after the export budget fills. Replayed IDs have no unique log target.
func (r *JobTimingRecorder) observePhaseStart(index int, id string) {
	if r.phaseStarts == nil {
		r.phaseStarts = make(map[string]int)
	}
	if _, seen := r.phaseStarts[id]; seen {
		r.phaseStarts[id] = -1
	} else if len(r.phaseStarts) < 128 {
		r.phaseStarts[id] = index
	}
}

// PhaseReporter binds local requests to the current command, never a caller-supplied parent.
func PhaseReporter(ctx context.Context) func(time.Time, api.CommandPhase) bool {
	binding, _ := ctx.Value(jobTimingKey{}).(jobTimingContext)
	r := binding.recorder
	if r == nil || !slices.Contains(r.limits.AttributeKeys, "command.phase") {
		return nil
	}
	return func(start time.Time, p api.CommandPhase) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if ctx.Err() != nil || len(r.operations)+r.phaseCount >= r.limits.MaxOperations {
			return false
		}
		p.OffsetUS = start.Sub(r.startedAt).Microseconds()
		if p.DurationUS <= 0 || p.OffsetUS < 0 || p.DurationUS > time.Since(r.startedAt).Microseconds()-p.OffsetUS {
			return false
		}
		for i := range slices.Backward(r.operations) {
			op := &r.operations[i]
			if op.DurationUS >= 0 || p.OffsetUS < op.OffsetUS {
				continue
			}
			if op.Name == "default command hook" || (op.Hook != nil && op.Hook.Name == "command") {
				op.Phases = append(op.Phases, p)
				r.phaseCount++
				return true
			}
		}
		return false
	}
}
