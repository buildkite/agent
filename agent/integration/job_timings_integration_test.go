package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/shellwords"
)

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
	}{
		{name: "success includes pre-exit", status: 202, instructions: true, wantReport: true},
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
			t.Parallel()
			endpoint := createTestAgentEndpoint()
			server := endpoint.server(route{
				Method: "POST", Path: "/jobs/{id}/timings",
				HandlerFunc: func(w http.ResponseWriter, r *http.Request) {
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
			})
			defer server.Close()
			hooks := t.TempDir()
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
				job.JobTimings = &api.JobTimingInstructions{MaxOperations: 128, MaxSizeBytes: 65536, PluginIndices: indices}
			}
			if tc.jobOptOut != "" {
				job.Env["BUILDKITE_NO_JOB_TIMINGS"] = tc.jobOptOut
			}

			bootstrap := shellwords.Quote(executable) + " bootstrap"
			if tc.debug {
				bootstrap += " --debug"
			}
			err := runJob(t, t.Context(), testRunJobConfig{
				job: job, server: server, cancelSignal: process.SIGTERM,
				agentCfg: agent.AgentConfiguration{
					BootstrapScript: bootstrap,
					BuildPath:       t.TempDir(), HooksPath: hooks, SkipCheckout: true, CommandEval: true,
					GitMirrorCheckoutMode: "reference",
					Shell:                 "/bin/sh -e -c", GitCommitVerification: "off", LocalHooksEnabled: true,
					NoJobTimings:   tc.agentOptOut,
					PluginsEnabled: true,
				},
			})
			if err != nil {
				t.Fatal(err)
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
