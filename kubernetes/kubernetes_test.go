//go:build !windows

package kubernetes

import (
	"context"
	"encoding/gob"
	"errors"
	"net/rpc"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/logger"
)

func TestOrderedClients(t *testing.T) {
	runner := newRunner(t, 3)
	socketPath := runner.conf.SocketPath

	clients := []*Client{{ID: 0}, {ID: 1}, {ID: 2}}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	for _, client := range clients {
		client.SocketPath = socketPath
		if err := connect(ctx, client); err != nil {
			t.Errorf("connect(ctx, client) error = %v", err)
		}
		t.Cleanup(client.Close)
	}

	for i := range clients {
		err := clients[i].StatusLoop(ctx, func(err error) {
			if err != nil {
				t.Errorf("clients[%d] interrupted after start: err = %v", i, err)
			}
		})
		if err != nil {
			t.Errorf("clients[%d].StatusLoop(ctx, onInterrupt) = %v", i, err)
		}
		if err := clients[i].Exit(0); err != nil {
			t.Errorf("clients[%d].Exit(0) = %v", i, err)
		}
	}

	select {
	case <-runner.Done():
		break
	default:
		t.Fatalf("runner should be done when all clients have exited")
	}

	if got, want := runner.WaitStatus().ExitStatus(), 0; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func TestLivenessCheck(t *testing.T) {
	runner := newRunner(t, 2)
	socketPath := runner.conf.SocketPath

	clients := []*Client{{ID: 0}, {ID: 1}}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	for _, client := range clients {
		client.SocketPath = socketPath
		if err := connect(ctx, client); err != nil {
			t.Errorf("connect(ctx, client) error = %v", err)
		}
		t.Cleanup(client.Close)
	}

	interrupted := make(chan struct{})

	// Only start the ping loop for client 0.
	// Client 1 should time out after 2 seconds.
	err := clients[0].StatusLoop(ctx, func(error) {
		// Don't care what the err is here - just that client0 is interrupted.
		select {
		case <-interrupted:
			// already closed
		default:
			close(interrupted)
		}
	})
	if err != nil {
		t.Errorf("clients[%d].StatusLoop(ctx, onInterrupt) = %v", 0, err)
	}

	select {
	case <-runner.Done():
		break
	case <-ctx.Done():
		t.Errorf("timed out waiting for clients[1] to be declared lost and job terminated")
	}

	<-interrupted
}

func TestDuplicateClients(t *testing.T) {
	runner := newRunner(t, 2)
	socketPath := runner.conf.SocketPath

	client0 := &Client{ID: 0, SocketPath: socketPath}
	client1 := &Client{ID: 0, SocketPath: socketPath}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}
	if err := connect(ctx, client1); err == nil {
		t.Errorf("connect(ctx, client1) error = %v, want some error (connecting a client with a duplicate ID)", err)
	}
}

func TestExcessClients(t *testing.T) {
	runner := newRunner(t, 1)
	socketPath := runner.conf.SocketPath

	client0 := &Client{ID: 0, SocketPath: socketPath}
	client1 := &Client{ID: 1, SocketPath: socketPath}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}
	if err := connect(ctx, client1); err == nil {
		t.Errorf("connect(ctx, client1) error = %v, want some error (connecting too many clients)", err)
	}
}

func TestWaitStatusNonZero(t *testing.T) {
	runner := newRunner(t, 2)

	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}
	client1 := &Client{ID: 1, SocketPath: runner.conf.SocketPath}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}
	if err := connect(ctx, client1); err != nil {
		t.Errorf("connect(ctx, client1) error = %v", err)
	}
	if err := client0.Exit(1); err != nil {
		t.Errorf("client0.Exit(1) error = %v", err)
	}
	if err := client1.Exit(0); err != nil {
		t.Errorf("client1.Exit(0) error = %v", err)
	}
	if got, want := runner.WaitStatus().ExitStatus(), 1; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func TestWaitStatusUnknown(t *testing.T) {
	runner := newRunner(t, 2)

	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}
	client1 := &Client{ID: 1, SocketPath: runner.conf.SocketPath}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	for _, client := range []*Client{client0, client1} {
		if err := connect(ctx, client); err != nil {
			t.Errorf("connect(ctx, client) error = %v", err)
		}
		t.Cleanup(client.Close)
	}

	if err := client0.Exit(0); err != nil {
		t.Errorf("client0.Exit(0) error = %v", err)
	}
	if err := runner.Terminate(); err != nil {
		t.Errorf("runner.Terminate() error = %v", err)
	}

	if got, want := runner.WaitStatus().ExitStatus(), unknownContainerExitStatus; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func TestWaitStatusUnknownState(t *testing.T) {
	runner := &Runner{clients: []*clientResult{{State: ClientState(99)}}}

	if got, want := runner.WaitStatus().ExitStatus(), unknownContainerExitStatus; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func TestInterruptBeforeStart(t *testing.T) {
	runner := newRunner(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}
	if err := runner.Interrupt(); err != nil {
		t.Errorf("runner.Interrupt() error = %v", err)
	}

	err := client0.StatusLoop(ctx, func(err error) {
		if err != nil {
			t.Errorf("client0 interrupted after start: err = %v", err)
		}
	})
	if !errors.Is(err, ErrInterruptBeforeStart) {
		t.Errorf("client0.StatusLoop(ctx, onInterrupt) = %v, want %v", err, ErrInterruptBeforeStart)
	}
}

func TestTerminateBeforeStart(t *testing.T) {
	runner := newRunner(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}
	if err := runner.Terminate(); err != nil {
		t.Errorf("runner.Terminate() error = %v", err)
	}

	err := client0.StatusLoop(ctx, func(err error) {
		if err != nil {
			t.Errorf("client0 interrupted after start: err = %v", err)
		}
	})
	if wantErr := rpc.ServerError(rpc.ErrShutdown.Error()); !errors.Is(err, wantErr) {
		t.Errorf("client0.StatusLoop(ctx, onInterrupt) = %[1]T(%[1]v), want %[2]T(%[2]v)", err, wantErr)
	}
}

func TestInterruptAfterStart(t *testing.T) {
	runner := newRunner(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}

	interrupted := make(chan struct{})
	err := client0.StatusLoop(ctx, func(err error) {
		if err != nil {
			t.Errorf("client0 interrupted after start: err = %v", err)
			return
		}
		close(interrupted)
	})
	if err != nil {
		t.Errorf("client0.StatusLoop(ctx, onInterrupt) = %v", err)
	}

	if err := runner.Interrupt(); err != nil {
		t.Errorf("runner.Interrupt() error = %v", err)
	}

	<-interrupted
}

func TestTerminateAfterStart(t *testing.T) {
	runner := newRunner(t, 1)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}

	if err := connect(ctx, client0); err != nil {
		t.Errorf("connect(ctx, client0) error = %v", err)
	}

	terminated := make(chan struct{})
	err := client0.StatusLoop(ctx, func(err error) {
		wantErr := rpc.ServerError(rpc.ErrShutdown.Error())
		if errors.Is(err, wantErr) {
			close(terminated)
			return
		}
		if err != nil {
			t.Errorf("client0 interrupted after start: err = %[1]T(%[1]v), want %[2]T(%[2]v)", err, wantErr)
		}
	})
	if err != nil {
		t.Errorf("client0.StatusLoop(ctx, onInterrupt) = %v", err)
	}

	if err := runner.Terminate(); err != nil {
		t.Errorf("runner.Terminate() error = %v", err)
	}

	<-terminated

	if got, want := runner.WaitStatus().ExitStatus(), unknownContainerExitStatus; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func newRunner(t *testing.T, clientCount int) *Runner {
	tempDir, err := os.MkdirTemp("", t.Name())
	if err != nil {
		t.Errorf("err error = %v", err)
	}
	socketPath := filepath.Join(tempDir, "bk.sock")
	t.Cleanup(func() {
		_ = os.RemoveAll(tempDir)
	})
	runner := NewRunner(logger.Discard, RunnerConfig{
		SocketPath:         socketPath,
		ClientCount:        clientCount,
		ClientStartTimeout: 10 * time.Minute,
		ClientLostTimeout:  2 * time.Second,
	})
	runnerCtx, cancelRunner := context.WithCancel(t.Context())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- runner.Run(runnerCtx)
	}()
	t.Cleanup(func() {
		cancelRunner()
		if err := <-runErrCh; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("runner.Run(runnerCtx) = %v", err)
		}
	})

	// wait for runner to listen
	timeout := time.After(10 * time.Second)
	check := time.Tick(time.Millisecond)
	var lastErr error
	for {
		select {
		case <-check:
			_, lastErr = os.Lstat(socketPath)
			if lastErr == nil {
				return runner
			}
		case <-timeout:
			t.Errorf("after 10 seconds, os.Lstat(%q) error = %v", socketPath, lastErr)
		}
	}
}

func init() {
	gob.Register(new(waitStatus))
}

// helper for ignoring the response from regular client.Connect
func connect(ctx context.Context, c *Client) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := c.Connect(ctx)
	return err
}

func TestStartTimeout(t *testing.T) {
	runner := NewRunner(logger.Discard, RunnerConfig{
		SocketPath:         filepath.Join(t.TempDir(), "bk.sock"),
		ClientCount:        1,
		ClientStartTimeout: 10 * time.Millisecond,
		ClientLostTimeout:  time.Second,
	})
	err := runner.Run(t.Context())
	timeout := new(StartTimeoutError)
	if !errors.As(err, &timeout) || timeout.Timeout != 10*time.Millisecond || err.Error() != "timed out waiting 10ms for all containers to connect" {
		t.Errorf("runner.Run() = %v, want a start timeout after 10ms", err)
	}

	select {
	case <-runner.Done():
	default:
		t.Errorf("runner.Done() is still open after runner.Run() returned")
	}
}

func TestDuplicateStartup(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "bk.sock")
	runner := NewRunner(logger.Discard, RunnerConfig{
		SocketPath:         socketPath,
		ClientCount:        2,
		ClientStartTimeout: 2 * time.Second,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- runner.Run(ctx) }()
	waitForSocket(t, socketPath)

	client0 := &Client{ID: 0, SocketPath: socketPath}
	dupe0 := &Client{ID: 0, SocketPath: socketPath}
	t.Cleanup(client0.Close)
	t.Cleanup(dupe0.Close)

	if err := connect(ctx, client0); err != nil {
		t.Fatalf("connect(ctx, client0) error = %v", err)
	}
	if err := connect(ctx, dupe0); err == nil {
		t.Errorf("connect(ctx, dupe0) error = nil, want an error (connecting a client with a duplicate ID)")
	}

	// Client 1 never connects, so startup must time out rather than be
	// satisfied by the duplicate registration of client 0.
	err := <-runErrCh
	if timeout := new(StartTimeoutError); !errors.As(err, &timeout) {
		t.Errorf("runner.Run(ctx) = %v, want a StartTimeoutError", err)
	}
}

func TestDuplicateNoTimeout(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "bk.sock")
	runner := NewRunner(logger.Discard, RunnerConfig{
		SocketPath:  socketPath,
		ClientCount: 1,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- runner.Run(ctx) }()
	waitForSocket(t, socketPath)
	t.Cleanup(func() {
		cancel()
		if err := <-runErrCh; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("runner.Run(ctx) = %v", err)
		}
	})

	client0 := &Client{ID: 0, SocketPath: socketPath}
	dupe0 := &Client{ID: 0, SocketPath: socketPath}
	t.Cleanup(client0.Close)
	t.Cleanup(dupe0.Close)

	if err := connect(ctx, client0); err != nil {
		t.Fatalf("connect(ctx, client0) error = %v", err)
	}

	dupeErrCh := make(chan error, 1)
	go func() { dupeErrCh <- connect(ctx, dupe0) }()
	select {
	case err := <-dupeErrCh:
		if err == nil {
			t.Errorf("connect(ctx, dupe0) error = nil, want an error (connecting a client with a duplicate ID)")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("connect(ctx, dupe0) did not return within 5s; Register is blocked")
	}
}

func waitForSocket(t *testing.T, socketPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(socketPath); err == nil {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("after 5 seconds, os.Lstat(%q) error = %v", socketPath, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestInterruptWhileWaitingIsNotLost(t *testing.T) {
	runner := newRunner(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	clients := []*Client{{ID: 0}, {ID: 1}}
	for _, client := range clients {
		client.SocketPath = runner.conf.SocketPath
		if err := connect(ctx, client); err != nil {
			t.Fatalf("connect(ctx, client) error = %v", err)
		}
		t.Cleanup(client.Close)
	}

	// Client 0 starts and keeps polling, as a running container does.
	interrupted := make(chan struct{})
	err := clients[0].StatusLoop(ctx, func(err error) {
		if err != nil {
			t.Errorf("clients[0] interrupted after start: err = %v", err)
			return
		}
		close(interrupted)
	})
	if err != nil {
		t.Fatalf("clients[0].StatusLoop(ctx, onInterrupt) = %v", err)
	}

	if err := runner.Interrupt(); err != nil {
		t.Fatalf("runner.Interrupt() error = %v", err)
	}
	<-interrupted

	// Client 1 is still waiting for its turn. It polls once, is told to
	// stop, and then never talks to the runner again (kubernetes-bootstrap
	// returns on ErrInterruptBeforeStart).
	var state RunState
	if err := clients[1].client.Call("Runner.Status", clients[1].ID, &state); err != nil {
		t.Fatalf("clients[1] Runner.Status error = %v", err)
	}
	if got, want := state, RunStateInterrupt; got != want {
		t.Fatalf("clients[1] Runner.Status = %v, want %v", got, want)
	}

	// Wait longer than ClientLostTimeout (2s).
	select {
	case <-runner.Done():
		t.Fatalf("runner done while clients[0] is still running; clients[1] lost = %t", runner.AnyClientIn(StateLost))
	case <-time.After(runner.conf.ClientLostTimeout + time.Second):
	}
	if runner.AnyClientIn(StateLost) {
		t.Errorf("runner.AnyClientIn(StateLost) = true, want false")
	}

	if err := clients[0].Exit(0); err != nil {
		t.Fatalf("clients[0].Exit(0) error = %v", err)
	}
	select {
	case <-runner.Done():
	case <-ctx.Done():
		t.Fatalf("runner not done after clients[0] exited")
	}
	if runner.AnyClientIn(StateLost) {
		t.Errorf("runner.AnyClientIn(StateLost) = true, want false")
	}
	if got, want := runner.WaitStatus().ExitStatus(), -1; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}

func TestInterruptAfterStartSilentIsLost(t *testing.T) {
	runner := newRunner(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	client0 := &Client{ID: 0, SocketPath: runner.conf.SocketPath}
	if err := connect(ctx, client0); err != nil {
		t.Fatalf("connect(ctx, client0) error = %v", err)
	}
	t.Cleanup(client0.Close)

	// Client 0 is told to start, is interrupted, and then goes silent.
	var state RunState
	if err := client0.client.Call("Runner.Status", client0.ID, &state); err != nil {
		t.Fatalf("client0 Runner.Status error = %v", err)
	}
	if got, want := state, RunStateStart; got != want {
		t.Fatalf("client0 Runner.Status = %v, want %v", got, want)
	}
	if err := runner.Interrupt(); err != nil {
		t.Fatalf("runner.Interrupt() error = %v", err)
	}
	if err := client0.client.Call("Runner.Status", client0.ID, &state); err != nil {
		t.Fatalf("client0 Runner.Status error = %v", err)
	}
	if got, want := state, RunStateInterrupt; got != want {
		t.Fatalf("client0 Runner.Status = %v, want %v", got, want)
	}

	select {
	case <-runner.Done():
	case <-ctx.Done():
		t.Fatalf("timed out waiting for client0 to be declared lost")
	}
	if !runner.AnyClientIn(StateLost) {
		t.Errorf("runner.AnyClientIn(StateLost) = false, want true")
	}
}

func TestInterruptWhileWaitingAfterOthersExited(t *testing.T) {
	runner := newRunner(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	clients := []*Client{{ID: 0}, {ID: 1}}
	for _, client := range clients {
		client.SocketPath = runner.conf.SocketPath
		if err := connect(ctx, client); err != nil {
			t.Fatalf("connect(ctx, client) error = %v", err)
		}
		t.Cleanup(client.Close)
	}

	var state RunState
	if err := clients[0].client.Call("Runner.Status", clients[0].ID, &state); err != nil {
		t.Fatalf("clients[0] Runner.Status error = %v", err)
	}
	if got, want := state, RunStateStart; got != want {
		t.Fatalf("clients[0] Runner.Status = %v, want %v", got, want)
	}
	if err := runner.Interrupt(); err != nil {
		t.Fatalf("runner.Interrupt() error = %v", err)
	}

	// Client 0 exits while client 1 is still connected, so this alone must
	// not finish the runner.
	if err := clients[0].Exit(0); err != nil {
		t.Fatalf("clients[0].Exit(0) error = %v", err)
	}
	select {
	case <-runner.Done():
		t.Fatalf("runner done before clients[1] was interrupted")
	default:
	}

	// Client 1 then polls once, is told to stop, and goes silent.
	if err := clients[1].client.Call("Runner.Status", clients[1].ID, &state); err != nil {
		t.Fatalf("clients[1] Runner.Status error = %v", err)
	}
	if got, want := state, RunStateInterrupt; got != want {
		t.Fatalf("clients[1] Runner.Status = %v, want %v", got, want)
	}

	// The runner must finish now, well before ClientLostTimeout (2s).
	select {
	case <-runner.Done():
	case <-time.After(runner.conf.ClientLostTimeout / 2):
		t.Fatalf("runner not done after every client exited or was interrupted before starting")
	}
	if runner.AnyClientIn(StateLost) {
		t.Errorf("runner.AnyClientIn(StateLost) = true, want false")
	}
	if got, want := runner.WaitStatus().ExitStatus(), -1; got != want {
		t.Errorf("runner.WaitStatus().ExitStatus() = %d, want %d", got, want)
	}
}
