package process_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/core"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/google/go-cmp/cmp"
)

func BenchmarkBufferedTimestamper(b *testing.B) {
	npm, err := os.ReadFile("fixtures/npm.sh.raw")
	if err != nil {
		b.Fatal(err)
	}
	line := []byte("ok  github.com/buildkite/agent/v4/internal/process  0.123s\n")
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"Single", line},
		{"Plain", bytes.Repeat(line, 5000)},
		{"NPM", npm},
		{"Progress", bytes.Repeat([]byte("\x1b[2Kdownloading 45%\r"), 5000)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			out := &process.Buffer{}
			w := process.NewPerWriteTimestamper(out, core.BKTimestamp, time.Second)
			b.ReportAllocs()
			for b.Loop() {
				for data := range slices.Chunk(tc.data, 4<<10) {
					if n, err := w.Write(data); err != nil || n != len(data) {
						b.Fatalf("Write = %d, %v; want %d, nil", n, err, len(data))
					}
				}
				if len(out.ReadAndTruncate()) < len(tc.data) {
					b.Fatal("incomplete output")
				}
			}
		})
	}
}

func BenchmarkTimestamper(b *testing.B) {
	npm, err := os.ReadFile("fixtures/npm.sh.raw")
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"Plain", bytes.Repeat([]byte("ok  github.com/buildkite/agent/v4/internal/process  0.123s\n"), 5000)},
		{"NPM", npm},
		{"Progress", bytes.Repeat([]byte("\x1b[2Kdownloading 45%\r"), 5000)},
	} {
		for _, chunk := range []struct {
			name string
			size int
		}{
			{"4KiB", 4 << 10},
			{"32KiB", 32 << 10},
			{"Whole", len(tc.data)},
		} {
			b.Run(tc.name+"/"+chunk.name, func(b *testing.B) {
				b.SetBytes(int64(len(tc.data)))
				b.ReportAllocs()
				for b.Loop() {
					w := process.NewPerWriteTimestamper(io.Discard, core.BKTimestamp, time.Second)
					for data := range slices.Chunk(tc.data, chunk.size) {
						if n, err := w.Write(data); err != nil || n != len(data) {
							b.Fatalf("Write = %d, %v; want %d, nil", n, err, len(data))
						}
					}
				}
			})
		}
	}
}

func TestPerWriteTimestamper(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	calls := 0
	w := process.NewPerWriteTimestamper(&out, func(time.Time) string {
		calls++
		return fmt.Sprintf("#%d: ", calls)
	}, time.Hour)
	for _, s := range []string{"a\nb\x1b[2Kc", "d", "\ne\nf"} {
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if want := "#1: a\n#1: b\x1b[2K#1: cd\n#2: e\n#2: f"; out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

func TestTimestamper(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input, want string
	}{
		{
			input: "alpacas\nllamas\n",
			want:  "#1: alpacas\n#2: llamas\n",
		},
		{
			input: "blah\x1b[Kbler\x1bgh",
			want:  "#1: blah\x1b[K#2: bler\x1bgh",
		},
		{
			input: "blah\x1b[2Kblergh",
			want:  "#1: blah\x1b[2K#2: blergh",
		},
		{
			input: "blah\x1b[1B\x1b[1A\x1b[2Kblergh",
			want:  "#1: blah\x1b[1B\x1b[1A\x1b[2K#2: blergh",
		},
		{
			input: "foo\n\x1b[1B and then some time later square-bracket K [Kllama",
			want:  "#1: foo\n#2: \x1b[1B and then some time later square-bracket K [Kllama",
		},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()

			var lineCounter int32
			out := &bytes.Buffer{}

			pw := process.NewTimestamper(out, func(time.Time) string {
				lineNumber := atomic.AddInt32(&lineCounter, 1)
				return fmt.Sprintf("#%d: ", lineNumber)
			}, 1*time.Second)

			n, err := pw.Write([]byte(tc.input))
			if err != nil {
				t.Fatalf("pw.Write([]byte(%q)) error = %v", tc.input, err)
			}

			if got, want := n, len(tc.input); got != want {
				t.Errorf("pw.Write([]byte(%q)) length = %d, want %d", tc.input, got, want)
			}

			if diff := cmp.Diff(out.String(), tc.want); diff != "" {
				t.Errorf("timestamper output diff (-got +want):\n%s", diff)
			}
		})
	}
}

func TestTimestamper_WithTimeout(t *testing.T) {
	t.Parallel()

	out := &bytes.Buffer{}
	pw := process.NewTimestamper(out, func(time.Time) string {
		return "..."
	}, 10*time.Millisecond)

	if _, err := pw.Write([]byte("I see you ")); err != nil {
		t.Fatalf("pw.Write(`I see you `) error = %v", err)
	}

	// Another write on the same line immediately should _not_ trigger a new
	// timestamp
	if _, err := pw.Write([]byte("shiver with antici\x1b[")); err != nil {
		t.Fatalf("pw.Write(`shiver with antici\x1b[`) error = %v", err)
	}

	// A write on the same line some time later should trigger a new timestamp
	// but not in the middle of an ANSI sequence
	time.Sleep(100 * time.Millisecond)
	if _, err := pw.Write([]byte("1mpation")); err != nil {
		t.Fatalf("pw.Write(`1mpation`) error = %v", err)
	}

	want := "...I see you shiver with antici\x1b[1m...pation"
	if diff := cmp.Diff(out.String(), want); diff != "" {
		t.Errorf("timestamper output diff (-got +want):\n%s", diff)
	}
}
