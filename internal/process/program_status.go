package process

import (
	"cmp"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/buildkite/osc7501"
)

// maxProgramStatusRecords bounds how many records ProgramStatusWriter
// remembers for skipping repeated reports. It matches the per-terminal record
// cap in the OSC 7501 spec.
const maxProgramStatusRecords = 256

// ProgramStatusWriter passes output through and, after each OSC 7501 program
// status report in it, writes a line describing the report. Terminals and the
// Buildkite log viewer hide the report itself, so the line makes it visible in
// the job log.
//
// Each report is written back with its title and message redacted. They are
// base64 encoded in the report, so a redactor downstream can't find secrets in
// them. Reports that fail to parse, and queries, are removed and not written
// back.
//
// Reports that repeat the previous report for the same record, or only change
// its progress, don't produce a line.
//
// See https://www.superlogical.com/rex/docs/build/program-status
type ProgramStatusWriter struct {
	mu       sync.Mutex
	out      lineTracker
	scanner  osc7501.Scanner
	strip    stripWriter
	redact   func(string) string
	logged   map[string]osc7501.Report // last report described, by record id
	lineErr  error                     // from writing a report's line
	onReport func(osc7501.Report)
}

// NewProgramStatusWriter returns a ProgramStatusWriter that writes to out.
// redact removes secrets from a report's title and message. If redact is nil,
// reports are written back without their title and message, which then only
// appear in the description line.
func NewProgramStatusWriter(out io.Writer, redact func(string) string) *ProgramStatusWriter {
	w := &ProgramStatusWriter{
		out:    lineTracker{w: out, last: '\n'},
		redact: redact,
		logged: make(map[string]osc7501.Report),
	}
	w.strip = stripWriter{w: &w.out}
	w.scanner = osc7501.Scanner{W: &w.strip, OnReport: w.describe}
	return w
}

// SetReportHandler installs a callback for every valid report, including
// repeats and progress updates, and returns a function that restores the
// previous handler. The callback runs before redaction and must not call w.
func (w *ProgramStatusWriter) SetReportHandler(handler func(osc7501.Report)) func() {
	w.mu.Lock()
	previous := w.onReport
	w.onReport = handler
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.onReport = previous
	}
}

// Write implements io.Writer.
func (w *ProgramStatusWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.scanner.Write(p)
	err, w.lineErr = cmp.Or(err, w.lineErr), nil
	return n, err
}

// Flush writes any bytes held back from an unterminated sequence at the end
// of the output. Output written afterwards is scanned afresh, so it can't
// complete a sequence that was flushed.
func (w *ProgramStatusWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Stripper.Flush resets the stripper, so reset the scanner to match.
	w.scanner = osc7501.Scanner{W: &w.strip, OnReport: w.describe}
	if held := w.strip.s.Flush(); len(held) > 0 {
		_, err := w.out.Write(held)
		return err
	}
	return nil
}

// describe is called by the scanner after a report's terminator has been
// written to the stripper, which has dropped the report and holds nothing, so
// writing to out here keeps the output in order.
func (w *ProgramStatusWriter) describe(r osc7501.Report) {
	if w.onReport != nil {
		w.onReport(r)
	}

	// The title and message are base64 encoded in the report, so redact them
	// here. The id and app are plain text, which the redactor downstream sees.
	// Encode truncates the title and message to the protocol limits on a rune
	// boundary, so text that grew when redacted still makes a valid report.
	encoded := r
	if w.redact == nil {
		encoded.Title, encoded.Msg = "", ""
	} else {
		// A secret that ends partway through a rune would leave invalid
		// UTF-8, which would make the report invalid.
		r.Title = strings.ToValidUTF8(w.redact(r.Title), "\uFFFD")
		r.Msg = strings.ToValidUTF8(w.redact(r.Msg), "\uFFFD")
		encoded = r
	}
	if _, err := w.out.Write(encoded.Encode()); err != nil {
		w.lineErr = err
		return
	}

	if !w.remember(r) {
		return
	}

	var line strings.Builder
	if w.out.last != '\n' {
		// The report arrived mid-line, e.g. during a progress bar.
		line.WriteByte('\n')
	}
	line.WriteString("\x1b[90m# Program status: state=" + r.State)
	if r.ID != "" {
		line.WriteString(" id=" + r.ID)
	}
	if r.Kind != "" {
		line.WriteString(" kind=" + r.Kind)
	}
	if r.Progress >= 0 && (r.State == osc7501.StateWorking || r.State == osc7501.StateBlocked) {
		line.WriteString(" progress=" + strconv.Itoa(r.Progress))
	}
	if r.App != "" {
		line.WriteString(" app=" + r.App)
	}
	// Title and message are decoded program output; quoting escapes any
	// invisible formatting characters, such as text direction overrides.
	if r.Title != "" {
		line.WriteString(" title=" + strconv.Quote(r.Title))
	}
	if r.Msg != "" {
		line.WriteString(" msg=" + strconv.Quote(r.Msg))
	}
	line.WriteString("\x1b[0m\n")

	// The scanner can't return errors from this callback, so Write does.
	if _, err := io.WriteString(&w.out, line.String()); err != nil {
		w.lineErr = err
	}
}

// remember records r as the latest report for its record and reports whether
// it differs from the previous one by more than progress.
func (w *ProgramStatusWriter) remember(r osc7501.Report) bool {
	key := r
	key.Progress = 0
	prev, seen := w.logged[r.ID]

	if r.State == osc7501.StateClear {
		// Clearing a record also clears the records beneath it, even if this
		// clear repeats the last one: they may have been reported since.
		for id := range w.logged {
			if id != r.ID && (r.ID == "" || strings.HasPrefix(id, r.ID+"/")) {
				delete(w.logged, id)
			}
		}
	}
	if seen && prev == key {
		return false
	}
	if len(w.logged) >= maxProgramStatusRecords {
		clear(w.logged)
	}
	w.logged[r.ID] = key
	return true
}

// stripWriter removes OSC 7501 sequences from what it writes to w.
type stripWriter struct {
	w io.Writer
	s osc7501.Stripper
}

func (s *stripWriter) Write(p []byte) (int, error) {
	out := s.s.Strip(p)
	if len(out) == 0 {
		return len(p), nil
	}
	if n, err := s.w.Write(out); err != nil {
		// Report no more than was accepted of the input.
		return min(n, len(p)), err
	}
	return len(p), nil
}

// lineTracker writes to w and remembers the last byte written outside an ANSI
// escape sequence, so a report's line can start on a new line if needed.
type lineTracker struct {
	w    io.Writer
	ansi ansiParser
	last byte
}

func (t *lineTracker) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	for i := range n {
		inside := t.ansi.insideCode()
		_, _ = t.ansi.Write(p[i : i+1])
		if !inside && p[i] != 0x1b {
			t.last = p[i]
		}
	}
	return n, err
}
