package integration

import (
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/agent/plugin"
	"github.com/buildkite/bintest/v3"
	"github.com/buildkite/osc7501"
	"github.com/google/go-cmp/cmp"
)

func TestProgramStatusReportsPhasesAndHooks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the plugin hook is a bash script")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	p := createTestPlugin(t, map[string][]string{
		"environment": {"#!/usr/bin/env bash", "true"},
	})
	pluginsJSON, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}
	plugins, err := plugin.CreateFromJSON(pluginsJSON)
	if err != nil {
		t.Fatalf("plugin.CreateFromJSON() error = %v", err)
	}
	pluginName := plugins[0].Name()

	tester.ExpectGlobalHook("pre-command").Once().AndExitWith(0)
	tester.ExpectGlobalHook("command").Once().AndExitWith(2)

	if err := tester.Run(t, "BUILDKITE_PLUGINS="+pluginsJSON, "BUILDKITE_PROGRAM_STATUS=true"); err == nil {
		t.Fatalf("tester.Run() succeeded, want the command to fail. Full output: %s", tester.Output)
	}

	var got []string
	scanner := osc7501.Scanner{W: io.Discard, OnReport: func(r osc7501.Report) {
		if r.App == "buildkite-agent" {
			got = append(got, strings.TrimSpace(r.State+" "+r.ID+" "+r.Msg))
		}
	}}
	_, _ = scanner.Write([]byte(tester.Output))

	pluginHook := "hook/plugin/" + pluginName + "/environment"
	want := []string{
		"working " + pluginHook + " Running plugin " + pluginName + " environment hook",
		"done " + pluginHook,
		"working checkout Checking out the repository",
		"done checkout",
		"working hook/agent/pre-command Running agent pre-command hook",
		"done hook/agent/pre-command",
		"working command Running the command",
		"working hook/agent/command Running agent command hook",
		"error hook/agent/command The agent command hook exited with status 2",
		"error command The command exited with status 2",
		// When the job ends, records that finished successfully are cleared.
		"clear " + pluginHook,
		"clear checkout",
		"clear hook/agent/pre-command",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("program status reports diff (-want +got):\n%s\nFull output: %s", diff, tester.Output)
	}

	// Reports are attached to the end of a line, so no header follows one.
	for _, h := range []string{"~~~", "---", "+++", "^^^ +++"} {
		if strings.Contains(tester.Output, "\x1b\\"+h) {
			t.Errorf("a %q header follows an OSC 7501 terminator. Full output: %q", h, tester.Output)
		}
	}
	if want := "~~~ Running agent pre-command hook\x1b]7501;"; !strings.Contains(tester.Output, want) {
		t.Errorf("output doesn't contain %q. Full output: %q", want, tester.Output)
	}
}

func TestProgramStatusCancelledCommandIsIdle(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("cancellation uses SIGINT")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	tester.MustMock(t, "blocking-command").Expect().Once().AndCallFunc(func(c *bintest.Call) {
		close(started)
		<-release
		c.Exit(1)
	})

	runDone := make(chan error, 1)
	go func() {
		runDone <- tester.Run(t, "BUILDKITE_COMMAND=blocking-command", "BUILDKITE_PROGRAM_STATUS=true")
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for command to start")
	}
	if err := tester.Cancel(); err != nil {
		t.Fatalf("tester.Cancel() = %v", err)
	}
	select {
	case err := <-runDone:
		// Bootstrap re-signals itself after handling cancellation.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("tester.Run() = %v, want an exit error from SIGINT", err)
		}
		if status, ok := exitErr.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGINT {
			t.Fatalf("tester.Run() = %v, want termination by SIGINT", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for cancelled job to finish")
	}

	states := make(map[string]string) // id -> last state
	scanner := osc7501.Scanner{W: io.Discard, OnReport: func(r osc7501.Report) {
		if r.App == "buildkite-agent" {
			states[r.ID] = r.State
		}
	}}
	_, _ = scanner.Write([]byte(tester.Output))

	if got := states["command"]; got != osc7501.StateIdle {
		t.Errorf("command record ended %q, want %q. Full output: %s", got, osc7501.StateIdle, tester.Output)
	}
}

// With program status turned off, the agent sends no reports of its own and
// leaves reports from programs untouched, even if the job turns reports on.
func TestProgramStatusDisabled(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// The program status writer re-encodes reports ending in ESC \, so one
	// ending in BEL only stays unchanged if the writer is off.
	const report = "\x1b]7501;state=working:id=build:app=cargo:msg=Q29tcGlsaW5n\a"
	tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
		_, _ = io.WriteString(c.Stdout, report+"\n")
		c.Exit(0)
	})

	tester.RunAndCheck(t, "BUILDKITE_PROGRAM_STATUS=true", "BUILDKITE_PROGRAM_STATUS_ENABLED=false")

	if !strings.Contains(tester.Output, report) {
		t.Errorf("output doesn't contain the program's report unchanged. Full output: %q", tester.Output)
	}
	if strings.Contains(tester.Output, "app=buildkite-agent") {
		t.Errorf("output contains the agent's own reports. Full output: %q", tester.Output)
	}
}

// A report at the end of a hook's output, with no newline after it, mustn't
// put the next section header partway through a line, where the log viewer
// wouldn't recognise it.
func TestProgramStatusReportEndingOutputKeepsHeaderOnNewLine(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
		_, _ = io.WriteString(c.Stdout, "\x1b]7501;state=done:id=build:app=cargo\a")
		c.Exit(0)
	})
	tester.ExpectGlobalHook("post-command").Once().AndExitWith(0)

	// Without debug logging, the header is the next thing the agent logs.
	tester.RunAndCheck(t, "BUILDKITE_PROGRAM_STATUS=true", "BUILDKITE_PROGRAM_STATUS_ENABLED=true", "BUILDKITE_AGENT_DEBUG=false")

	const want = "\x1b]7501;state=done:id=build:app=cargo\x1b\\\n~~~ Running agent post-command hook"
	if !strings.Contains(tester.Output, want) {
		t.Errorf("output doesn't contain %q. Full output: %q", want, tester.Output)
	}
}
