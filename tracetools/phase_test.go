package tracetools_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/osc7501"
)

func TestPhaseBookmarkRequiresUniqueLogAnchor(t *testing.T) {
	const id = "phase/tests/0123456789abcdef"
	for _, copies := range []int{0, 1, 2} {
		r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 4, MaxSizeBytes: 65536, AttributeKeys: []string{"command.phase", "buildkite.program_status"}})
		span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", tracetools.BackendNone)
		start := time.Now()
		time.Sleep(time.Millisecond)
		if !tracetools.PhaseReporter(ctx)(start, api.CommandPhase{Name: "tests", DurationUS: 500, Outcome: "success", BookmarkID: id}) {
			t.Fatal("phase rejected")
		}
		for range copies {
			for _, state := range []string{"working", "done"} {
				tracetools.RecordProgramStatus(ctx, osc7501.Report{App: "buildkite-agent", ID: id, State: state}, false, func(s string) string { return s })
			}
		}
		span.End()
		want := ""
		if copies == 1 {
			want = id
		}
		if got := r.Report().Operations[0].Phases[0].BookmarkID; got != want {
			t.Errorf("%d copies: bookmark %q, want %q", copies, got, want)
		}
	}
}

func TestPhaseStatusNegotiation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, key := range []string{"command.phase", "buildkite.program_status"} {
			r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 2, MaxSizeBytes: 65536, AttributeKeys: []string{key}})
			span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", tracetools.BackendNone)
			start := time.Now()
			emit := func(id string) {
				tracetools.RecordProgramStatus(ctx, osc7501.Report{App: "buildkite-agent", ID: id, State: "working"}, false, func(s string) string { return s })
			}
			const id = "phase/tests/0123456789abcdef"
			if key == "command.phase" {
				for i := range 128 {
					emit(fmt.Sprintf("phase/bad%d", i))
				}
				emit(id)
				time.Sleep(time.Microsecond)
				if !tracetools.PhaseReporter(ctx)(start, api.CommandPhase{Name: "tests", DurationUS: 1, BookmarkID: id}) {
					t.Fatal("phase rejected")
				}
			} else {
				emit(id)
				emit("phase/other")
			}
			span.End()
			op := r.Report().Operations[0]
			if key == "command.phase" && op.Phases[0].BookmarkID != id {
				t.Error("phase link depends on ordinary status export")
			}
			if key == "buildkite.program_status" && (len(op.ProgramStatus) != 1 || op.ProgramStatus[0].ID != "phase/other") {
				t.Error("reserved phase markers consumed ordinary status budget")
			}
		}
	})
}

func TestPhaseBookmarkReplayAfterStatusLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "phase/tests/0123456789abcdef"
		r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 2, MaxSizeBytes: 65536, AttributeKeys: []string{"command.phase", "buildkite.program_status"}})
		span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", tracetools.BackendNone)
		start := time.Now()
		status := func(id string) {
			tracetools.RecordProgramStatus(ctx, osc7501.Report{App: "buildkite-agent", ID: id, State: "working"}, false, func(s string) string { return s })
		}
		status(id)
		for range 128 {
			status("other")
		}
		status(id)
		time.Sleep(time.Microsecond)
		if !tracetools.PhaseReporter(ctx)(start, api.CommandPhase{Name: "tests", DurationUS: 1, BookmarkID: id}) {
			t.Fatal("phase rejected")
		}
		span.End()
		op := r.Report().Operations[0]
		if op.Phases[0].BookmarkID != "" || len(op.ProgramStatus) != 128 || op.ProgramStatus[0].ID != "other" {
			t.Fatal("replayed phase retained a link or displaced ordinary events")
		}
	})
}

func TestPhaseBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		record := func(limit int) *api.JobTimingReport {
			r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 10, MaxSizeBytes: limit, AttributeKeys: []string{"command.phase", "buildkite.program_status", "buildkite.program_status.message"}})
			span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", tracetools.BackendNone)
			start := time.Now()
			time.Sleep(time.Millisecond)
			for _, name := range []string{"one", "two", "three", "four", "five"} {
				id := "phase/" + name + "/0123456789abcdef"
				for _, state := range []string{"working", "done"} {
					tracetools.RecordProgramStatus(ctx, osc7501.Report{App: "buildkite-agent", ID: id, State: state, Msg: strings.Repeat("m", 200)}, false, func(s string) string { return s })
				}
				if !tracetools.PhaseReporter(ctx)(start, api.CommandPhase{Name: name, DurationUS: 1, Outcome: "success", BookmarkID: id}) {
					t.Fatal("phase rejected")
				}
			}
			span.End()
			return r.Report()
		}
		want := record(1800)
		op := &want.Operations[0]
		if len(op.Phases) != 5 || op.Phases[4].BookmarkID == "" || len(op.ProgramStatus) != 0 {
			t.Fatal(op)
		}
		for i := range op.Phases {
			op.Phases[i].BookmarkID = ""
		}
		for _, n := range []int{5, 4} {
			op.Phases = op.Phases[:n]
			want.StartedAt = time.Now().UTC()
			expected, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(record(len(expected) + 1))
			if err != nil || string(got) != string(expected) {
				t.Fatalf("got %s (%v), want %s", got, err, expected)
			}
		}
	})
}

func TestCommandPhase(t *testing.T) {
	for _, limit := range []int{65536, 350} {
		r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 3, MaxSizeBytes: limit, AttributeKeys: []string{"command.phase"}})
		record := tracetools.PhaseReporter(ctx)
		span, _ := tracetools.StartHookSpanFromContext(ctx, "plugin command hook", tracetools.BackendNone, api.JobTimingHook{Name: "command", Scope: "plugin"})
		start := time.Now()
		time.Sleep(time.Millisecond)
		phase := api.CommandPhase{Name: "tests", DurationUS: 500, Outcome: "failure"}
		if record(start.Add(-time.Hour), phase) || record(start.Add(time.Hour), phase) || !record(start, phase) || !record(start, phase) || record(start, phase) {
			t.Fatal("incorrect interval or capacity check")
		}
		span.End()
		post, _ := tracetools.StartSpanFromContext(ctx, "post-command", tracetools.BackendNone)
		post.End()
		ops := r.Report().Operations
		if len(ops) != 2 || ops[1].Name != "post-command" {
			t.Fatalf("lost native operations: %+v", ops)
		}
		if limit == 350 && len(ops[0].Phases) != 0 {
			t.Fatal("phase displaced native data")
		}
		if limit == 65536 && (len(ops[0].Phases) != 1 || ops[0].Phases[0].Outcome != "failure") {
			t.Fatal(ops)
		}
	}
}
