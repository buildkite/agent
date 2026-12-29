package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/shellwords"
)

func TestJobTimingReplacedBootstrap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX bootstrap script")
	}
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent")
	ctx := self.OverridePath(t.Context(), exe)
	if err := os.Symlink(os.Args[0], exe); err != nil {
		t.Fatal(err)
	}
	endpoint := createTestAgentEndpoint()
	server := endpoint.server()
	defer server.Close()
	job := &api.Job{
		ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
		JobTimings: &api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536},
	}
	jr := newTestJobRunner(t, ctx, testRunJobConfig{
		job: job, server: server,
		agentCfg: agent.AgentConfiguration{BootstrapScript: shellwords.Quote(exe) + " bootstrap", JobContextDir: dir},
	})
	// Replace the executable after preparing the handoff. Older bootstraps ignore the extra JSON field.
	script := `#!/bin/sh
[ "$*" = bootstrap ] || exit 97
case "$BUILDKITE_JOB_TIMINGS" in *report_path*) ;; *) exit 96;; esac
if (echo inherited >&3) 2>/dev/null; then exit 98; fi
`
	if err := os.WriteFile(exe+".new", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(exe+".new", exe); err != nil {
		t.Fatal(err)
	}
	if err := jr.Run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := endpoint.finishesFor(t, defaultJobID); len(got) != 1 || got[0].ExitStatus != "0" {
		t.Fatalf("replacement bootstrap failed: %+v", got)
	}
	checkCompletionTimings(t, endpoint, false, false, false, false)
	if len(endpoint.calls["/jobs/"+defaultJobID+"/timings"]) != 0 {
		t.Error("an empty file should not trigger an upload")
	}
}

func TestJobTimingCancelledBeforeBootstrap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file handoff requires a Unix bootstrap")
	}
	t.Parallel()
	endpoint := createTestAgentEndpoint()
	runner := make(chan *agent.JobRunner, 1)
	server := endpoint.server(route{
		Method: "PUT", Path: "/jobs/{id}/start",
		HandlerFunc: func(w http.ResponseWriter, _ *http.Request) {
			if err := (<-runner).Cancel(agent.CancelReasonAgentStopping); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusOK)
		},
	})
	defer server.Close()
	ctx := t.Context()
	jr := newTestJobRunner(t, ctx, testRunJobConfig{
		job: &api.Job{
			ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 1024,
			JobTimings: &api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536, CompletionTimings: true},
		},
		server:   server,
		agentCfg: agent.AgentConfiguration{BootstrapScript: shellwords.Quote(self.Path(ctx)) + " bootstrap", JobContextDir: t.TempDir()},
	})
	runner <- jr

	if err := jr.Run(ctx, nil); err != nil {
		t.Fatal(err)
	}

	if got := endpoint.finishesFor(t, defaultJobID); len(got) != 1 || got[0].SignalReason != agent.SignalReasonAgentStop || got[0].ExitStatus != "-1" {
		t.Fatalf("expected cancellation before bootstrap, got %+v", got)
	}
	checkCompletionTimings(t, endpoint, false, false, false, false)
}

func checkCompletionTimings(t *testing.T, endpoint *testAgentEndpoint, enabled, wait, upload, overlap bool) {
	t.Helper()
	endpoint.mtx.Lock()
	defer endpoint.mtx.Unlock()
	var finish map[string]json.RawMessage
	if err := json.Unmarshal(endpoint.calls["/jobs/"+defaultJobID+"/finish"][0], &finish); err != nil {
		t.Fatal(err)
	}
	raw, ok := finish["completion_timings"]
	if ok != enabled {
		t.Fatalf("completion_timings = %s, want present: %t", raw, enabled)
	}
	rawOffsets, ok := finish["completion_offsets_us"]
	if ok != enabled {
		t.Fatalf("completion_offsets_us = %s, want present: %t", rawOffsets, enabled)
	}
	if !enabled {
		return
	}
	var offsets map[string]json.RawMessage
	if err := json.Unmarshal(rawOffsets, &offsets); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var start time.Time
	if err := json.Unmarshal(fields["started_at"], &start); err != nil || start.IsZero() || start.Location() != time.UTC {
		t.Errorf("invalid started_at: %s", fields["started_at"])
	}
	delete(fields, "started_at")
	duration, _ := strconv.ParseInt(string(fields["duration_us"]), 10, 64)
	type interval struct{ start, end int64 }
	intervals := make(map[string]interval)
	for key, want := range map[string]bool{"duration_us": true, "log_flush_us": true, "timing_wait_us": wait, "timing_upload_us": upload} {
		value, present := fields[key]
		us, err := strconv.ParseInt(string(value), 10, 64)
		if present != want || (present && (err != nil || us < 0 || us > time.Hour.Microseconds())) {
			t.Errorf("%s = %s, want present: %t", key, value, want)
		}
		if overlap && (key == "duration_us" || key == "timing_upload_us") && us < 250000 {
			t.Errorf("%s = %d, missing delayed response", key, us)
		}
		if key != "duration_us" {
			name := strings.TrimSuffix(key, "_us")
			rawOffset, ok := offsets[name]
			offset, err := strconv.ParseInt(string(rawOffset), 10, 64)
			if ok != present || (ok && (err != nil || offset < 0 || offset > duration-us)) {
				t.Errorf("%s offset = %s, duration = %s, total = %d", name, rawOffset, value, duration)
			}
			if ok {
				intervals[name] = interval{start: offset, end: offset + us}
			}
			delete(offsets, name)
		}
		delete(fields, key)
	}
	flush := intervals["log_flush"]
	if wait && intervals["timing_wait"].start < flush.end {
		t.Errorf("timing wait starts at %d µs before log flush ends at %d µs", intervals["timing_wait"].start, flush.end)
	}
	if overlap {
		report := intervals["timing_upload"]
		if max(flush.start, report.start) >= min(flush.end, report.end) {
			t.Errorf("log flush %+v and timing upload %+v do not overlap", flush, report)
		}
	}
	if len(offsets) != 0 {
		t.Errorf("unexpected completion offsets: %v", offsets)
	}
	if len(fields) != 0 {
		t.Errorf("unexpected completion fields: %v", fields)
	}
}

func TestJobTimingCommandPhases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	phase := shellwords.Quote(exe) + " phase tests -- "
	for _, tc := range []struct {
		name            string
		advertised, osc bool
	}{
		{"with bookmarks", true, true},
		{"without bookmarks", true, false},
		{"without phase support", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The default macOS test directory exceeds the Unix socket path limit.
			dir, err := os.MkdirTemp("/tmp", "bk-phase")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})
			path := filepath.Join(dir, "report")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			keys := []string{"buildkite.program_status"}
			if tc.advertised {
				keys = append(keys, "command.phase")
			}
			instructions, err := json.Marshal(map[string]any{
				"attribute_keys": keys, "max_operations": 128, "max_size_bytes": 65536, "report_path": path,
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, "bootstrap", "--build-path", dir, "--job", "demo", "--phases", "command",
				"--repository", ".", "--commit", "HEAD", "--branch", "main", "--pipeline-provider", "custom", "--agent", "a",
				"--organization", "o", "--pipeline", "p", "--command", phase+"true\n"+phase+"sh -c 'exit 23'")
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BUILDKITE_BUILD_CHECKOUT_PATH=" + dir,
				"BUILDKITE_JOB_TIMINGS=" + string(instructions), "BUILDKITE_PROGRAM_STATUS_ENABLED=true", "BUILDKITE_PROGRAM_STATUS=" + strconv.FormatBool(tc.osc),
			}
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState.ExitCode() != 23 {
				t.Fatalf("expected child exit 23, got %v: %s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var report api.JobTimingReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatalf("reading timing report: %v; output: %s", err, out)
			}
			i := slices.IndexFunc(report.Operations, func(op api.JobTimingOperation) bool { return op.Name == "default command hook" })
			if i < 0 {
				t.Fatal("missing command hook")
			}
			phases := report.Operations[i].Phases
			if !tc.advertised {
				if len(phases) != 0 {
					t.Errorf("reported unrequested phases: %+v", phases)
				}
				return
			}
			if len(phases) != 2 || phases[0].Outcome != "success" || phases[1].Outcome != "failure" {
				t.Fatalf("unexpected phases: %+v; output: %s", phases, out)
			}
			for _, p := range phases {
				if p.Name != "tests" || p.DurationUS <= 0 || (p.BookmarkID != "") != tc.osc {
					t.Errorf("unexpected phase: %+v", p)
				}
				if tc.osc && strings.Count(string(out), "state=working:id="+p.BookmarkID+":") != 1 {
					t.Errorf("expected a unique start marker for %q in %q", p.BookmarkID, out)
				}
			}
		})
	}
}

func TestJobTimingReportingPreservesJobResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell hooks")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		status, exit              int
		instructions, agentOptOut bool
		jobOptOut                 string
		wantIgnored               bool
		wantReport                bool
		pluginIndices             []int
		stalled, cancelled, debug bool
		overlap, cancelUpload     bool
		invalidLimits             bool
		missingFile               bool
	}{
		{name: "missing file falls back to direct reporting", instructions: true, missingFile: true, status: 202, wantReport: true},
		{name: "invalid limits", invalidLimits: true},
		{name: "success includes pre-exit", status: 202, instructions: true, wantReport: true},
		{name: "flush logs while reporting", status: 202, instructions: true, wantReport: true, overlap: true},
		{name: "cancel in-flight upload", instructions: true, wantReport: true, overlap: true, cancelUpload: true},
		{name: "failure preserves exit status", status: 202, exit: 23, instructions: true, wantReport: true},
		{name: "refused report preserves success", status: 429, instructions: true, wantReport: true},
		{name: "refused report in debug mode", status: 429, instructions: true, wantReport: true, debug: true},
		{name: "unavailable API preserves failure", status: 503, exit: 23, instructions: true, wantReport: true},
		{name: "missing instructions"},
		{name: "job opt-out", instructions: true, jobOptOut: "true"},
		{name: "agent opt-out", instructions: true, agentOptOut: true},
		{name: "both opt out", instructions: true, agentOptOut: true, jobOptOut: "on"},
		{name: "agent overrides job", instructions: true, agentOptOut: true, jobOptOut: "false", wantIgnored: true},
		{name: "job allows reporting", instructions: true, jobOptOut: "off", status: 202, wantReport: true},
		{name: "invalid job opt-out", instructions: true, jobOptOut: "invalid", wantIgnored: true, status: 202, wantReport: true},
		{name: "filtered plugin positions", status: 202, instructions: true, wantReport: true, pluginIndices: []int{1, 2}},
		{name: "report deadline preserves success", status: 202, instructions: true, wantReport: true, stalled: true},
		{name: "cancelled job skips reporting", instructions: true, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Avoid competing for the upload deadline with other bootstrap processes.
			if !tc.overlap {
				t.Parallel()
			}
			endpoint := createTestAgentEndpoint()
			reporting := make(chan struct{})
			hooks := t.TempDir()
			finalChunk := make(chan struct{})
			finished := make(chan struct{})
			cancelRequested := make(chan struct{})
			contextDir := t.TempDir()
			filePattern := filepath.Join(contextDir, "job-timings-*")
			server := endpoint.server(route{
				Method: "GET", Path: "/jobs/{id}",
				HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-cancelRequested:
						_, _ = fmt.Fprint(w, `{"state":"canceling"}`)
					default:
						endpoint.getJobsHandler()(w, r)
					}
				},
			}, route{
				Method: "POST", Path: "/jobs/{id}/timings",
				HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
					if tc.overlap {
						close(reporting)
						select {
						case <-finalChunk:
						case <-r.Context().Done():
							t.Error("timing upload blocked the final log chunk")
							return
						}
						if tc.cancelUpload {
							close(cancelRequested)
							select {
							case <-r.Context().Done():
							case <-time.After(time.Second):
								t.Error("Cancel did not stop the upload")
							}
							return
						}
						select {
						case <-finished:
							t.Error("job finished before the timing response")
						case <-time.After(250 * time.Millisecond):
						}
					}
					if tc.stalled {
						started := time.Now()
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
						}
						if elapsed := time.Since(started); elapsed > 4*time.Second {
							t.Errorf("timing request exceeded its two-second deadline: %v", elapsed)
						}
						return
					}
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(tc.status)
					if tc.status != http.StatusAccepted {
						_, _ = fmt.Fprint(w, "private upstream response")
					}
				},
			}, route{
				Method: "POST", Path: "/jobs/{id}/chunks",
				HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
					endpoint.chunksHandler()(w, r)
					if !tc.overlap {
						return
					}
					seq, _ := strconv.Atoi(r.URL.Query().Get("sequence"))
					endpoint.mtx.Lock()
					chunk := endpoint.logChunks[seq]
					endpoint.mtx.Unlock()
					if !strings.Contains(chunk, "pre-exit-ran") {
						return
					}
					select {
					case <-reporting:
						close(finalChunk)
					case <-time.After(5 * time.Second):
						t.Error("log flush blocked timing upload")
					}
				},
			}, route{
				Method: "PUT", Path: "/jobs/{id}/finish",
				HandlerFunc: func(w http.ResponseWriter, _ *http.Request) {
					close(finished)
					if files, err := filepath.Glob(filePattern); err != nil || len(files) != 0 {
						t.Errorf("timing files remaining at finish: %v, %v", files, err)
					}
					w.WriteHeader(http.StatusOK)
				},
			})
			defer server.Close()
			checkout := t.TempDir()
			for _, plugin := range []string{"plugin-a", "plugin-b"} {
				dir := filepath.Join(checkout, plugin, "hooks")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, hook := range []string{"pre-command", "pre-exit"} {
					if err := os.WriteFile(filepath.Join(dir, hook), []byte("#!/bin/sh\necho plugin-hook-ran\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			preExitHook := "#!/bin/sh\necho pre-exit-ran\n"
			if tc.cancelled {
				preExitHook += "export BUILDKITE_JOB_CANCELLED=true\n"
			}
			if err := os.WriteFile(filepath.Join(hooks, "pre-exit"), []byte(preExitHook), 0o755); err != nil {
				t.Fatal(err)
			}
			command := "test -z \"${TRACEPARENT:-}\" || exit 97; exit 0"
			if tc.exit != 0 {
				command = "exit 23"
			}
			job := &api.Job{
				ID: defaultJobID, Token: "bkaj_job-token", ChunksMaxSizeBytes: 100000,
				Env: map[string]string{
					"BUILDKITE_AGENT_NAME": "timings-test", "BUILDKITE_BRANCH": "main",
					"BUILDKITE_ARTIFACT_PATHS": "",
					"BUILDKITE_COMMAND":        command, "BUILDKITE_COMMIT": "HEAD",
					"BUILDKITE_JOB_ID": defaultJobID, "BUILDKITE_ORGANIZATION_SLUG": "test",
					"BUILDKITE_OPENTELEMETRY_TRACING": "false",
					"BUILDKITE_PIPELINE_PROVIDER":     "custom", "BUILDKITE_PIPELINE_SLUG": "test",
					"BUILDKITE_REPO":                "https://example.invalid/private.git",
					"BUILDKITE_BUILD_CHECKOUT_PATH": checkout,
					"BUILDKITE_PLUGINS":             `[{"./plugin-a":{"secret":"private-config"}},{"./plugin-b":{}}]`,
					"TRACEPARENT":                   "",
				},
			}
			if tc.instructions {
				indices := tc.pluginIndices
				if indices == nil {
					indices = []int{0, 1}
				}
				job.JobTimings = &api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536, PluginIndices: indices, CompletionTimings: true}
			}
			if tc.invalidLimits {
				job.JobTimings = &api.JobTimingInstructions{MaxSizeBytes: 65536}
			}
			if tc.jobOptOut != "" {
				job.Env["BUILDKITE_NO_JOB_TIMINGS"] = tc.jobOptOut
			}
			ctx := t.Context()
			if tc.overlap {
				job.JobTimings.AttributeKeys = []string{"buildkite.program_status", "buildkite.program_status.message", "buildkite.program_status.id"}
				command = `printf '\033]7501;state=working:id=build:app=cargo:msg=Q29tcGlsaW5n\007'; ` + command
				job.Env["BUILDKITE_JOB_TIMINGS"] = `{"report_path":"ignored"}`
				job.Env["BUILDKITE_COMMAND"] = `case "$BUILDKITE_JOB_TIMINGS" in *report_path*) exit 98;; esac; ` + command
				job.ChunksIntervalSeconds = 60
			}

			bootstrap := shellwords.Quote(executable) + " bootstrap"
			if tc.debug {
				bootstrap += " --debug"
			}
			jr := newTestJobRunner(t, ctx, testRunJobConfig{
				job: job, server: server, cancelSignal: process.SIGTERM,
				statusInterval: 100 * time.Millisecond,
				agentCfg: agent.AgentConfiguration{
					BootstrapScript:      bootstrap,
					JobContextDir:        contextDir,
					ProgramStatusEnabled: true,
					CancelSignalTimeout:  5 * time.Second,
					BuildPath:            t.TempDir(), HooksPath: hooks, SkipCheckout: true, CommandEval: true,
					GitMirrorCheckoutMode: "reference",
					Shell:                 "/bin/sh -e -c", GitCommitVerification: "off", LocalHooksEnabled: true,
					NoJobTimings:   tc.agentOptOut,
					PluginsEnabled: true,
				},
			})
			files, err := filepath.Glob(filePattern)
			wantFile := tc.instructions && !tc.agentOptOut && tc.jobOptOut != "true" && !tc.debug
			if err != nil || len(files) > 1 || (len(files) == 1) != wantFile {
				t.Fatalf("timing files = %v, %v; want file: %t", files, err, wantFile)
			}
			if tc.missingFile {
				if err := os.Remove(files[0]); err != nil {
					t.Fatal(err)
				}
			}
			if err := jr.Run(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if wantFile {
				if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
					t.Errorf("timing file not cleaned up: %v", err)
				}
			}
			finishes := endpoint.finishesFor(t, defaultJobID)
			wantExit := "0"
			if tc.exit != 0 {
				wantExit = "23"
			}
			logs := endpoint.logsFor(t, defaultJobID)
			if len(finishes) != 1 || finishes[0].ExitStatus != wantExit || !strings.Contains(logs, "pre-exit-ran") {
				t.Fatalf("finishes = %+v, want exit %s; logs:\n%s", finishes, wantExit, logs)
			}
			checkCompletionTimings(t, endpoint, wantFile || tc.debug, wantFile, wantFile && tc.wantReport && !tc.missingFile, tc.overlap && !tc.cancelUpload)
			if strings.Contains(logs, "Ignored BUILDKITE_JOB_TIMINGS") {
				t.Error("server timing instructions produced a protected-environment warning")
			}
			if got := strings.Contains(logs, "Ignored BUILDKITE_NO_JOB_TIMINGS"); got != tc.wantIgnored {
				t.Errorf("ignored job timing opt-out warning = %t, want %t", got, tc.wantIgnored)
			}
			if strings.Contains(logs, "private upstream response") {
				t.Error("upstream response body leaked into job logs")
			}
			wantWarning := tc.debug && tc.wantReport && (tc.stalled || tc.status != http.StatusAccepted)
			if got := strings.Contains(logs, "Could not report job timings"); got != wantWarning {
				t.Errorf("reporting warning = %t, want %t; logs:\n%s", got, wantWarning, logs)
			}
			endpoint.mtx.Lock()
			bodies := endpoint.calls["/jobs/"+defaultJobID+"/timings"]
			endpoint.mtx.Unlock()
			wantCalls := 0
			if tc.wantReport {
				wantCalls = 1
			}
			if len(bodies) != wantCalls {
				t.Fatalf("timing requests = %d, want %d; logs:\n%s", len(bodies), wantCalls, logs)
			}
			if !tc.wantReport {
				return
			}
			var report api.JobTimingReport
			if err := json.Unmarshal(bodies[0], &report); err != nil {
				t.Fatal(err)
			}
			var commandSeen, preExitSeen bool
			var pluginHooks []int
			for _, operation := range report.Operations {
				if operation.Name == "default command hook" {
					commandSeen = true
					if tc.overlap && !slices.ContainsFunc(operation.ProgramStatus, func(event api.JobTimingStatus) bool {
						return event.ID == "build" && event.App == "cargo" && event.State == "working" && event.Message == "Compiling"
					}) {
						t.Errorf("missing command marker: %+v", operation.ProgramStatus)
					}
					wantOutcome := "success"
					if tc.exit != 0 {
						wantOutcome = "failure"
					}
					if operation.Outcome != wantOutcome {
						t.Errorf("command outcome = %s, want %s", operation.Outcome, wantOutcome)
					}
				}
				if operation.Hook != nil && operation.Hook.Name == "pre-exit" && operation.Hook.Scope == "agent" {
					preExitSeen = true
				}
				if operation.Hook != nil && operation.Hook.Scope == "plugin" {
					if operation.Hook.PluginIndex == nil {
						t.Fatalf("missing configured plugin position: %+v", operation.Hook)
					}
					pluginHooks = append(pluginHooks, *operation.Hook.PluginIndex)
				}
			}
			if !commandSeen || !preExitSeen {
				t.Errorf("report missing command or pre-exit hook: %+v", report)
			}
			wantHooks := []int{0, 1, 1, 0}
			if tc.pluginIndices != nil {
				wantHooks = []int{1, 2, 2, 1}
			}
			if !slices.Equal(pluginHooks, wantHooks) {
				t.Errorf("plugin hook positions = %v, want %v", pluginHooks, wantHooks)
			}
			if strings.Contains(string(bodies[0]), "private") || len(bodies[0]) > 65536 {
				t.Errorf("report exposed private context or exceeded size limit: %s", bodies[0])
			}
		})
	}
}
