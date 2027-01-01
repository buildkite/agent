package clicommand

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/tracetools"
	"github.com/urfave/cli/v3"
)

const bootstrapHelpDescription = `Usage:

     buildkite-agent bootstrap [options...]

Description:

The bootstrap command executes a Buildkite job locally.

Generally the bootstrap command is run as a sub-process of the buildkite-agent to execute
a given job sent from buildkite.com, but you can also invoke the bootstrap manually.

Execution is broken down into phases. By default, the bootstrap runs a plugin phase which
sets up any plugins specified, then a checkout phase which pulls down your code and then a
command phase that executes the specified command in the created environment.

You can run only specific phases with the --phases flag.

The bootstrap is also responsible for executing hooks around the phases.
See https://buildkite.com/docs/agent/hooks for more details.

Example:

    $ eval $(curl -s -H "Authorization: Bearer xxx" \
       "https://api.buildkite.com/v2/organizations/[org]/pipelines/[proj]/builds/[build]/jobs/[job]/env.txt" | \
       sed 's/^/export /' \
     )
    $ buildkite-agent bootstrap --build-path builds`

type BootstrapConfig struct {
	Command                                 string        `cli:"command"`
	JobID                                   string        `cli:"job" validate:"required"`
	Repository                              string        `cli:"repository" validate:"required"`
	AllowedRepositories                     []string      `cli:"allowed-repositories" normalize:"list"`
	Commit                                  string        `cli:"commit" validate:"required"`
	Branch                                  string        `cli:"branch" validate:"required"`
	Tag                                     string        `cli:"tag"`
	RefSpec                                 string        `cli:"refspec"`
	Plugins                                 string        `cli:"plugins"`
	Secrets                                 string        `cli:"secrets"`
	PullRequest                             string        `cli:"pullrequest"`
	PullRequestHeadCommit                   string        `cli:"pull-request-head-commit"`
	PullRequestUsingMergeRefspec            bool          `cli:"pull-request-using-merge-refspec"`
	GitSubmodules                           bool          `cli:"git-submodules"`
	GitLFSEnabled                           bool          `cli:"git-lfs-enabled"`
	GitSnapshots                            bool          `cli:"git-snapshots"`
	SSHKeyscan                              bool          `cli:"ssh-keyscan"`
	AgentName                               string        `cli:"agent" validate:"required"`
	Queue                                   string        `cli:"queue"`
	OrganizationSlug                        string        `cli:"organization" validate:"required"`
	PipelineSlug                            string        `cli:"pipeline" validate:"required"`
	PipelineProvider                        string        `cli:"pipeline-provider" validate:"required"`
	AutomaticArtifactUploadPaths            string        `cli:"artifact-upload-paths"`
	ArtifactUploadDestination               string        `cli:"artifact-upload-destination"`
	CleanCheckout                           bool          `cli:"clean-checkout"`
	SkipCheckout                            bool          `cli:"skip-checkout"`
	GitCheckoutTimeout                      int           `cli:"git-checkout-timeout"`
	GitSkipFetchExistingCommits             bool          `cli:"git-skip-fetch-existing-commits"`
	GitFetchBaseBranch                      string        `cli:"git-fetch-base-branch"`
	GitCheckoutFlags                        string        `cli:"git-checkout-flags"`
	GitCloneFlags                           string        `cli:"git-clone-flags"`
	GitFetchFlags                           string        `cli:"git-fetch-flags"`
	GitSparseCheckoutPaths                  []string      `cli:"git-sparse-checkout-paths" normalize:"list"`
	GitSparseCheckoutMode                   string        `cli:"git-sparse-checkout-mode"`
	GitCloneMirrorFlags                     string        `cli:"git-clone-mirror-flags"`
	GitCleanFlags                           string        `cli:"git-clean-flags"`
	GitSSHKey                               string        `cli:"git-ssh-key"`
	GitCommitVerification                   string        `cli:"git-commit-verification"`
	GitRemoteMirrorURL                      string        `cli:"git-remote-mirror-url"`
	GitAcceleratorURL                       string        `cli:"git-accelerator-url"`
	GitAcceleratorHosts                     []string      `cli:"git-accelerator-hosts" normalize:"list"`
	GitMirrorsPath                          string        `cli:"git-mirrors-path" normalize:"filepath"`
	GitMirrorCheckoutMode                   string        `cli:"git-mirror-checkout-mode"`
	GitMirrorsLockTimeout                   int           `cli:"git-mirrors-lock-timeout"`
	GitMirrorsSkipUpdate                    bool          `cli:"git-mirrors-skip-update"`
	GitMirrorsLFSCache                      bool          `cli:"git-mirrors-lfs-cache"`
	GitSubmoduleCloneConfig                 []string      `cli:"git-submodule-clone-config" normalize:"list"`
	CheckoutOverrideMode                    string        `cli:"checkout-override-mode"`
	ProtectedEnvironmentVariables           []string      `cli:"protected-environment-variables" normalize:"list"`
	ProtectDangerousGitEnvironmentVariables bool          `cli:"protect-dangerous-git-environment-variables"`
	BinPath                                 string        `cli:"bin-path" normalize:"filepath"`
	BuildPath                               string        `cli:"build-path" normalize:"filepath"`
	HooksPath                               string        `cli:"hooks-path" normalize:"filepath"`
	AdditionalHooksPaths                    []string      `cli:"additional-hooks-paths" normalize:"list"`
	SocketsPath                             string        `cli:"sockets-path" normalize:"filepath"`
	PluginsPath                             string        `cli:"plugins-path" normalize:"filepath"`
	CommandEval                             bool          `cli:"command-eval"`
	PluginsEnabled                          bool          `cli:"plugins-enabled"`
	ProgramStatusEnabled                    bool          `cli:"program-status-enabled"`
	PluginValidation                        bool          `cli:"plugin-validation"`
	PluginsAlwaysCloneFresh                 bool          `cli:"plugins-always-clone-fresh"`
	LocalHooksEnabled                       bool          `cli:"local-hooks-enabled"`
	StrictSingleHooks                       bool          `cli:"strict-single-hooks"`
	PTY                                     bool          `cli:"pty"`
	LogLevel                                string        `cli:"log-level"`
	Debug                                   bool          `cli:"debug"`
	Shell                                   string        `cli:"shell"`
	HooksShell                              string        `cli:"hooks-shell"`
	Experiments                             []string      `cli:"experiment" normalize:"list"`
	Phases                                  []string      `cli:"phases" normalize:"list"`
	Profile                                 string        `cli:"profile"`
	CancelSignal                            string        `cli:"cancel-signal"`
	CancelSignalTimeout                     time.Duration `cli:"cancel-signal-timeout"`
	CancelCleanupTimeout                    time.Duration `cli:"cancel-cleanup-timeout"`
	RedactedVars                            []string      `cli:"redacted-vars" normalize:"list"`
	OpenTelemetryTracing                    bool          `cli:"opentelemetry-tracing"`
	TelemetryServiceName                    string        `cli:"telemetry-service-name"`
	TracingTraceParent                      string        `cli:"tracing-traceparent"`
	TracingTraceState                       string        `cli:"tracing-tracestate"`
	NoJobAPI                                bool          `cli:"no-job-api"`
	JobLogsOTLP                             bool          `cli:"job-logs-otlp"`
	JobTimings                              string        `cli:"job-timings"`
	NoJobTimings                            bool          `cli:"no-job-timings"`
	DisableWarningsFor                      []string      `cli:"disable-warnings-for" normalize:"list"`
	CheckoutAttempts                        int           `cli:"checkout-attempts"`
}

// checkoutOverrideMode resolves the configured mode, forcing strict when command-eval is off.
// BootstrapConfig stores CommandEval (the AgentStartConfig sibling stores NoCommandEval).
func (cfg *BootstrapConfig) checkoutOverrideMode() (env.CheckoutOverrideMode, error) {
	return resolveCheckoutOverrideMode(cfg.CheckoutOverrideMode, cfg.CommandEval)
}

var BootstrapCommand = &cli.Command{
	Name:        "bootstrap",
	Usage:       "Harness used internally by the agent to run jobs as subprocesses",
	Category:    categoryInternal,
	Description: bootstrapHelpDescription,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:    "command",
			Value:   "",
			Usage:   "The command to run",
			Sources: cli.EnvVars("BUILDKITE_COMMAND"),
		},
		&cli.StringFlag{
			Name:    "job",
			Value:   "",
			Usage:   "The ID of the job being run",
			Sources: cli.EnvVars("BUILDKITE_JOB_ID"),
		},
		&cli.StringFlag{
			Name:    "repository",
			Value:   "",
			Usage:   "The repository to clone and run the job from",
			Sources: cli.EnvVars("BUILDKITE_REPO"),
		},
		&cli.StringSliceFlag{
			Name:    "allowed-repositories",
			Usage:   "A comma-separated list of regular expressions representing repositories the agent is allowed to check out",
			Sources: cli.EnvVars("BUILDKITE_ALLOWED_REPOSITORIES"),
		},
		&cli.StringFlag{
			Name:    "commit",
			Value:   "",
			Usage:   "The commit to checkout in the repository",
			Sources: cli.EnvVars("BUILDKITE_COMMIT"),
		},
		&cli.StringFlag{
			Name:    "branch",
			Value:   "",
			Usage:   "The branch the commit is in",
			Sources: cli.EnvVars("BUILDKITE_BRANCH"),
		},
		&cli.StringFlag{
			Name:    "tag",
			Value:   "",
			Usage:   "The tag the commit",
			Sources: cli.EnvVars("BUILDKITE_TAG"),
		},
		&cli.StringFlag{
			Name:    "refspec",
			Value:   "",
			Usage:   "Optional refspec to override git fetch",
			Sources: cli.EnvVars("BUILDKITE_REFSPEC"),
		},
		&cli.StringFlag{
			Name:    "plugins",
			Value:   "",
			Usage:   "The plugins for the job",
			Sources: cli.EnvVars("BUILDKITE_PLUGINS"),
		},
		&cli.StringFlag{
			Name:    "secrets",
			Value:   "",
			Usage:   "Secrets to be loaded into the job environment",
			Sources: cli.EnvVars("BUILDKITE_SECRETS_CONFIG"),
		},
		&cli.StringFlag{
			Name:    "pullrequest",
			Value:   "",
			Usage:   "The number/id of the pull request this commit belonged to",
			Sources: cli.EnvVars("BUILDKITE_PULL_REQUEST"),
		},
		&cli.StringFlag{
			Name:    "pull-request-head-commit",
			Value:   "",
			Usage:   "The expected head commit for a pull request build",
			Sources: cli.EnvVars("BUILDKITE_PULL_REQUEST_HEAD_COMMIT"),
		},
		&cli.BoolFlag{
			Name:    "pull-request-using-merge-refspec",
			Usage:   "Whether the agent should attempt to checkout the pull request commit using the merge refspec. This feature is in private preview and requires backend enablement—contact support to enable (default: false)",
			Sources: cli.EnvVars("BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC"),
		},
		&cli.StringFlag{
			Name:    "agent",
			Value:   "",
			Usage:   "The name of the agent running the job",
			Sources: cli.EnvVars("BUILDKITE_AGENT_NAME"),
		},
		&cli.StringFlag{
			Name:    "queue",
			Value:   "",
			Usage:   "The name of the queue the agent belongs to, if tagged",
			Sources: cli.EnvVars("BUILDKITE_AGENT_META_DATA_QUEUE"),
		},
		&cli.StringFlag{
			Name:    "organization",
			Value:   "",
			Usage:   "The slug of the organization that the job is a part of",
			Sources: cli.EnvVars("BUILDKITE_ORGANIZATION_SLUG"),
		},
		&cli.StringFlag{
			Name:    "pipeline",
			Value:   "",
			Usage:   "The slug of the pipeline that the job is a part of",
			Sources: cli.EnvVars("BUILDKITE_PIPELINE_SLUG"),
		},
		&cli.StringFlag{
			Name:    "pipeline-provider",
			Value:   "",
			Usage:   "The id of the SCM provider that the repository is hosted on",
			Sources: cli.EnvVars("BUILDKITE_PIPELINE_PROVIDER"),
		},
		&cli.StringFlag{
			Name:    "artifact-upload-paths",
			Value:   "",
			Usage:   "Paths to files to automatically upload at the end of a job",
			Sources: cli.EnvVars("BUILDKITE_ARTIFACT_PATHS"),
		},
		&cli.StringFlag{
			Name:    "artifact-upload-destination",
			Value:   "",
			Usage:   "A custom location to upload artifact paths to (for example, s3://my-custom-bucket/and/prefix)",
			Sources: cli.EnvVars("BUILDKITE_ARTIFACT_UPLOAD_DESTINATION"),
		},
		&cli.BoolFlag{
			Name:    "clean-checkout",
			Usage:   "Whether or not the bootstrap should remove the existing repository before running the command (default: false)",
			Sources: cli.EnvVars("BUILDKITE_CLEAN_CHECKOUT"),
		},

		// Various git related flags shared with agent start
		SkipCheckoutFlag,
		CheckoutOverrideModeFlag,
		ProtectedEnvironmentVariablesFlag,
		ProtectDangerousGitEnvironmentVariablesFlag,
		GitCheckoutFlagsFlag,
		GitCloneFlagsFlag,
		GitCloneMirrorFlagsFlag,
		GitCleanFlagsFlag,
		GitCommitVerificationFlag,
		GitFetchFlagsFlag,
		GitSparseCheckoutPathsFlag,
		GitSparseCheckoutModeFlag,
		&cli.StringFlag{
			Name:    "git-ssh-key",
			Usage:   "SSH private key to use for git checkout",
			Sources: cli.EnvVars("BUILDKITE_GIT_SSH_KEY"),
		},
		&cli.StringFlag{
			Name:    "git-remote-mirror-url",
			Usage:   "Backend-provided remote Git mirror used as an optional checkout source",
			Sources: cli.EnvVars("BUILDKITE_GIT_REMOTE_MIRROR_URL"),
		},
		GitAcceleratorURLFlag,
		GitAcceleratorHostsFlag,
		GitMirrorsPathFlag,
		GitMirrorCheckoutModeFlag,
		GitMirrorsLockTimeoutFlag,
		GitMirrorsSkipUpdateFlag,
		GitMirrorsLFSCacheFlag,
		GitSubmoduleCloneConfigFlag,
		GitCheckoutTimeoutFlag,
		GitSkipFetchExistingCommitsFlag,
		GitFetchBaseBranchFlag,
		CheckoutAttemptsFlag,

		&cli.StringFlag{
			Name:    "bin-path",
			Value:   "",
			Usage:   "Directory where the buildkite-agent binary lives",
			Sources: cli.EnvVars("BUILDKITE_BIN_PATH"),
		},

		// Various file path flags shared with agent start
		BuildPathFlag,
		HooksPathFlag,
		AdditionalHooksPathsFlag,
		SocketsPathFlag,
		PluginsPathFlag,

		&cli.BoolFlag{
			Name:    "command-eval",
			Usage:   "Allow running of arbitrary commands (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_COMMAND_EVAL"),
		},
		&cli.BoolFlag{
			Name:    "plugins-enabled",
			Usage:   "Allow plugins to be run (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_PLUGINS_ENABLED"),
		},
		&cli.BoolFlag{
			Name:    "program-status-enabled",
			Usage:   "Process OSC 7501 program status reports in the job log, and report the job's progress as program status (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_PROGRAM_STATUS_ENABLED"),
		},
		&cli.BoolFlag{
			Name:    "plugin-validation",
			Usage:   "Validate plugin configuration (default: false)",
			Sources: cli.EnvVars("BUILDKITE_PLUGIN_VALIDATION"),
		},
		&cli.BoolFlag{
			Name:    "plugins-always-clone-fresh",
			Usage:   "Always make a new clone of plugin source, even if already present (default: false)",
			Sources: cli.EnvVars("BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH"),
		},
		&cli.BoolFlag{
			Name:    "local-hooks-enabled",
			Usage:   "Allow local hooks to be run (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_LOCAL_HOOKS_ENABLED"),
		},
		&cli.BoolFlag{
			Name:    "ssh-keyscan",
			Usage:   "Accept new SSH host keys for the default checkout instead of requiring known hosts (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_SSH_KEYSCAN"),
		},
		&cli.BoolFlag{ // no-git-submodules in agent start
			Name:    "git-submodules",
			Usage:   "Enable git submodules (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_GIT_SUBMODULES"),
		},
		&cli.BoolFlag{
			Name:    "git-lfs-enabled",
			Usage:   "Enable Git LFS object download during checkout (default: false)",
			Sources: cli.EnvVars("BUILDKITE_GIT_LFS_ENABLED"),
		},
		&cli.BoolFlag{
			Name:    "git-snapshots",
			Usage:   "Restore the repository from a Git snapshot in Buildkite Cache before checkout, and save it afterwards, instead of using any Git mirror (default: false)",
			Sources: cli.EnvVars("BUILDKITE_GIT_SNAPSHOTS"),
		},
		&cli.BoolFlag{
			Name:    "pty",
			Usage:   "Run jobs within a pseudo terminal (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_PTY"),
		},
		&cli.StringFlag{
			Name:    "shell",
			Usage:   "The shell to use to interpret build commands",
			Sources: cli.EnvVars("BUILDKITE_SHELL"),
			Value:   DefaultShell(),
		},
		&cli.StringFlag{
			Name:    "hooks-shell",
			Usage:   "The shell to use to interpret hooks commands",
			Sources: cli.EnvVars("BUILDKITE_HOOKS_SHELL"),
		},
		&cli.StringSliceFlag{
			Name:    "phases",
			Usage:   "The specific phases to execute. The order they're defined is irrelevant.",
			Sources: cli.EnvVars("BUILDKITE_BOOTSTRAP_PHASES"),
		},
		&cli.BoolFlag{
			Name:    "opentelemetry-tracing",
			Usage:   "Enable tracing for build jobs with OpenTelemetry OTLP. Configure OTLP with standard OTEL_EXPORTER_OTLP_* env vars (default: false)",
			Sources: cli.EnvVars("BUILDKITE_OPENTELEMETRY_TRACING"),
		},
		&cli.StringFlag{
			Name:    "telemetry-service-name",
			Usage:   "Service name to use when reporting traces.",
			Sources: cli.EnvVars("BUILDKITE_TELEMETRY_SERVICE_NAME"),
			Value:   "buildkite-agent",
		},
		&cli.StringFlag{
			Name:    "tracing-traceparent",
			Usage:   "W3C Trace Parent for tracing",
			Sources: cli.EnvVars("BUILDKITE_TRACING_TRACEPARENT"),
			Value:   "",
		},
		&cli.StringFlag{
			Name:    "tracing-tracestate",
			Usage:   "W3C Trace State for tracing",
			Sources: cli.EnvVars("BUILDKITE_TRACING_TRACESTATE"),
			Value:   "",
		},
		&cli.BoolFlag{
			Name:    "no-job-api",
			Usage:   "Disables the Job API, which gives commands in jobs some abilities to introspect and mutate the state of the job (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_NO_JOB_API"),
		},
		&cli.BoolFlag{
			Name:    "job-logs-otlp",
			Usage:   "Export job logs directly as OpenTelemetry log records using the OTEL_EXPORTER_OTLP_LOGS_* / OTEL_EXPORTER_OTLP_* environment configuration (default: false)",
			Sources: cli.EnvVars("BUILDKITE_JOB_LOGS_OTLP"),
		},
		&cli.StringFlag{
			Name:    "job-timings",
			Usage:   "Backend-provided job timing instructions",
			Sources: cli.EnvVars("BUILDKITE_JOB_TIMINGS"),
			Hidden:  true,
		},
		NoJobTimingsFlag,
		&cli.StringSliceFlag{
			Name:    "disable-warnings-for",
			Usage:   "A list of warning IDs to disable",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DISABLE_WARNINGS_FOR"),
		},
		cancelSignalFlag,
		cancelSignalTimeoutFlag,
		cancelCleanupTimeoutFlag,

		// Global flags
		DebugFlag,
		LogLevelFlag,
		ExperimentsFlag,
		ProfileFlag,
		RedactedVars,
		StrictSingleHooksFlag,
	},
	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[BootstrapConfig](ctx, c)
		defer done()

		if err := validateGitAcceleratorCloneKit(ctx); err != nil {
			return err
		}
		if experiments.IsEnabled(ctx, experiments.GitAcceleratorMirror) {
			if err := job.ValidateGitAcceleratorConfig(cfg.GitAcceleratorURL, cfg.GitAcceleratorHosts); err != nil {
				return err
			}
		}

		// Turn of PTY support if we're on Windows
		runInPty := cfg.PTY
		if runtime.GOOS == "windows" {
			runInPty = false
		}

		// Validate phases
		for _, phase := range cfg.Phases {
			switch phase {
			case "plugin", "checkout", "command":
				// Valid phase
			default:
				return fmt.Errorf("invalid phase %q", phase)
			}
		}

		if !slices.Contains(mirrorCheckoutModes, cfg.GitMirrorCheckoutMode) {
			return fmt.Errorf("invalid git mirror checkout mode %q, must be one of %v", cfg.GitMirrorCheckoutMode, mirrorCheckoutModes)
		}

		sparseCheckoutMode, err := job.ParseSparseCheckoutMode(cfg.GitSparseCheckoutMode)
		if err != nil {
			return err
		}

		cancelSig, err := process.ParseSignal(cfg.CancelSignal)
		if err != nil {
			return fmt.Errorf("failed to parse cancel-signal: %w", err)
		}

		checkoutMode, err := cfg.checkoutOverrideMode()
		if err != nil {
			return err
		}

		protectedEnvPatterns, err := env.ProtectedEnvPatterns(cfg.ProtectedEnvironmentVariables, cfg.ProtectDangerousGitEnvironmentVariables)
		if err != nil {
			return err
		}

		tracingBackend := tracetools.BackendNone
		if cfg.OpenTelemetryTracing {
			tracingBackend = tracetools.BackendOpenTelemetry
		}

		var allowedRepositories []*regexp.Regexp
		for _, pattern := range cfg.AllowedRepositories {
			compiled, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("compiling allowed repository pattern: %w", err)
			}
			allowedRepositories = append(allowedRepositories, compiled)
		}

		// Configure the bootstrapper
		bootstrap := job.New(job.ExecutorConfig{
			AllowedRepositories:          allowedRepositories,
			AgentName:                    cfg.AgentName,
			ArtifactUploadDestination:    cfg.ArtifactUploadDestination,
			AutomaticArtifactUploadPaths: cfg.AutomaticArtifactUploadPaths,
			BinPath:                      cfg.BinPath,
			Branch:                       cfg.Branch,
			BuildPath:                    cfg.BuildPath,
			SocketsPath:                  cfg.SocketsPath,
			CancelSignal:                 cancelSig,
			SignalGracePeriod:            cfg.CancelSignalTimeout,
			CleanCheckout:                cfg.CleanCheckout,
			SkipCheckout:                 cfg.SkipCheckout,
			GitCheckoutTimeout:           cfg.GitCheckoutTimeout,
			GitSkipFetchExistingCommits:  cfg.GitSkipFetchExistingCommits,
			GitFetchBaseBranch:           cfg.GitFetchBaseBranch,
			CheckoutOverrideMode:         checkoutMode,
			ProtectedEnvPatterns:         protectedEnvPatterns,
			Command:                      cfg.Command,
			CommandEval:                  cfg.CommandEval,
			Commit:                       cfg.Commit,
			Debug:                        cfg.Debug,
			GitCheckoutFlags:             cfg.GitCheckoutFlags,
			GitCleanFlags:                cfg.GitCleanFlags,
			GitCommitVerification:        cfg.GitCommitVerification,
			GitCloneFlags:                cfg.GitCloneFlags,
			GitCloneMirrorFlags:          cfg.GitCloneMirrorFlags,
			GitFetchFlags:                cfg.GitFetchFlags,
			GitLFSEnabled:                cfg.GitLFSEnabled,
			GitSnapshots:                 cfg.GitSnapshots,
			GitSparseCheckoutPaths:       cfg.GitSparseCheckoutPaths,
			GitSparseCheckoutMode:        sparseCheckoutMode.String(),
			GitSSHKey:                    cfg.GitSSHKey,
			GitMirrorsLockTimeout:        cfg.GitMirrorsLockTimeout,
			GitMirrorsPath:               cfg.GitMirrorsPath,
			GitMirrorCheckoutMode:        cfg.GitMirrorCheckoutMode,
			GitMirrorsSkipUpdate:         cfg.GitMirrorsSkipUpdate,
			GitMirrorsLFSCache:           cfg.GitMirrorsLFSCache,
			GitRemoteMirrorURL:           cfg.GitRemoteMirrorURL,
			GitAcceleratorURL:            cfg.GitAcceleratorURL,
			GitAcceleratorHosts:          cfg.GitAcceleratorHosts,
			GitSubmodules:                cfg.GitSubmodules,
			GitSubmoduleCloneConfig:      cfg.GitSubmoduleCloneConfig,
			HooksPath:                    cfg.HooksPath,
			AdditionalHooksPaths:         cfg.AdditionalHooksPaths,
			JobID:                        cfg.JobID,
			LocalHooksEnabled:            cfg.LocalHooksEnabled,
			OrganizationSlug:             cfg.OrganizationSlug,
			Phases:                       cfg.Phases,
			PipelineProvider:             cfg.PipelineProvider,
			PipelineSlug:                 cfg.PipelineSlug,
			PluginValidation:             cfg.PluginValidation,
			Plugins:                      cfg.Plugins,
			PluginsEnabled:               cfg.PluginsEnabled,
			ProgramStatusEnabled:         cfg.ProgramStatusEnabled,
			PluginsAlwaysCloneFresh:      cfg.PluginsAlwaysCloneFresh,
			PluginsPath:                  cfg.PluginsPath,
			PullRequest:                  cfg.PullRequest,
			PullRequestHeadCommit:        cfg.PullRequestHeadCommit,
			PullRequestUsingMergeRefspec: cfg.PullRequestUsingMergeRefspec,
			Queue:                        cfg.Queue,
			RedactedVars:                 cfg.RedactedVars,
			RefSpec:                      cfg.RefSpec,
			Repository:                   cfg.Repository,
			RunInPty:                     runInPty,
			SSHKeyscan:                   cfg.SSHKeyscan,
			Shell:                        cfg.Shell,
			HooksShell:                   cfg.HooksShell,
			StrictSingleHooks:            cfg.StrictSingleHooks,
			Tag:                          cfg.Tag,
			TracingBackend:               tracingBackend,
			TelemetryServiceName:         cfg.TelemetryServiceName,
			TracingTraceParent:           cfg.TracingTraceParent,
			TracingTraceState:            cfg.TracingTraceState,
			JobAPI:                       !cfg.NoJobAPI,
			JobLogsOTLP:                  cfg.JobLogsOTLP,
			JobTimings:                   cfg.JobTimings,
			NoJobTimings:                 cfg.NoJobTimings,
			DisabledWarnings:             cfg.DisableWarningsFor,
			Secrets:                      cfg.Secrets,
			CheckoutAttempts:             cfg.CheckoutAttempts,
		})

		cctx, cancel := context.WithCancel(ctx)
		defer cancel()

		signals := make(chan os.Signal, 1)
		signal.Notify(
			signals, os.Interrupt,
			syscall.SIGHUP,
			syscall.SIGTERM,
			syscall.SIGINT,
			syscall.SIGQUIT,
		)
		defer signal.Stop(signals)

		var (
			cancelled bool
			received  os.Signal
			signalMu  sync.Mutex
		)

		// Listen for signals in the background and cancel the bootstrap
		go func() {
			sig := <-signals
			signalMu.Lock()
			defer signalMu.Unlock()

			// Cancel the bootstrap
			if err := bootstrap.Cancel(); err != nil {
				l.Debugf("Failed to cancel bootstrap: %v", err)
			}

			// Track the state and signal used
			cancelled = true
			received = sig

			// Remove our signal handler so subsequent signals kill
			signal.Stop(signals)
		}()

		// Open the report before running hooks and keep its path out of the
		// environment that bootstrap passes to the job.
		var exitStatusFile *os.File
		if path := os.Getenv(job.BootstrapExitStatusFileEnv); path != "" {
			_ = os.Unsetenv(job.BootstrapExitStatusFileEnv)
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				l.Warnf("Could not open bootstrap exit status file: %v", err)
			} else {
				exitStatusFile = file
				defer file.Close() //nolint:errcheck // Best-effort cleanup.
			}
		}
		exitCode := bootstrap.RunWithExitStatusFile(cctx, exitStatusFile)

		signalMu.Lock()
		defer signalMu.Unlock()

		// If cancelled and our child process returns a non-zero, we should terminate
		// ourselves with the same signal so that our caller can detect and handle appropriately
		if cancelled && runtime.GOOS != "windows" {
			// Per https://pkg.go.dev/os/signal:
			// "A SIGQUIT, SIGILL, SIGTRAP, SIGABRT, SIGSTKFLT, SIGEMT, or
			// SIGSYS signal causes the program to exit with a stack dump."
			// Of these, `received` can only be SIGQUIT.
			if received == syscall.SIGQUIT {
				return &SilentExitError{code: 131} // 128 + 3 (SIGQUIT).
			}
			if err := signalSelf(l, received); err != nil {
				l.Errorf("Failed to signal self: %v", err)
			}
		}

		return &SilentExitError{code: exitCode}
	},
}

func signalSelf(l logger.Logger, sig os.Signal) error {
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		return fmt.Errorf("failed to find current process: %w", err)
	}

	l.Debugf("Terminating bootstrap after cancellation with %v", sig)
	err = p.Signal(sig)
	if err != nil {
		return fmt.Errorf("failed to signal self: %v", err)
	}

	// Wait for a bit to allow the signal to be processed. Without this, the program can exit before the signal actually
	// get sent and received, and the WaitStatus of this process won't indicate that it was signalled.
	// Note that in almost all cases, we won't actually wait for 10 seconds, as the signal is generally processed extremely
	// quickly. Sending ourself a SIGTERM will stop the agent before the time.Sleep is up.
	time.Sleep(10 * time.Second)
	return nil
}
