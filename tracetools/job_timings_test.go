package tracetools_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/osc7501"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestJobTimingProgramStatusLimits(t *testing.T) {
	keys := []string{"buildkite.program_status", "buildkite.program_status.message", "buildkite.program_status.id"}
	recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 2, MaxSizeBytes: 65536, AttributeKeys: keys})
	redact := func(s string) string { return strings.ReplaceAll(s, "secret", "[REDACTED]") }
	span, first := tracetools.StartSpanFromContext(ctx, "command", tracetools.BackendNone)
	marker := osc7501.Report{ID: "command", State: "working", Msg: strings.Repeat("a", 253) + "secret"}
	tracetools.RecordProgramStatus(first, marker, false, redact)
	span.End()
	span, second := tracetools.StartSpanFromContext(ctx, "checkout", tracetools.BackendNone)
	marker.Msg = strings.Repeat("界", 86)
	for range 128 {
		tracetools.RecordProgramStatus(second, marker, false, redact)
	}
	tracetools.RecordProgramStatus(second, osc7501.Report{ID: "checkout", State: "working"}, true, redact)
	span.End()

	ops := recorder.Report().Operations
	if len(ops[0].Attributes) != 0 || len(ops[0].ProgramStatus) != 1 || ops[0].ProgramStatus[0].Message != strings.Repeat("a", 253)+"[RE" {
		t.Fatalf("tool marker = %+v", ops[0])
	}
	if len(ops[1].ProgramStatus) != 127 || ops[1].ProgramStatus[0].Message != strings.Repeat("界", 85) || ops[1].Attributes["buildkite.program_status.id"] != "checkout" {
		t.Fatalf("got %d events and attributes %v", len(ops[1].ProgramStatus), ops[1].Attributes)
	}
}

func TestJobTimingAttributes(t *testing.T) {
	keys := []string{"checkout.attempt", "checkout.repo_name", "git.remote_mirror.outcome", "git.skipped", "git-accelerator-clonekit", "download_ms"}
	recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 3, MaxSizeBytes: 65536, AttributeKeys: keys})

	checkout, ctx := tracetools.StartSpanFromContext(ctx, "repo-checkout", tracetools.BackendNone)
	checkout.SetAttributes(attribute.Int("checkout.attempt", 2), attribute.String("checkout.repo_name", "private"), attribute.String("git.remote_mirror.outcome", "timeout"))
	fetch, _ := tracetools.StartSpanFromContext(ctx, "git.fetch", tracetools.BackendNone)
	fetch.SetAttributes(attribute.Bool("git.skipped", false), attribute.Bool("git.pull_request", true))
	fetch.End()
	accelerator, child := tracetools.StartSpanFromContext(ctx, "git-accelerator-clonekit", tracetools.BackendNone)
	tracetools.SpanFromContext(child).SetAttributes(attribute.Float64("download_seconds", 1.25))
	accelerator.End()
	checkout.End()

	ops := recorder.Report().Operations
	if len(ops) != 3 || len(ops[0].Attributes) != 2 || ops[0].Attributes["checkout.attempt"] != int64(2) || ops[0].Attributes["git.remote_mirror.outcome"] != "timeout" {
		t.Fatalf("operations = %+v", ops)
	}
	if len(ops[1].Attributes) != 1 || ops[1].Attributes["git.skipped"] != false || ops[2].Attributes["download_ms"] != int64(1250) {
		t.Errorf("child attributes = %+v", ops[1:])
	}
}

func TestJobTimingCloneKitPreservesFallback(t *testing.T) {
	keys := []string{"bytes", "download_ms", "fallback", "manifest_ms", "outcome", "ranges", "source", "stage", "verify_ms"}
	recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 1, MaxSizeBytes: 65536, AttributeKeys: keys})
	span, _ := tracetools.StartSpanFromContext(ctx, "origin-clonekit", tracetools.BackendNone)
	span.SetAttributes(attribute.Float64("manifest_seconds", 0.5), attribute.Int("ranges", 3))
	span.SetAttributes(attribute.Float64("download_seconds", 1.5), attribute.Int64("bytes", 1024), attribute.Float64("verify_seconds", 0.25))
	span.SetAttributes(attribute.String("outcome", "error"), attribute.String("stage", "publish"), attribute.String("source", "canonical"), attribute.Bool("fallback", true))
	span.End()

	attrs := recorder.Report().Operations[0].Attributes
	if len(attrs) != 8 || attrs["fallback"] != true || attrs["ranges"] != nil {
		t.Errorf("origin attributes = %v", attrs)
	}
}

func TestJobTimingAttributesPreserveOperations(t *testing.T) {
	for _, limit := range []int{65536, 212} {
		recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 1, MaxSizeBytes: limit, AttributeKeys: []string{"git.skipped"}})
		parent, ctx := tracetools.StartSpanFromContext(ctx, "git.fetch", tracetools.BackendNone)
		parent.SetAttributes(attribute.Bool("git.skipped", false))
		child, childCtx := tracetools.StartSpanFromContext(ctx, "git.fetch", tracetools.BackendNone)
		tracetools.SpanFromContext(childCtx).SetAttributes(attribute.Bool("git.skipped", true))
		child.End()
		parent.End()

		report := recorder.Report()
		if report == nil || len(report.Operations) != 1 || report.DroppedOperations != 1 {
			t.Fatalf("report = %+v", report)
		}
		attrs := report.Operations[0].Attributes
		if (limit == 212 && len(attrs) != 0) || (limit == 65536 && attrs["git.skipped"] != false) {
			t.Errorf("limit %d: attributes = %v", limit, attrs)
		}
	}
}

func TestJobTimingReportPrioritisesBookmarksAndOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const statusID = "buildkite.program_status.id"
		keys := []string{statusID, "buildkite.program_status", "buildkite.program_status.message", "git.skipped"}
		record := func(limit int) *api.JobTimingReport {
			r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 2, MaxSizeBytes: limit, AttributeKeys: keys})
			span, ctx := tracetools.StartSpanFromContext(ctx, "checkout", tracetools.BackendNone)
			redact := func(s string) string { return s }
			tracetools.RecordProgramStatus(ctx, osc7501.Report{ID: "checkout", State: "working", App: "agent", Msg: "Checking out"}, true, redact)
			fetch, child := tracetools.StartSpanFromContext(ctx, "git.fetch", tracetools.BackendNone)
			fetch.SetAttributes(attribute.Bool("git.skipped", false))
			time.Sleep(time.Microsecond)
			tracetools.RecordProgramStatus(child, osc7501.Report{ID: "tool", State: "done"}, false, redact)
			fetch.End()
			tracetools.RecordProgramStatus(ctx, osc7501.Report{ID: "checkout", State: "done", App: "agent", Msg: "Finished"}, true, redact)
			span.End()
			return r.Report()
		}

		want := record(65536)
		check := func(stage string) {
			t.Helper()
			want.StartedAt = time.Now().UTC()
			expected, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(record(len(expected) + 1))
			if err != nil || string(got) != string(expected) {
				t.Fatalf("%s: got %s (%v), want %s", stage, got, err, expected)
			}
		}
		check("exact fit including newline")
		events := want.Operations[0].ProgramStatus
		for i := range events {
			events[i].Message = ""
		}
		check("without messages")
		want.Operations[1].Attributes = nil
		check("without checkout diagnostics")
		for i := range events {
			events[i].App = ""
			events[i].Progress = nil
		}
		check("bookmarks only")
		want.Operations[0].ProgramStatus = events[:1]
		check("remove parent finish before child bookmark")
		want.Operations[1].ProgramStatus = nil
		check("earliest bookmark")
		want.Operations[0].ProgramStatus = nil
		check("operation ID only")
		want.Operations[0].Attributes = nil
		check("all timings")
		want.Operations = want.Operations[:1]
		want.DroppedOperations = 1
		check("parent timing only")
	})
}

func TestJobTimingsPreserveNestingAtMicrosecondBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536})
		time.Sleep(900 * time.Nanosecond)
		parent, ctx := tracetools.StartSpanFromContext(ctx, "command", tracetools.BackendNone)
		time.Sleep(100 * time.Nanosecond)
		child, _ := tracetools.StartHookSpanFromContext(ctx, "repository command hook", tracetools.BackendNone, api.JobTimingHook{Name: "command", Scope: "repository"})
		time.Sleep(1050 * time.Nanosecond)
		tracetools.FinishWithError(child, errors.New("private error text"))
		time.Sleep(50 * time.Nanosecond)
		tracetools.FinishWithError(parent, nil)

		report := recorder.Report()

		if report == nil || len(report.Operations) != 2 || report.DurationUS != 2 {
			t.Fatalf("report = %+v", report)
		}
		outer, inner := report.Operations[0], report.Operations[1]
		if outer.Parent != nil || outer.OffsetUS != 0 || outer.DurationUS != 2 || outer.Outcome != "success" {
			t.Errorf("parent operation = %+v", outer)
		}
		if inner.Parent == nil || *inner.Parent != 0 || inner.OffsetUS != 1 || inner.DurationUS != 1 || inner.Outcome != "failure" || inner.Name != "hook" || inner.Hook.Scope != "repository" {
			t.Errorf("child operation = %+v", inner)
		}
	})
}

func TestJobTimingsIndependentOfCustomerSamplingAndAttributes(t *testing.T) {
	for _, tc := range []struct {
		name, sampler                  string
		unsampledParent, wantRecording bool
	}{
		{name: "customer sampling disabled", sampler: "always_off"},
		{name: "incoming parent unsampled", sampler: "parentbased_always_on", unsampledParent: true},
		{name: "customer sampling enabled", sampler: "always_on", wantRecording: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_SAMPLER", tc.sampler)
			previous := otel.GetTracerProvider()
			customerSpans := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(customerSpans))
			otel.SetTracerProvider(provider)
			t.Cleanup(func() {
				otel.SetTracerProvider(previous)
				_ = provider.Shutdown(t.Context())
			})
			ctx := t.Context()
			if tc.unsampledParent {
				ctx = trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
					TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, Remote: true,
				}))
			}
			recorder, ctx := tracetools.NewJobTimingRecorder(ctx, api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536})
			parent, ctx := tracetools.StartSpanFromContext(ctx, "checkout", tracetools.BackendOpenTelemetry)
			if got := parent.IsRecording(); got != tc.wantRecording {
				t.Errorf("customer span recording = %t, want %t", got, tc.wantRecording)
			}
			parent.SetAttributes(attribute.String("checkout.repo_name", "https://private.example/secret"))
			child, _ := tracetools.StartSpanFromContext(ctx, "git.clone", tracetools.BackendOpenTelemetry)
			tracetools.FinishWithError(child, errors.New("secret error"))
			parent.End()

			report := recorder.Report()

			if report == nil || len(report.Operations) != 2 || report.Operations[1].Outcome != "failure" {
				t.Fatalf("report = %+v", report)
			}
			encoded, err := json.Marshal(report)
			if err != nil || strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), "repo_name") {
				t.Errorf("report exposed unbounded context: %s, %v", encoded, err)
			}
			wantSpans := 0
			if tc.wantRecording {
				wantSpans = 2
			}
			if got := len(customerSpans.Ended()); got != wantSpans {
				t.Errorf("customer spans = %d, want %d", got, wantSpans)
			}
		})
	}
}

func TestJobTimingsBoundsAndUnknownOperations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		maxOperations, maxBytes int
	}{
		{name: "operation limit", maxOperations: 2, maxBytes: 65536},
		{name: "encoded size limit", maxOperations: 128, maxBytes: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: tc.maxOperations, MaxSizeBytes: tc.maxBytes, PluginIndices: []int{0}})
			parent, ctx := tracetools.StartSpanFromContext(ctx, "checkout", tracetools.BackendNone)
			unknown, ctx := tracetools.StartSpanFromContext(ctx, "private customer operation", tracetools.BackendNone)
			for range 5 {
				child, _ := tracetools.StartSpanFromContext(ctx, "git.fetch", tracetools.BackendNone)
				child.End()
			}
			unknown.End()
			parent.End()

			report := recorder.Report()

			if report == nil || len(report.Operations) > tc.maxOperations || len(report.Operations)+report.DroppedOperations != 6 {
				t.Fatalf("report = %+v", report)
			}
			encoded, err := json.Marshal(report)
			if err != nil || len(encoded)+1 > tc.maxBytes || strings.Contains(string(encoded), "private customer") {
				t.Errorf("report = %s, error = %v", encoded, err)
			}
			for i, operation := range report.Operations {
				if i > 0 && (operation.Parent == nil || *operation.Parent != 0) {
					t.Errorf("operation %d parent = %v", i, operation.Parent)
				}
			}
		})
	}
}
