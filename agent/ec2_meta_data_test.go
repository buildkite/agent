package agent

import (
	"errors"
	"strings"
	"testing"
)

type trackingReadCloser struct {
	reader *strings.Reader
	err    error
	closed bool
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	if t.err != nil {
		return 0, t.err
	}
	return t.reader.Read(p)
}

func (t *trackingReadCloser) Close() error {
	t.closed = true
	return nil
}

func TestReadAndClose(t *testing.T) {
	t.Parallel()

	t.Run("closes on success", func(t *testing.T) {
		t.Parallel()
		rc := &trackingReadCloser{reader: strings.NewReader("spot")}
		got, err := readAndClose(rc)
		if err != nil {
			t.Fatalf("readAndClose() error = %v", err)
		}
		if string(got) != "spot" {
			t.Errorf("readAndClose() = %q, want %q", got, "spot")
		}
		if !rc.closed {
			t.Error("expected ReadCloser to be closed")
		}
	})

	t.Run("closes on read error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("boom")
		rc := &trackingReadCloser{err: wantErr}
		if _, err := readAndClose(rc); !errors.Is(err, wantErr) {
			t.Fatalf("readAndClose() error = %v, want %v", err, wantErr)
		}
		if !rc.closed {
			t.Error("expected ReadCloser to be closed on read error")
		}
	})
}
