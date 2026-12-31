package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/core"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/job/hook"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/agent/v4/kubernetes"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/metrics"
	"github.com/buildkite/agent/v4/status"
	"github.com/buildkite/go-pipeline"
)

const (
	// Think very carefully about adding new signal reasons. If you must add a new signal reason, it must also be added to
	// the Job::Event::SignalReason enum in the rails app.
	//
	// They are meant to represent the reason a job was stopped, but they've also been used to
	// represent the reason a job wasn't started at all. This is fine but we don't want to pile more
	// on as customers catch these signal reasons when configuring retry attempts. When we add more
	// signal reasons we force customers to update their retry configurations to catch the new signal
	// reasons.
	//
	// We should consider adding new fields 'not_run_reason' and 'not_run_details' instead of adding
	// more signal reasons.

	// SignalReasonAgentRefused is used when the agent refused to run the job, e.g. due to a failed `pre-bootstrap` hook,
	// or a failed allowlist validation.
	SignalReasonAgentRefused = "agent_refused"

	// SignalReasonAgentStop is used when the agent is stopping, e.g. due to a pending host shutdown or EC2 spot instance termination.
	SignalReasonAgentStop = "agent_stop"

	// SignalReasonCancel is used when the job was cancelled via the Buildkite web UI.
	SignalReasonCancel = "cancel"

	// SignalReasonSignatureRejected is used when the job was signed with a signature that could not be verified, either
	// because the signature is invalid, or because the agent does not have the verification key.
	SignalReasonSignatureRejected = "signature_rejected"

	// SignalReasonProcessRunError is used when the process to run the bootstrap script failed to run, e.g. due to a
	// missing executable, or a permission error
	SignalReasonProcessRunError = "process_run_error"

	// SignalReasonStackError is used when the job was stopped due to a stack error, eg because in Kubernetes the pod running
	// could not be launched. This signal reason is not used directly by the agent, but is used by the agent-stack-kubernetes
	// to signal that the job was not run due to a stack error.
	SignalReasonStackError = "stack_error"
)

type missingKeyError struct {
	signature string
}

func (e *missingKeyError) Error() string {
	return fmt.Sprintf("job was signed with signature %q, but no verification key was provided", e.signature)
}

// Run runs the job.
func (r *JobRunner) Run(ctx context.Context, ignoreAgentInDispatches *bool) (err error) {
	defer r.removeTimingFile()
	if r.dockerContextDir != "" {
		defer func() {
			if err := os.RemoveAll(r.dockerContextDir); err != nil {
				r.agentLogger.Warnf("Error removing Docker job context: %v", err)
			}
		}()
	}
	if r.cancelled.Load() {
		return errors.New("job already cancelled before running")
	}

	r.agentLogger.Infof("Starting job at %s", r.conf.Job.URL())

	ctx, done := status.AddItem(ctx, "Job Runner", "", nil)
	defer done()

	r.startedAt = time.Now()

	// Start the build in the Buildkite Agent API. This is the first thing
	// we do so if it fails, we don't have to worry about cleaning things
	// up like started log streamer workers, and so on.
	if err := r.client.StartJob(ctx, r.conf.Job, r.startedAt); err != nil {
		return err
	}

	// If this agent successfully grabs the job from the API, publish metric for
	// how long this job was in the queue for, if we can calculate that
	if r.conf.Job.RunnableAt != "" {
		runnableAt, err := time.Parse(time.RFC3339Nano, r.conf.Job.RunnableAt)
		if err != nil {
			r.agentLogger.Errorf("Metric submission failed to parse %s", r.conf.Job.RunnableAt)
		} else {
			r.conf.MetricsScope.Timing("queue.duration", r.startedAt.Sub(runnableAt))
		}
	}

	// Start the log streamer. Launches multiple goroutines.
	if err := r.logStreamer.Start(ctx); err != nil {
		return err
	}

	// Default exit status is no exit status
	exit := core.ProcessExit{}

	var logProducer, statusChecker sync.WaitGroup
	var postBootstrapHook string

	// Set up a child context for helper goroutines related to running the job.
	cctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		// Use the parent context so stopping the helpers does not cancel the flush.
		r.cleanup(ctx, &logProducer, &statusChecker, exit, ignoreAgentInDispatches, postBootstrapHook)

		// In acquire-job mode, we want to return any failed exit code so that
		// the program can exit with the same code.
		if r.conf.AgentConfiguration.AcquireJob != "" && exit.Status != 0 {
			// Use errors.Join to return both this exit, and whatever err may
			// be being returned already.
			err = errors.Join(exit, err)
		}
	}()

	job := r.conf.Job

	if len(job.Warnings) > 0 {
		_, _ = fmt.Fprintln(r.jobLogs, "+++ ⚠️ Warnings from Buildkite")
		for _, w := range job.Warnings {
			_, _ = fmt.Fprintln(r.jobLogs, w.Message)
		}
	}

	// Refuse before signature verification or allowlists look at the env,
	// since neither can make sense of an env that failed to normalize.
	if r.jobEnvError != nil {
		err := fmt.Errorf("invalid job environment: %w", r.jobEnvError)
		_, _ = fmt.Fprintln(r.jobLogs, err.Error())
		r.agentLogger.Errorf("%v", err)

		exit.Status = -1
		exit.SignalReason = SignalReasonAgentRefused
		return nil
	}

	if r.conf.JWKS == nil && job.Step.Signature != nil {
		r.verificationFailureLogs(
			VerificationBehaviourBlock,
			fmt.Errorf("cannot verify signature. JWK for pipeline verification is not configured"),
		)

		if r.VerificationFailureBehavior == VerificationBehaviourBlock {
			r.captureJobError(ctx, "buildkite.job_signature_rejected",
				"This agent rejected the job because its step is signed, but the agent has no verification key (--verification-jwks-file). Run the step on agents that verify signatures, or configure this agent's verification key.")
			exit.Status = -1
			exit.SignalReason = SignalReasonSignatureRejected
			return nil
		}
	}

	if r.conf.JWKS != nil {
		ise := &invalidSignatureError{}
		switch err := r.verifyJob(ctx, r.conf.JWKS); {
		case errors.Is(err, ErrNoSignature) || errors.As(err, &ise):
			r.verificationFailureLogs(r.VerificationFailureBehavior, err)
			if r.VerificationFailureBehavior == VerificationBehaviourBlock {
				switch {
				case errors.Is(err, ErrNoSignature):
					r.captureJobError(ctx, "buildkite.job_signature_rejected",
						"This agent rejected the job because it only runs signed jobs, and the step has no signature. Sign the pipeline when uploading it, for example with `buildkite-agent pipeline upload --jwks-file`, or run the step on agents that do not require signatures.")
				case errors.Is(err, ErrInvalidJob):
					r.captureJobError(ctx, "buildkite.job_signature_rejected",
						"This agent rejected the job because the job no longer matches its signed step, for example a different command, environment, plugins, or matrix values. Re-upload the pipeline to sign the step again, and avoid changing signed fields after upload.")
				default:
					r.captureJobError(ctx, "buildkite.job_signature_rejected",
						"This agent rejected the job because the step's signature does not verify with any of the agent's verification keys. Sign the pipeline with a key that matches this agent's --verification-jwks-file, or run the step on agents that trust the signing key.")
				}
				exit.Status = -1
				exit.SignalReason = SignalReasonSignatureRejected
				return nil
			}

		case err != nil: // some other error
			r.verificationFailureLogs(VerificationBehaviourBlock, err) // errors in verification are always fatal
			fallback := "This agent rejected the job because it could not verify the step's signature. Check the agent's verification keys."
			detail := fmt.Sprintf("This agent rejected the job because it could not verify the step's signature: %v. Check the agent's verification keys.", err)
			r.captureJobError(ctx, "buildkite.job_signature_rejected", jobapi.CapturedErrorMessage(detail, fallback))
			exit.Status = -1
			exit.SignalReason = SignalReasonSignatureRejected
			return nil

		default: // no error, all good, keep going
			l := r.agentLogger.WithFields(logger.StringField("jobID", job.ID), logger.StringField("signature", job.Step.Signature.Value))
			l.Infof("Successfully verified job")
			_, _ = fmt.Fprintln(r.jobLogs, "~~~ ✅ Job signature verified")
			_, _ = fmt.Fprintf(r.jobLogs, "signature: %s\n", job.Step.Signature.Value)
		}
	}

	// The step signature does not cover the resolved Docker image. Do not
	// let a job choose the bootstrap runtime when verification is required.
	if r.conf.Executor == ExecutorDocker && job.Image != "" && r.conf.JWKS != nil && r.VerificationFailureBehavior == VerificationBehaviourBlock {
		const reason = "This agent rejected the job because a per-job Docker image is not covered by the step signature. Remove the job image and use --executor-docker-image on the agent instead."
		r.verificationFailureLogs(VerificationBehaviourBlock, errors.New("per-job Docker images are not covered by step signatures; use --executor-docker-image on the agent instead"))
		r.captureJobError(ctx, "buildkite.job_signature_rejected", reason)
		exit.Status = -1
		exit.SignalReason = SignalReasonSignatureRejected
		return nil
	}

	// Log a message if the job has cache settings but is running on a self-hosted agent.
	if cache := job.Step.Cache; cache != nil && !cache.Disabled && len(cache.Paths) > 0 {
		if job.Env["BUILDKITE_COMPUTE_TYPE"] == "self-hosted" {
			_, _ = fmt.Fprintln(r.jobLogs, "+++ ⚠️ Cache settings detected on self-hosted agent")
			_, _ = fmt.Fprintf(r.jobLogs, "cache paths: %s\n", strings.Join(cache.Paths, ", "))
			r.agentLogger.Infof("Job %s has cache settings but is running on a self-hosted agent", job.ID)
		}
	}

	// Validate the repository if the list of allowed repositories is set.
	if err := r.validateConfigAllowlists(job); err != nil {
		_, _ = fmt.Fprintln(r.jobLogs, err.Error())
		r.agentLogger.Errorf("%v", err)

		// Mask credentials in a refused repository URL or plugin source.
		option, invalid := new(allowlistError), new(invalidPluginsError)
		switch {
		case errors.As(err, &invalid):
			fix := "Fix the plugins in the step."
			message := "The step's plugins could not be parsed. " + fix
			// Only a syntax error is safe to quote: other decoding errors can
			// name keys from the plugins' configuration.
			if errors.As(invalid.err, new(*json.SyntaxError)) {
				message = jobapi.CapturedErrorMessage(fmt.Sprintf("The step's plugins could not be parsed: %v. %s", invalid.err, fix), message)
			}
			r.captureJobError(ctx, "buildkite.job_rejected", message)
		case errors.As(err, &option):
			fix := "Run the step on agents that allow it, or ask the agent's operator to change the option."
			fallback := fmt.Sprintf("This agent rejected the job because its --%s option does not allow it. %s", option.option, fix)
			noMatch := new(noMatchError)
			if !errors.As(option.err, &noMatch) {
				r.captureJobError(ctx, "buildkite.job_rejected", jobapi.CapturedErrorMessage(
					fmt.Sprintf("This agent rejected the job because its --%s option does not allow it: %v. %s", option.option, option.err, fix), fallback))
				break
			}
			// URL masking stops at whitespace, "<" and ">", so it can't mask
			// a password containing them, such as "https://user:pass word@host".
			// Leave out a value that contains them or doesn't parse, as
			// describeCheckout does in the job's checkout errors.
			if strings.ContainsAny(noMatch.value, " \t\n\f\r<>") || redact.URLCredentials(noMatch.value) == "(invalid URL)" {
				r.reportJobError(ctx, "buildkite.job_rejected", fallback)
				break
			}
			// Mask URLs in the refused value from the job, but not in the
			// operator's patterns, which masking would corrupt. Mask before
			// sizing, because masking can shorten the value.
			detail := fmt.Sprintf("This agent rejected the job because its --%s option does not allow it: %s. %s",
				option.option, noMatch.describe(maskURLs(noMatch.value)), fix)
			r.reportJobError(ctx, "buildkite.job_rejected", jobapi.CapturedErrorMessage(detail, fallback))
		}

		exit.Status = -1
		exit.SignalReason = SignalReasonAgentRefused
		return nil
	}
	if r.droppedRemoteMirrorURL != "" {
		_, _ = fmt.Fprintf(
			r.jobLogs,
			"Remote Git mirror is not permitted by --allowed-repositories; using %s: %s\n",
			r.droppedRemoteMirrorFallback,
			redact.URLCredentials(r.droppedRemoteMirrorURL),
		)
	}

	// Before executing the bootstrap process with the received Job env, execute the pre-bootstrap hook (if present) for
	// it to tell us whether it is happy to proceed.
	if hook, _ := hook.Find(nil, r.conf.AgentConfiguration.HooksPath, "pre-bootstrap"); hook != "" {
		// Once we have a hook any failure to run it MUST be fatal to the job to guarantee a true positive result from the hook
		ok, err := r.executePreBootstrapHook(ctx, hook)
		if !ok {
			// Keep the hook path and output in the agent logs.
			jobLog := "pre-bootstrap hook rejected this job, see the buildkite-agent logs for more details"
			message := "This agent's pre-bootstrap hook rejected the job. The hook's output is in the agent's logs, not the job log. Run the step on other agents, or ask the agent's operator why the hook rejected it."
			if errors.Is(err, errPreBootstrapHookTimeout) {
				jobLog = "pre-bootstrap hook timed out; this job was rejected. See the buildkite-agent logs for more details."
				message = "This agent's pre-bootstrap hook timed out before approving the job. Ask the agent's operator to check the hook and its configured timeout."
			}
			_, _ = fmt.Fprintln(r.jobLogs, jobLog)
			r.agentLogger.Errorf("pre-bootstrap hook rejected this job: %s", err)
			r.captureJobError(ctx, "buildkite.job_rejected", message)

			exit.Status = -1
			exit.SignalReason = SignalReasonAgentRefused

			return nil
		}
	}

	// Kick off log streaming and job status checking when the process starts.
	logProducer.Go(func() { r.streamJobLogsAfterProcessStart(ctx, cctx.Done()) })
	if r.timingFile == nil {
		statusChecker.Go(func() { r.jobCancellationChecker(cctx, r.process.Done()) })
		exit = r.runJob(cctx)
		r.completion.start()
	} else {
		// Keep polling for cancellation until the upload ends, independently of log cleanup.
		r.cancelLock.Lock()
		if r.cancelled.Load() {
			r.cancelLock.Unlock()
			exit = core.ProcessExit{Status: -1, SignalReason: SignalReasonCancel}
			if r.agentStopping.Load() {
				exit.SignalReason = SignalReasonAgentStop
			}
			return nil
		}
		timingCtx, cancelTimings := context.WithCancel(ctx)
		r.cancelTimings = cancelTimings
		r.cancelLock.Unlock()
		r.timings.Go(func() { r.jobCancellationChecker(timingCtx, nil) })
		exit = r.runJob(cctx)
		r.completion.start()
		r.timings.Go(func() {
			defer cancelTimings()
			r.uploadTimings(timingCtx)
		})
	}
	if experiments.IsEnabled(ctx, experiments.PostBootstrapHook) {
		postBootstrapHook, _ = hook.Find(nil, r.conf.AgentConfiguration.HooksPath, "post-bootstrap")
	}
	// The defer mutates the error return in some cases.
	return nil
}

// allowlistError reports which agent allowlist refused a job.
type allowlistError struct {
	name   string // as shown in logs, such as "repo"
	option string // the agent option, such as "allowed-repositories"
	err    error
}

func (e *allowlistError) Error() string {
	return fmt.Sprintf("failed to validate %s: %v", e.name, e.err)
}
func (e *allowlistError) Unwrap() error { return e.err }

func (r *JobRunner) validateConfigAllowlists(jobToValidate *api.Job) error {
	validations := []struct {
		name, option string
		validate     func() error
	}{
		{"repo", "allowed-repositories", func() error {
			repository := jobToValidate.Env["BUILDKITE_REPO"]
			patterns := r.conf.AgentConfiguration.AllowedRepositories
			if !job.RepositoryAllowed(patterns, repository) {
				return &noMatchError{value: repository, patterns: patterns}
			}
			return nil
		}},
		{"environment variables", "allowed-environment-variables", func() error {
			return validateEnv(r.signedJobEnv, r.conf.AgentConfiguration.AllowedEnvironmentVariables)
		}},
		{"plugins", "allowed-plugins", r.validatePlugins},
	}

	for _, v := range validations {
		if err := v.validate(); err != nil {
			return &allowlistError{name: v.name, option: v.option, err: err}
		}
	}

	return nil
}

// validateEnv checks if the environment variables are allowed by ensuring their names match at least one of the regular
// expressions in the allowedVariablePatterns list. The error message will contain all of the variables that aren't are
// invalid.
func validateEnv(env map[string]string, allowedVariablePatterns []*regexp.Regexp) error {
	if len(allowedVariablePatterns) == 0 {
		return nil
	}

	for k := range env {
		if !job.MatchesAllowedPatterns(allowedVariablePatterns, k) {
			return fmt.Errorf("%s has no match in %s", k, allowedVariablePatterns)
		}
	}

	return nil
}

// noMatchError is returned for a job value that the allowlist refuses.
type noMatchError struct {
	value    string
	patterns []*regexp.Regexp
	// dotSegment is set when value matches but has a ".." path segment.
	dotSegment bool
}

func (e *noMatchError) Error() string { return e.describe(e.value) }

// describe explains the refusal, naming value in place of the refused value.
func (e *noMatchError) describe(value string) string {
	if e.dotSegment {
		return fmt.Sprintf("%s has a \"..\" path segment or invalid percent-encoding, which isn't allowed because Git can resolve it to a repository the patterns don't match", value)
	}
	return fmt.Sprintf("%s has no match in %s", value, e.patterns)
}

// invalidPluginsError is returned when the job's plugins are not valid JSON,
// which is a problem with the step rather than with what the agent allows.
type invalidPluginsError struct{ err error }

func (e *invalidPluginsError) Error() string {
	return "failed to unmarshal plugins for validation: " + e.err.Error()
}
func (e *invalidPluginsError) Unwrap() error { return e.err }

// validatePlugins unmarshals and validates the plugins, if the list of allowed plugins is set.
// Disabled plugins or errors in json.Unmarshal will bypass the plugin verification.
func (r *JobRunner) validatePlugins() error {
	if !r.conf.AgentConfiguration.PluginsEnabled {
		return nil
	}

	pluginsVar := []byte(r.conf.Job.Env["BUILDKITE_PLUGINS"])
	if len(pluginsVar) == 0 {
		return nil
	}

	var ps pipeline.Plugins
	if err := json.Unmarshal(pluginsVar, &ps); err != nil {
		return &invalidPluginsError{err: err}
	}

	for _, plugin := range ps {
		source := plugin.FullSource()
		patterns := r.conf.AgentConfiguration.AllowedPlugins
		if !job.PluginAllowed(patterns, source) {
			return &noMatchError{value: source, patterns: patterns, dotSegment: job.MatchesAllowedPatterns(patterns, source)}
		}
	}

	return nil
}

func (r *JobRunner) verificationFailureLogs(behavior string, err error) {
	l := r.agentLogger.WithFields(
		logger.StringField("jobID", r.conf.Job.ID),
		logger.StringField("error", err.Error()),
	)
	prefix := "+++ ⚠️"
	if behavior == VerificationBehaviourBlock {
		prefix = "+++ ⛔"
	}

	l.Warnf("Job verification failed")
	_, _ = fmt.Fprintf(r.jobLogs, "%s Job signature verification failed\n", prefix)
	_, _ = fmt.Fprintf(r.jobLogs, "error: %s\n", err)

	if errors.Is(err, ErrNoSignature) {
		_, _ = fmt.Fprintln(r.jobLogs, "no signature in job")
	} else if ise := new(invalidSignatureError); errors.As(err, &ise) {
		_, _ = fmt.Fprintf(r.jobLogs, "signature: %s\n", r.conf.Job.Step.Signature.Value)
	} else if mke := new(missingKeyError); errors.As(err, &mke) {
		_, _ = fmt.Fprintf(r.jobLogs, "signature: %s\n", mke.signature)
	}

	if behavior == VerificationBehaviourWarn {
		l.Warnf("Job will be run whether or not it can be verified - this is not recommended.")
		l.Warnf("You can change this behavior with the `verification-failure-behavior` agent configuration option.")
		_, _ = fmt.Fprintln(r.jobLogs, "Job will be run without verification")
	}
}

func (r *JobRunner) runJob(ctx context.Context) core.ProcessExit {
	exit := core.ProcessExit{}
	// Run the process. This will block until it finishes.
	if err := r.process.Run(ctx); err != nil {
		// Send the error to job logs
		_, _ = fmt.Fprintf(r.jobLogs, "Error running job: %s\n", err)

		if timeout := new(kubernetes.StartTimeoutError); errors.As(err, &timeout) && !r.agentStopping.Load() {
			r.captureJobError(ctx, "buildkite.kubernetes_container_not_connected", fmt.Sprintf(
				"Not every container connected to the agent within %v, the agent's --kubernetes-container-start-timeout. The container image may not have been pulled (ImagePullBackOff). Check that each image in the podSpec exists and the cluster can pull it, and check the pod's events.",
				timeout.Timeout))
		}

		// The process did not run at all, so make sure it fails
		exit := core.ProcessExit{
			Status:       -1,
			SignalReason: SignalReasonProcessRunError,
		}
		if r.conf.Executor != ExecutorDocker && r.conf.Executor != ExecutorSmolVM {
			return exit
		}
		switch {
		case r.agentStopping.Load():
			exit.SignalReason = SignalReasonAgentStop
		case r.cancelled.Load():
			exit.SignalReason = SignalReasonCancel
		}
		return exit
	}
	// Intended to capture situations where the job-exec (aka bootstrap) container did not
	// start. Normally such errors are hidden in the Kubernetes events. Let's feed them up
	// to the user as they may be the caused by errors in the pipeline definition.
	k8sProcess, isK8s := r.process.(interface {
		AnyClientIn(kubernetes.ClientState) bool
	})
	if isK8s && !r.agentStopping.Load() {
		switch {
		case r.cancelled.Load() && k8sProcess.AnyClientIn(kubernetes.StateNotYetConnected):
			_, _ = fmt.Fprint(r.jobLogs, `+++ Unknown container exit status
One or more containers never connected to the agent. Perhaps the container image specified in your podSpec could not be pulled (ImagePullBackOff)?
`)
			r.captureJobError(ctx, "buildkite.kubernetes_container_not_connected",
				"The job was canceled while one or more containers had not connected to the agent. If the job did not start, the container image may not have been pulled (ImagePullBackOff). Check that each image in the podSpec exists and the cluster can pull it, and check the pod's events.")
		case k8sProcess.AnyClientIn(kubernetes.StateLost):
			_, _ = fmt.Fprint(r.jobLogs, `+++ Unknown container exit status
One or more containers connected to the agent, but then stopped communicating without exiting normally. Perhaps the container was OOM-killed?
`)
			r.captureJobError(ctx, "buildkite.kubernetes_container_lost",
				"One or more containers stopped communicating with the agent without reporting an exit status. The container may have been OOM-killed. Check the container's memory limit and the pod's events.")
		}
	}

	// Collect the finished process' exit status
	exit.Status = r.process.WaitStatus().ExitStatus()

	// The executor (bootstrap subprocess) returns ExitCodeSetupFailure
	// (125) when it fails during setUp — e.g. DNS errors fetching
	// secrets, shell creation failures, or Job API init errors — before
	// the user's command ever runs. Map this to -1 so it is consistent
	// with other agent-level "command never ran" failures and can be
	// caught with automatic_retry on exit_status -1.
	if exit.Status == job.ExitCodeSetupFailure {
		exit.Status = -1
		exit.SignalReason = SignalReasonProcessRunError
	}

	if ws := r.process.WaitStatus(); ws.Signaled() {
		exit.Signal = process.SignalString(ws.Signal())
	}

	switch {
	case r.agentStopping.Load():
		// The agent is being ungracefully stopped, and we signaled the job to
		// end. Often due to pending host shutdown or EC2 spot instance termination
		exit.SignalReason = SignalReasonAgentStop

	case r.cancelled.Load():
		// The job was signaled because it was cancelled via the buildkite web UI
		exit.SignalReason = SignalReasonCancel

		if exit.Status == 0 {
			// On Windows, a signalled process exits 0 rather than non-zero.
			// This is inconsistent with cancellation on other platforms.
			exit.Status = 1
		}
	}

	return exit
}

func (r *JobRunner) cleanup(ctx context.Context, logProducer, statusChecker *sync.WaitGroup, exit core.ProcessExit, ignoreAgentInDispatches *bool, postBootstrapHook string) {
	finishedAt := time.Now()

	flushStart := time.Now()

	// Wait for the log streamer to finish enqueueing any output it has
	// already read before we drain the remaining output and stop the workers.
	logProducer.Wait()

	// Flush the job logs. If the process is never started, then logs from prior to the attempt to
	// start the process will still be buffered. Also, there may still be logs in the buffer that
	// were left behind because the uploader goroutine exited before it could flush them.
	if err := r.logStreamer.Process(ctx, r.output.ReadAndTruncate()); err != nil {
		r.agentLogger.Warnf("Log streamer couldn't process final logs: %v", err)
	}

	// Stop the log streamer. This will block until all the chunks have been uploaded
	r.logStreamer.Stop()
	if r.completion != nil {
		r.completion.logFlush = time.Since(flushStart)
		r.completion.logFlushOffset = flushStart.Sub(r.completion.startedAt)
	}

	// Warn about failed chunks
	if count := r.logStreamer.FailedChunks(); count > 0 {
		r.agentLogger.Warnf("%d chunks failed to upload for this job", count)
	}

	// A cancelled status request can finish in parallel with the log flush.
	statusChecker.Wait()

	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), jobExecutionCleanupTimeout)
	if err := r.process.Cleanup(cleanupCtx); err != nil {
		r.agentLogger.Errorf("[JobRunner] Error cleaning up job execution: %v", err)
	}
	cancelCleanup()

	// Upload final bootstrap diagnostics before potentially slow host cleanup.
	// Keep the env files and job token available, and finish host cleanup before
	// FinishJob allows the API to assign more work. Job cancellation must not
	// interrupt this hook, including when the bootstrap was forcefully killed.
	if postBootstrapHook != "" {
		r.executePostBootstrapHook(context.WithoutCancel(ctx), postBootstrapHook, exit)
		finishedAt = time.Now()
	}

	// Remove the env file, if any
	for _, f := range []*os.File{r.envShellFile, r.envJSONFile} {
		if f == nil {
			continue
		}
		if err := os.Remove(f.Name()); err != nil {
			r.agentLogger.Warnf("[JobRunner] Error cleaning up env file: %s", err)
			continue
		}
		r.agentLogger.Debugf("[JobRunner] Deleted env file: %s", f.Name())
	}

	// Remove the job log tmpfile, if any. This is safe only now: the process
	// has finished (including the PTY output drain that runs after Done()
	// closes), runJob has written its final notices, and the helper routines
	// have been waited for. Nothing else writes to the job logs after this.
	r.removeJobLogTmpfile()

	// Remove the job timeout marker file if it was created. It is fine if
	// the file does not exist — Cancel only writes it on a job-level timeout.
	if r.jobTimeoutFilePath != "" {
		if err := os.Remove(r.jobTimeoutFilePath); err != nil && !os.IsNotExist(err) {
			r.agentLogger.Warnf("[JobRunner] Error cleaning up job timeout file: %s", err)
		}
	}

	// Write some metrics about the job run
	jobMetrics := r.conf.MetricsScope.With(metrics.Tags{"exit_code": strconv.Itoa(exit.Status)})
	jobMetrics.Timing("jobs.duration", finishedAt.Sub(r.startedAt))
	jobMetrics.Count("jobs.finished", 1)

	// The job token is only valid while the agent owns this job.
	waitStart := time.Now()
	r.timings.Wait()
	if r.completion != nil && r.timingFile != nil {
		r.completion.wait = new(time.Since(waitStart))
		r.completion.waitOffset = waitStart.Sub(r.completion.startedAt)
	}
	r.removeTimingFile()

	// Finish the build in the Buildkite Agent API
	// Once we tell the API we're finished it might assign us new work, so make sure everything else is done first.
	r.conf.Job.CompletionTimings, r.conf.Job.CompletionOffsetsUS = r.completion.report(time.Now())
	if err := r.client.FinishJob(ctx, r.conf.Job, finishedAt, exit, r.logStreamer.FailedChunks(), ignoreAgentInDispatches); err != nil {
		r.agentLogger.Errorf("Couldn't mark job as finished: %v", err)
	}

	r.agentLogger.Infof("Finished job at %s", r.conf.Job.URL())
}

// streamJobLogsAfterProcessStart waits for the process to start, then grabs the job output
// every few seconds and sends it back to Buildkite.
// stop ends polling, but only cancellation of the worker context ctx should
// interrupt enqueueing output already removed from the buffer.
func (r *JobRunner) streamJobLogsAfterProcessStart(ctx context.Context, stop <-chan struct{}) {
	ctx, setStat, done := status.AddSimpleItem(ctx, "Job Log Streamer")
	defer done()
	setStat("🏃 Starting...")

	defer func() {
		r.agentLogger.Debugf("[JobRunner] Routine that processes the log has finished")
	}()

	select {
	case <-r.process.Started():
	case <-stop:
		return
	}

	processInterval := 1 * time.Second
	if r.conf.Job.ChunksIntervalSeconds > 0 {
		processInterval = time.Duration(r.conf.Job.ChunksIntervalSeconds) * time.Second
	}

	// We want log chunks to be uploaded regularly. If there were only a few
	// agents in the world, a simple ticker loop would be fine. But there are a
	// lot of agents, and we want to spread the requests over time. Some things
	// to consider when designing such a loop:
	//
	// - Large groups of agents all starting the loop at the same time
	// - Clock drift or backend issues causing the loops among agents to start
	//   synchronising
	// - Statistical reasons for agents tending to synchronise
	// - Having loose or tight bounds on the time between requests
	//
	// In this case we want both a lower bound, because fewer larger chunks are
	// more efficient than lots of smaller chunks, but also we probably want an
	// upper bound, to improve the experience of tailing a log in the UI.
	//
	// Below is a loop within a loop. The inner loop is just a plain ticker loop
	// that processes chunks once per interval pretty much exactly.
	// The outer loop periodically restarts the inner loop at a random offset
	// in time (jitter).
	// Periodically applying jitter prevents large numbers of agents from
	// synchronising, but only doing so every so often makes the time between
	// requests regular (most of the time).
	//
	// 32 intervals is an arbitrarily chosen amount of time between jittering.
	// Increasing it will make it more susceptible to spontaneous
	// synchronsiation problems like clock drift,
	// decreasing it will add more variability but also add more "large gaps"
	// at the point where jitter is added.
	//
	// The outer loop repeats every 33 intervals, in order to fit both the inner
	// loop (32 intervals) and the jitter (between 0 and 1 interval):
	//   32 intervals < (jitter + inner loop) < 33 intervals
	// So the gap between requests will usually be 1 interval, but occasionally
	// be longer (up to 2 intervals).

	const runLength = 32
	rejitterTicker := time.Tick((runLength + 1) * processInterval)
	for {
		// The inner loop starts at a random offset within an interval.
		jitter := rand.N(processInterval)
		setStat(fmt.Sprintf("🫨 Jittering for %v", jitter))
		select {
		case <-time.After(jitter):
			// continue below
		case <-stop:
			return
		case <-r.process.Done():
			return
		}

		// The inner loop processes once per interval pretty much exactly.
		intervalTicker := time.Tick(processInterval)
		for range runLength {
			setStat("📨 Sending process output to log streamer")

			// Send the output of the process to the log streamer for processing
			if err := r.logStreamer.Process(ctx, r.output.ReadAndTruncate()); err != nil {
				r.agentLogger.Errorf("Could not stream the log output: %v", err)
				// LogStreamer.Process only returns an error when it can no longer
				// accept logs (maybe Stop was called, or a hard limit was reached).
				// Since we can no longer send logs, Close the buffer, which causes
				// future Writes to return io.ErrClosedPipe, typically SIGPIPE-ing
				// the running process (if it is still running).
				if err := r.output.Close(); err != nil && err != process.ErrAlreadyClosed {
					r.agentLogger.Errorf("Process output buffer could not be closed: %v", err)
				}
				return
			}

			setStat("😴 Waiting for next log processing interval tick")
			select {
			case <-intervalTicker:
				// continue next loop iteration
			case <-stop:
				return
			case <-r.process.Done():
				return
			}
		}

		// Start the next run on a fixed schedule (for statistical reasons).
		setStat("😴 Waiting for next re-jittering interval tick")
		select {
		case <-rejitterTicker:
			// continue next loop iteration
		case <-stop:
			return
		case <-r.process.Done():
			return
		}
	}

	// The final output after the process has finished is processed in Run().
}

// Cancel cancels the job. It can be summarised as:
//   - Send the process an Interrupt. When run via a subprocess, this translates
//     into SIGTERM. When run via the k8s socket, this transitions the connected
//     client to RunStateInterrupt.
//   - Wait for the signal grace period.
//   - If the job hasn't exited, send the process a Terminate. This is either
//     SIGKILL or closing the k8s socket server.
//
// Cancel blocks until this process is complete.
// The `agentStopping` arg mainly affects logged messages.
func (r *JobRunner) Cancel(reason CancelReason) error {
	r.cancelLock.Lock()
	defer r.cancelLock.Unlock()

	if r.cancelTimings != nil {
		select {
		case <-r.process.Done():
			// Bootstrap has exited, even if its terminal is still draining.
			r.cancelTimings()
			return nil
		default:
		}
	}

	// In case the user clicks "Cancel" in the UI while the agent happens to be
	// stopping, only go from !stopping -> stopping.
	r.agentStopping.Store(r.agentStopping.Load() || reason == CancelReasonAgentStopping)

	// Return early if already cancelled.
	if !r.cancelled.CompareAndSwap(false, true) {
		return nil
	}

	if r.process == nil {
		r.agentLogger.Errorf("No process to kill")
		return nil
	}

	r.agentLogger.Infof(
		"Canceling job %s with a signal grace period of %v (%s)",
		r.conf.Job.ID,
		r.conf.AgentConfiguration.CancelSignalTimeout,
		reason,
	)

	// If we are cancelling because of a Buildkite job-level timeout, write the
	// marker file before sending the signal. The bootstrap's signal handler
	// reads the file from the path in BUILDKITE_AGENT_JOB_TIMEOUT_FILE and uses
	// its presence to set BUILDKITE_JOB_TIMED_OUT=true for the post-command
	// hook. Failing to write the marker is non-fatal: the cancellation still
	// proceeds and the hook will simply see BUILDKITE_JOB_CANCELLED only.
	if reason == CancelReasonJobTimeout && r.jobTimeoutFilePath != "" {
		if err := os.WriteFile(r.jobTimeoutFilePath, []byte("true"), 0o644); err != nil {
			r.agentLogger.Warnf("Failed to write job timeout marker file %s: %v", r.jobTimeoutFilePath, err)
		}
	}

	// First we interrupt the process with the configured CancelSignal.
	// At some point in the past, for subprocesses, the default was intended to
	// be SIGINT, but you will find that the cancel-signal flag default and
	// the process package's default are both SIGTERM.
	if err := r.process.Interrupt(); err != nil {
		return err
	}

	select {
	// Grace period between Interrupt and Terminate = the signal grace period.
	// Extra time between the end of the signal grace period and the end of the
	// cancel grace period is the time we (agent side) need to upload logs and
	// disconnect (if the agent is exiting).
	case <-time.After(r.conf.AgentConfiguration.CancelSignalTimeout):
		r.agentLogger.Infof(
			"Job %s hasn't stopped within %v, terminating",
			r.conf.Job.ID,
			r.conf.AgentConfiguration.CancelSignalTimeout,
		)

		// Terminate the process as we've exceeded our context
		return r.process.Terminate()

	// Process successfully terminated
	case <-r.process.Done():
		return nil
	}
}

// CancelReason captures the reason why Cancel is called.
type CancelReason int

const (
	CancelReasonJobState CancelReason = iota
	CancelReasonAgentStopping
	CancelReasonInvalidToken
	CancelReasonJobTimeout
)

func (r CancelReason) String() string {
	switch r {
	case CancelReasonJobState:
		return "job cancelled on Buildkite"
	case CancelReasonAgentStopping:
		return "agent is stopping"
	case CancelReasonInvalidToken:
		return "access token is invalid"
	case CancelReasonJobTimeout:
		return "job timed out on Buildkite"
	}
	return "unknown"
}
