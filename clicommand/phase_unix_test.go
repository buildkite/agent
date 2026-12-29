//go:build unix

package clicommand

import (
	"bufio"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/urfave/cli/v3"
)

func TestPhaseProcess(t *testing.T) {
	if os.Getenv("TEST_PHASE_CHILD") == "1" {
		app := cli.Command{Commands: []*cli.Command{PhaseCommand}}
		os.Exit(PrintMessageAndReturnExitCode(app.Run(t.Context(), os.Args[2:])))
	}
	command := func(name, script string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPhaseProcess$", "--", "phase", name, "--", "sh", "-c", script)
		cmd.Env = append(os.Environ(), "TEST_PHASE_CHILD=1", "BUILDKITE_PROGRAM_STATUS=true", "BUILDKITE_AGENT_JOB_API_SOCKET=")
		return cmd
	}
	for _, name := range []string{"help", "h", "tests"} {
		cmd := command(name, "echo ran; exit 37")
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = w.Close() })
		cmd.Stderr = w
		out, err := cmd.Output()
		if string(out) != "ran\n" || cmd.ProcessState.ExitCode() != 37 {
			t.Errorf("%s: output %q, error %v", name, out, err)
		}
	}
	// Like cache exec, the wrapper waits for the child even if it receives
	// TERM itself. Only a group signal should reach the child, exactly once.
	for _, group := range []bool{false, true} {
		cmd := command("tests", `
count=0
trap 'count=$((count+1))' TERM
echo ready
read finish
echo "$count"
exit 42`)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		stop := time.AfterFunc(5*time.Second, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		lines := bufio.NewScanner(stdout)
		if !lines.Scan() || lines.Text() != "ready" {
			t.Fatal("command failed to start")
		}
		target, want := pid, "0"
		if group {
			target, want = -pid, "1"
		}
		if err := syscall.Kill(target, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		_ = stdin.Close()
		if !lines.Scan() || lines.Text() != want {
			t.Errorf("group=%t: received %q signals, want %s", group, lines.Text(), want)
		}
		err = cmd.Wait()
		stop.Stop()
		if cmd.ProcessState.ExitCode() != 42 {
			t.Errorf("group=%t: %v", group, err)
		}
	}
}
