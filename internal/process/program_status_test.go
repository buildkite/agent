package process_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/replacer"
	"github.com/buildkite/osc7501"
	"github.com/google/go-cmp/cmp"
)

func TestProgramStatusWriter(t *testing.T) {
	t.Parallel()

	const (
		// msg=Compiling
		compiling40 = "\x1b]7501;state=working:id=build:progress=40:app=cargo:msg=Q29tcGlsaW5n\x1b\\"
		compiling60 = "\x1b]7501;state=working:id=build:progress=60:app=cargo:msg=Q29tcGlsaW5n\x07"
		// msg=Linking
		linking = "\x1b]7501;state=working:id=build:app=cargo:msg=TGlua2luZw==\x07"
		// title=Tests
		testsDone = "\x1b]7501;state=done:id=build/test:title=VGVzdHM=\x1b\\"
		noState   = "\x1b]7501;id=build:msg=TGlua2luZw==\x1b\\"
	)

	// Reports are written back re-encoded, always ending in ESC \.
	const (
		compiling40Out = "\x1b]7501;state=working:id=build:progress=40:app=cargo:msg=Q29tcGlsaW5n\x1b\\"
		compiling60Out = "\x1b]7501;state=working:id=build:progress=60:app=cargo:msg=Q29tcGlsaW5n\x1b\\"
		linkingOut     = "\x1b]7501;state=working:id=build:app=cargo:msg=TGlua2luZw==\x1b\\"
		testsDoneOut   = "\x1b]7501;state=done:id=build/test:title=VGVzdHM=\x1b\\"
	)

	var out bytes.Buffer
	w := process.NewProgramStatusWriter(&out, redactor())
	var reports []osc7501.Report
	w.SetReportHandler(func(r osc7501.Report) { reports = append(reports, r) })

	for _, chunk := range []string{
		// A report split across writes, arriving mid-line.
		"progress: 40%", compiling40[:9], compiling40[9:],
		// Only progress changed: no line.
		"\r\n", compiling60,
		// At the start of a line, after a colour code: no extra newline.
		"\x1b[32m", linking,
		"\x1b[0m", noState, testsDone,
	} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("w.Write(%q) error = %v", chunk, err)
		}
	}

	want := "progress: 40%" + compiling40Out +
		"\n\x1b[90m# Program status: state=working id=build progress=40 app=cargo msg=\"Compiling\"\x1b[0m\n" +
		"\r\n" + compiling60Out +
		"\x1b[32m" + linkingOut +
		"\x1b[90m# Program status: state=working id=build app=cargo msg=\"Linking\"\x1b[0m\n" +
		"\x1b[0m" + testsDoneOut +
		"\x1b[90m# Program status: state=done id=build/test title=\"Tests\"\x1b[0m\n"
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Errorf("output diff (-want +got):\n%s", diff)
	}
	wantReports := []osc7501.Report{
		{State: "working", ID: "build", Progress: 40, App: "cargo", Msg: "Compiling"},
		{State: "working", ID: "build", Progress: 60, App: "cargo", Msg: "Compiling"},
		{State: "working", ID: "build", Progress: -1, App: "cargo", Msg: "Linking"},
		{State: "done", ID: "build/test", Progress: -1, Title: "Tests"},
	}
	if diff := cmp.Diff(wantReports, reports); diff != "" {
		t.Errorf("reports (-want +got):\n%s", diff)
	}
}

func TestProgramStatusWriterRepeatedClear(t *testing.T) {
	t.Parallel()

	const (
		clearAll = "\x1b]7501;state=clear\x07"
		building = "\x1b]7501;state=working:id=build\x07"
	)

	var out bytes.Buffer
	w := process.NewProgramStatusWriter(&out, redactor())
	for _, chunk := range []string{clearAll, building, clearAll, building} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("w.Write(%q) error = %v", chunk, err)
		}
	}

	// The second clear repeats the first, so it gets no line, but it still
	// clears build, so the build report after it does.
	const (
		clearLine    = "\x1b[90m# Program status: state=clear\x1b[0m\n"
		buildingLine = "\x1b[90m# Program status: state=working id=build\x1b[0m\n"
	)
	const (
		clearAllOut = "\x1b]7501;state=clear\x1b\\"
		buildingOut = "\x1b]7501;state=working:id=build\x1b\\"
	)
	want := clearAllOut + clearLine + buildingOut + buildingLine + clearAllOut + buildingOut + buildingLine
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Errorf("output diff (-want +got):\n%s", diff)
	}
}

func TestProgramStatusWriterFlush(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	w := process.NewProgramStatusWriter(&out, redactor())

	// An unterminated sequence is held back until Flush releases it unchanged.
	const partial = "\x1b]7501;state=working:msg=QQ=="
	if _, err := w.Write([]byte("before" + partial)); err != nil {
		t.Fatalf("w.Write() error = %v", err)
	}
	if got, want := out.String(), "before"; got != want {
		t.Errorf("output before Flush = %q, want %q", got, want)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("w.Flush() error = %v", err)
	}
	if got, want := out.String(), "before"+partial; got != want {
		t.Errorf("output after Flush = %q, want %q", got, want)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("second w.Flush() error = %v", err)
	}
	if got, want := out.String(), "before"+partial; got != want {
		t.Errorf("output after second Flush = %q, want %q", got, want)
	}
}

// After Flush, output from the next process starts afresh: it doesn't
// complete a sequence the previous process left unfinished.
func TestProgramStatusWriterFlushResets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		before string // ends partway into a sequence
		after  string
	}{
		{"unterminated sequence", "a\x1b]7501;state=wor", "king\a\n"},
		{"lone esc", "a\x1b", "]7501;state=done:msg=c2VjcmV0\a\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer
			w := process.NewProgramStatusWriter(&out, redactor())
			if _, err := w.Write([]byte(tt.before)); err != nil {
				t.Fatalf("w.Write(%q) error = %v", tt.before, err)
			}
			if err := w.Flush(); err != nil {
				t.Fatalf("w.Flush() error = %v", err)
			}
			if _, err := w.Write([]byte(tt.after)); err != nil {
				t.Fatalf("w.Write(%q) error = %v", tt.after, err)
			}
			if got, want := out.String(), tt.before+tt.after; got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}

func TestProgramStatusWriterMidLine(t *testing.T) {
	t.Parallel()

	const (
		report = "\x1b]7501;state=done:id=a:msg=QQ==\x07"
		out    = "\x1b]7501;state=done:id=a:msg=QQ==\x1b\\"
		line   = "\x1b[90m# Program status: state=done id=a msg=\"A\"\x1b[0m\n"
	)

	tests := []struct {
		name, input, want string
	}{
		{"mid-line", "text" + report, "text" + out + "\n" + line},
		{"line start", "text\n" + report, "text\n" + out + line},
		{"after re-encoded report", "text" + report + "more" + report[:0], "text" + out + "\n" + line + "more"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := process.NewProgramStatusWriter(&buf, redactor())
			if _, err := w.Write([]byte(test.input)); err != nil {
				t.Fatalf("w.Write() error = %v", err)
			}
			if diff := cmp.Diff(test.want, buf.String()); diff != "" {
				t.Errorf("output diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestProgramStatusWriterRedaction(t *testing.T) {
	t.Parallel()

	const (
		envSecret = "hunter2-correct-horse"
		token     = "bkua_0123456789abcdefghijklmnopqrstuvwxyzABCD"
	)
	tests := []struct {
		name               string
		redact             func(string) string
		title, msg         string
		wantTitle, wantMsg string // decoded from the report written back
		wantLine           string // the start of the description line
		secrets            []string
	}{
		{
			name:      "secrets",
			redact:    redactor(envSecret),
			title:     "deploy " + token,
			msg:       "token " + envSecret,
			wantTitle: "deploy [REDACTED]",
			wantMsg:   "token [REDACTED]",
			wantLine:  `# Program status: state=error id=build title="deploy [REDACTED]" msg="token [REDACTED]"`,
			secrets:   []string{envSecret, token},
		},
		{
			name:      "no secrets",
			redact:    redactor(envSecret),
			title:     "Tests",
			msg:       "Compiling",
			wantTitle: "Tests",
			wantMsg:   "Compiling",
			wantLine:  `# Program status: state=error id=build title="Tests" msg="Compiling"`,
		},
		{
			// The report is written back without its text, which only appears
			// in the description line for the redactor downstream.
			name:     "no redactor",
			title:    "deploy " + token,
			msg:      "token " + envSecret,
			wantLine: `# Program status: state=error id=build title="deploy ` + token + `" msg="token ` + envSecret + `"`,
		},
		{
			// "[REDACTED]" is longer than the secret, so the text no longer
			// fits the protocol limits and is cut on a rune boundary.
			name:      "truncated",
			redact:    redactor("secret"),
			title:     "secreta" + strings.Repeat("é", 92),   // 191 bytes, max 192
			msg:       "secreta" + strings.Repeat("é", 1020), // 2047 bytes, max 2048
			wantTitle: "[REDACTED]a" + strings.Repeat("é", 90),
			wantMsg:   "[REDACTED]a" + strings.Repeat("é", 1018),
			wantLine:  `# Program status: state=error id=build title="[REDACTED]a` + strings.Repeat("é", 92) + `"`,
			secrets:   []string{"secret"},
		},
		{
			// A secret that isn't valid UTF-8 could leave half a rune.
			name:     "secret ends partway through a rune",
			redact:   redactor("secret\xc3"),
			msg:      "secreté!",
			wantMsg:  "[REDACTED]\uFFFD!",
			wantLine: `# Program status: state=error id=build msg="[REDACTED]` + "\uFFFD" + `!"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			report := osc7501.Report{State: "error", ID: "build", Title: test.title, Msg: test.msg}
			var buf bytes.Buffer
			w := process.NewProgramStatusWriter(&buf, test.redact)
			if _, err := w.Write(report.Encode()); err != nil {
				t.Fatalf("w.Write() error = %v", err)
			}
			out := buf.String()

			var got []osc7501.Report
			scanner := osc7501.Scanner{W: &bytes.Buffer{}, OnReport: func(r osc7501.Report) { got = append(got, r) }}
			if _, err := scanner.Write(buf.Bytes()); err != nil {
				t.Fatalf("scanner.Write() error = %v", err)
			}
			want := []osc7501.Report{{State: "error", ID: "build", Progress: -1, Title: test.wantTitle, Msg: test.wantMsg}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("reports written back (-want +got):\n%s\nOutput: %q", diff, out)
			}
			if !strings.Contains(out, test.wantLine) {
				t.Errorf("output = %q, want it to contain %q", out, test.wantLine)
			}

			var leaks []string
			if len(test.secrets) > 0 {
				leaks = append(leaks, base64.StdEncoding.EncodeToString([]byte(test.title)), base64.StdEncoding.EncodeToString([]byte(test.msg)))
			}
			for _, secret := range test.secrets {
				leaks = append(leaks, secret, base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawStdEncoding.EncodeToString([]byte(secret)))
			}
			for _, leak := range leaks {
				if strings.Contains(out, leak) {
					t.Errorf("output = %q, want it not to contain %q", out, leak)
				}
			}
		})
	}
}

func TestProgramStatusWriterLineError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("disk full")
	w := process.NewProgramStatusWriter(failingLineWriter{err: wantErr}, redactor())

	// The report is the last output, so only this Write can return the error.
	if _, err := w.Write([]byte("\x1b]7501;state=done\x07")); !errors.Is(err, wantErr) {
		t.Errorf("w.Write(report) error = %v, want %v", err, wantErr)
	}
}

// failingLineWriter fails to write program status lines, and accepts
// everything else.
type failingLineWriter struct{ err error }

func (f failingLineWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("# Program status:")) {
		return 0, f.err
	}
	return len(p), nil
}

// redactor returns a function that redacts needles and Buildkite tokens, like
// the job executor's.
func redactor(needles ...string) func(string) string {
	return func(s string) string {
		var out strings.Builder
		r := replacer.New(&out, needles, redact.Redacted)
		r.AddPrefixes(redact.TokenPrefixes()...)
		_, _ = r.Write([]byte(s))
		_ = r.Flush()
		return out.String()
	}
}
