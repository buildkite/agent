package process

import (
	"bytes"
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func BenchmarkBufferReadAndTruncate(b *testing.B) {
	for _, tc := range []struct {
		name  string
		size  int
		every int
	}{
		{"Steady", 4 << 10, 1},
		{"SteadyLarge", 256 << 10, 1},
		{"Alternating", 256 << 10, 2},
		{"Burst", 1 << 20, 32},
	} {
		b.Run(tc.name, func(b *testing.B) {
			large := bytes.Repeat([]byte("x"), tc.size)
			small := large[:4<<10]
			b.ReportAllocs()
			for b.Loop() {
				var buf Buffer
				for i := range 32 {
					data := small
					if i%tc.every == 0 {
						data = large
					}
					if _, err := buf.Write(data); err != nil {
						b.Fatal(err)
					}
					if got := len(buf.ReadAndTruncate()); got != len(data) {
						b.Fatalf("read %d bytes, want %d", got, len(data))
					}
				}
			}
		})
	}
}

func TestBuffer(t *testing.T) {
	var b Buffer

	// New buffer should be empty.
	if got, want := b.ReadAndTruncate(), []byte(nil); !cmp.Equal(got, want) {
		t.Errorf("b.ReadAndTruncate() = %v, want %v", got, want)
	}

	text := []byte("Kronk! Pull the lever!")
	got, err := b.Write(text)
	if err != nil {
		t.Errorf("b.Write(%q) error = %v", text, err)
	}
	if want := 22; got != want {
		t.Errorf("b.Write(%q) = %d, want %d", text, got, want)
	}

	// ReadAndTruncate should return all current contents.
	if diff := cmp.Diff(b.ReadAndTruncate(), text); diff != "" {
		t.Errorf("b.ReadAndTruncate() diff (-got +want):\n%s", diff)
	}

	// Buffer should now be empty
	if got, want := b.ReadAndTruncate(), []byte(nil); !cmp.Equal(got, want) {
		t.Errorf("b.ReadAndTruncate() = %v, want %v", got, want)
	}
}

func TestBufferAfterBurst(t *testing.T) {
	t.Parallel()
	var buf Buffer
	flush := func(data string) []byte {
		t.Helper()
		if _, err := buf.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
		return buf.ReadAndTruncate()
	}
	flush("a much larger initial batch")
	first := flush("first")
	second := flush("second")
	if got := string(first); got != "first" {
		t.Errorf("first batch after next write = %q, want first", got)
	}
	if got := string(second); got != "second" {
		t.Errorf("second batch = %q, want second", got)
	}
}

func TestBufferClose(t *testing.T) {
	var b Buffer

	if err := b.Close(); err != nil {
		t.Errorf("initial b.Close() = %v", err)
	}

	gotN, gotErr := b.Write([]byte("This shouldn't work"))
	wantN, wantErr := 0, io.ErrClosedPipe
	if gotN != wantN || gotErr != wantErr {
		t.Errorf("after b.Close(): b.Write() = (%d, %v), want (%d, %v)", gotN, gotErr, wantN, wantErr)
	}

	if err := b.Close(); err != ErrAlreadyClosed {
		t.Errorf("double b.Close() = %v, want %v", err, ErrAlreadyClosed)
	}
}
