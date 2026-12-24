package jobapi

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/programstatus"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/socket"
)

type PhaseReporter func(time.Time, api.CommandPhase) bool

func WithPhaseReporter(record PhaseReporter) ServerOpts {
	return func(s *Server) { s.recordPhase = record }
}

type Phase struct {
	Name       string    `json:"name"`
	StartedAt  time.Time `json:"started_at"`
	DurationUS int64     `json:"duration_us"`
	Failed     bool      `json:"failed"`
	BookmarkID string    `json:"bookmark_id,omitempty"`
}

var phaseName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

func (p Phase) ValidName() bool { return phaseName.MatchString(p.Name) }

func (p Phase) validBookmark() bool {
	return p.BookmarkID == "" || programstatus.PhaseName(p.BookmarkID) == p.Name
}

func (s *Server) handlePhase(w http.ResponseWriter, r *http.Request) {
	reject := func(status int, message string) {
		if err := socket.WriteError(w, message, status); err != nil {
			s.Logger.Errorf("Job API: couldn't write phase error response: %v", err)
		}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
	dec.DisallowUnknownFields()
	var p Phase
	if dec.Decode(&p) != nil || requireJSONEOF(dec) != nil || !p.ValidName() || !p.validBookmark() {
		reject(http.StatusBadRequest, "invalid phase report")
		return
	}
	needles := s.redactors.Needles()
	if redact.StringWithTokens(p.Name, needles) != p.Name {
		reject(http.StatusUnprocessableEntity, "phase name requires redaction")
		return
	}
	if p.BookmarkID != "" && redact.StringWithTokens(p.BookmarkID, needles) != p.BookmarkID {
		p.BookmarkID = ""
	}
	outcome := "success"
	if p.Failed {
		outcome = "failure"
	}
	if !s.recordPhase(p.StartedAt, api.CommandPhase{Name: p.Name, DurationUS: p.DurationUS, Outcome: outcome, BookmarkID: p.BookmarkID}) {
		reject(http.StatusUnprocessableEntity, "phase could not be recorded")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Client) ReportPhase(ctx context.Context, p Phase) error {
	return c.client.Do(ctx, http.MethodPost, "http://job/api/current-job/v0/phases", p, nil)
}
