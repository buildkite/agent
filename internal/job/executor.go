// package job provides management of the phases of execution of a
// Buildkite job.
//
// It is intended for internal use by buildkite-agent only.
package job

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/agent/plugin"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/file"
	"github.com/buildkite/agent/v4/internal/job/hook"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/programstatus"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/replacer"
	"github.com/buildkite/agent/v4/internal/secrets"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/internal/shellscript"
	"github.com/buildkite/agent/v4/internal/tempfile"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/shellwords"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/term"
)

// Executor represents the phases of execution in a Buildkite Job. It's run as
// a sub-process of the buildkite-agent and finishes at the conclusion of a job.
//
// Historically (prior to v3) the job executor was a shell script, but was ported
// to Go for portability and testability.
type Executor struct {
	// ExecutorConfig provides the executor configuration
	ExecutorConfig

	// Shell is the shell environment for the executor
	shell *shell.Shell

	// programStatus redacts program status reports in stdout.
	// Nil unless ProgramStatusEnabled is set.
	programStatus *process.ProgramStatusWriter

	// canonicalRepository is the backend-supplied repository captured before
	// hooks may rewrite Repository. A remote mirror is only eligible while they
	// still match.
	canonicalRepository string

	checkoutDir checkoutDirectory

	// Only a successful ancestry check sets this, not a skipped or unavailable check.
	commitVerified bool

	// The job's Git snapshot restore, which the save after checkout completes.
	// Nil when no snapshot was restored or seeded.
	gitSnapshot *gitSnapshot

	// Whether keyscan should be skipped for the primary repository because its
	// SSH URL is rewritten to HTTPS. Plugins and submodules still use SSHKeyscan.
	skipRepositorySSHKeyscan bool

	// Plugins to use
	plugins []*plugin.Plugin

	// Original configured positions, retained when Kubernetes filters a plugin out.
	jobTimingPluginIndices []int

	// Plugin checkouts from the plugin phases
	pluginCheckouts         []*pluginCheckout
	pluginCheckoutsReversed []*pluginCheckout

	// Directories to clean up at end of job execution
	cleanupDirs []string

	// A channel to track cancellation
	cancelMu  sync.Mutex
	cancelCh  chan struct{}
	cancelled bool

	// cancelledAt is when Cancel was called. It is guarded by cancelMu.
	cancelledAt time.Time

	// redactors for the job logs. The will be populated with values both from environment variable and through the Job API.
	// In order for the latter to happen, a reference is passed into the the Job API server as well
	redactors *replacer.Mux

	// otlpJobLogger exports job log output as OTLP log records while job log
	// export is enabled. The executor updates its current span context at
	// phase and hook boundaries via outputSpan.
	otlpJobLogger *otlpJobLogger

	// jobAPI is the Job API server for this job. It's retained so the executor
	// can consume out-of-band requests made by hooks, such as a working
	// directory set by an unwrapped hook via the /workdir endpoint.
	jobAPI *jobapi.Server

	// stdoutTee carries the redacted child-process output (hook/command stdout
	// and stderr) to stdout and, when OTLP job logging is enabled, mirrors it
	// into the OTLP exporter.
	stdoutTee *teeWriter

	// outputTail keeps the end of the redacted child-process output, so
	// captured errors can include what a failed hook or command printed. It is
	// fed by outputTailRedactor, which receives only hook, command, and plugin
	// checkout output, never the agent's own logging.
	outputTail         outputTail
	outputTailRedactor *replacer.Replacer

	// commandHook describes the command hook that ran instead of the step's
	// command, such as "The agent command hook", if any.
	commandHook string

	// status reports the job's phases and hooks as program status records.
	status *jobStatus

	// stderrTee carries the redacted shell logger output (section headers,
	// prompts, comments, warnings) to stderr and, when OTLP job logging is
	// enabled, mirrors it into the OTLP exporter so the exported records match
	// the customer-facing Buildkite job log.
	stderrTee *teeWriter
}

// New returns a new executor instance
func New(conf ExecutorConfig) *Executor {
	return &Executor{
		ExecutorConfig:      conf,
		canonicalRepository: conf.Repository,
		cancelCh:            make(chan struct{}),
		redactors:           replacer.NewMux(),
	}
}

const (
	// ExitCodeSetupFailure is used internally by the executor subprocess
	// to signal that it failed during setUp (e.g. secret-fetch DNS errors,
	// shell creation failures) before the user's command ran. The parent
	// job runner maps this to exit_status -1 so that it is consistent
	// with other "command never ran" agent-level failures.
	ExitCodeSetupFailure = 125
)

// Run the job and return the exit code
func (e *Executor) Run(ctx context.Context) (exitCode int) {
	// Create a context to use for cancelation of the job
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Start with stdout and stderr as their usual selves.
	stdout, stderr := io.Writer(os.Stdout), io.Writer(os.Stderr)

	// The shell environment is initially the current environment, needed for setupRedactors.
	environ := env.FromSlice(os.Environ())

	// Create a logger to stderr that can be used for things prior to the
	// redactor setup.
	// Be careful not to log customer secrets here!
	tempLog := shell.NewWriterLogger(stderr, true, e.DisabledWarnings)

	// setup the redactors here once and for the life of the executor
	// they will be flushed at the end of each hook
	preRedactedStdout, preRedactedLogger := e.setupRedactors(tempLog, environ, stdout, stderr)

	// Report the job's phases and hooks as program status records, if
	// ProgramStatusEnabled and BUILDKITE_PROGRAM_STATUS turn reports on. The agent's
	// own reports go on the logger stream, attached to the end of a log line
	// so they never come before a section header.
	if e.ProgramStatusEnabled &&
		programstatus.Enabled(environ.Get, term.IsTerminal(int(os.Stdout.Fd()))) {
		t := &statusTrailer{w: preRedactedLogger.Writer}
		preRedactedLogger.Writer = t // logger -> trailer -> redactor -> real stderr
		e.status = newJobStatus(t, e.cancelCh)
	}

	// Redact the title and message of OSC 7501 program status reports. This
	// must happen before redaction: the title and message are base64-encoded,
	// so the log redactor can't see secrets in them.
	if e.ProgramStatusEnabled {
		e.programStatus = process.NewProgramStatusWriter(preRedactedStdout, e.redactText) // shell -> program status -> redactor
		preRedactedStdout = e.programStatus
	}

	// Check if not nil to allow for tests to overwrite shell.
	if e.shell == nil {
		sh, err := shell.New(
			shell.WithDebug(e.Debug),
			shell.WithEnv(environ),
			shell.WithLogger(preRedactedLogger), // shell -> logger -> redactor -> real stderr
			shell.WithInterruptSignal(e.CancelSignal),
			shell.WithPTY(e.RunInPty),
			shell.WithStdout(preRedactedStdout), // shell -> redactor -> real stdout
			shell.WithSignalGracePeriod(e.SignalGracePeriod),
		)
		if err != nil {
			fmt.Printf("Error creating shell: %v", err)
			return 1
		}
		e.shell = sh
	}

	var retErr error
	span, ctx, stopper := e.startTracing(ctx)
	defer stopper()
	defer func() { tracetools.FinishWithError(span, retErr) }()

	finishTimings, ctx := e.startJobTimings(ctx)
	defer finishTimings()

	// Listen for cancellation. Once ctx is cancelled, some tasks can run
	// afterwards during the signal grace period. These use graceCtx.
	graceCtx, graceCancel := WithGracePeriod(ctx, e.remainingGracePeriod)
	defer graceCancel()
	go func() {
		<-e.cancelCh
		e.shell.Commentf("Received cancellation signal, interrupting")
		cancel()
	}()

	// Create an empty env for us to keep track of our env changes in
	e.shell.Env = env.FromSlice(os.Environ())

	// OTLP job log export lives entirely in the bootstrap process, which is the
	// single home for this feature. When OpenTelemetry tracing is enabled, log
	// records carry the span context of the nearest enclosing phase/hook span,
	// falling back to the root job span. With tracing disabled, records are
	// still emitted but remain uncorrelated.
	if e.JobLogsOTLP {
		cleanup := e.setupOTLPJobLogger(ctx)
		defer cleanup()
	}
	defer e.outputSpan(ctx)()

	// Initialize the Job API when enabled.
	if e.JobAPI {
		cleanup, err := e.startJobAPI(ctx)
		if err != nil {
			e.shell.Errorf("Error setting up Job API: %v", err)
			retErr = err
			return 1
		}
		defer cleanup()
	} else {
		e.shell.Env.Remove("BUILDKITE_AGENT_JOB_API_CAPTURE_ERROR")
		e.shell.OptionalWarningf("job-api-disabled", "The Job API has been disabled. Features like automatic redaction of secrets and polyglot hooks will either not work or have degraded functionality")
	}

	// Once the pre-exit hooks have run, remove the status records that
	// finished successfully.
	defer e.status.clearDone()

	// Tear down the environment (and fire pre-exit hook) before we exit
	defer func() {
		// We strive to let the executor tear-down happen whether or not the job
		// (and thus ctx) is cancelled, so it can run during the grace period.
		if err := e.tearDown(graceCtx); err != nil {
			e.shell.Errorf("Error tearing down job executor: %v", err)

			// this gets passed back via the named return
			exitCode = shell.ExitCode(err)
		}
	}()

	// Install the credential helper (and legacy GitHub App rewrite) before
	// setUp so environment hooks can clone private repositories. Provider-
	// specific rewrite/keyscan decisions that depend on BUILDKITE_REPO wait
	// until after setUp refreshes the repository URL.
	if e.useRepositoryProviderGitCredentials() {
		if err := e.configureRepositoryProviderGitCredentials(ctx, false); err != nil {
			e.shell.Errorf("Error configuring repository credentials: %v", err)
			retErr = err
			return shell.ExitCode(err)
		}
	}

	// Initialize the environment, a failure here will still call the tearDown.
	// setUp can fail due to infrastructure errors (secret fetch, env init)
	// or due to a user hook (environment hook) returning non-zero.
	if retErr = e.setUp(ctx); retErr != nil {
		e.shell.Errorf("Error setting up job executor: %v", retErr)

		// If the error is a typed ExitError (e.g. from a hook), preserve
		// the hook's exit code. Otherwise it's an infra error — return
		// ExitCodeSetupFailure so the parent can map it to -1.
		if exitErr := new(shell.ExitError); errors.As(retErr, &exitErr) {
			return exitErr.Code
		}
		return ExitCodeSetupFailure
	}

	if e.useRepositoryProviderGitCredentials() {
		if err := e.configureRepositoryProviderGitCredentials(ctx, true); err != nil {
			e.shell.Errorf("Error configuring repository credentials: %v", err)
			retErr = err
			return shell.ExitCode(err)
		}
	}

	// Execute the job phases in order
	var phaseErr error

	if e.includePhase("plugin") {
		phaseErr = e.preparePlugins(ctx)

		if phaseErr == nil {
			phaseErr = e.PluginPhase(ctx)
		}
	}

	if phaseErr == nil && e.includePhase("checkout") {
		phaseErr = e.CheckoutPhase(ctx)
	} else {
		// For various reasons we should still pretend there was a checkout
		// phase. It might have happened in a different container, or may have
		// been disabled, but there can be important files at the checkout path,
		// e.g. local hooks, which require a checkout root.
		checkoutDir, exists := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
		if exists {
			_ = e.shell.Chdir(checkoutDir)
		}
		if err := e.checkoutDir.replaceRoot(e.shell, e.shell.Getwd()); err != nil {
			phaseErr = cmp.Or(phaseErr, err)
		}
	}

	if phaseErr == nil && e.GitCommitVerification == GitCommitVerificationFailClosed && !e.commitVerified {
		phaseErr = fmt.Errorf("%w: fail-closed mode requires successful verification in the checkout phase", ErrCommitVerificationUnavailable)
		captureCheckoutError(ctx, e.shell, phaseErr)
	}

	if phaseErr == nil && e.includePhase("plugin") {
		phaseErr = e.VendoredPluginPhase(ctx)
	}

	if phaseErr == nil && e.includePhase("command") {
		var commandErr error
		phaseErr, commandErr = e.CommandPhase(ctx)
		/*
			Five possible states at this point:

			Pre-command failed
			Pre-command succeeded, command failed, post-command succeeded
			Pre-command succeeded, command failed, post-command failed
			Pre-command succeeded, command succeeded, post-command succeeded
			Pre-command succeeded, command succeeded, post-command failed

			All states should attempt an artifact upload, to change this would
			not be backwards compatible.

			At this point, if commandErr != nil, BUILDKITE_COMMAND_EXIT_STATUS
			has been set.
		*/

		// Add command exit error info. This is distinct from a phaseErr, which is
		// an error from the hook/job logic. These are both good to report but
		// shouldn't override each other in reporting.
		if commandErr != nil {
			e.shell.Printf("user command error: %v", commandErr)
			tracetools.RecordError(span, commandErr)
		}

		// Only upload artifacts as part of the command phase.
		// The artifacts might be relevant for debugging job timeouts, so it can
		// run during the grace period.
		if err := e.artifactPhase(graceCtx); err != nil {
			e.shell.Errorf("%v", err)

			if commandErr != nil {
				// Both command and upload have errored.
				//
				// Ignore the agent upload error, rely on the phase and command
				// error reporting below.
			} else {
				// Only upload has errored, report its error.
				return shell.ExitCode(err)
			}
		}
	}

	// Phase errors are where something of ours broke that merits a big red error
	// this won't include command failures, as we view that as more in the user space
	if phaseErr != nil {
		retErr = phaseErr
		e.shell.Errorf("%v", phaseErr)
		return shell.ExitCode(phaseErr)
	}

	// Use the exit code from the command phase
	exitStatus, _ := e.shell.Env.Get("BUILDKITE_COMMAND_EXIT_STATUS")
	exitStatusCode, _ := strconv.Atoi(exitStatus)

	return exitStatusCode
}

func (e *Executor) useRepositoryProviderGitCredentials() bool {
	// A separate command container may not even have Git installed.
	if !e.includePhase("checkout") {
		return false
	}
	return e.shell.Env.GetString("BUILDKITE_USE_REPOSITORY_PROVIDER_GIT_CREDENTIALS", "") == "true" ||
		e.shell.Env.GetString("BUILDKITE_USE_GITHUB_APP_GIT_CREDENTIALS", "") == "true"
}

// configureRepositoryProviderGitCredentials installs managed git credentials.
// When afterSetUp is false, it installs the credential helper and applies the
// legacy GitHub App's unconditional rewrite/keyscan behavior. When true, it
// applies only the provider-neutral flag's repository-dependent rewrite using
// the latest repository URL. Checkout refreshes this after pre-checkout hooks
// in case a later hook changed BUILDKITE_REPO.
//
// When both flags are set, preserve legacy behavior so existing jobs retain
// their pre-setUp GitHub rewrite while the provider-neutral flag rolls out.
func (e *Executor) configureRepositoryProviderGitCredentials(ctx context.Context, afterSetUp bool) error {
	genericFlag := e.shell.Env.GetString("BUILDKITE_USE_REPOSITORY_PROVIDER_GIT_CREDENTIALS", "") == "true"
	legacyFlag := e.shell.Env.GetString("BUILDKITE_USE_GITHUB_APP_GIT_CREDENTIALS", "") == "true"
	legacyGithubApp := legacyFlag
	providerNeutral := genericFlag && !legacyFlag

	if !afterSetUp {
		if err := e.configureGitCredentialHelper(ctx); err != nil {
			return err
		}
		if legacyGithubApp {
			e.SSHKeyscan = false
			if err := e.configureHTTPSInsteadOfSSH(ctx); err != nil {
				return err
			}
		}
		return nil
	}

	if !providerNeutral {
		return nil
	}

	e.skipRepositorySSHKeyscan = strings.HasPrefix(e.Repository, "git@github.com:")
	// Intentionally sticky for the job: once enabled, this rewrite remains active
	// if hooks change BUILDKITE_REPO, so later GitHub URLs use managed credentials.
	if e.skipRepositorySSHKeyscan {
		if err := e.configureHTTPSInsteadOfSSH(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) includePhase(phase string) bool {
	if len(e.Phases) == 0 {
		return true
	}
	return slices.Contains(e.Phases, phase)
}

// Cancel interrupts any running shell processes and causes the job to stop.
func (e *Executor) Cancel() error {
	// Closing e.cancelCh broadcasts to any goroutine receiving that the job is
	// being cancelled/stopped.
	// Double-closing a channel is a panic, so guard it with a bool and a mutex.
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	if e.cancelled {
		return errors.New("already cancelled")
	}
	e.cancelled = true
	e.shell.Env.Set("BUILDKITE_JOB_CANCELLED", "true")
	// If the agent dropped a timeout marker before signaling us, surface that
	// to the post-command hook as BUILDKITE_JOB_TIMED_OUT=true so users can
	// distinguish a job-level timeout from other cancellations.
	if path, ok := e.shell.Env.Get("BUILDKITE_AGENT_JOB_TIMEOUT_FILE"); ok && path != "" {
		if _, err := os.Stat(path); err == nil {
			e.shell.Env.Set("BUILDKITE_JOB_TIMED_OUT", "true")
		}
	}
	e.cancelledAt = time.Now()
	close(e.cancelCh)
	return nil
}

// remainingGracePeriod returns how much of the signal grace period is left. All
// work that runs after a cancellation shares one grace period, which starts
// when the job is cancelled.
func (e *Executor) remainingGracePeriod() time.Duration {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()

	if e.cancelledAt.IsZero() {
		return e.SignalGracePeriod
	}
	return e.SignalGracePeriod - time.Since(e.cancelledAt)
}

const (
	HookScopeAgent      = "agent"
	HookScopeRepository = "repository"
	HookScopePlugin     = "plugin"
)

type HookConfig struct {
	Name           string
	Scope          string
	Path           string
	Env            *env.Environment
	SpanAttributes map[string]string
	PluginName     string
	PluginIndex    *int

	// PluginID is the plugin's short name, such as docker-compose, for
	// program status record ids.
	PluginID string
}

// executeHook runs a hook script with the hookRunner
func (e *Executor) executeHook(ctx context.Context, hookCfg HookConfig) (retErr error) {
	id := hookStatusID(hookCfg)
	spanName := fmt.Sprintf("%s %s hook", hookCfg.Scope, hookCfg.Name)
	timingHook := api.JobTimingHook{Name: hookCfg.Name, Scope: hookCfg.Scope, PluginIndex: hookCfg.PluginIndex}
	span, ctx := tracetools.StartHookSpanFromContext(ctx, spanName, e.TracingBackend, timingHook)
	defer func() { tracetools.FinishWithError(span, retErr) }()
	if e.status != nil {
		span.SetAttributes(attribute.String("buildkite.program_status.id", id))
	}
	span.SetAttributes(
		attribute.String("hook.type", hookCfg.Scope),
		attribute.String("hook.name", hookCfg.Name),
		attribute.String("hook.command", hookCfg.Path),
	)
	for k, v := range hookCfg.SpanAttributes {
		span.SetAttributes(attribute.String(k, v))
	}
	defer e.outputSpan(ctx)()

	hookName := hookCfg.Scope
	if hookCfg.PluginName != "" {
		hookName += " " + hookCfg.PluginName
	}
	hookName += " " + hookCfg.Name

	// A command hook's failure is the command's failure, which CommandPhase
	// captures instead.
	if hookCfg.Name != "command" {
		defer func() { e.captureHookError(ctx, hookCfg, hookName, retErr) }()
	}

	if !osutil.FileExists(hookCfg.Path) {
		if e.Debug {
			e.shell.Commentf("Skipping %s hook, no script at \"%s\"", hookName, hookCfg.Path)
		}
		return nil
	}
	e.resetRecentOutput()

	// Record which command hook runs, so a failure is attributed to it rather
	// than to the step's command. Several plugins' command hooks can run, and
	// the last to run is the one that failed.
	if hookCfg.Name == "command" {
		e.commandHook = map[string]string{
			HookScopeAgent:      "The agent command hook",
			HookScopeRepository: "The repository command hook",
			HookScopePlugin:     fmt.Sprintf("The %s plugin's command hook", hookCfg.PluginName),
		}[hookCfg.Scope]
	}

	e.status.start(id, "Running "+hookName+" hook")
	defer func() { e.status.finish(id, retErr, "The "+hookName+" hook") }()
	// Release output held back at the end of the hook, whatever its type, so
	// it reaches this hook's section of the log.
	defer e.flushOutput()

	e.shell.Headerf("Running %s hook", hookName)

	hookType, err := hook.Type(hookCfg.Path)
	if err != nil {
		return fmt.Errorf("determining hook type for %q hook: %w", hookName, err)
	}

	switch hookType {
	case hook.TypeScript:
		if runtime.GOOS == "windows" {
			// We use shebangs to figure out how to run scripts, and Windows has no way to interpret a shebang
			// ie, on linux, we can just point the OS to a file of some sort and say "run that", and as part of that it will try to
			// read a shebang, and run the script using the interpreter specified. Windows can't do this, so we can't run scripts
			// directly on Windows

			// Potentially there's something that we could do with file extensions, but that's a bit of a minefield, and would
			// probably mean that we have to have a list of blessed hook runtimes on windows only... or something.

			// Regardless: not supported right now, or potentially ever.
			sheb, _ := shellscript.ShebangLine(hookCfg.Path) // we know this won't error because it must have a shebang to be a script

			err := fmt.Errorf(`when trying to run the hook at %q, the agent found that it was a script with a shebang that isn't for a shellscripting language - in this case, %q.
Hooks of this kind are unfortunately not supported on Windows, as we have no way of interpreting a shebang on Windows`, hookCfg.Path, sheb)
			return err
		}

		// It's a script, and we can rely on the OS to figure out how to run it (because we're not on windows), so run it
		// directly without wrapping
		if err := e.runUnwrappedHook(ctx, hookName, hookCfg); err != nil {
			return fmt.Errorf("running %q script hook: %w", hookName, err)
		}

		return nil
	case hook.TypeBinary:
		// It's a binary, so we'll just run it directly, no wrapping needed or possible
		if err := e.runUnwrappedHook(ctx, hookName, hookCfg); err != nil {
			return fmt.Errorf("running %q binary hook: %w", hookName, err)
		}

		return nil
	case hook.TypeShell:
		// It's definitely a shell script, wrap it so that we can snaffle the changed environment variables
		if err := e.runWrappedShellScriptHook(ctx, hookName, hookCfg); err != nil {
			return fmt.Errorf("running %q shell hook: %w", hookName, err)
		}

		return nil
	default:
		return fmt.Errorf("unknown hook type %q for %q hook", hookType, hookName)
	}
}

func (e *Executor) runUnwrappedHook(ctx context.Context, _ string, hookCfg HookConfig) error {
	environ := hookCfg.Env.Copy()

	environ.Set("BUILDKITE_HOOK_PHASE", hookCfg.Name)
	environ.Set("BUILDKITE_HOOK_PATH", hookCfg.Path)
	environ.Set("BUILDKITE_HOOK_SCOPE", hookCfg.Scope)

	err := e.shell.Command(hookCfg.Path).Run(ctx, shell.WithExtraEnv(environ), e.teeRecentOutput())
	// Store the last hook exit code for subsequent steps, matching wrapped shell hooks.
	e.shell.Env.Set("BUILDKITE_LAST_HOOK_EXIT_STATUS", strconv.Itoa(shell.ExitCode(err)))
	if err != nil {
		return err
	}
	// Passing an empty env changes through because in polyglot hook we can't detect
	// env change.
	// But we call this method anyway because a hook might use buildkite-agent env set to update environment.
	//
	// Unwrapped hooks can also request a working directory change via
	// `buildkite-agent workdir set`, which the Job API records as a pending
	// workdir. Consume it here and apply it via applyEnvironmentChanges (which
	// calls shell.Chdir). Once applied it persists in shell.wd, so subsequent
	// hooks and the command phase run in the new directory.
	changes := hook.EnvChanges{}
	if e.jobAPI != nil {
		if wd, ok := e.jobAPI.TakePendingWorkdir(); ok {
			changes = hook.EnvChangesForWorkdir(wd)
		}
	}
	e.applyEnvironmentChanges(changes)
	return nil
}

func logOpenedHookInfo(l shell.Logger, debug bool, hookName, path string) {
	switch {
	case runtime.GOOS == "linux":
		procPath, err := file.OpenedBy(l, debug, path)
		if err != nil {
			l.Errorf("The %s hook failed to run because it was already open. We couldn't find out what process had the hook open", hookName)
		} else {
			l.Errorf("The %s hook failed to run the %s process has the hook file open", hookName, procPath)
		}
	case osutil.FileExists("/dev/fd"):
		isOpened, err := file.IsOpened(l, debug, path)
		if err == nil {
			if isOpened {
				l.Errorf("The %s hook failed to run because it was opened by this buildkite-agent")
			} else {
				l.Errorf("The %s hook failed to run because it was opened by another process")
			}
			break
		}
		fallthrough
	default:
		l.Errorf("The %s hook failed to run because it was opened", hookName)
	}
}

func logMissingHookInfo(l shell.Logger, hookName, wrapperPath string) {
	// It's unlikely, but possible, that the script wrapper was spontaneously
	// deleted or corrupted (it's usually in /tmp, which is fair game).
	// A common setup error is to try to run a Bash hook in a container or other
	// environment without Bash (or Bash is not in the expected location).
	shebang, err := shellscript.ShebangLine(wrapperPath)
	if err != nil {
		// It's reasonable to assume the script wrapper was spontaneously
		// deleted, or had something equally horrible happen to it.
		l.Errorf("The %s hook failed to run - perhaps the wrapper script %q was spontaneously deleted", hookName, wrapperPath)
		return
	}
	interpreter := strings.TrimPrefix(shebang, "#!")
	if interpreter == "" {
		// Either the script never had a shebang, or the script was
		// spontaneously corrupted.
		// If it didn't have a shebang line, we defaulted to using Bash, and if
		// that's not present we already logged a warning.
		// If it was spontaneously corrupted, we should expect a different error
		// than ENOENT.
		return
	}
	l.Errorf("The %s hook failed to run - perhaps the script interpreter %q is missing", hookName, interpreter)
}

// hookExitError keeps the cause of a hook's exit, such as the signal that
// terminated it, behind the short message shown in the job log.
type hookExitError struct {
	message string
	err     error
}

func (e hookExitError) Error() string { return e.message }
func (e hookExitError) Unwrap() error { return e.err }

// flushOutput writes output that the program status writer and the redactors
// are holding back, such as the start of a possible secret at the end of a
// hook's output.
func (e *Executor) flushOutput() {
	if e.programStatus != nil {
		if err := e.programStatus.Flush(); err != nil {
			e.shell.Errorf("Error flushing program status writer: %v", err)
		}
	}
	if err := e.redactors.Flush(); err != nil {
		e.shell.Errorf("Error flushing redactors: %v", err)
	}
}

func (e *Executor) runWrappedShellScriptHook(ctx context.Context, hookName string, hookCfg HookConfig) error {
	script, err := hook.NewWrapper(ctx, hook.WithPath(hookCfg.Path))
	if err != nil {
		e.shell.Errorf("Error creating hook script: %v", err)
		return err
	}
	defer script.Close()

	cleanHookPath := hookCfg.Path

	// Show a relative path if we can
	if strings.HasPrefix(hookCfg.Path, e.shell.Getwd()) {
		var err error
		if cleanHookPath, err = filepath.Rel(e.shell.Getwd(), hookCfg.Path); err != nil {
			cleanHookPath = hookCfg.Path
		}
	}

	// Show the hook runner in debug, but the thing being run otherwise 💅🏻
	if e.Debug {
		e.shell.Commentf("A hook runner was written to %q with the following:", script.Path())
		e.shell.Promptf("%s", process.FormatCommand(script.Path(), nil))
	} else {
		e.shell.Promptf("%s", process.FormatCommand(cleanHookPath, []string{}))
	}

	err = func() error {
		script, err := e.shell.Script(script.Path(), e.HooksShell)
		if err != nil {
			return err
		}
		return script.Run(ctx, shell.ShowPrompt(false), shell.WithExtraEnv(hookCfg.Env), e.teeRecentOutput())
	}()
	if err != nil {
		exitCode := shell.ExitCode(err)
		e.shell.Env.Set("BUILDKITE_LAST_HOOK_EXIT_STATUS", strconv.Itoa(exitCode))

		// If the hook exited with a non-zero exit code, then we should pass that back to the executor
		// so it may inform the Buildkite API
		if shell.IsExitError(err) {
			return &shell.ExitError{
				Code: exitCode,
				Err:  hookExitError{message: fmt.Sprintf("the %s hook exited with status %d", hookName, exitCode), err: err},
			}
		}

		switch {
		case errors.Is(err, syscall.ETXTBSY):
			// If the underlying error is _still_ ETXTBSY
			// (after the retry within script.Run), then inspect the file
			// to see what process had it open for write, to log something helpful
			logOpenedHookInfo(e.shell.Logger, e.Debug, hookName, script.Path())

		case errors.Is(err, syscall.ENOENT):
			// Unfortunately the wrapping os.PathError's Path is always the
			// program we tried to exec, even if the missing file/directory was
			// actually the interpreter specified on the shebang line.
			// Try to figure out which part is missing from the wrapper.
			logMissingHookInfo(e.shell.Logger, hookName, script.Path())
		}

		return err
	}

	// Store the last hook exit code for subsequent steps
	e.shell.Env.Set("BUILDKITE_LAST_HOOK_EXIT_STATUS", "0")

	// Get changed environment
	changes, err := script.Changes()
	if err != nil {
		// Could not compute the changes in environment or working directory
		// for some reason...

		switch err.(type) {
		case *hook.ExitError:
			// ...because the hook called exit(), tsk we ignore any changes
			// since we can't discern them but continue on with the job
			break
		default:
			// ...because something else happened, report it and stop the job
			return fmt.Errorf("failed to get environment: %w", err)
		}
	} else {
		// Hook exited successfully (and not early!) We have an environment and
		// wd change we can apply to our subsequent phases
		e.applyEnvironmentChanges(changes)
	}

	return nil
}

// 1. Apply env changes -> e.shell.Env
// 2. Refresh executor config (e.shell.Env might change via Job API)
// 3. Log all changes.
func (e *Executor) applyEnvironmentChanges(changes hook.EnvChanges) {
	if afterWd, err := changes.GetAfterWd(); err == nil {
		if afterWd != e.shell.Getwd() {
			_ = e.shell.Chdir(afterWd)
		}
	}

	// Prevent any changes to vars that are protected even within the job.
	// This is a courtesy to hook/plugin authors that write a hook that mutates
	// an env var only to find out that the change has no effect, or perhaps
	// breaks the rest of the job.
	var protected []string
	for k := range changes.Diff.Keys {
		if env.IsProtectedFromWithinJob(k) || env.IsCheckoutLocked(k, e.CheckoutOverrideMode) {
			protected = append(protected, k)
			changes.Diff.Remove(k)
		}
	}
	if len(protected) > 0 {
		e.shell.Commentf("Changes to some env vars were blocked; the affected vars are: %v", protected)
	}

	e.shell.Env.Apply(changes.Diff)
	e.addOutputRedactors()

	// First, let see any of the environment variables are supposed
	// to change the job configuration at run time.
	// Note this func mutates/refreshes the ExecutorConfig too.
	executorConfigEnvChanges := e.ReadFromEnvironment(e.shell.Env)

	// If a hook, plugin, or the Job API just enabled LFS, ensure GIT_LFS_SKIP_SMUDGE
	// is set before checkout so LFS objects go through the controlled fetch/checkout
	// path rather than the automatic smudge filter. setUp handles the agent-config
	// and secret paths; this covers within-job sources that flip it afterward.
	if e.GitLFSEnabled {
		e.shell.Env.Set("GIT_LFS_SKIP_SMUDGE", "1")
	}

	// Print out the env vars that changed. As we go through each
	// one, we'll determine if it was a special environment variable
	// that has changed the executor configuration at runtime.
	//
	// If it's "special", we'll show the value it was changed to -
	// otherwise we'll hide it. Since we don't know if an
	// environment variable contains sensitive information (such as
	// THIRD_PARTY_API_KEY) we'll just not show any values for
	// anything not controlled by us.
	executorConfigEnvChangesLogged := make(map[string]bool)

	for k, v := range changes.Diff.Added {
		if _, ok := executorConfigEnvChanges[k]; ok {
			executorConfigEnvChangesLogged[k] = true
			e.shell.Commentf("%s is now %q", k, v)
		} else {
			e.shell.Commentf("%s added", k)
		}
	}
	for k, v := range changes.Diff.Changed {
		if _, ok := executorConfigEnvChanges[k]; ok {
			executorConfigEnvChangesLogged[k] = true
			e.shell.Commentf("%s was %q and is now %q", k, v.Old, v.New)
		} else {
			e.shell.Commentf("%s changed", k)
		}
	}
	for k, v := range changes.Diff.Removed {
		if _, ok := executorConfigEnvChanges[k]; ok {
			executorConfigEnvChangesLogged[k] = true
			e.shell.Commentf("%s is now %q", k, v)
		} else {
			e.shell.Commentf("%s removed", k)
		}
	}

	// When an env var is changed via buildkite-agent env set instead,
	// it might not appear in the script "changes".
	for k, v := range executorConfigEnvChanges {
		if !executorConfigEnvChangesLogged[k] {
			e.shell.Commentf("%s is now %q", k, v)
		}
	}
}

// Should be called whenever we updated our e.shell.Env.
func (e *Executor) addOutputRedactors() {
	// reset output redactors based on new environment variable values
	toRedact, short, err := redact.Vars(e.RedactedVars, e.shell.Env.DumpPairs())
	if err != nil {
		e.shell.OptionalWarningf("bad-redacted-vars", "Couldn't match environment variable names against redacted-vars: %v", err)
	}
	if len(short) > 0 {
		slices.Sort(short)
		e.shell.OptionalWarningf("short-redacted-vars", "Some variables have values below minimum length (%d bytes) and will not be redacted: %s", redact.LengthMin, strings.Join(short, ", "))
	}

	// This should probably be a reset rather than a mutate.
	// But does a particular string stop being a secret if we learn new secret strings?
	// For produence, we use Add.
	for _, pair := range toRedact {
		e.redactors.Add(pair.Value, redact.GoEscaped(pair.Value))
	}
}

func (e *Executor) hasGlobalHook(name string) bool {
	_, err := hook.Find(nil, e.HooksPath, name)
	if err == nil {
		return true
	}
	for _, additional := range e.AdditionalHooksPaths {
		_, err := hook.Find(nil, additional, name)
		if err == nil {
			return true
		}
	}
	return false
}

// find all matching paths for the specified hook
func (e *Executor) getAllGlobalHookPaths(name string) ([]string, error) {
	hooks := []string{}
	p, err := hook.Find(nil, e.HooksPath, name)
	if err != nil {
		if !os.IsNotExist(err) {
			return []string{}, err
		}
	} else {
		hooks = append(hooks, p)
	}

	for _, additional := range e.AdditionalHooksPaths {
		p, err = hook.Find(nil, additional, name)
		// as this is an additional hook, don't fail if there's a problem here
		if err == nil {
			hooks = append(hooks, p)
		}
	}

	return hooks, nil
}

// Executes a global hook if one exists
func (e *Executor) executeGlobalHook(ctx context.Context, name string) error {
	allHooks, err := e.getAllGlobalHookPaths(name)
	if err != nil {
		return nil
	}
	for _, h := range allHooks {
		err = e.executeHook(ctx, HookConfig{
			Scope: HookScopeAgent,
			Name:  name,
			Path:  h,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Returns the absolute path to a local hook, or os.ErrNotExist if none is found
func (e *Executor) localHookPath(name string) (string, error) {
	// A job can fail before checkout and still attempt pre-exit hooks.
	root := e.checkoutDir.root
	if root == nil {
		return "", os.ErrNotExist
	}

	// Prefer hooks in the working directory, but the original checkout remains
	// their boundary even if a hook changes BUILDKITE_BUILD_CHECKOUT_PATH.
	// Resolve both paths so symlink aliases (e.g. after cd -P) compare equally.
	checkoutPath, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", os.ErrNotExist
	}
	// Root.Name may be relative, while the shell's working directory is absolute.
	checkoutPath, err = filepath.Abs(checkoutPath)
	if err != nil {
		return "", os.ErrNotExist
	}
	workdir, err := filepath.EvalSymlinks(e.shell.Getwd())
	if err != nil {
		return "", os.ErrNotExist
	}
	rel, err := filepath.Rel(checkoutPath, workdir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", os.ErrNotExist
	}
	dir := filepath.Join(rel, ".buildkite", "hooks")
	// Keep lookup rooted so symlinks cannot escape the checkout.
	hookPath, err := hook.Find(root, dir, name)
	if !errors.Is(err, os.ErrNotExist) || rel == "." {
		return hookPath, err
	}

	// Preserve shared root hooks when the working directory has no matching hook.
	return hook.Find(root, filepath.Join(".buildkite", "hooks"), name)
}

func (e *Executor) hasLocalHook(name string) bool {
	_, err := e.localHookPath(name)
	return err == nil
}

// Executes a local hook
func (e *Executor) executeLocalHook(ctx context.Context, name string) error {
	localHookPath, err := e.localHookPath(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// If the hook doesn't exist, that's fine, we'll just skip it
			if e.Debug {
				e.shell.Commentf("Local hook %s doesn't exist: %s, skipping", name, err)
			}
			return nil
		}

		// This should not be possible under the current state of the code base
		// as hook.Find only returns os.ErrNotExist but that assumes implementation
		// details that could change in the future
		return err
	}

	// For high-security configs, we allow the disabling of local hooks.
	localHooksEnabled := e.LocalHooksEnabled

	// Allow hooks to disable local hooks by setting BUILDKITE_NO_LOCAL_HOOKS=true
	noLocalHooks, _ := e.shell.Env.Get("BUILDKITE_NO_LOCAL_HOOKS")
	if noLocalHooks == "true" || noLocalHooks == "1" {
		localHooksEnabled = false
	}

	if !localHooksEnabled {
		// Say which setting disabled local hooks, since only the step's
		// environment can be changed from the repository.
		disabledBy, fix := "BUILDKITE_NO_LOCAL_HOOKS", "Remove BUILDKITE_NO_LOCAL_HOOKS from the job's environment, or remove the hook from the repository."
		if !e.LocalHooksEnabled {
			disabledBy, fix = "the agent's --no-local-hooks option", "Remove the hook from the repository, or run the step on agents that allow local hooks."
		}
		relPath, _ := filepath.Rel(e.shell.Env.GetString("BUILDKITE_BUILD_CHECKOUT_PATH", ""), localHookPath)
		captureJobError(ctx, e.shell, "buildkite.local_hook_rejected", jobapi.CapturedErrorMessage(
			fmt.Sprintf("The repository has a %s hook at %s, but %s disables local hooks, so the job failed. %s", name, filepath.ToSlash(relPath), disabledBy, fix),
			fmt.Sprintf("The repository has a %s hook, but %s disables local hooks, so the job failed. %s", name, disabledBy, fix)))
		return localHookRefusedError{path: localHookPath}
	}

	return e.executeHook(ctx, HookConfig{
		Scope: HookScopeRepository,
		Name:  name,
		Path:  localHookPath,
	})
}

// localHookRefusedError is returned for a repository hook the agent refused
// to run because local hooks are disabled. The refusal is captured where it
// happens, so it is not captured again as a failure of the command.
type localHookRefusedError struct{ path string }

func (e localHookRefusedError) Error() string {
	return fmt.Sprintf("refusing to run %s, local hooks are disabled", e.path)
}

var badCharsRE = regexp.MustCompile("[[:^alnum:]]")

func dirForAgentName(agentName string) string {
	return badCharsRE.ReplaceAllString(agentName, "-")
}

func dirForRepository(repository string) string {
	return badCharsRE.ReplaceAllString(repository, "-")
}

// setUp is run before all the phases run. It's responsible for initializing the
// job environment
func (e *Executor) setUp(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "environment", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()
	defer e.outputSpan(ctx)()

	// Add the $BUILDKITE_BIN_PATH to the $PATH if we've been given one
	if e.BinPath != "" {
		path, _ := e.shell.Env.Get("PATH")
		// BinPath goes last so we don't disturb other tools
		e.shell.Env.Set("PATH", fmt.Sprintf("%s%c%s", path, os.PathListSeparator, e.BinPath))
	}

	// Set a BUILDKITE_BUILD_CHECKOUT_PATH unless one exists already. We do this here
	// so that the environment will have a checkout path to work with
	if _, exists := e.shell.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH"); !exists {
		if e.BuildPath == "" {
			return fmt.Errorf("must set either a BUILDKITE_BUILD_PATH or a BUILDKITE_BUILD_CHECKOUT_PATH")
		}
		e.shell.Env.Set("BUILDKITE_BUILD_CHECKOUT_PATH",
			filepath.Join(e.BuildPath, dirForAgentName(e.AgentName), e.OrganizationSlug, e.PipelineSlug))
	}

	// The job runner sets BUILDKITE_IGNORED_ENV with any keys that were ignored
	// or overwritten. This shows a warning to the user so they don't get confused
	// when their environment changes don't seem to do anything
	if ignored, _ := e.shell.Env.Get("BUILDKITE_IGNORED_ENV"); ignored != "" {
		e.shell.Headerf("Detected protected environment variables")
		e.shell.Commentf("Your pipeline environment has protected environment variables set. " +
			"These can only be set via hooks, plugins or the agent configuration.")

		for name := range strings.SplitSeq(ignored, ",") {
			if e.CheckoutOverrideMode == env.CheckoutOverrideLimited && env.IsCloneOrFetchFlags(name) {
				e.shell.Warningf("Ignored %s: limited mode accepts --depth=N (N > 0), --filter=blob:none and --filter=tree:0 in any combination. Agent settings take precedence.", name)
				continue
			}
			e.shell.Warningf("Ignored %s", name)
		}

		e.shell.Printf("^^^ +++")
	}

	if e.Debug {
		e.shell.Headerf("Buildkite environment variables")
		for _, envar := range e.shell.Env.ToSlice() {
			if strings.HasPrefix(envar, "BUILDKITE") || strings.HasPrefix(envar, "CI") || strings.HasPrefix(envar, "PATH") {
				e.shell.Printf("%s", formatDebugEnvironmentVariable(envar))
			}
		}
	}

	// Disable any interactive Git/SSH prompting
	e.shell.Env.Set("GIT_TERMINAL_PROMPT", "0")

	// Configure SSH to automatically accept new host keys (TOFU - Trust On First Use)
	// This replaces the previous ssh-keyscan approach with a simpler mechanism that
	// achieves the same security model: accept new hosts, reject changed keys.
	e.configureSSHKeyChecking(e.SSHKeyscan)

	// Fetch and set secrets before environment hook execution
	if e.Secrets != "" {
		if err := e.fetchAndSetSecrets(ctx); err != nil {
			return fmt.Errorf("failed to fetch secrets for job: %w", err)
		}
		// fetchAndSetSecrets only writes to e.shell.Env. Refresh the executor
		// config so a checkout-scoped var a secret is allowed to set (none mode)
		// reaches the checkout phase, which reads struct fields like e.GitCloneFlags
		// rather than the env. With no environment/plugin hook nothing else triggers
		// a refresh before checkout. Discard the returned changes: fetchAndSetSecrets
		// already announces each secret by name, and we must not echo secret-backed
		// values into the log even redacted (that would rely on the redactor never
		// missing an escaping, the exact failure mode being hardened against).
		e.ReadFromEnvironment(e.shell.Env)
	}

	// Suppress automatic LFS smudge only when LFS is enabled, so the checkout
	// phase can materialise objects explicitly; otherwise git's default applies.
	// After the secret refresh above so a secret that enables LFS is honoured here
	// rather than leaving smudge on for the plain checkout.
	if e.GitLFSEnabled {
		e.shell.Env.Set("GIT_LFS_SKIP_SMUDGE", "1")
	}

	// It's important to do this before checking out plugins, in case you want
	// to use the global environment hook to whitelist the plugins that are
	// allowed to be used.
	return e.executeGlobalHook(ctx, "environment")
}

func formatDebugEnvironmentVariable(envar string) string {
	name, value, ok := strings.Cut(envar, "=")
	if !ok {
		return strings.ReplaceAll(envar, "\n", "\\n")
	}
	switch name {
	case "BUILDKITE_AGENT_ACCESS_TOKEN":
		value = "******************"
	case "BUILDKITE_REPO", "BUILDKITE_GIT_REMOTE_MIRROR_URL":
		value = redact.URLCredentials(value)
	}
	return name + "=" + strings.ReplaceAll(value, "\n", "\\n")
}

// fetchAndSetSecrets handles secrets fetching and processing directly
func (e *Executor) fetchAndSetSecrets(ctx context.Context) error {
	if e.Secrets == "" {
		return nil // No secrets to process
	}

	// Parse secrets from JSON using the pipeline.Secret type
	var pipelineSecrets []*pipeline.Secret
	if err := json.Unmarshal([]byte(e.Secrets), &pipelineSecrets); err != nil {
		return fmt.Errorf("failed to parse secrets JSON: %w", err)
	}

	if len(pipelineSecrets) == 0 {
		return nil // No secrets to process
	}

	e.shell.Headerf("Preparing secrets")

	// Validate destinations before fetching any secrets. An empty destination
	// still means fetch for redaction only.
	keys := make([]string, len(pipelineSecrets))
	for i, ps := range pipelineSecrets {
		if name := ps.EnvironmentVariable; name != "" && !env.ValidName(name) {
			err := fmt.Errorf("secret %q has an invalid environment_variable name: names cannot contain '=', NUL, or line breaks", ps.Key)
			message := jobapi.CapturedErrorMessage(err.Error(), "A secret has an invalid environment_variable name. Use a name without '=', NUL, or line breaks.")
			captureJobError(ctx, e.shell, "buildkite.secret_environment_variable_invalid", message)
			return err
		}
		keys[i] = ps.Key
	}

	// Create API client for fetching secrets.
	secretLogger := logger.NewBuffer()
	apiClient := api.NewClient(secretLogger, api.Config{
		Endpoint: e.shell.Env.GetString("BUILDKITE_AGENT_ENDPOINT", ""),
		Token:    e.shell.Env.GetString("BUILDKITE_AGENT_ACCESS_TOKEN", ""),
	})

	// Fetch all secrets
	fetchedSecrets, errs := secrets.FetchSecrets(ctx, secretLogger, apiClient, e.JobID, keys, 10)
	if len(errs) > 0 {
		var errorMsg strings.Builder
		for _, err := range errs {
			fmt.Fprintf(&errorMsg, "\n   %s", err)
		}
		failedKeys, detail := secrets.DescribeFetchErrors("Could not fetch these secrets for the job:", errs)
		fallback := "Could not fetch the job's secrets. " + secrets.FetchErrorFix
		if len(failedKeys) > 0 {
			fallback = fmt.Sprintf("Could not fetch these secrets for the job: %s. %s", secrets.ListKeys(failedKeys, 5), secrets.FetchErrorFix)
		}
		captureJobError(ctx, e.shell, "buildkite.secrets_fetch_failed", jobapi.CapturedErrorMessage(detail, fallback))
		return errors.New(errorMsg.String())
	}

	secretValuesByKey := make(map[string]string, len(fetchedSecrets))
	for _, fetchedSecret := range fetchedSecrets {
		secretValuesByKey[fetchedSecret.Key] = fetchedSecret.Value
	}

	// Set environment variables and register for redaction
	for _, pipelineSecret := range pipelineSecrets {
		if secretValue, exists := secretValuesByKey[pipelineSecret.Key]; exists {
			// Always register the secret value for redaction regardless of env var setting
			e.redactors.Add(secretValue, redact.GoEscaped(secretValue))

			// Set the environment variable only if environment_variable is specified and non-nil
			if pipelineSecret.EnvironmentVariable != "" {
				// Check if the environment variable is protected
				var rejected error
				switch {
				case env.IsProtected(pipelineSecret.EnvironmentVariable):
					rejected = fmt.Errorf("secret %q cannot set protected environment variable %q", pipelineSecret.Key, pipelineSecret.EnvironmentVariable)
				case env.MatchesProtectedEnv(pipelineSecret.EnvironmentVariable, e.ProtectedEnvPatterns):
					rejected = fmt.Errorf("secret %q cannot set environment variable %q protected by --protected-environment-variables or --protect-dangerous-git-environment-variables", pipelineSecret.Key, pipelineSecret.EnvironmentVariable)
				case env.IsCheckoutLockedForSecrets(pipelineSecret.EnvironmentVariable, e.CheckoutOverrideMode):
					rejected = fmt.Errorf("secret %q cannot set checkout-locked environment variable %q while BUILDKITE_CHECKOUT_OVERRIDE_MODE=%s", pipelineSecret.Key, pipelineSecret.EnvironmentVariable, e.CheckoutOverrideMode)
				}
				if rejected != nil {
					message := jobapi.CapturedErrorMessage(rejected.Error()+". Map the secret to a different environment_variable in the step.", "A secret cannot set this protected or checkout-locked environment variable. Map it to a different environment_variable in the step.")
					captureJobError(ctx, e.shell, "buildkite.secret_environment_variable_rejected", message)
					return rejected
				}

				var alreadySet bool
				_, alreadySet = e.shell.Env.Get(pipelineSecret.EnvironmentVariable)

				e.shell.Env.Set(pipelineSecret.EnvironmentVariable, secretValue)

				if alreadySet {
					e.shell.Commentf("Secret %s added as environment variable %s (overwritten)", pipelineSecret.Key, pipelineSecret.EnvironmentVariable)
				} else {
					e.shell.Commentf("Secret %s added as environment variable %s", pipelineSecret.Key, pipelineSecret.EnvironmentVariable)
				}
			}
		}
	}

	return nil
}

// tearDown is called before the executor exits, even on error
func (e *Executor) tearDown(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "pre-exit", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()
	defer e.outputSpan(ctx)()

	// In vanilla agent usage, there's always a command phase.
	// But over in agent-stack-k8s, which splits the agent phases among
	// containers (the checkout phase happens in a separate container to the
	// command phase), the two phases have different environments.
	// Unfortunately pre-exit hooks are often not written with this split in
	// mind.
	if e.includePhase("command") {
		if experiments.IsEnabled(ctx, experiments.LegacyPostHookOrder) {
			// Legacy order = same order as pre-checkout
			if err := e.executeHooksForward(ctx, "pre-exit"); err != nil {
				return err
			}
		} else {
			// Modern order = reverse, to make composition easier
			if err := e.executeHooksReverse(ctx, "pre-exit"); err != nil {
				return err
			}
		}
	}

	for _, dir := range e.cleanupDirs {
		if err := os.RemoveAll(dir); err != nil {
			e.shell.Warningf("Failed to remove dir %s: %v", dir, err)
		}
	}

	return nil
}

// runPreCommandHooks runs the pre-command hooks and adds tracing spans.
func (e *Executor) runPreCommandHooks(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "pre-command", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()

	return e.executeHooksForward(ctx, "pre-command")
}

// runCommand runs the command and adds tracing spans.
func (e *Executor) runCommand(ctx context.Context) error {
	// There can only be one command hook, so we check them in order of plugin, local
	switch {
	case e.hasPluginHook("command"):
		return e.executePluginHook(ctx, "command", e.pluginCheckouts)
	case e.hasLocalHook("command"):
		return e.executeLocalHook(ctx, "command")
	case e.hasGlobalHook("command"):
		return e.executeGlobalHook(ctx, "command")
	default:
		return e.defaultCommandPhase(ctx)
	}
}

// runPostCommandHooks runs the post-command hooks and adds tracing spans.
func (e *Executor) runPostCommandHooks(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "post-command", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()

	if experiments.IsEnabled(ctx, experiments.LegacyPostHookOrder) {
		// Legacy order = same order as pre-checkout
		if err := e.executeHooksForward(ctx, "post-command"); err != nil {
			return err
		}
	} else {
		// Modern order = reverse, to make composition easier
		if err := e.executeHooksReverse(ctx, "post-command"); err != nil {
			return err
		}
	}
	return nil
}

// CommandPhase determines how to run the build, and then runs it
func (e *Executor) CommandPhase(ctx context.Context) (hookErr, commandErr error) {
	var preCommandErr error

	span, ctx := tracetools.StartSpanFromContext(ctx, "command", e.TracingBackend)
	if e.status != nil {
		span.SetAttributes(attribute.String("buildkite.program_status.id", commandStatusID))
	}
	defer func() {
		if hookErr != nil {
			tracetools.FinishWithError(span, hookErr)
		} else {
			tracetools.FinishWithError(span, commandErr)
		}
	}()
	defer e.outputSpan(ctx)()

	// Run postCommandHooks, even if there is an error from the command, but not if there is an
	// error from the pre-command hooks. Note: any post-command hook error will be returned.
	defer func() {
		if preCommandErr != nil {
			return
		}
		// Because post-command hooks are often used for post-job cleanup, they
		// can run during the grace period.
		graceCtx, cancel := WithGracePeriod(ctx, e.remainingGracePeriod)
		defer cancel()
		hookErr = e.runPostCommandHooks(graceCtx)
	}()

	// Run pre-command hooks
	if preCommandErr = e.runPreCommandHooks(ctx); preCommandErr != nil {
		return preCommandErr, nil
	}

	if e.GitCommitVerification == GitCommitVerificationFailClosed && !e.commitVerified {
		preCommandErr = fmt.Errorf("%w: fail-closed mode requires successful verification in the checkout phase", ErrCommitVerificationUnavailable)
		captureCheckoutError(ctx, e.shell, preCommandErr)
		return preCommandErr, nil
	}

	// Run the command
	e.status.start(commandStatusID, "Running the command")
	commandErr = e.runCommand(ctx)
	e.status.finish(commandStatusID, commandErr, "The command")

	// Save the command exit status to the env so hooks + plugins can access it. If there is no
	// error this will be zero. It's used to set the exit code later, so it's important
	e.shell.Env.Set(
		"BUILDKITE_COMMAND_EXIT_STATUS",
		strconv.Itoa(shell.ExitCode(commandErr)),
	)

	// Exit early if there was no error
	if commandErr == nil {
		return nil, nil
	}

	// Expand the job log header from the command to surface the error
	e.shell.Printf("^^^ +++")

	e.captureCommandError(ctx, commandErr)

	isExitError := shell.IsExitError(commandErr)
	isExitSignaled := shell.IsExitSignaled(commandErr)

	switch {
	case isExitError && isExitSignaled:
		e.shell.Errorf("The command was interrupted by a signal: %v", commandErr)
		return nil, commandErr

	case isExitError && !isExitSignaled:
		e.shell.Errorf("The command exited with status %d", shell.ExitCode(commandErr))
		return nil, commandErr

	default:
		e.shell.Errorf("%s", commandErr)

		// error is not an exit error, we don't want to return it
		return nil, nil
	}
}

var (
	errNoCommand                = errors.New("the command phase has no `command` to execute; provide a `command` field in your step configuration or define a `command` hook in a step plugin, your repository `.buildkite/hooks`, or the agent `hooks-path`")
	errCommandEvalDisabled      = errors.New("this agent is not allowed to evaluate console commands; to allow this, re-run the agent without the `--no-command-eval` option or specify a script within your repository to run instead (such as scripts/test.sh)")
	errCommandOutsideRepository = errors.New("this agent is only allowed to run scripts within your repository; to allow this, re-run the agent without the `--no-command-eval` option or specify a script within your repository to run instead (such as scripts/test.sh)")
)

// defaultCommandPhase is executed if there is no global or plugin command hook
func (e *Executor) defaultCommandPhase(ctx context.Context) (retErr error) {
	span, ctx := tracetools.StartSpanFromContext(ctx, "default command hook", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, retErr) }()
	span.SetAttributes(
		attribute.String("hook.name", "command"),
		attribute.String("hook.type", "default"),
	)
	defer e.outputSpan(ctx)()

	// Flush held output before the OTLP span restore above runs, so any
	// withheld bytes are released and attributed to this span.
	defer e.flushOutput()

	e.resetRecentOutput()

	// Make sure we actually have a command to run
	if strings.TrimSpace(e.Command) == "" {
		return errNoCommand
	}

	scriptFileName := strings.ReplaceAll(e.Command, "\n", "")
	pathToCommand, err := filepath.Abs(filepath.Join(e.shell.Getwd(), scriptFileName))
	commandIsScript := err == nil && osutil.FileExists(pathToCommand)
	span.SetAttributes(attribute.String("hook.command", pathToCommand))

	// If the command isn't a script, then it's something we need
	// to eval. But before we even try running it, we should double
	// check that the agent is allowed to eval commands.
	if !commandIsScript && !e.CommandEval {
		e.shell.Commentf("No such file: \"%s\"", scriptFileName)
		return errCommandEvalDisabled
	}

	// Also make sure that the script we've resolved is definitely within this
	// repository checkout and isn't elsewhere on the system.
	if commandIsScript && !e.CommandEval && !strings.HasPrefix(pathToCommand, e.shell.Getwd()+string(os.PathSeparator)) {
		e.shell.Commentf("No such file: \"%s\"", scriptFileName)
		return errCommandOutsideRepository
	}

	var cmdToExec string

	// The interpreter gets parsed based on the operating system
	interpreter, err := shellwords.Split(e.Shell)
	if err != nil {
		return fmt.Errorf("failed to split shell (%q) into tokens: %w", e.Shell, err)
	}

	if len(interpreter) == 0 {
		return fmt.Errorf("no shell set for job")
	}

	// Windows CMD.EXE is horrible and can't handle newline delimited commands. We write
	// a batch script so that it works, but we don't like it
	if strings.ToUpper(filepath.Base(interpreter[0])) == "CMD.EXE" {
		batchScript, err := e.writeBatchScript(e.Command)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(batchScript) }()

		e.shell.Headerf("Running batch script")
		if e.Debug {
			contents, err := os.ReadFile(batchScript)
			if err != nil {
				return err
			}
			e.shell.Commentf("Wrote batch script %s\n%s", batchScript, contents)
		}

		cmdToExec = batchScript
	} else if commandIsScript {
		// If we're running without CommandEval, the usual reason is we're
		// trying to protect the agent from malicious activity from outside
		// (including from the master).
		//
		// Because without this guard, we'll try to make the named file +x,
		// and then attempt to run it, irrespective of any git attributes,
		// should the queue source/master be compromised, this then becomes a
		// vector through which a no-command-eval agent could potentially be
		// made to run code not desired or vetted by the operator.
		//
		// Such undesired payloads could be delivered by hiding that payload in
		// non-executable objects in the repo (such as through partial shell
		// fragments, or other material not intended to be run on its own),
		// or by obfuscating binary executable code into other types of binaries.
		//
		// This also closes the risk factor with agents where you
		// may have a dangerous script committed, but not executable (maybe
		// because it's part of a deployment process), but you don't want that
		// script to ever be executed on the buildkite agent itself!  With
		// command-eval agents, such risks are everpresent since the master
		// can tell the agent to do anything anyway, but no-command-eval agents
		// shouldn't be vulnerable to this!
		if e.CommandEval {
			// Make script executable
			if err = osutil.ChmodExecutable(pathToCommand); err != nil {
				e.shell.Warningf("Error marking script %q as executable: %v", pathToCommand, err)
				return err
			}
		}

		// Make the path relative to the shell working dir
		scriptPath, err := filepath.Rel(e.shell.Getwd(), pathToCommand)
		if err != nil {
			return err
		}

		e.shell.Headerf("Running script")
		cmdToExec = fmt.Sprintf(".%c%s", os.PathSeparator, scriptPath)
	} else {
		e.shell.Headerf("Running commands")
		cmdToExec = e.Command
	}

	var cmd []string
	cmd = append(cmd, interpreter...)
	cmd = append(cmd, cmdToExec)

	if e.Debug {
		e.shell.Promptf("%s", process.FormatCommand(cmd[0], cmd[1:]))
	} else {
		e.shell.Promptf("%s", cmdToExec)
	}

	err = e.shell.Command(cmd[0], cmd[1:]...).Run(ctx, shell.ShowPrompt(false), e.teeRecentOutput())
	return err
}

/*
If line is another batch script, it should be prefixed with `call ` so that
the second batch script doesn’t early exit our calling script.

See https://www.robvanderwoude.com/call.php
*/
func shouldCallBatchLine(line string) bool {
	// "  	gubiwargiub.bat /S  /e -e foo"
	// "    "

	/*
		1. Trim leading whitespace characters
		2. Split on whitespace into an array
		3. Take the first element
		4. If element ends in .bat or .cmd (case insensitive), the line should be prefixed, else not.
	*/

	trim := strings.TrimSpace(line) // string

	elements := strings.Fields(trim) // []string

	if len(elements) < 1 {
		return false
	}

	first := strings.ToLower(elements[0]) // string

	return (strings.HasSuffix(first, ".bat") || strings.HasSuffix(first, ".cmd"))
}

func (e *Executor) writeBatchScript(cmd string) (string, error) {
	scriptFile, err := tempfile.New(tempfile.WithName("buildkite-script.bat"), tempfile.KeepingExtension())
	if err != nil {
		return "", err
	}

	scriptContents := []string{"@echo off"}

	for line := range strings.SplitSeq(cmd, "\n") {
		if line != "" {
			if shouldCallBatchLine(line) {
				scriptContents = append(scriptContents, "call "+line)
			} else {
				scriptContents = append(scriptContents, line)
			}
			scriptContents = append(scriptContents, "if %errorlevel% neq 0 exit /b %errorlevel%")
		}
	}

	_, err = io.WriteString(scriptFile, strings.Join(scriptContents, "\n"))
	if err != nil {
		_ = scriptFile.Close()
		return "", err
	}

	if err := scriptFile.Close(); err != nil {
		return "", err
	}

	return scriptFile.Name(), nil
}

// setupRedactors creates new stdout and [shell.Logger] to use for a new shell,
// that write to stdout and stderr respectively, each via a [replacer.Replacer]
// set up as a secret redactor. References to the redactors are retained in
// e.redactors so they can be updated with new secrets.
//
// Pictorally:
//
//	(returned io.Writer) == redactor 1 -> stdout
//
// and
//
//	(returned *shell.WriterLogger) -> redactor 2 -> stderr
func (e *Executor) setupRedactors(log shell.Logger, environ *env.Environment, stdout, stderr io.Writer) (io.Writer, *shell.WriterLogger) {
	varsToRedact, short, err := redact.Vars(e.RedactedVars, environ.DumpPairs())
	if err != nil {
		log.OptionalWarningf("bad-redacted-vars", "Couldn't match environment variable names against redacted-vars: %v", err)
	}
	if len(short) > 0 {
		slices.Sort(short)
		log.OptionalWarningf("short-redacted-vars", "Some variables have values below minimum length (%d bytes) and will not be redacted: %s", redact.LengthMin, strings.Join(short, ", "))
	}

	if e.Debug {
		log.Commentf("Enabling output redaction for values from environment variables matching: %v", e.RedactedVars)
	}

	needles := make([]string, 0, len(varsToRedact))
	for _, pair := range varsToRedact {
		needles = append(needles, pair.Value)
	}
	needles = redact.AppendGoEscaped(needles)

	// As well as the known values above, redact anything that looks like a
	// Buildkite-issued token. Some tokens are never in the job environment
	// (e.g. the job acquisition token, which is only in the agent's command
	// line) but can still end up in the log, e.g. via `ps`.
	tokenPrefixes := redact.TokenPrefixes()

	// Child-process output writes through this redactor into stdoutTee, whose
	// primary sink is stdout. When OTLP job logging is enabled, a secondary
	// sink is attached so the same already-redacted output is mirrored into
	// the OTLP exporter.
	e.stdoutTee = &teeWriter{primary: stdout}
	stdoutRedactor := replacer.New(e.stdoutTee, needles, redact.Redacted)
	stdoutRedactor.AddPrefixes(tokenPrefixes...)
	e.redactors.Append(stdoutRedactor)
	// Captured errors include the end of a failed command's output. Redact it
	// as a whole stream, with the same needles as the job log, before
	// keeping only its end.
	e.outputTailRedactor = replacer.New(&e.outputTail, needles, redact.Redacted)
	e.outputTailRedactor.AddPrefixes(tokenPrefixes...)
	e.redactors.Append(e.outputTailRedactor)
	// The shell logger writes through this redactor into stderrTee, whose
	// primary sink is stderr. When OTLP job logging is enabled, a secondary
	// sink is attached so the same already-redacted control output is mirrored
	// into the OTLP exporter.
	e.stderrTee = &teeWriter{primary: stderr}
	loggerRedactor := replacer.New(e.stderrTee, needles, redact.Redacted)
	loggerRedactor.AddPrefixes(tokenPrefixes...)
	e.redactors.Append(loggerRedactor)

	logger := shell.NewWriterLogger(loggerRedactor, true, e.DisabledWarnings)
	return stdoutRedactor, logger
}
