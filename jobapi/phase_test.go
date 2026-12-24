package jobapi_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/replacer"
	"github.com/buildkite/agent/v4/internal/socket"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/osc7501"
)

func TestPhaseReporting(t *testing.T) {
	r, ctx := tracetools.NewJobTimingRecorder(t.Context(), api.JobTimingInstructions{MaxOperations: 3, MaxSizeBytes: 65536, AttributeKeys: []string{"command.phase"}})
	span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", tracetools.BackendNone)
	defer span.End()
	srv, token, err := testServer(t, testEnviron(), replacer.NewMux(redact.New(io.Discard, nil)), jobapi.WithPhaseReporter(tracetools.PhaseReporter(ctx)))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	client, err := jobapi.NewClient(ctx, srv.SocketPath, token)
	if err != nil {
		t.Fatal(err)
	}
	checkRejected := func(p jobapi.Phase, status int) {
		t.Helper()
		err := client.ReportPhase(ctx, p)
		var apiErr socket.APIErr
		if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Msg == "" || strings.Contains(apiErr.Msg, p.Name) {
			t.Errorf("expected a static API error with status %d, got %v", status, err)
		}
	}
	p := jobapi.Phase{Name: "tests", StartedAt: time.Now(), DurationUS: 1, BookmarkID: "phase/deploy/0123456789abcdef"}
	checkRejected(p, http.StatusBadRequest)
	name := "bkua_" + strings.Repeat("a", 24)
	for _, id := range []string{"", "phase/" + name + "/0123456789abcdef"} {
		secret := jobapi.Phase{Name: name, StartedAt: p.StartedAt, DurationUS: 1, BookmarkID: id}
		checkRejected(secret, http.StatusUnprocessableEntity)
	}

	p.BookmarkID = "phase/tests/0123456789abcdef"
	tracetools.RecordProgramStatus(ctx, osc7501.Report{App: "buildkite-agent", ID: p.BookmarkID, State: "working"}, false, func(s string) string { return s })
	if err := client.ReportPhase(ctx, p); err != nil {
		t.Fatal(err)
	}
	// A job can register a secret after the start marker reaches the log.
	if _, err := client.RedactionCreate(ctx, "phase/tests"); err != nil {
		t.Fatal(err)
	}
	if err := client.ReportPhase(ctx, p); err != nil {
		t.Errorf("redacting the bookmark lost the phase: %v", err)
	}
	// The command hook and two phases fill the operation budget.
	checkRejected(p, http.StatusUnprocessableEntity)
	phases := r.Report().Operations[0].Phases
	if len(phases) != 2 || phases[0].BookmarkID != p.BookmarkID || phases[1].BookmarkID != "" || phases[1].Name != "tests" {
		t.Fatalf("expected two safe phases, only the first with a bookmark: %+v", phases)
	}
}
