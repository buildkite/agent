package job

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/shell"
)

func TestGracePeriodIsSharedAfterCancel(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		e := New(ExecutorConfig{SignalGracePeriod: 10 * time.Second})
		e.shell = shell.NewTestShell(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := time.Now()
		if err := e.Cancel(); err != nil {
			t.Fatalf("e.Cancel() = %v", err)
		}
		cancel()

		// The command takes 7 seconds to stop. A hook that runs after that only
		// has what is left of the grace period.
		time.Sleep(7 * time.Second)
		graceCtx, graceCancel := WithGracePeriod(ctx, e.remainingGracePeriod)
		defer graceCancel()

		<-graceCtx.Done()
		if got, want := time.Since(start), 10*time.Second; got != want {
			t.Errorf("grace period ended %v after the cancel, want %v", got, want)
		}
		if got := context.Cause(graceCtx); !errors.Is(got, process.ErrGracePeriodExpired) {
			t.Errorf("context.Cause(graceCtx) = %v, want %v", got, process.ErrGracePeriodExpired)
		}
	})
}
