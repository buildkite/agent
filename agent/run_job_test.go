package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/metrics"
	"github.com/google/go-cmp/cmp"
)

func TestRunJob_ExecutionErrorSignalReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cancelled     bool
		agentStopping bool
		want          string
	}{
		{name: "not_cancelled", want: SignalReasonProcessRunError},
		{name: "cancelled", cancelled: true, want: SignalReasonCancel},
		{name: "agent_stopping", cancelled: true, agentStopping: true, want: SignalReasonAgentStop},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &JobRunner{conf: JobRunnerConfig{Executor: ExecutorDocker}, process: failingExecution{}, jobLogs: io.Discard}
			r.cancelled.Store(tc.cancelled)
			r.agentStopping.Store(tc.agentStopping)

			exit := r.runJob(t.Context())
			if exit.Status != -1 {
				t.Errorf("exit.Status = %d, want -1", exit.Status)
			}
			if exit.SignalReason != tc.want {
				t.Errorf("exit.SignalReason = %q, want %q", exit.SignalReason, tc.want)
			}
		})
	}
}

// failingExecution is a JobExecution whose Run fails, as an executor's does
// when the job is cancelled before its container starts.
type failingExecution struct{}

func (failingExecution) Started() <-chan struct{}       { return nil }
func (failingExecution) Done() <-chan struct{}          { return nil }
func (failingExecution) Run(context.Context) error      { return errors.New("cancelled before start") }
func (failingExecution) Interrupt() error               { return nil }
func (failingExecution) Terminate() error               { return nil }
func (failingExecution) WaitStatus() process.WaitStatus { return nil }
func (failingExecution) Cleanup(context.Context) error  { return nil }

func newLogTestRunner(t *testing.T, transport jobTransport, finish chan struct{}) (*JobRunner, *logExecution) {
	t.Helper()
	client := api.NewClient(logger.Discard, api.Config{
		HTTPClient: &http.Client{Transport: transport},
	})
	m := metrics.NewCollector(logger.Discard, metrics.CollectorConfig{})
	r, err := NewJobRunner(t.Context(), logger.Discard, client, JobRunnerConfig{
		AgentConfiguration: AgentConfiguration{BootstrapScript: "true"},
		JobStatusInterval:  time.Minute,
		MetricsScope:       m.Scope(metrics.Tags{}),
		JobContextDir:      t.TempDir(),
		Job:                &api.Job{ID: "flush", ChunksMaxSizeBytes: 2, Env: map[string]string{}},
	})
	if err != nil {
		t.Fatal(err)
	}

	e := &logExecution{
		output:  r.output,
		started: make(chan struct{}),
		done:    make(chan struct{}),
		finish:  finish,
	}

	r.process = e
	r.logStreamer.conf.Concurrency = 1
	return r, e
}

func TestJobRunnerFlushesInFlightLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		uploading := make(chan struct{})
		r, execution := newLogTestRunner(t, jobTransport{}, uploading)

		// Block the only worker on the first chunk, leaving the second
		// queued and the third waiting for space when the job exits.
		r.logStreamer.queue = make(chan *api.Chunk, 1)
		var got []*api.Chunk
		r.logStreamer.callback = func(_ context.Context, ch *api.Chunk) error {
			if len(got) == 0 {
				close(uploading)
				// Let Run reach cleanup before making space in the queue.
				synctest.Wait()
			}
			got = append(got, ch)
			return nil
		}
		if err := r.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if !execution.succeeded {
			t.Fatal("log-producing process did not run successfully")
		}
		want := []*api.Chunk{
			{Sequence: 1, Offset: 0, Size: 2, Data: []byte("ab")},
			{Sequence: 2, Offset: 2, Size: 2, Data: []byte("cd")},
			{Sequence: 3, Offset: 4, Size: 2, Data: []byte("ef")},
			{Sequence: 4, Offset: 6, Size: 1, Data: []byte("!")},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("log chunks (-want +got):\n%s", diff)
		}
	})
}

func TestJobRunnerFlushesLogsWhileStatusRequestStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checking := make(chan struct{})
		var got strings.Builder
		r, execution := newLogTestRunner(t, jobTransport{onStatus: func(ctx context.Context) {
			close(checking)
			<-ctx.Done()
			// Keep the cancelled request open until all other goroutines block.
			synctest.Wait()
			if got.String() != "abcdef!" {
				t.Errorf("log before status request returned = %q, want abcdef!", got.String())
			}
		}}, checking)
		r.logStreamer.callback = func(_ context.Context, ch *api.Chunk) error {
			_, err := got.Write(ch.Data)
			return err
		}
		if err := r.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if !execution.succeeded {
			t.Fatal("log-producing process did not run successfully")
		}
	})
}

type logExecution struct {
	succeeded bool
	failingExecution
	output                io.Writer
	started, done, finish chan struct{}
}

func (e *logExecution) Started() <-chan struct{}       { return e.started }
func (e *logExecution) Done() <-chan struct{}          { return e.done }
func (e *logExecution) WaitStatus() process.WaitStatus { return new(syscall.WaitStatus) }
func (e *logExecution) Run(context.Context) (err error) {
	defer func() { e.succeeded = err == nil }()
	defer close(e.done)
	if _, err := io.WriteString(e.output, "abcdef"); err != nil {
		return err
	}
	close(e.started)
	<-e.finish
	_, err = io.WriteString(e.output, "!")
	return err
}

// jobTransport acknowledges job status requests without network I/O inside synctest.
type jobTransport struct{ onStatus func(context.Context) }

func (tr jobTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if req.Method == http.MethodGet && tr.onStatus != nil {
		tr.onStatus(req.Context())
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
}
