package job

import (
	"testing"
)

func TestExecutorCancelBeforeShellInitialized(t *testing.T) {
	t.Parallel()

	e := &Executor{
		cancelCh: make(chan struct{}),
	}

	if err := e.Cancel(); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	if err := e.Cancel(); err == nil {
		t.Fatal("second Cancel() error = nil, want already cancelled error")
	}
}
