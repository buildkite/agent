package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buildkite/agent/v4/internal/process"
)

type smolVMExecutor struct {
	parent string
	signal process.Signal
}

func (e smolVMExecutor) New(_ context.Context, req JobExecutionRequest) (JobExecution, error) {
	return &smolVMExecution{
		smolVMExecutor: e,
		req:            req,
		name:           "bk-" + strings.ToLower(rand.Text()),
		started:        make(chan struct{}),
		done:           make(chan struct{}),
		interrupt:      make(chan struct{}),
		terminate:      make(chan struct{}),
	}, nil
}

type smolVMExecution struct {
	smolVMExecutor
	req                          JobExecutionRequest
	name                         string
	started, done                chan struct{}
	interrupt, terminate         chan struct{}
	onceInterrupt, onceTerminate sync.Once
	attempted                    bool
	status                       process.WaitStatus
}

func (x *smolVMExecution) Started() <-chan struct{}       { return x.started }
func (x *smolVMExecution) Done() <-chan struct{}          { return x.done }
func (x *smolVMExecution) WaitStatus() process.WaitStatus { return x.status }

func (x *smolVMExecution) Interrupt() error {
	x.onceInterrupt.Do(func() { close(x.interrupt) })
	return nil
}

func (x *smolVMExecution) Terminate() error {
	x.onceTerminate.Do(func() { close(x.terminate) })
	return nil
}

// The CLI manages the host's VM store. Never give it job-controlled PATH,
// HOME, loader settings or SMOLVM_* configuration, even during cleanup.
func smolCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "smolvm", append([]string{"machine"}, args...)...)
	cmd.Env = []string{}
	for _, key := range []string{"HOME", "PATH", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "TMPDIR"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (x *smolVMExecution) Run(ctx context.Context) error {
	close(x.started)
	defer close(x.done)
	if x.req.Image != "" {
		return errors.New("smolvm requires an agent-configured parent, not a job image")
	}
	if err := x.cancelled(ctx); err != nil {
		return err
	}
	// Let branch finish registering the child before handling cancellation.
	// Killing the CLI mid-branch can leave an untracked VM.
	setup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	x.attempted = true
	branch := smolCommand(setup, "branch", "--from", x.parent, "--name", x.name)
	branch.Stderr = x.req.Output
	if err := branch.Run(); err != nil {
		return fmt.Errorf("branching %s: %w", x.parent, err)
	}
	if err := x.cancelled(ctx); err != nil {
		return err
	}

	cmd := smolCommand(ctx, "exec", "--stream", "--name", x.name)
	cmd.Stdout, cmd.Stderr = x.req.Output, x.req.Output
	var timeoutFile string
	for i, entry := range x.req.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.HasPrefix(key, "-") {
			return errors.New("invalid smolvm job environment key")
		}
		switch key {
		case "BUILDKITE_AGENT_TOKEN", "BUILDKITE_AGENT_ACQUIRE_JOB", "BUILDKITE_AGENT_PID", "BUILDKITE_CONFIG_PATH", "BUILDKITE_JOB_LOG_TMPFILE":
			continue
		case "BUILDKITE_BIN_PATH":
			value = "/usr/local/bin"
		case "BUILDKITE_AGENT_JOB_TIMEOUT_FILE":
			timeoutFile = value
			value = "/tmp/bk-timeout"
		case "BUILDKITE_ENV_FILE", "BUILDKITE_ENV_JSON_FILE":
			guest := "/tmp/" + key
			cp := smolCommand(setup, "cp", value, x.name+":"+guest)
			cp.Stderr = x.req.Output
			if err := cp.Run(); err != nil {
				return fmt.Errorf("copying %s: %w", key, err)
			}
			value = guest
		}
		// Literal values never appear in argv or the machine record.
		ref := "BK_EXEC_" + strconv.Itoa(i)
		cmd.Env = append(cmd.Env, ref+"="+value)
		cmd.Args = append(cmd.Args, "--secret-env", key+"="+ref)
	}
	// An exec transport failure and a failing bootstrap can both exit 1.
	// Confirm nonzero exits against the guest before reporting a job result.
	const bootstrap = `/bin/sh -ec 'echo $$ >/tmp/bk-pid; exec /usr/local/bin/buildkite-agent bootstrap' || {
		status=$?; echo "$status" >/tmp/bk-status; exit "$status"
	}`
	cmd.Args = append(cmd.Args, "--", "/bin/sh", "-ec", bootstrap)
	if err := x.cancelled(ctx); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting smolvm exec: %w", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	interrupt := x.interrupt
	for {
		select {
		case err := <-finished:
			if err != nil {
				check, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				status, readErr := smolCommand(check, "exec", "--name", x.name, "--", "head", "-c", "5", "/tmp/bk-status").Output()
				if readErr != nil || cmd.ProcessState.ExitCode() < 1 || strings.TrimSpace(string(status)) != strconv.Itoa(cmd.ProcessState.ExitCode()) {
					return fmt.Errorf("smolvm exec failed without a matching bootstrap exit: %w", err)
				}
			}
			x.status = cmd.ProcessState.Sys().(process.WaitStatus)
			return nil
		case <-interrupt:
			interrupt = nil
			x.signalGuest(ctx, timeoutFile)
		case <-x.terminate:
			_ = cmd.Process.Kill()
			return errors.Join(context.Canceled, <-finished)
		}
	}
}

func (x *smolVMExecution) cancelled(ctx context.Context) error {
	select {
	case <-x.interrupt:
		return context.Canceled
	case <-x.terminate:
		return context.Canceled
	default:
		return ctx.Err()
	}
}

func (x *smolVMExecution) signalGuest(ctx context.Context, timeoutFile string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	sig := x.signal
	if sig == 0 || sig == process.SIGKILL {
		sig = process.SIGTERM
	}
	script := `kill -"$1" "$(cat /tmp/bk-pid)"`
	if _, err := os.Stat(timeoutFile); err == nil {
		script = "echo true >/tmp/bk-timeout; " + script
	}
	if err := smolCommand(ctx, "exec", "--name", x.name, "--", "/bin/sh", "-ec", script, "sh", strconv.Itoa(int(sig))).Run(); err != nil {
		// The stream may still be starting, without a guest PID to signal.
		_ = x.Terminate()
	}
}

func (x *smolVMExecution) Cleanup(ctx context.Context) error {
	if !x.attempted {
		return nil
	}
	if err := smolCommand(ctx, "delete", "--name", x.name, "--force").Run(); err != nil {
		return fmt.Errorf("deleting smolvm branch %s: %w", x.name, err)
	}
	return nil
}
