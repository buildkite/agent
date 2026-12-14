package process

import (
	"cmp"
	"io"
	"strings"
	"sync"

	"github.com/buildkite/osc7501"
)

// ProgramStatusWriter passes output through, redacting the title and message
// of each OSC 7501 program status report in it. They are base64 encoded in the
// report, so a redactor downstream can't find secrets in them. Reports that
// fail to parse, and queries, are removed and not written back.
//
// If a report is the last thing written before Flush, Flush ends the line, so
// whatever is logged next, such as a section header, starts a new line. The
// log viewer only recognises a header at the start of a line, and the report
// is invisible, so the program may not have ended the line itself.
//
// See https://www.superlogical.com/rex/docs/build/program-status
type ProgramStatusWriter struct {
	mu         sync.Mutex
	out        io.Writer
	scanner    osc7501.Scanner
	strip      stripWriter
	redact     func(string) string
	writeErr   error // from writing a report back
	lastReport bool  // the last thing written was a report
	onReport   func(osc7501.Report)
}

// NewProgramStatusWriter returns a ProgramStatusWriter that writes to out.
// redact removes secrets from a report's title and message; if nil, reports
// are written back without their title and message.
func NewProgramStatusWriter(out io.Writer, redact func(string) string) *ProgramStatusWriter {
	w := &ProgramStatusWriter{out: out, redact: redact}
	w.strip = stripWriter{w: textWriter{w}}
	w.scanner = osc7501.Scanner{W: &w.strip, OnReport: w.writeReport}
	return w
}

// SetReportHandler installs a callback for every valid report and returns a
// function that restores the previous handler. The callback runs before
// redaction and must not call w.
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
	err, w.writeErr = cmp.Or(err, w.writeErr), nil
	return n, err
}

// Flush writes any bytes held back from an unterminated sequence at the end
// of the output. Output written afterwards is scanned afresh, so it can't
// complete a sequence that was flushed.
func (w *ProgramStatusWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Stripper.Flush resets the stripper, so reset the scanner to match.
	w.scanner = osc7501.Scanner{W: &w.strip, OnReport: w.writeReport}
	if held := w.strip.s.Flush(); len(held) > 0 {
		w.lastReport = false
		_, err := w.out.Write(held)
		return err
	}
	if w.lastReport {
		w.lastReport = false
		_, err := io.WriteString(w.out, "\n")
		return err
	}
	return nil
}

// writeReport is called by the scanner after a report's terminator has been
// written to the stripper, which has dropped the report and holds nothing, so
// writing to out here keeps the output in order.
func (w *ProgramStatusWriter) writeReport(r osc7501.Report) {
	if w.onReport != nil {
		w.onReport(r)
	}

	// The title and message are base64 encoded in the report, so redact them
	// here. The id and app are plain text, which the redactor downstream sees.
	// Encode truncates the title and message to the protocol limits on a rune
	// boundary, so text that grew when redacted still makes a valid report.
	if w.redact == nil {
		r.Title, r.Msg = "", ""
	} else {
		// A secret that ends partway through a rune would leave invalid UTF-8,
		// which would make the report invalid.
		r.Title = strings.ToValidUTF8(w.redact(r.Title), "\uFFFD")
		r.Msg = strings.ToValidUTF8(w.redact(r.Msg), "\uFFFD")
	}

	// The scanner can't return errors from this callback, so Write does.
	if _, err := w.out.Write(r.Encode()); err != nil {
		w.writeErr = err
	}
	w.lastReport = true
}

// textWriter writes the output around reports.
type textWriter struct{ w *ProgramStatusWriter }

func (t textWriter) Write(p []byte) (int, error) {
	t.w.lastReport = false
	return t.w.out.Write(p)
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
