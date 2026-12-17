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
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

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
