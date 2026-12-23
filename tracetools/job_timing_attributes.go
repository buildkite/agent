package tracetools

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/programstatus"
	"github.com/buildkite/osc7501"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// SpanFromContext lets checkout helpers update the same timing as their caller
// without replacing the customer's active OpenTelemetry span.
func SpanFromContext(ctx context.Context) trace.Span {
	binding, _ := ctx.Value(jobTimingKey{}).(jobTimingContext)
	if binding.current != nil {
		return binding.current
	}
	return trace.SpanFromContext(ctx)
}

// Only these operation-specific diagnostics can be requested. In particular,
// never forward repository URLs, command paths or arbitrary hook attributes.
var timingAttributes = map[string][]string{
	"repo-checkout": {
		"checkout.attempt", "checkout.is_using_git_mirrors",
		"git.remote_mirror.duration_ms", "git.remote_mirror.error", "git.remote_mirror.outcome",
		"git.remote_mirror.seed", "git.remote_mirror.site", "git.remote_mirror.skip_reason", "git.remote_mirror.source",
	},
	"git.fetch":                   {"git.fetch_base_branch", "git.pull_request", "git.refspec_kind", "git.skipped"},
	"git.clone":                   {"git.blobless_filter", "git.mirror_mode", "git.sparse"},
	"git.sparse_checkout":         {"git.path_count", "git.sparse_mode"},
	"git.submodules":              {"git.count", "git.mirrored"},
	"git.mirror.lock_wait.clone":  {"git.timed_out"},
	"git.mirror.lock_wait.update": {"git.timed_out"},
	"origin-clonekit":             {"bytes", "download_ms", "fallback", "manifest_ms", "outcome", "ranges", "source", "stage", "verify_ms"},
	"git-accelerator-clonekit":    {"bytes", "download_ms", "manifest_ms", "outcome", "ranges", "stage", "verify_ms"},
}

func (s *jobTimingSpan) SetAttributes(attrs ...attribute.KeyValue) {
	s.Span.SetAttributes(attrs...)
	r := s.recorder
	if len(r.limits.AttributeKeys) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	op := &r.operations[s.index]
	for _, attr := range attrs {
		key := string(attr.Key)
		value := attr.Value.AsInterface()
		switch key {
		case "download_seconds", "manifest_seconds", "verify_seconds":
			key = strings.TrimSuffix(key, "_seconds") + "_ms"
			value = int64(attr.Value.AsFloat64() * 1000)
		}
		if !slices.Contains(timingAttributes[op.Name], key) || !slices.Contains(r.limits.AttributeKeys, key) {
			continue
		}
		switch v := value.(type) {
		case string:
			if len(v) > 64 {
				continue
			}
		case bool, int64:
		default:
			continue
		}
		setTimingAttribute(op, key, value)
	}
}

func setTimingAttribute(op *api.JobTimingOperation, key string, value any) {
	if op.Attributes == nil {
		op.Attributes = make(map[string]any)
	}
	if _, exists := op.Attributes[key]; !exists && len(op.Attributes) >= 8 {
		// A complete origin attempt has nine fields. Keep the fallback decision
		// and timings ahead of the download range count, regardless of order.
		if op.Name != "origin-clonekit" || op.Attributes["ranges"] == nil {
			return
		}
		delete(op.Attributes, "ranges")
	}
	op.Attributes[key] = value
}

// RecordProgramStatus keeps bookmarks for the current operation. Only the
// agent's own reporter can identify the operation, regardless of the app name
// a program writes to stdout.
func RecordProgramStatus(ctx context.Context, report osc7501.Report, fromAgent bool, redact func(string) string) {
	binding, _ := ctx.Value(jobTimingKey{}).(jobTimingContext)
	if binding.current == nil {
		return
	}
	r := binding.recorder
	keys := r.limits.AttributeKeys
	r.mu.Lock()
	defer r.mu.Unlock()
	op := &r.operations[binding.current.index]
	if op.DurationUS >= 0 {
		return
	}
	// Phase markers live in the log. Only their verified start ID belongs in
	// the timing report, so they cannot crowd out other program statuses.
	if report.App == programstatus.App && programstatus.PhaseName(report.ID) != "" {
		if report.State == osc7501.StateWorking && slices.Contains(keys, "command.phase") && redact(report.ID) == report.ID {
			r.observePhaseStart(binding.current.index, report.ID)
		}
		return
	}
	recordID := fromAgent && report.State == osc7501.StateWorking && slices.Contains(keys, "buildkite.program_status.id")
	recordEvent := len(r.statusOrder) < 128 && slices.Contains(keys, "buildkite.program_status")
	if !recordID && !recordEvent {
		return
	}
	id := redact(report.ID)
	if recordID && len(id) <= 64 && utf8.ValidString(id) {
		setTimingAttribute(op, "buildkite.program_status.id", id)
	}
	if !recordEvent {
		return
	}
	event := api.JobTimingStatus{
		OffsetUS: time.Since(r.startedAt).Microseconds(),
		ID:       id,
		App:      redact(report.App),
		State:    report.State,
		Kind:     report.Kind,
	}
	if report.Progress >= 0 && (report.State == osc7501.StateWorking || report.State == osc7501.StateBlocked) {
		progress := report.Progress
		event.Progress = &progress
	}
	if slices.Contains(keys, "buildkite.program_status.message") {
		// Redact first so truncation cannot expose a prefix of a secret.
		message := redact(report.Msg)
		if len(message) > 256 {
			message = message[:256]
		}
		event.Message = strings.ToValidUTF8(message, "")
	}
	if len(event.ID) > 128 || !utf8.ValidString(event.ID) {
		event.ID = ""
	}
	if len(event.App) > 32 || !utf8.ValidString(event.App) {
		event.App = ""
	}
	op.ProgramStatus = append(op.ProgramStatus, event)
	r.statusOrder = append(r.statusOrder, binding.current.index)
}
