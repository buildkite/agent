package clicommand

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/kubernetes"
	"github.com/urfave/cli/v3"
)

const kubernetesBootstrapHelpDescription = `Usage:

     buildkite-agent kubernetes-bootstrap [options...]

Description:

This command is used internally by Buildkite Kubernetes jobs. It is not
intended to be used directly.`

type KubernetesBootstrapConfig struct {
	KubernetesContainerID                int           `cli:"kubernetes-container-id"`
	KubernetesBootstrapConnectionTimeout time.Duration `cli:"kubernetes-bootstrap-connection-timeout"`
	JobContextDir                        string        `cli:"job-context-dir" normalize:"filepath"`

	// Global flags for debugging, etc
	LogLevel    string   `cli:"log-level"`
	Debug       bool     `cli:"debug"`
	Experiments []string `cli:"experiment" normalize:"list"`
	Profile     string   `cli:"profile"`
}

var KubernetesBootstrapCommand = &cli.Command{
	Name:        "kubernetes-bootstrap",
	Usage:       "Harness used internally by the agent to run jobs on Kubernetes",
	Category:    categoryInternal,
	Description: kubernetesBootstrapHelpDescription,
	Flags: []cli.Flag{
		KubernetesContainerIDFlag,
		JobContextDirFlag,
		&cli.DurationFlag{
			Name: "kubernetes-bootstrap-connection-timeout",
			Usage: "This is intended to be used only by the Buildkite k8s stack " +
				"(github.com/buildkite/agent-stack-k8s); it set the max time a container will wait " +
				"to connect Agent.",
			Sources: cli.EnvVars("BUILDKITE_KUBERNETES_BOOTSTRAP_CONNECTION_TIMEOUT"),
		},

		// Global flags for debugging, etc
		DebugFlag,
		LogLevelFlag,
		ExperimentsFlag,
		ProfileFlag,
	},
	Action: func(ctx context.Context, c *cli.Command) error {
		// kubernetes-bootstrap first register with the agent server container (the container that runs `buildkite-agent start`)
		// As part the process, it will gain a bunch of env vars.
		// After registration, it will run `buildkite-agent bootstrap`
		ctx, cfg, l, _, done := setupLoggerAndConfig[KubernetesBootstrapConfig](ctx, c)
		defer done()

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Connect the socket.
		socket := &kubernetes.Client{
			ID:         cfg.KubernetesContainerID,
			SocketPath: kubernetes.SocketPath(cfg.JobContextDir),
		}

		// Registration passes down the env vars the agent normally sets on the
		// subprocess, but in this case the bootstrap is in a separate
		// container.
		connectionTimeout := 120 * time.Second
		if cfg.KubernetesBootstrapConnectionTimeout > 0 {
			connectionTimeout = cfg.KubernetesBootstrapConnectionTimeout
		}
		connectCtx, connectCancel := context.WithTimeout(ctx, connectionTimeout)
		defer connectCancel()
		regResp, err := socket.Connect(connectCtx)
		if err != nil {
			return fmt.Errorf("error connecting to kubernetes runner: %w", err)
		}
		defer socket.Close()

		// Build the subprocess env by starting with the current env, then
		// overriding mainly with the registration response env. Nearly all of
		// the registration env is higher priority than existing env, but we're
		// given some higher-priority info from agent-stack-k8s or the
		// container's default setup.
		environ := env.FromSlice(os.Environ())

		// Snapshot which containerShellPriority vars the command container set
		// itself, before the loop below starts writing registration values into
		// environ.
		containerSetShell := make(map[string]bool, len(containerShellPriority))
		for name := range containerShellPriority {
			if _, set := environ.Get(name); set {
				containerSetShell[name] = true
			}
		}

		for name, val := range env.SeqSlice(regResp.Env) {
			if _, skip := existingEnvPriority[name]; skip {
				continue
			}
			if strings.HasPrefix(name, "KUBERNETES_") {
				continue
			}
			if containerSetShell[name] {
				// The command container set its own shell; keep it.
				continue
			}
			environ.Set(name, val)
		}

		// The registration env contains file paths that the agent computed in
		// its own mount namespace. The shared volume may be mounted at a
		// different path in this container, so rebase them onto the local job
		// context directory.
		contextDir := cfg.JobContextDir
		if contextDir == "" {
			contextDir = kubernetes.DefaultContextDir
		}
		rebaseJobContextPaths(environ, contextDir)

		// Capture parameters from the agent that affect how the subprocess
		// should be run: build path, PTY, cancel signal, and signal grace period.
		buildPath := environ.GetString("BUILDKITE_BUILD_PATH", "/workspace/build")
		runInPTY := environ.GetBool("BUILDKITE_PTY", true)
		cancelSignal := process.SIGTERM
		if sig, has := environ.Get("BUILDKITE_CANCEL_SIGNAL"); has {
			cs, err := process.ParseSignal(sig)
			if err != nil {
				return err
			}
			// CancelSignal == SIGKILL means the user wants the command to be
			// killed instead of signaled more gracefully (SIGTERM, SIGINT,
			// etc).
			// We don't send SIGKILL to the bootstrap itself as a cancel signal,
			// because that would kill the bootstrap immediately, which would
			// prevent capturing the exit status of the command, executing
			// various pre-exit hooks, and other cleanup.
			if cs == process.SIGKILL {
				cs = process.SIGTERM
			}
			cancelSignal = cs
		}
		cancelSignalTimeout := defaultCancelSignalTimeout
		if s, has := environ.Get("BUILDKITE_CANCEL_SIGNAL_TIMEOUT"); has {
			d, err := time.ParseDuration(s)
			if err != nil {
				return fmt.Errorf("failed to parse BUILDKITE_CANCEL_SIGNAL_TIMEOUT: %w", err)
			}
			cancelSignalTimeout = d
		}
		cancelCleanupTimeout := defaultCancelCleanupTimeout
		if s, has := environ.Get("BUILDKITE_CANCEL_CLEANUP_TIMEOUT"); has {
			d, err := time.ParseDuration(s)
			if err != nil {
				return fmt.Errorf("failed to parse BUILDKITE_CANCEL_CLEANUP_TIMEOUT: %w", err)
			}
			cancelCleanupTimeout = d
		}
		cancelGracePeriod := cancelSignalTimeout + cancelCleanupTimeout

		// BUILDKITE_KUBERNETES_EXEC is a legacy environment variable. It was used to activate the socket
		// on the bootstrap command, and to activate the socket server on `buildkite-agent start`.
		// The former has been superseded by this `kubernetes-bootstrap` command.
		// We keep this env var because some users depend on it as a k8s environment detection mechanism.
		environ.Set("BUILDKITE_KUBERNETES_EXEC", "true")

		// Program status is off by default on Kubernetes. The agent container
		// normally sets this, but an older agent doesn't.
		if _, exists := environ.Get("BUILDKITE_PROGRAM_STATUS_ENABLED"); !exists {
			environ.Set("BUILDKITE_PROGRAM_STATUS_ENABLED", "false")
		}

		if _, exists := environ.Get("BUILDKITE_BUILD_CHECKOUT_PATH"); !exists {
			// The OG agent runs as a long-live worker, therefore it set a checkout path dynamically to cater
			// for different workloads.
			// The path can gets really long because Agent name contain auto generated uuid, it might break some customers'
			// use case.
			// The k8s agent runs emphemerally, there is no need to carefully craft a checkout path.
			environ.Set("BUILDKITE_BUILD_CHECKOUT_PATH", filepath.Join(buildPath, "buildkite"))
		}

		// BUILDKITE_BIN_PATH is a funny one. The bootstrap adds it to PATH,
		// and the agent deduces it from its own path (as we do below), but in
		// the k8s stack the agent could run from two different locations:
		// - /usr/local/bin (agent, checkout container)
		// - /workspace (command containers with arbitrary images)
		self, err := os.Executable()
		if err != nil {
			return fmt.Errorf("finding absolute path to executable: %w", err)
		}
		environ.Set("BUILDKITE_BIN_PATH", filepath.Dir(self))

		// So that the agent doesn't exit early thinking the client is lost, we want
		// to continue talking to the agent container for as long as possible (after
		// Interrupt). Hence detach the StatusLoop context from cancellation using
		// [context.WithoutCancel]. The goroutine will exit with the process.
		// (Why even have a context arg? Testing and possible future value-passing)
		if err := socket.StatusLoop(context.WithoutCancel(ctx), func(err error) {
			// If the k8s client is interrupted for any reason (either the server
			// is in state interrupted or the connection died or ...), we should
			// cancel the job.
			if err != nil {
				l.Errorf("kubernetes-bootstrap: Error waiting for client interrupt: %v; cancelling work", err)
			} else {
				l.Warnf("kubernetes-bootstrap: Either the job was cancelled or the pod is being deleted; cancelling work")
			}
			// The context cancellation handler in process.Run first calls
			// Interrupt, waits for its signalGracePeriod, and then calls
			// Terminate.
			cancel()
			// If we block the StatusLoop goroutine, the client will be
			// considered missing after a short while.
			go func() {
				// If we're cancelling because the job was cancelled in the UI, we
				// should self-exit after cancelGracePeriod to be sure.
				// (If we're cancelling because the pod is being deleted, Kubernetes
				// enforces it after terminationGracePeriodSeconds, so self-exiting
				// in that case is superfluous.)
				time.Sleep(cancelGracePeriod)
				// We get here if the main goroutine hasn't returned yet.
				l.Infof("kubernetes-bootstrap: Timed out waiting for subprocess to exit; exiting immediately with status 1")
				os.Exit(1)
			}()
		}); err != nil {
			return fmt.Errorf("connecting to k8s socket: %w", err)
		}

		phases := environ.GetString("BUILDKITE_BOOTSTRAP_PHASES", "(unknown)")
		_, _ = fmt.Fprintf(socket, "~~~ Bootstrapping phases %s\n", phases)

		// Each container runs its own bootstrap. Send any exit status it
		// reported with that container's exit message.
		exitStatusFile, err := job.CreateBootstrapExitStatusFile("")
		environ.Remove(job.BootstrapExitStatusFileEnv)
		if err != nil {
			l.Warnf("Could not create bootstrap exit status file: %v", err)
		} else {
			environ.Set(job.BootstrapExitStatusFileEnv, exitStatusFile.Name())
			defer func() {
				if err := job.RemoveBootstrapExitStatusFile(exitStatusFile); err != nil {
					l.Warnf("Could not remove bootstrap exit status file: %v", err)
				}
			}()
		}

		// Now we can run the real `buildkite-agent bootstrap`.
		// Compare with the setup in [agent.NewJobRunner].
		// Tee both stdout and stderr to the k8s socket client, so that the
		// logs are shipped to the agent container and then to Buildkite, but
		// are also visible as container logs.
		proc := process.New(l, process.Config{
			Path:              self, // TODO: support custom bootstrap scripts?
			Args:              []string{"bootstrap"},
			Env:               environ.ToSlice(),
			Stdout:            io.MultiWriter(os.Stdout, socket),
			Stderr:            io.MultiWriter(os.Stderr, socket),
			Dir:               buildPath,
			PTY:               runInPTY,
			Nice:              5, // Lower priority for bootstrap subprocess so kubernetes-bootstrap's StatusLoop stays responsive
			InterruptSignal:   cancelSignal,
			SignalGracePeriod: cancelSignalTimeout,
		})

		// We aren't expecting the user to Ctrl-C the process (we're in k8s),
		// but Kubernetes might send signals.
		// All the containers in the pod get SIGTERM when the pod is deleted,
		// followed up by SIGKILL after ~TerminationGracePeriodSeconds.
		// Instead of forwarding Kubernetes's SIGTERM to the subprocess
		// ourselves, we'll instead swallow the signals, and wait until the
		// agent container interrupts us via the Unix socket.
		signals := make(chan os.Signal, 1)
		signal.Notify(
			signals,
			os.Interrupt,
			syscall.SIGHUP,
			syscall.SIGTERM,
			syscall.SIGINT,
			syscall.SIGQUIT,
		)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-proc.Done():
					return
				case sig := <-signals:
					// Log but otherwise swallow the signal
					l.Infof("kubernetes-bootstrap: Received %v; awaiting interrupt from agent", sig)
				}
			}
		}()

		exitCode := -1
		defer func() {
			reported125 := exitCode == job.ExitCodeSetupFailure && job.BootstrapReportedExit125(exitStatusFile)
			_ = socket.ReportExit(exitCode, reported125)
		}()

		// NB: Run blocks until the subprocess exits.
		if err := proc.Run(ctx); err != nil {
			_, _ = fmt.Fprintf(socket, "Couldn't execute bootstrap: %v\n", err)
			return &ExitError{1, err}
		}

		exitCode = proc.WaitStatus().ExitStatus()
		return &SilentExitError{code: exitCode}
	},
}

// jobContextFileVars are env vars holding paths of files that live directly
// in the job context directory (see the --job-context-dir flag).
var jobContextFileVars = []string{
	"BUILDKITE_ENV_FILE",
	"BUILDKITE_ENV_JSON_FILE",
	"BUILDKITE_AGENT_JOB_TIMEOUT_FILE",
}

// rebaseJobContextPaths rewrites the jobContextFileVars in environ to point
// into contextDir, keeping their base names.
//
// The agent sends these vars as absolute paths computed in its own mount
// namespace, and an absolute path is only meaningful in the namespace that
// created it. Since the agent creates all of these files directly in its job
// context directory, joining the base name onto this container's context
// directory yields the local path of the same file on the shared volume.
//
// When every container mounts the shared volume at the same path (the
// supported configuration, and the only one agent-stack-k8s produces), this
// is a no-op. It matters only when the volume is mounted at different paths
// per container: the socket is still found via the local
// BUILDKITE_JOB_CONTEXT_DIR (see existingEnvPriority), so without this
// rebasing the job would connect fine and then fail on unreachable env file
// paths.
func rebaseJobContextPaths(environ *env.Environment, contextDir string) {
	for _, name := range jobContextFileVars {
		if val, has := environ.Get(name); has && val != "" {
			environ.Set(name, filepath.Join(contextDir, filepath.Base(val)))
		}
	}
}

// existingEnvPriority lists existing env vars (the ones this process started
// with) that should take priority over the registration response env. This is
// vaguely similar to the "protectedEnv" map, but is distinct and inverted.
//
// The two reasons for including an env var in this map are:
//
//   - The value is set by agent-stack-k8s in the env config of the container,
//     and the value would be different to the one computed by the agent.
//   - The value is provided by the underlying container and could be breakingly
//     different from the agent container's value.
var existingEnvPriority = map[string]struct{}{
	// BUILDKITE_BOOTSTRAP_PHASES varies depending on whether this is a checkout
	// or command container. The agent would have us run all phases.
	"BUILDKITE_BOOTSTRAP_PHASES": {},
	// agent-stack-k8s interprets the job definition itself, and sets
	// BUILDKITE_COMMAND to one that could be radically different to the one the
	// agent normally sets.
	"BUILDKITE_COMMAND": {},
	// BUILDKITE_CONTAINER_ID is preserved in case of Hyrum's Law.
	"BUILDKITE_CONTAINER_ID": {},
	// BUILDKITE_JOB_CONTEXT_DIR is set per container by whatever builds the
	// pod (self-managed --kubernetes-exec setups; agent-stack-k8s does not
	// set it and relies on the /workspace default). Each container's value
	// describes where the shared volume is mounted locally, so it must win
	// over the agent container's value.
	"BUILDKITE_JOB_CONTEXT_DIR": {},
	// BUILDKITE_SOCKETS_PATH is set by agent-stack-k8s and varies by container
	// name.
	"BUILDKITE_SOCKETS_PATH": {},
	// We don't want to use the agent container's HOME, HOSTNAME, PWD, PATH,
	// KUBERNETES_*, etc.
	"HOME":     {},
	"HOSTNAME": {},
	"PATH":     {},
	"PWD":      {},
	"SHLVL":    {},
	"TERM":     {},
	// "KUBERNETES_*": {}, // implemented as a strings.HasPrefix check
}

// containerShellPriority lists shell-selection vars where the command
// container's own value wins if it sets one, else the agent's value is used
// (the container's image may lack the agent's shell path, e.g. distroless).
var containerShellPriority = map[string]struct{}{
	"BUILDKITE_SHELL":       {},
	"BUILDKITE_HOOKS_SHELL": {},
}
