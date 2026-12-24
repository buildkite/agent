package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/shellwords"
)

func TestCompletionTimingsRequireJobToken(t *testing.T) {
	t.Parallel()
	r := controlPlaneTestRunner(t, map[string]string{}, AgentConfiguration{})
	r.conf.Job.JobTimings = &api.JobTimingInstructions{CompletionTimings: true}
	if _, err := r.createEnvironment(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.completion != nil {
		t.Error("agent token enabled completion timings without a job token")
	}
}

func TestCompletionTimings(t *testing.T) {
	t.Parallel()
	start := time.Now()
	c := completionTimings{
		startedAt: start, logFlushOffset: 1500 * time.Nanosecond,
		upload: new(time.Duration(0)), uploadOffset: 2 * time.Microsecond,
		wait: new(time.Duration(0)), waitOffset: 3 * time.Microsecond,
	}
	_, offsets := c.report(start.Add(time.Millisecond))
	if offsets == nil || offsets.LogFlush != 1 || offsets.TimingUpload == nil || *offsets.TimingUpload != 2 || offsets.TimingWait == nil || *offsets.TimingWait != 3 {
		t.Fatalf("unexpected start offsets: %+v", offsets)
	}
	for _, invalid := range []time.Duration{-1, time.Hour + 1} {
		c := completionTimings{startedAt: start, logFlush: invalid}
		if got, offsets := c.report(start); got != nil || offsets != nil {
			t.Error("reported invalid log flush")
		}
		c.logFlush = 0
		if got, offsets := c.report(start.Add(invalid)); got != nil || offsets != nil {
			t.Error("reported invalid duration")
		}
		c.upload = &invalid
		wait := time.Duration(0)
		c.wait = &wait
		got, offsets := c.report(start.Add(time.Hour))
		if offsets == nil || offsets.TimingUpload != nil || offsets.TimingWait == nil || *offsets.TimingWait != 0 {
			t.Errorf("unexpected boundary offsets: %+v", offsets)
		}
		if got == nil || got.DurationUS != 3600000000 || got.TimingUploadUS != nil || got.TimingWaitUS == nil || *got.TimingWaitUS != 0 {
			t.Errorf("unexpected boundary measurements: %+v", got)
		}
	}
}

func TestJobTimingCancellationAfterProcessExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := process.New(logger.Discard, process.Config{Path: os.Args[0], Args: []string{"-test.run=^$"}})
	r := &JobRunner{process: execExecution{p}, cancelTimings: cancel}
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	// The PTY can still be draining when the process exit is available.
	if err := r.Cancel(CancelReasonJobState); err != nil {
		t.Fatal(err)
	}

	if ctx.Err() == nil || r.cancelled.Load() {
		t.Error("cancellation after exit should stop only the timing upload")
	}
}

func TestJobTimingFileRequiresPrivateJobClient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, token string
		debugHTTP   bool
	}{
		{name: "missing job token"},
		{name: "HTTP debugging", token: "bkaj_job-token", debugHTTP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &JobRunner{apiClient: api.NewClient(logger.Discard, api.Config{DebugHTTP: tc.debugHTTP})}
			r.conf.Job = &api.Job{Token: tc.token}
			r.conf.JobContextDir = t.TempDir()
			r.conf.AgentConfiguration.BootstrapScript = shellwords.Quote(self.Path(t.Context())) + " bootstrap"
			defer r.removeTimingFile()

			r.prepareTimingFile(t.Context(), map[string]string{}, &api.JobTimingInstructions{MaxOperations: 1, MaxSizeBytes: 1024})

			if r.timingFile != nil {
				t.Error("expected bootstrap to retain direct reporting")
			}
		})
	}
}

func TestJobTimingFilePhases(t *testing.T) {
	const body = `{"operations":[{"name":"default command hook","phases":[{"name":"tests"}]},{"name":"post-command"}]}`
	limits := api.JobTimingInstructions{MaxOperations: 3, MaxSizeBytes: 65536}
	if readTimingReport(strings.NewReader(body), limits) != nil {
		t.Error("accepted unrequested phases")
	}
	limits.AttributeKeys = []string{"command.phase"}
	got := readTimingReport(strings.NewReader(body), limits)
	if got == nil || len(got.Operations[0].Phases) != 1 || got.Operations[0].Phases[0].Name != "tests" {
		t.Fatalf("lost phase at limit: %+v", got)
	}
	limits.MaxOperations = 2
	if readTimingReport(strings.NewReader(body), limits) != nil {
		t.Error("ignored phase in operation count")
	}
}

func TestJobTimingFileLimits(t *testing.T) {
	t.Parallel()
	const report = `{"started_at":"2026-12-06T12:00:00Z","duration_us":100,"dropped_operations":0,"operations":[{"name":"command","parent":null,"offset_us":10,"duration_us":80,"outcome":"success"}]}`
	const compact = `{"started_at":"2026-12-06T12:00:00Z","duration_us":100,"operations":[{"name":"command","offset_us":10,"duration_us":80,"outcome":"success"}]}`
	for _, tc := range []struct {
		name, data        string
		operations, bytes int
		wantReport        bool
	}{
		{"exact limits including newline", report + "\n", 1, len(report) + 1, true},
		{"input too large", report + "\n ", 1, len(report) + 1, false},
		{"encoded body too large", compact, 1, len(report), false},
		{"server operation limit", `{"operations":[{},{}]}`, 1, 65536, false},
		{"agent operation limit", `{"operations":[` + strings.Repeat(`{},`, 128) + `{}]}`, 200, 65536, false},
		{"agent byte limit", strings.Replace(compact, "command", strings.Repeat("a", 65400), 1), 1, 100000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := api.JobTimingInstructions{MaxOperations: tc.operations, MaxSizeBytes: tc.bytes}

			got := readTimingReport(strings.NewReader(tc.data), limits)

			if (got != nil) != tc.wantReport {
				t.Errorf("got report = %t, want %t", got != nil, tc.wantReport)
			}
		})
	}
}

func TestJobTimingFileCleanup(t *testing.T) {
	t.Parallel()
	file, err := os.CreateTemp(t.TempDir(), "report")
	if err != nil {
		t.Fatal(err)
	}
	log := logger.NewBuffer()
	r := &JobRunner{agentLogger: log, timingFile: file}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory fails removal even when the test runs as root.
	if err := os.MkdirAll(filepath.Join(file.Name(), "child"), 0o700); err != nil {
		t.Fatal(err)
	}

	r.removeTimingFile()

	if len(log.Messages) != 2 || !strings.Contains(log.Messages[0], "Error closing job timing file") || !strings.Contains(log.Messages[1], "Error cleaning up job timing file") {
		t.Errorf("expected close and removal warnings, got %v", log.Messages)
	}
}
