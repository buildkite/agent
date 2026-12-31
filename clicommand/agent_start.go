package clicommand

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/core"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/agentapi"
	"github.com/buildkite/agent/v4/internal/artifact"
	"github.com/buildkite/agent/v4/internal/awslib"
	"github.com/buildkite/agent/v4/internal/concurrently"
	awssigner "github.com/buildkite/agent/v4/internal/cryptosigner/aws"
	gcpsigner "github.com/buildkite/agent/v4/internal/cryptosigner/gcp"
	vaultsigner "github.com/buildkite/agent/v4/internal/cryptosigner/vault"
	"github.com/buildkite/agent/v4/internal/dockerexec"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/job/hook"
	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/process"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/metrics"
	"github.com/buildkite/agent/v4/status"
	"github.com/buildkite/agent/v4/version"
	"github.com/buildkite/shellwords"
	"github.com/lestrrat-go/jwx/v4/jwk"
	"github.com/urfave/cli/v3"
)

const startDescription = `Usage:

    buildkite-agent start [options...]

Description:

Starts a Buildkite agent. The agent registers with Buildkite using the agent
token, then waits for jobs that match its queue and tags. It runs each job it
receives, streams the job's log output back to Buildkite, and reports the exit
status when the job finishes.

To run a job, the agent calls the bootstrap script. By default this is the
agent's own "bootstrap" subcommand, which checks out the code, runs plugins and
hooks, and then runs the command defined in the pipeline step. You can replace
it with your own script using --bootstrap-script. Jobs run inside a pseudo
terminal (PTY) where one is available, unless you pass --no-pty.

By default the agent runs one job at a time and keeps running until it's
stopped. Use --spawn to run several agents from one process, and
--disconnect-after-job or --disconnect-after-idle-timeout to stop it once its
work is done.

Example:

    $ buildkite-agent start --token xxx --tags "queue=linux,docker=true"

To register with an OIDC token instead of an agent token, point
--workload-identity-source at a file holding a token issued for an agent trust
policy's audience. The agent rereads the file on every registration attempt, so
the token can rotate:

    $ buildkite-agent start --workload-identity-source file:///var/run/secrets/buildkite/token

On AWS or GCP, the agent can get the token itself, using the AWS credentials or
GCP service account available to it. Pass the trust policy's URN as the audience:

    $ buildkite-agent start \
        --workload-identity-source aws-sts \
        --trust-policy urn:buildkite:agent:organization:ORG_UUID:trust-policy:POLICY_UUID
`

const pingModePingOnly = "ping-only"

const acquisitionFailedExitCode = 27 // chosen by fair dice roll

var (
	verificationFailureBehaviors = []string{agent.VerificationBehaviourBlock, agent.VerificationBehaviourWarn}

	pingModes = []string{
		agent.PingModeAuto,
		agent.PingModePollOnly,
		pingModePingOnly, // canonicalises to agent.PingModePollOnly
		agent.PingModeStreamOnly,
	}

	mirrorCheckoutModes = []string{"dissociate", "reference"}

	buildkiteSetEnvironmentVariables = []*regexp.Regexp{
		regexp.MustCompile("^BUILDKITE$"),
		regexp.MustCompile("^BUILDKITE_.*$"),
		regexp.MustCompile("^CI$"),
	}
)

// Adding config requires changes in a few different spots
// - The AgentStartConfig struct with a cli parameter
// - As a flag in the AgentStartCommand (with matching env)
// - Into an env to be passed to the bootstrap in agent/job_runner.go, createEnvironment()
// - Into clicommand/bootstrap.go to read it from the env into the bootstrap config

type AgentStartConfig struct {
	GlobalConfig

	Config string `cli:"config"`

	Name              string   `cli:"name"`
	Priority          string   `cli:"priority"`
	Spawn             int      `cli:"spawn"`
	SpawnPerCPU       int      `cli:"spawn-per-cpu"`
	SpawnWithPriority string   `cli:"spawn-with-priority"`
	RedactedVars      []string `cli:"redacted-vars" normalize:"list"`
	CancelSignal      string   `cli:"cancel-signal"`

	SigningJWKSKeyID string `cli:"signing-jwks-key-id"`

	SigningJWKSFile        string `cli:"signing-jwks-file" normalize:"filepath"`
	SigningAWSKMSKey       string `cli:"signing-aws-kms-key"`
	SigningGCPKMSKey       string `cli:"signing-gcp-kms-key"`
	SigningVaultTransitKey string `cli:"signing-vault-transit-key"`
	DebugSigning           bool   `cli:"debug-signing"`

	VerificationJWKSFile        string `cli:"verification-jwks-file" normalize:"filepath"`
	VerificationFailureBehavior string `cli:"verification-failure-behavior"`

	AcquireJob                  string        `cli:"acquire-job"`
	StartPausedTimeoutInMinutes int           `cli:"start-paused-timeout-in-minutes"`
	DisconnectAfterJob          bool          `cli:"disconnect-after-job"`
	DisconnectAfterIdleTimeout  int           `cli:"disconnect-after-idle-timeout"`
	DisconnectAfterUptime       int           `cli:"disconnect-after-uptime"`
	CancelSignalTimeout         time.Duration `cli:"cancel-signal-timeout"`
	CancelCleanupTimeout        time.Duration `cli:"cancel-cleanup-timeout"`
	PreBootstrapTimeout         time.Duration `cli:"pre-bootstrap-timeout"`
	PostBootstrapTimeout        time.Duration `cli:"post-bootstrap-timeout"`
	ReflectExitStatus           bool          `cli:"reflect-exit-status"`

	EnableJobLogTmpfile bool   `cli:"enable-job-log-tmpfile"`
	JobLogPath          string `cli:"job-log-path" normalize:"filepath"`

	LogFormat            string   `cli:"log-format"`
	WriteJobLogsToStdout bool     `cli:"write-job-logs-to-stdout"`
	JobLogsOTLP          bool     `cli:"job-logs-otlp"`
	NoJobTimings         bool     `cli:"no-job-timings"`
	DisableWarningsFor   []string `cli:"disable-warnings-for" normalize:"list"`

	BuildPath            string   `cli:"build-path" normalize:"filepath" validate:"required"`
	HooksPath            string   `cli:"hooks-path" normalize:"filepath"`
	AdditionalHooksPaths []string `cli:"additional-hooks-paths" normalize:"list"`
	SocketsPath          string   `cli:"sockets-path" normalize:"filepath"`
	PluginsPath          string   `cli:"plugins-path" normalize:"filepath"`

	Shell           string `cli:"shell"`
	HooksShell      string `cli:"hooks-shell"`
	BootstrapScript string `cli:"bootstrap-script" normalize:"commandpath"`
	NoPTY           bool   `cli:"no-pty"`

	Executor                  string   `cli:"executor"`
	ExecutorSmolVMParent      string   `cli:"executor-smolvm-parent"`
	ExecutorDockerImage       string   `cli:"executor-docker-image"`
	ExecutorDockerMountSocket bool     `cli:"executor-docker-mount-socket"`
	ExecutorDockerMount       []string `cli:"executor-docker-mount"`
	ExecutorDockerEnv         []string `cli:"executor-docker-env"`
	ExecutorDockerNetwork     string   `cli:"executor-docker-network"`

	Queue                     string        `cli:"queue"`
	Tags                      []string      `cli:"tags" normalize:"list"`
	TagsFromEC2MetaData       bool          `cli:"tags-from-ec2-meta-data"`
	TagsFromEC2MetaDataPaths  []string      `cli:"tags-from-ec2-meta-data-paths" normalize:"list"`
	TagsFromEC2Tags           bool          `cli:"tags-from-ec2-tags"`
	TagsFromECSMetaData       bool          `cli:"tags-from-ecs-meta-data"`
	TagsFromGCPMetaData       bool          `cli:"tags-from-gcp-meta-data"`
	TagsFromGCPMetaDataPaths  []string      `cli:"tags-from-gcp-meta-data-paths" normalize:"list"`
	TagsFromGCPLabels         bool          `cli:"tags-from-gcp-labels"`
	TagsFromHost              bool          `cli:"tags-from-host"`
	FailOnMissingTags         bool          `cli:"fail-on-missing-tags"`
	WaitForEC2TagsTimeout     time.Duration `cli:"wait-for-ec2-tags-timeout"`
	WaitForEC2MetaDataTimeout time.Duration `cli:"wait-for-ec2-meta-data-timeout"`
	WaitForECSMetaDataTimeout time.Duration `cli:"wait-for-ecs-meta-data-timeout"`
	WaitForGCPLabelsTimeout   time.Duration `cli:"wait-for-gcp-labels-timeout"`

	GitCheckoutFlags            string   `cli:"git-checkout-flags"`
	GitCloneFlags               string   `cli:"git-clone-flags"`
	GitCloneMirrorFlags         string   `cli:"git-clone-mirror-flags"`
	GitCleanFlags               string   `cli:"git-clean-flags"`
	GitFetchFlags               string   `cli:"git-fetch-flags"`
	GitSparseCheckoutPaths      []string `cli:"git-sparse-checkout-paths" normalize:"list"`
	GitSparseCheckoutMode       string   `cli:"git-sparse-checkout-mode"`
	GitAcceleratorURL           string   `cli:"git-accelerator-url"`
	GitAcceleratorHosts         []string `cli:"git-accelerator-hosts" normalize:"list"`
	GitMirrorsPath              string   `cli:"git-mirrors-path" normalize:"filepath"`
	GitMirrorCheckoutMode       string   `cli:"git-mirror-checkout-mode"`
	GitMirrorsLockTimeout       int      `cli:"git-mirrors-lock-timeout"`
	GitMirrorsSkipUpdate        bool     `cli:"git-mirrors-skip-update"`
	GitMirrorsLFSCache          bool     `cli:"git-mirrors-lfs-cache"`
	GitCheckoutTimeout          int      `cli:"git-checkout-timeout"`
	GitCommitVerification       string   `cli:"git-commit-verification"`
	NoGitSubmodules             bool     `cli:"no-git-submodules"`
	GitSubmoduleCloneConfig     []string `cli:"git-submodule-clone-config"`
	SkipCheckout                bool     `cli:"skip-checkout"`
	GitSkipFetchExistingCommits bool     `cli:"git-skip-fetch-existing-commits"`
	GitFetchBaseBranch          string   `cli:"git-fetch-base-branch"`
	CheckoutOverrideMode        string   `cli:"checkout-override-mode"`
	CheckoutAttempts            int      `cli:"checkout-attempts"`

	NoSSHKeyscan            bool     `cli:"no-ssh-keyscan"`
	NoCommandEval           bool     `cli:"no-command-eval"`
	NoLocalHooks            bool     `cli:"no-local-hooks"`
	NoPlugins               bool     `cli:"no-plugins"`
	NoProgramStatus         bool     `cli:"no-program-status"`
	NoPluginValidation      bool     `cli:"no-plugin-validation"`
	PluginsAlwaysCloneFresh bool     `cli:"plugins-always-clone-fresh"`
	NoFeatureReporting      bool     `cli:"no-feature-reporting"`
	AllowedRepositories     []string `cli:"allowed-repositories" normalize:"list"`
	AllowedPlugins          []string `cli:"allowed-plugins" normalize:"list"`

	EnableEnvironmentVariableAllowList      bool     `cli:"enable-environment-variable-allowlist"`
	AllowedEnvironmentVariables             []string `cli:"allowed-environment-variables" normalize:"list"`
	ProtectedEnvironmentVariables           []string `cli:"protected-environment-variables" normalize:"list"`
	ProtectDangerousGitEnvironmentVariables bool     `cli:"protect-dangerous-git-environment-variables"`

	HealthCheckAddr string `cli:"health-check-addr"`

	// Metrics config
	OpenTelemetryMetrics bool `cli:"opentelemetry-metrics"`

	// Tracing config
	OpenTelemetryTracing bool   `cli:"opentelemetry-tracing"`
	TelemetryServiceName string `cli:"telemetry-service-name"`

	// Other shared flags
	StrictSingleHooks               bool          `cli:"strict-single-hooks"`
	KubernetesExec                  bool          `cli:"kubernetes-exec"`
	KubernetesContainerStartTimeout time.Duration `cli:"kubernetes-container-start-timeout"`
	JobContextDir                   string        `cli:"job-context-dir" normalize:"filepath"`
	NoMultipartArtifactUpload       bool          `cli:"no-multipart-artifact-upload"`
	ArtifactUploadConcurrency       int           `cli:"artifact-upload-concurrency"`
	ObjectAttributes                string        `cli:"object-attributes" config:"literal"`

	// API + agent behaviour
	PingMode string `cli:"ping-mode"`

	// API config
	DebugHTTP              bool   `cli:"debug-http"`
	TraceHTTP              bool   `cli:"trace-http"`
	Token                  string `cli:"token"`
	WorkloadIdentitySource string `cli:"workload-identity-source"`
	TrustPolicy            string `cli:"trust-policy"`
	Endpoint               string `cli:"endpoint" validate:"required"`
	NoHTTP2                bool   `cli:"no-http2"`
}

// checkoutOverrideMode resolves the configured mode, forcing strict when command-eval is off.
// AgentStartConfig stores NoCommandEval (the BootstrapConfig sibling stores CommandEval).
func (cfg *AgentStartConfig) checkoutOverrideMode() (env.CheckoutOverrideMode, error) {
	return resolveCheckoutOverrideMode(cfg.CheckoutOverrideMode, !cfg.NoCommandEval)
}

// programStatusEnabled reports whether jobs get program status. It's on by
// default only with the exec executor; explicitlySet means no-program-status
// was given as a flag, environment variable or config file setting, and then
// it decides. Call it after the executor has been resolved.
func (asc AgentStartConfig) programStatusEnabled(explicitlySet bool) bool {
	if explicitlySet {
		return !asc.NoProgramStatus
	}
	return asc.Executor == agent.ExecutorExec
}

func (asc AgentStartConfig) Features(ctx context.Context) []string {
	if asc.NoFeatureReporting {
		return []string{}
	}

	features := make([]string, 0, 9)

	if asc.GitMirrorsPath != "" {
		features = append(features, "git-mirrors")
	}

	if endpointURL, err := url.Parse(asc.Endpoint); err == nil {
		if endpointURL.Host == "agent-edge.buildkite.com" && asc.PingMode != agent.PingModePollOnly {
			features = append(features, "streaming-pings")
		}
	}

	if asc.AcquireJob != "" {
		features = append(features, "acquire-job")
	}

	if asc.OpenTelemetryTracing {
		features = append(features, "opentelemetry-tracing")
	}

	// This agent can consume control-plane OTLP exporter configuration from
	// the registration response (design:
	// https://linear.app/buildkite/issue/A-1641).
	features = append(features, "control-plane-otlp-tracing", "control-plane-otlp-job-logs")

	if !asc.NoJobTimings {
		features = append(features, "job-timings")
	}

	if asc.DisconnectAfterJob {
		features = append(features, "disconnect-after-job")
	}

	if asc.DisconnectAfterIdleTimeout != 0 {
		features = append(features, "disconnect-after-idle")
	}

	if asc.DisconnectAfterUptime != 0 {
		features = append(features, "disconnect-after-uptime")
	}

	if asc.NoPlugins {
		features = append(features, "no-plugins")
	}

	if asc.NoCommandEval {
		features = append(features, "no-script-eval")
	}

	if asc.NoHTTP2 {
		features = append(features, "no-http2")
	}

	if len(asc.AllowedRepositories) > 0 {
		features = append(features, "allowed-repositories")
	}

	if len(asc.AllowedPlugins) > 0 {
		features = append(features, "allowed-plugins")
	}

	for _, exp := range experiments.Enabled(ctx) {
		features = append(features, fmt.Sprintf("experiment-%s", exp))
	}

	if envHasKey("HTTP_PROXY") || envHasKey("http_proxy") {
		features = append(features, "env-http-proxy")
	}

	if envHasKey("GODEBUG") {
		features = append(features, "env-godebug")
	}

	if asc.OpenTelemetryMetrics {
		features = append(features, "opentelemetry-metrics")
	}

	return features
}

func DefaultShell() string {
	// https://github.com/golang/go/blob/master/src/internal/syslist/syslist.go#L17
	switch runtime.GOOS {
	case "windows":
		return `C:\Windows\System32\CMD.exe /S /C`
	case "freebsd", "openbsd":
		return "/usr/local/bin/bash -e -c"
	case "netbsd":
		return "/usr/pkg/bin/bash -e -c"
	default:
		// On most Unix-like systems, bash is at /bin/bash and we prefer to use it
		// directly to avoid PATH manipulation concerns with /usr/bin/env.
		// However, some systems like NixOS or GNU Guix don't have /bin/bash.
		// In those cases, fall back to /usr/bin/env bash which will find bash in PATH.
		if _, err := os.Stat("/bin/bash"); err == nil {
			return "/bin/bash -e -c"
		}
		return "/usr/bin/env bash -e -c"
	}
}

func defaultConfigFilePaths() (paths []string) {
	// Toggle between windows and *nix paths
	if runtime.GOOS == "windows" {
		paths = []string{
			"C:\\buildkite-agent\\buildkite-agent.cfg",
			"$USERPROFILE\\AppData\\Local\\buildkite-agent\\buildkite-agent.cfg",
			"$USERPROFILE\\AppData\\Local\\BuildkiteAgent\\buildkite-agent.cfg",
		}
	} else {
		paths = []string{
			"$HOME/.buildkite-agent/buildkite-agent.cfg",
		}

		// For Apple Silicon Macs, prioritise the `/opt/homebrew` path over `/usr/local`
		if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
			paths = append(paths, "/opt/homebrew/etc/buildkite-agent/buildkite-agent.cfg")
		}

		paths = append(paths, "/usr/local/etc/buildkite-agent/buildkite-agent.cfg", "/etc/buildkite-agent/buildkite-agent.cfg")
	}

	// Also check to see if there's a buildkite-agent.cfg in the folder
	// that the binary is running in.
	exePath, err := os.Executable()
	if err == nil {
		pathToBinary, err := filepath.Abs(filepath.Dir(exePath))
		if err == nil {
			pathToRelativeConfig := filepath.Join(pathToBinary, "buildkite-agent.cfg")
			paths = append([]string{pathToRelativeConfig}, paths...)
		}
	}

	return paths
}

var AgentStartCommand = &cli.Command{
	Name:        "start",
	Usage:       "Starts a Buildkite agent",
	Description: startDescription,
	Flags: append(
		slices.Concat(globalFlags(), artifactObjectAttributeFlags()),
		&cli.StringFlag{
			Name:    "config",
			Value:   "",
			Usage:   "Path to a configuration file",
			Sources: cli.EnvVars("BUILDKITE_AGENT_CONFIG"),
		},
		&cli.StringFlag{
			Name:    "name",
			Value:   "",
			Usage:   "The name of the agent",
			Sources: cli.EnvVars("BUILDKITE_AGENT_NAME"),
		},
		&cli.StringFlag{
			Name:    "priority",
			Value:   "",
			Usage:   "The priority of the agent (higher priorities are assigned work first)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_PRIORITY"),
		},
		&cli.StringFlag{
			Name:    "acquire-job",
			Value:   "",
			Usage:   "Start this agent and only run the specified job, disconnecting after it's finished",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ACQUIRE_JOB"),
		},
		&cli.IntFlag{
			Name:        "start-paused-timeout-in-minutes",
			Usage:       "Register paused for a positive number of whole minutes (server sets the maximum); requires --experiment=start-paused and server organization enablement; automatically resumes even if the host has not been repaired (no default)",
			Sources:     cli.EnvVars("BUILDKITE_AGENT_START_PAUSED_TIMEOUT_MINUTES"),
			HideDefault: true,
		},
		&cli.BoolFlag{
			Name:    "reflect-exit-status",
			Usage:   "When used with --acquire-job, causes the agent to exit with the same exit status as the job (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_REFLECT_EXIT_STATUS"),
		},
		&cli.BoolFlag{
			Name:    "disconnect-after-job",
			Usage:   "Disconnect the agent after running exactly one job. When used in conjunction with the ′--spawn′ flag, each worker booted will run exactly one job (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DISCONNECT_AFTER_JOB"),
		},
		&cli.IntFlag{
			Name:    "disconnect-after-idle-timeout",
			Value:   0,
			Usage:   "The maximum idle time in seconds to wait for a job before disconnecting. The default of 0 means no timeout",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DISCONNECT_AFTER_IDLE_TIMEOUT"),
		},
		&cli.IntFlag{
			Name:    "disconnect-after-uptime",
			Value:   0,
			Usage:   "The maximum uptime in seconds before the agent stops accepting new jobs and shuts down after any running jobs complete. The default of 0 means no timeout",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DISCONNECT_AFTER_UPTIME"),
		},
		cancelSignalTimeoutFlag,
		&cli.DurationFlag{
			Name:    "pre-bootstrap-timeout",
			Value:   agent.DefaultPreBootstrapTimeout,
			Usage:   "Maximum runtime of the pre-bootstrap hook (requires --experiment pre-bootstrap-hook-timeout); timeout rejects the job",
			Sources: cli.EnvVars("BUILDKITE_PRE_BOOTSTRAP_TIMEOUT"),
		},
		&cli.DurationFlag{
			Name:    "post-bootstrap-timeout",
			Value:   time.Second,
			Usage:   "Maximum runtime of the experimental post-bootstrap hook (requires --experiment post-bootstrap-hook); timeout does not change the job result",
			Sources: cli.EnvVars("BUILDKITE_POST_BOOTSTRAP_TIMEOUT"),
		},
		&cli.BoolFlag{
			Name:    "enable-job-log-tmpfile",
			Usage:   "Store the job logs in a temporary file ′BUILDKITE_JOB_LOG_TMPFILE′ that is accessible during the job and removed at the end of the job (default: false)",
			Sources: cli.EnvVars("BUILDKITE_ENABLE_JOB_LOG_TMPFILE"),
		},
		&cli.StringFlag{
			Name:    "job-log-path",
			Usage:   "Location to store job logs created by configuring ′enable-job-log-tmpfile`, by default job log will be stored in TempDir",
			Sources: cli.EnvVars("BUILDKITE_JOB_LOG_PATH"),
		},
		&cli.BoolFlag{
			Name:    "write-job-logs-to-stdout",
			Usage:   "Writes job logs to the agent process' stdout. This simplifies log collection if running agents in Docker (default: false)",
			Sources: cli.EnvVars("BUILDKITE_WRITE_JOB_LOGS_TO_STDOUT"),
		},
		&cli.BoolFlag{
			Name:    "job-logs-otlp",
			Usage:   "Export job logs directly as OpenTelemetry log records using the OTEL_EXPORTER_OTLP_LOGS_* / OTEL_EXPORTER_OTLP_* environment configuration (default: false)",
			Sources: cli.EnvVars("BUILDKITE_JOB_LOGS_OTLP"),
		},
		NoJobTimingsFlag,
		&cli.StringFlag{
			Name:    "shell",
			Value:   DefaultShell(),
			Usage:   "The shell command used to interpret build commands, e.g /bin/bash -e -c",
			Sources: cli.EnvVars("BUILDKITE_SHELL"),
		},
		&cli.StringFlag{
			Name:    "hooks-shell",
			Usage:   "The shell command used to interpret hooks commands, e.g pwsh -Command",
			Sources: cli.EnvVars("BUILDKITE_HOOKS_SHELL"),
		},
		&cli.StringFlag{
			Name:    "queue",
			Usage:   "The queue the agent will listen to for jobs. If not set, the agent will use the default queue. Overwrites the queue tag in the agent's tags",
			Sources: cli.EnvVars("BUILDKITE_AGENT_QUEUE"),
		},
		&cli.StringSliceFlag{
			Name:    "tags",
			Value:   nil,
			Usage:   "A comma-separated list of tags for the agent (for example, \"linux\" or \"mac,xcode=8\")",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-host",
			Usage:   "Include tags from the host (hostname, machine-id, os) (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_HOST"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-ec2-meta-data",
			Usage:   "Include the default set of host EC2 meta-data as tags (instance-id, instance-type, ami-id, and instance-life-cycle)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_EC2_META_DATA"),
		},
		&cli.StringSliceFlag{
			Name:    "tags-from-ec2-meta-data-paths",
			Value:   nil,
			Usage:   "Include additional tags fetched from EC2 meta-data using tag & path suffix pairs, e.g \"tag_name=path/to/value\"",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_EC2_META_DATA_PATHS"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-ec2-tags",
			Usage:   "Include the host's EC2 tags as tags (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_EC2_TAGS"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-ecs-meta-data",
			Usage:   "Include the host's ECS meta-data as tags (container-name, image, and task-arn) (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_ECS_META_DATA"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-gcp-meta-data",
			Usage:   "Include the default set of host Google Cloud instance meta-data as tags (instance-id, machine-type, preemptible, project-id, region, and zone)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_GCP_META_DATA"),
		},
		&cli.StringSliceFlag{
			Name:    "tags-from-gcp-meta-data-paths",
			Value:   nil,
			Usage:   "Include additional tags fetched from Google Cloud instance meta-data using tag & path suffix pairs, e.g \"tag_name=path/to/value\"",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_GCP_META_DATA_PATHS"),
		},
		&cli.BoolFlag{
			Name:    "tags-from-gcp-labels",
			Usage:   "Include the host's Google Cloud instance labels as tags (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TAGS_FROM_GCP_LABELS"),
		},
		&cli.DurationFlag{
			Name:    "wait-for-ec2-tags-timeout",
			Usage:   "The amount of time to wait for tags from EC2 before proceeding",
			Sources: cli.EnvVars("BUILDKITE_AGENT_WAIT_FOR_EC2_TAGS_TIMEOUT"),
			Value:   time.Second * 10,
		},
		&cli.DurationFlag{
			Name:    "wait-for-ec2-meta-data-timeout",
			Usage:   "The amount of time to wait for meta-data from EC2 before proceeding",
			Sources: cli.EnvVars("BUILDKITE_AGENT_WAIT_FOR_EC2_META_DATA_TIMEOUT"),
			Value:   time.Second * 10,
		},
		&cli.DurationFlag{
			Name:    "wait-for-ecs-meta-data-timeout",
			Usage:   "The amount of time to wait for meta-data from ECS before proceeding",
			Sources: cli.EnvVars("BUILDKITE_AGENT_WAIT_FOR_ECS_META_DATA_TIMEOUT"),
			Value:   time.Second * 10,
		},
		&cli.DurationFlag{
			Name:    "wait-for-gcp-labels-timeout",
			Usage:   "The amount of time to wait for labels from GCP before proceeding",
			Sources: cli.EnvVars("BUILDKITE_AGENT_WAIT_FOR_GCP_LABELS_TIMEOUT"),
			Value:   time.Second * 10,
		},
		&cli.BoolFlag{
			Name:    "fail-on-missing-tags",
			Usage:   "Exit the agent with an error if any enabled cloud tag source (EC2, ECS, GCP) fails to return tags (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_FAIL_ON_MISSING_TAGS"),
		},

		// Various git related flags shared with bootstrap
		SkipCheckoutFlag,
		CheckoutOverrideModeFlag,
		GitCheckoutFlagsFlag,
		GitCloneFlagsFlag,
		GitCleanFlagsFlag,
		GitCommitVerificationFlag,
		GitFetchFlagsFlag,
		GitSparseCheckoutPathsFlag,
		GitSparseCheckoutModeFlag,
		GitCloneMirrorFlagsFlag,
		GitAcceleratorURLFlag,
		GitAcceleratorHostsFlag,
		GitMirrorsPathFlag,
		GitMirrorCheckoutModeFlag,
		GitMirrorsLockTimeoutFlag,
		GitMirrorsSkipUpdateFlag,
		GitMirrorsLFSCacheFlag,
		GitCheckoutTimeoutFlag,
		GitSubmoduleCloneConfigFlag,
		GitSkipFetchExistingCommitsFlag,
		GitFetchBaseBranchFlag,
		CheckoutAttemptsFlag,

		&cli.StringFlag{
			Name: "executor",
			Usage: "How to launch each job's bootstrap. One of: exec, which runs --bootstrap-script " +
				"as a local process, docker (Linux only; requires --experiment docker-executor), or smolvm (Linux only; requires --experiment smolvm-executor). Default: exec",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR"),
			// No Value: leaving it empty lets resolveExecutor tell an unset
			// executor apart from an explicit one that conflicts with
			// --kubernetes-exec.
		},
		&cli.StringFlag{
			Name:    "executor-smolvm-parent",
			Usage:   "Running branchable SmolVM machine containing /usr/local/bin/buildkite-agent. Each job runs in a new branch",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_SMOLVM_PARENT"),
		},
		&cli.StringFlag{
			Name:    "executor-docker-image",
			Usage:   "Default image when Buildkite does not specify one. The image must supply the configured shell, Git and CA certificates",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_DOCKER_IMAGE"),
		},
		&cli.BoolFlag{
			Name:    "executor-docker-mount-socket",
			Usage:   "Mount the Docker daemon socket into job containers, giving jobs control of the Docker host",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_DOCKER_MOUNT_SOCKET"),
		},
		&cli.StringSliceFlag{
			Name: "executor-docker-mount",
			Usage: "An extra bind mount for docker executor job containers, as src:dst or src:dst:ro. " +
				"HOME in the container is /tmp/buildkite-home, but ssh reads its config and keys from the " +
				"agent user's home directory in /etc/passwd, so mount ~/.ssh at that path. Can be repeated",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_DOCKER_MOUNT"),
		},
		&cli.StringSliceFlag{
			Name: "executor-docker-env",
			Usage: "An extra environment variable for docker executor job containers, as KEY=VALUE, or " +
				"KEY to copy the value from the agent's environment (use KEY for values containing commas). " +
				"Job environment variables take precedence. Can be repeated",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_DOCKER_ENV"),
		},
		&cli.StringFlag{
			Name:    "executor-docker-network",
			Usage:   "The Docker network mode for docker executor job containers (default: Docker's default bridge network)",
			Sources: cli.EnvVars("BUILDKITE_EXECUTOR_DOCKER_NETWORK"),
		},
		&cli.StringFlag{
			Name:    "bootstrap-script",
			Value:   "",
			Usage:   "The command that is executed for bootstrapping a job, defaults to the bootstrap sub-command of this binary",
			Sources: cli.EnvVars("BUILDKITE_BOOTSTRAP_SCRIPT_PATH"),
		},

		// Various file path flags shared with agent start
		BuildPathFlag,
		HooksPathFlag,
		AdditionalHooksPathsFlag,
		SocketsPathFlag,
		PluginsPathFlag,

		&cli.StringFlag{
			Name:    "health-check-addr",
			Usage:   "Start an HTTP server on this addr:port that returns whether the agent is healthy, disabled by default",
			Sources: cli.EnvVars("BUILDKITE_AGENT_HEALTH_CHECK_ADDR"),
		},
		&cli.BoolFlag{
			Name:    "no-pty",
			Usage:   "Do not run jobs within a pseudo terminal (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_PTY"),
		},
		&cli.BoolFlag{
			Name:    "no-ssh-keyscan",
			Usage:   "Require known SSH host keys for the default checkout instead of accepting new keys (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_SSH_KEYSCAN"),
		},
		&cli.BoolFlag{
			Name:    "no-command-eval",
			Usage:   "Don't allow this agent to run arbitrary console commands, including plugins; also forces checkout-override-mode to 'strict' (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_COMMAND_EVAL"),
		},
		&cli.BoolFlag{
			Name:    "no-plugins",
			Usage:   "Don't allow this agent to load plugins (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_PLUGINS"),
		},
		&cli.BoolFlag{
			Name:    "no-program-status",
			Usage:   "Don't process OSC 7501 program status reports in job logs, report the job's progress as program status, or set BUILDKITE_PROGRAM_STATUS=true in jobs. Program status is off by default with the kubernetes and docker executors; set this to false to turn it on (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_PROGRAM_STATUS"),
		},
		&cli.BoolFlag{
			Name:    "no-plugin-validation",
			Usage:   "Don't validate plugin configuration and requirements (default: true)",
			Value:   true,
			Sources: cli.EnvVars("BUILDKITE_NO_PLUGIN_VALIDATION"),
		},
		&cli.BoolFlag{
			Name:    "plugins-always-clone-fresh",
			Usage:   "Always make a new clone of plugin source, even if already present (default: false)",
			Sources: cli.EnvVars("BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH"),
		},
		&cli.BoolFlag{
			Name:    "no-local-hooks",
			Usage:   "Don't allow local hooks to be run from checked out repositories (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_LOCAL_HOOKS"),
		},
		&cli.BoolFlag{ // git-submodules in bootstrap
			Name:    "no-git-submodules",
			Usage:   "Don't automatically checkout git submodules (default: false)",
			Sources: cli.EnvVars("BUILDKITE_NO_GIT_SUBMODULES", "BUILDKITE_DISABLE_GIT_SUBMODULES"),
		},
		&cli.BoolFlag{
			Name:    "no-feature-reporting",
			Usage:   "Disables sending a list of enabled features back to the Buildkite mothership. We use this information to measure feature usage, but if you're not comfortable sharing that information then that's totally okay :) (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_NO_FEATURE_REPORTING"),
		},
		&cli.StringSliceFlag{
			Name:    "allowed-repositories",
			Value:   nil,
			Usage:   `A comma-separated list of regular expressions representing repositories the agent is allowed to clone (for example, "^git@github.com:buildkite/.*" or "^https://github.com/buildkite/.*")`,
			Sources: cli.EnvVars("BUILDKITE_ALLOWED_REPOSITORIES"),
		},
		&cli.BoolFlag{
			Name:    "enable-environment-variable-allowlist",
			Usage:   "Only run jobs where all environment variables are allowed by the allowed-environment-variables option, or have been set by Buildkite (default: false)",
			Sources: cli.EnvVars("BUILDKITE_ENABLE_ENVIRONMENT_VARIABLE_ALLOWLIST"),
		},
		ProtectedEnvironmentVariablesFlag,
		ProtectDangerousGitEnvironmentVariablesFlag,
		&cli.StringSliceFlag{
			Name:    "allowed-environment-variables",
			Value:   nil,
			Usage:   `A comma-separated list of regular expressions representing environment variables the agent will pass to jobs (for example, "^MYAPP_.*$"). Environment variables set by Buildkite will always be allowed. Requires --enable-environment-variable-allowlist to be set`,
			Sources: cli.EnvVars("BUILDKITE_ALLOWED_ENVIRONMENT_VARIABLES"),
		},
		&cli.StringSliceFlag{
			Name:    "allowed-plugins",
			Value:   nil,
			Usage:   `A comma-separated list of regular expressions representing plugins the agent is allowed to use (for example, "^buildkite-plugins/.*$" or "^/var/lib/buildkite-plugins/.*")`,
			Sources: cli.EnvVars("BUILDKITE_ALLOWED_PLUGINS"),
		},
		&cli.BoolFlag{
			Name:    "opentelemetry-metrics",
			Usage:   "Enable agent metrics export over OpenTelemetry OTLP. Configure OTLP with standard OTEL_EXPORTER_OTLP_* env vars (default: false)",
			Sources: cli.EnvVars("BUILDKITE_OPENTELEMETRY_METRICS"),
		},
		&cli.StringFlag{
			Name:    "log-format",
			Usage:   "The format to use for the logger output",
			Sources: cli.EnvVars("BUILDKITE_LOG_FORMAT"),
			Value:   "text",
		},
		&cli.IntFlag{
			Name:    "spawn",
			Usage:   "The number of agents to spawn in parallel (mutually exclusive with --spawn-per-cpu)",
			Value:   1,
			Sources: cli.EnvVars("BUILDKITE_AGENT_SPAWN"),
		},
		&cli.IntFlag{
			Name:    "spawn-per-cpu",
			Usage:   "The number of agents to spawn per cpu in parallel (mutually exclusive with --spawn)",
			Value:   0,
			Sources: cli.EnvVars("BUILDKITE_AGENT_SPAWN_PER_CPU"),
		},
		&cli.StringFlag{
			Name:    "spawn-with-priority",
			Usage:   `Assign priorities to every spawned agent (when using --spawn or --spawn-per-cpu). Pass "static" (the configured --priority for every agent, or no priority if unset), "ascending" (1, 2, 3, ...), or "descending" (-1, -2, -3, ...). Descending helps jobs be assigned across all hosts when the value of --spawn varies between hosts`,
			Value:   "static",
			Sources: cli.EnvVars("BUILDKITE_AGENT_SPAWN_WITH_PRIORITY"),
		},
		cancelSignalFlag,
		cancelCleanupTimeoutFlag,
		&cli.BoolFlag{
			Name:    "opentelemetry-tracing",
			Usage:   "Enable tracing for build jobs with OpenTelemetry OTLP. Configure OTLP with standard OTEL_EXPORTER_OTLP_* env vars (default: false)",
			Sources: cli.EnvVars("BUILDKITE_OPENTELEMETRY_TRACING"),
		},
		&cli.StringFlag{
			Name:    "telemetry-service-name",
			Usage:   "Service name to use when reporting telemetry.",
			Sources: cli.EnvVars("BUILDKITE_TELEMETRY_SERVICE_NAME"),
			Value:   "buildkite-agent",
		},
		&cli.StringFlag{
			Name:      "verification-jwks-file",
			Usage:     "Path to a file containing a JSON Web Key Set (JWKS), used to verify job signatures. ",
			Sources:   cli.EnvVars("BUILDKITE_AGENT_VERIFICATION_JWKS_FILE"),
			TakesFile: true,
		},
		&cli.StringFlag{
			Name:      "signing-jwks-file",
			Usage:     `Path to a file containing a signing key. Passing this flag enables pipeline signing for all pipelines uploaded by this agent. For hmac-sha256, the raw file content is used as the shared key. When using Docker containers to upload pipeline steps dynamically, use environment variable propagation (for example, "docker run -e BUILDKITE_AGENT_JWKS_FILE") to allow all steps within the pipeline to be signed.`,
			Sources:   cli.EnvVars("BUILDKITE_AGENT_SIGNING_JWKS_FILE"),
			TakesFile: true,
		},
		&cli.StringFlag{
			Name:    "signing-jwks-key-id",
			Usage:   "The JWKS key ID to use when signing the pipeline. If omitted, and the signing JWKS contains only one key, that key will be used.",
			Sources: cli.EnvVars("BUILDKITE_AGENT_SIGNING_JWKS_KEY_ID"),
		},
		&cli.StringFlag{
			Name:    "signing-aws-kms-key",
			Usage:   "The KMS KMS key ID, or key alias used when signing and verifying the pipeline.",
			Sources: cli.EnvVars("BUILDKITE_AGENT_SIGNING_AWS_KMS_KEY"),
		},
		&cli.StringFlag{
			Name:    "signing-gcp-kms-key",
			Usage:   "The GCP KMS key resource name used when signing and verifying the pipeline. Format: projects/*/locations/*/keyRings/*/cryptoKeys/*/cryptoKeyVersions/*",
			Sources: cli.EnvVars("BUILDKITE_AGENT_SIGNING_GCP_KMS_KEY"),
		},
		vaultTransitSigningFlag(),
		&cli.BoolFlag{
			Name:    "debug-signing",
			Usage:   "Enable debug logging for pipeline signing. This can potentially leak secrets to the logs as it prints each step in full before signing. Requires debug logging to be enabled (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DEBUG_SIGNING"),
		},
		&cli.StringFlag{
			Name:    "verification-failure-behavior",
			Value:   agent.VerificationBehaviourBlock,
			Usage:   fmt.Sprintf("The behavior when a job is received without a valid verifiable signature (without a signature, with an invalid signature, or with a signature that fails verification). One of: %v. Defaults to %s", verificationFailureBehaviors, agent.VerificationBehaviourBlock),
			Sources: cli.EnvVars("BUILDKITE_AGENT_JOB_VERIFICATION_NO_SIGNATURE_BEHAVIOR"),
		},
		&cli.StringSliceFlag{
			Name:    "disable-warnings-for",
			Usage:   "A list of warning IDs to disable",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DISABLE_WARNINGS_FOR"),
		},

		// API + agent behaviour
		&cli.StringFlag{
			Name:    "ping-mode",
			Usage:   "Selects available protocols for dispatching work to this agent. One of auto (default, prefer streaming, but fall back to polling when necessary), poll-only, or stream-only.",
			Value:   "auto",
			Sources: cli.EnvVars("BUILDKITE_AGENT_PING_MODE"),
		},

		// API Flags
		AgentRegisterTokenFlag, // != AgentAccessToken
		&cli.StringFlag{
			Name:    "workload-identity-source",
			Usage:   "Register with a workload identity instead of --token. One of file://PATH, to read an OIDC token issued for an agent trust policy's audience from PATH on every registration attempt; aws-sts, to get one from AWS STS GetWebIdentityToken; or gcp-metadata, to get one from the GCP metadata server. aws-sts and gcp-metadata need --trust-policy",
			Sources: cli.EnvVars("BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE"),
		},
		&cli.StringFlag{
			Name:    "trust-policy",
			Usage:   "The agent trust policy's URN, used as the token's audience with --workload-identity-source aws-sts or gcp-metadata, such as urn:buildkite:agent:organization:ORG_UUID:trust-policy:POLICY_UUID",
			Sources: cli.EnvVars("BUILDKITE_AGENT_TRUST_POLICY"),
		},
		EndpointFlag,
		NoHTTP2Flag,
		DebugHTTPFlag,
		TraceHTTPFlag,

		// Kubernetes
		&cli.BoolFlag{
			Name: "kubernetes-exec",
			Usage: "This is intended to be used only by the Buildkite k8s stack " +
				"(github.com/buildkite/agent-stack-k8s); it enables a Unix socket for transporting " +
				"logs and exit statuses between containers in a pod (default: false)",
			Sources: cli.EnvVars("BUILDKITE_KUBERNETES_EXEC"),
		},
		&cli.DurationFlag{
			Name:    "kubernetes-container-start-timeout",
			Usage:   "Timeout for waiting for all containers to start in a Kubernetes pod (default: 5m)",
			Sources: cli.EnvVars("BUILDKITE_KUBERNETES_CONTAINER_START_TIMEOUT"),
			Value:   5 * time.Minute,
		},
		JobContextDirFlag,

		// Other shared flags
		RedactedVars,
		StrictSingleHooksFlag,
		NoMultipartArtifactUploadFlag,
		AgentArtifactUploadConcurrencyFlag,
	),
	Action: func(ctx context.Context, c *cli.Command) error {
		// If a plaintext registration token was passed via the command line
		// or environment, re-exec (on Unix) with the token passed over a pipe
		// instead, so it isn't readable in /proc/PID/cmdline or
		// /proc/PID/environ for the life of the agent. On success this
		// replaces the process and never returns.
		if err := reexecToScrubRegistrationToken(); err != nil {
			_, _ = fmt.Fprintf(c.Root().ErrWriter, "Couldn't re-exec to remove the registration token from the process command line/environment, continuing anyway: %v\n", err)
		}

		ctx, cfg, l, configFile, done := setupLoggerAndConfig[AgentStartConfig](ctx, c, withConfigFilePaths(
			defaultConfigFilePaths(),
		))
		defer done()

		if configFile != nil {
			l.WithFields(logger.StringField("path", configFile.LoadedPath)).Infof("Configuration loaded")
		}

		// Reject malformed defaults before registering an agent. Provider limits
		// are checked at upload time, when the destination is known.
		if _, err := artifact.ParseObjectAttributes(cfg.ObjectAttributes); err != nil {
			return fmt.Errorf("object-attributes: %w", err)
		}

		const pauseDurationGuidance = "--start-paused-timeout-in-minutes (BUILDKITE_AGENT_START_PAUSED_TIMEOUT_MINUTES, config start-paused-timeout-in-minutes) must be a positive whole number of minutes that fits in a duration, for example 60. See buildkite-agent start --help"
		durationSet := c.IsSet("start-paused-timeout-in-minutes")
		if raw, set := os.LookupEnv("BUILDKITE_AGENT_START_PAUSED_TIMEOUT_MINUTES"); !durationSet && set && raw == "" {
			return errors.New(pauseDurationGuidance)
		}
		if configFile != nil {
			if raw, ok := configFile.Config["start-paused-timeout-in-minutes"]; ok && !durationSet {
				durationSet = true
				value, err := strconv.Atoi(raw)
				if err != nil {
					return fmt.Errorf("invalid config start-paused-timeout-in-minutes=%q: %s", raw, pauseDurationGuidance)
				}
				cfg.StartPausedTimeoutInMinutes = value
			}
		}
		if durationSet {
			if cfg.AcquireJob != "" {
				return errors.New("--start-paused-timeout-in-minutes cannot be used with --acquire-job; remove one option")
			}
			if cfg.StartPausedTimeoutInMinutes < 1 || int64(cfg.StartPausedTimeoutInMinutes) > math.MaxInt64/int64(time.Minute) {
				return errors.New(pauseDurationGuidance)
			}
			if !experiments.IsEnabled(ctx, experiments.StartPaused) {
				return errors.New("--start-paused-timeout-in-minutes requires --experiment=start-paused (BUILDKITE_AGENT_EXPERIMENT=start-paused, config experiment=start-paused); agent will not register")
			}
		}

		workloadIdentity, err := workloadIdentitySource(ctx, cfg.Token, cfg.WorkloadIdentitySource, cfg.TrustPolicy)
		if err != nil {
			return err
		}

		// Resolve indirect registration tokens (fd://N from the re-exec
		// above, or file://PATH) into the real token.
		if isIndirectToken(cfg.Token) {
			token, err := resolveToken(cfg.Token)
			if err != nil {
				return fmt.Errorf("failed to resolve registration token %q: %w", cfg.Token, err)
			}
			cfg.Token = token
		}

		// used later to force the shutdown of the agent
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Capture whether the operator explicitly configured
		// tracing-propagate-traceparent before UnsetConfigFromEnvironment
		// removes the env var below: an explicit local false must win over
		// control-plane tracing policy (see agent.ApplyControlPlaneTracing).
		localPropagateTraceparentSet := c.IsSet("tracing-propagate-traceparent")
		if _, ok := os.LookupEnv("BUILDKITE_TRACING_PROPAGATE_TRACEPARENT"); ok {
			localPropagateTraceparentSet = true
		}
		if configFile != nil {
			if _, exists := configFile.Config["tracing-propagate-traceparent"]; exists {
				localPropagateTraceparentSet = true
			}
		}

		localTracingSet := c.IsSet("opentelemetry-tracing")
		if _, ok := os.LookupEnv("BUILDKITE_OPENTELEMETRY_TRACING"); ok {
			localTracingSet = true
		}
		if configFile != nil {
			if _, exists := configFile.Config["opentelemetry-tracing"]; exists {
				localTracingSet = true
			}
		}

		// A local false must remain an opt-out after configuration env is removed.
		localJobLogsSet := c.IsSet("job-logs-otlp")
		if _, ok := os.LookupEnv("BUILDKITE_JOB_LOGS_OTLP"); ok {
			localJobLogsSet = true
		}
		if configFile != nil {
			if _, exists := configFile.Config["job-logs-otlp"]; exists {
				localJobLogsSet = true
			}
		}

		noProgramStatusSet := c.IsSet("no-program-status")
		if _, ok := os.LookupEnv("BUILDKITE_NO_PROGRAM_STATUS"); ok {
			noProgramStatusSet = true
		}
		if configFile != nil {
			if _, exists := configFile.Config["no-program-status"]; exists {
				noProgramStatusSet = true
			}
		}

		// Remove any config env from the environment to prevent them propagating to bootstrap
		if err := UnsetConfigFromEnvironment(c); err != nil {
			return fmt.Errorf("failed to unset config from environment: %w", err)
		}

		if cfg.SigningVaultTransitKey != "" {
			if err := checkVaultTransitSigningConflict(cfg.SigningVaultTransitKey, cfg.SigningJWKSFile, cfg.SigningAWSKMSKey, cfg.SigningGCPKMSKey); err != nil {
				return err
			}
			// Startup needs only the reference. Upload processes connect to Vault;
			// workers verify independently using the configured public JWKS.
			if err := vaultsigner.ValidateKeyReference(cfg.SigningVaultTransitKey); err != nil {
				return fmt.Errorf("invalid signing-vault-transit-key: %w", err)
			}
		}

		if !slices.Contains(mirrorCheckoutModes, cfg.GitMirrorCheckoutMode) {
			return fmt.Errorf("invalid git mirror checkout mode %q, must be one of %v", cfg.GitMirrorCheckoutMode, mirrorCheckoutModes)
		}

		sparseCheckoutMode, err := job.ParseSparseCheckoutMode(cfg.GitSparseCheckoutMode)
		if err != nil {
			return err
		}

		if !slices.Contains(pingModes, cfg.PingMode) {
			return fmt.Errorf("invalid ping mode %q, must be one of %v", cfg.PingMode, pingModes)
		}
		// Calling it "ping-only" was a mistake, so canonicalise it to "poll-only"
		// on the very remote chance someone is using that.
		if cfg.PingMode == pingModePingOnly {
			cfg.PingMode = agent.PingModePollOnly
		}

		executor, err := resolveExecutor(cfg.Executor, cfg.KubernetesExec)
		if err != nil {
			return err
		}
		cfg.Executor = executor
		if cfg.Executor == agent.ExecutorSmolVM {
			switch {
			case !experiments.IsEnabled(ctx, experiments.SmolVMExecutor):
				return fmt.Errorf("--executor smolvm requires --experiment %s", experiments.SmolVMExecutor)
			case runtime.GOOS != "linux":
				return errors.New("--executor smolvm requires Linux")
			case cfg.BootstrapScript != "":
				return errors.New("--bootstrap-script cannot be combined with --executor smolvm")
			case cfg.ExecutorSmolVMParent == "":
				return errors.New("--executor smolvm requires --executor-smolvm-parent")
			}
			if _, err := exec.LookPath("smolvm"); err != nil {
				return fmt.Errorf("locating smolvm: %w", err)
			}
		} else if cfg.ExecutorSmolVMParent != "" {
			return errors.New("--executor-smolvm-parent requires --executor smolvm")
		}
		if cfg.Executor != agent.ExecutorDocker && (cfg.ExecutorDockerImage != "" || !cfg.ExecutorDockerMountSocket || len(cfg.ExecutorDockerMount) > 0 || len(cfg.ExecutorDockerEnv) > 0 || cfg.ExecutorDockerNetwork != "") {
			l.Warnf("executor-docker-* settings are ignored because the executor is %s, not docker", cfg.Executor)
		}
		if cfg.Executor == agent.ExecutorDocker {
			if !experiments.IsEnabled(ctx, experiments.DockerExecutor) {
				return fmt.Errorf("--executor docker requires --experiment %s", experiments.DockerExecutor)
			}
			if cfg.BootstrapScript != "" {
				return fmt.Errorf("--bootstrap-script cannot be combined with --executor docker")
			}
			// Jobs see the job context dir through a bind mount, so give
			// them a dedicated one rather than the whole temp dir.
			if cfg.JobContextDir == "" {
				dir, err := os.MkdirTemp("", "buildkite-job-context-")
				if err != nil {
					return fmt.Errorf("creating a job context dir for the docker executor: %w", err)
				}
				defer os.RemoveAll(dir) //nolint:errcheck // Best effort on the way out.
				cfg.JobContextDir = dir
			}
		}

		validSpawnWithPriorities := []string{"static", "ascending", "descending"}
		if !slices.Contains(validSpawnWithPriorities, cfg.SpawnWithPriority) {
			return fmt.Errorf("invalid spawn-with-priority, must be one of %v", validSpawnWithPriorities)
		}

		if cfg.VerificationJWKSFile != "" {
			if !slices.Contains(verificationFailureBehaviors, cfg.VerificationFailureBehavior) {
				return fmt.Errorf(
					"invalid job verification no signature behavior %q. Must be one of: %v",
					cfg.VerificationFailureBehavior,
					verificationFailureBehaviors,
				)
			}
		}

		// The config file is loaded after CLI flag validation, so validate its
		// commit verification and base branch fetch values here as well.
		if err := validateGitCommitVerification(cfg.GitCommitVerification); err != nil {
			return err
		}
		if err := validateGitFetchBaseBranch(cfg.GitFetchBaseBranch); err != nil {
			return err
		}
		if err := validateGitAcceleratorCloneKit(ctx); err != nil {
			return err
		}
		if experiments.IsEnabled(ctx, experiments.GitAcceleratorMirror) {
			if err := job.ValidateGitAcceleratorConfig(cfg.GitAcceleratorURL, cfg.GitAcceleratorHosts); err != nil {
				return err
			}
		} else if cfg.GitAcceleratorURL != "" || len(cfg.GitAcceleratorHosts) > 0 {
			l.Warnf("git-accelerator-* settings are ignored because the %s experiment is not enabled", experiments.GitAcceleratorMirror)
		}

		// Force some settings if on Windows (these aren't supported yet)
		if runtime.GOOS == "windows" {
			cfg.NoPTY = true
		}

		if cfg.BootstrapScript == "" && cfg.Executor != agent.ExecutorDocker && cfg.Executor != agent.ExecutorSmolVM {
			exePath, err := os.Executable()
			if err != nil {
				return errors.New("unable to find executable path for bootstrap")
			}
			cfg.BootstrapScript = fmt.Sprintf("%s bootstrap", shellwords.Quote(exePath))
		}

		isSetNoPlugins := c.IsSet("no-plugins")
		if configFile != nil {
			if _, exists := configFile.Config["no-plugins"]; exists {
				isSetNoPlugins = true
			}
		}

		// Show a warning if plugins are enabled by no-command-eval or no-local-hooks is set
		if isSetNoPlugins && !cfg.NoPlugins {
			msg := "Plugins have been specifically enabled, despite %s being enabled. " +
				"Plugins can execute arbitrary hooks and commands, make sure you are " +
				"whitelisting your plugins in " +
				"your environment hook."

			switch {
			case cfg.NoCommandEval:
				l.Warnf(msg, "no-command-eval")
			case cfg.NoLocalHooks:
				l.Warnf(msg, "no-local-hooks")
			}
		}

		// Turning off command eval or local hooks will also turn off plugins unless
		// `--no-plugins=false` is provided specifically
		if (cfg.NoCommandEval || cfg.NoLocalHooks) && !isSetNoPlugins {
			cfg.NoPlugins = true
		}

		checkoutMode, err := cfg.checkoutOverrideMode()
		if err != nil {
			return err
		}

		// Guess the shell if none is provided
		if cfg.Shell == "" {
			cfg.Shell = DefaultShell()
		}

		mc := metrics.NewCollector(l, metrics.CollectorConfig{
			Enabled:     cfg.OpenTelemetryMetrics,
			ServiceName: cfg.TelemetryServiceName,
		})

		if experiments.IsEnabled(ctx, experiments.AgentAPI) {
			shutdown, err := runAgentAPI(ctx, l, cfg.SocketsPath)
			if err != nil {
				return err
			}
			defer shutdown()
		}

		// if the agent is provided a KMS key ID, it should use the KMS signer, otherwise
		// it should load the JWKS from the file
		var verificationJWKS any
		switch {
		case cfg.SigningAWSKMSKey != "":

			var logMode aws.ClientLogMode
			// log requests and retries if we are debugging signing
			// see https://aws.github.io/aws-sdk-go-v2/docs/configuring-sdk/logging/
			if cfg.DebugSigning {
				logMode = aws.LogRetries | aws.LogRequest
			}

			// this is currently loaded here to ensure it is ONLY loaded if the agent is using KMS for signing
			// this will limit the possible impact of this new SDK on the rest of the agent users
			awscfg, err := awslib.GetConfigV2(
				ctx,
				config.WithClientLogMode(logMode),
			)
			if err != nil {
				return err
			}

			// assign a crypto signer which uses the KMS key to sign the pipeline
			verificationJWKS, err = awssigner.NewKMS(kms.NewFromConfig(awscfg), cfg.SigningAWSKMSKey)
			if err != nil {
				return fmt.Errorf("couldn't create AWS KMS signer: %w", err)
			}

		case cfg.SigningGCPKMSKey != "":
			// assign a crypto signer which uses the GCP KMS key to sign the pipeline
			verificationJWKS, err = gcpsigner.NewKMS(ctx, cfg.SigningGCPKMSKey)
			if err != nil {
				return fmt.Errorf("couldn't create GCP KMS signer: %w", err)
			}

		case cfg.VerificationJWKSFile != "":
			var err error
			verificationJWKS, err = parseAndValidateJWKS(ctx, "verification", cfg.VerificationJWKSFile)
			if err != nil {
				l.Fatalf("Verification JWKS failed validation: %v", err)
			}
		}

		if cfg.SigningJWKSFile != "" {
			// The actual JWKS itself doesn't get used until `buildkite-agent pipeline upload` is called, but validate it here anyway
			signingJWKS, err := parseAndValidateJWKS(ctx, "signing", cfg.SigningJWKSFile)
			if err != nil {
				l.Fatalf("Signing JWKS failed validation: %v", err)
			}

			for i := range signingJWKS.Len() {
				key, _ := signingJWKS.Key(i)
				if err := checkSigningKey(key); err != nil {
					l.Fatalf("Signing JWKS failed validation: %v", err)
				}
			}
		}

		if len(cfg.AllowedEnvironmentVariables) > 0 && !cfg.EnableEnvironmentVariableAllowList {
			l.Fatalf("allowed-environment-variables is set, but enable-environment-variable-allowlist is not set")
		}

		if _, err := env.ProtectedEnvPatterns(cfg.ProtectedEnvironmentVariables, cfg.ProtectDangerousGitEnvironmentVariables); err != nil {
			return err
		}

		var allowedEnvironmentVariables []*regexp.Regexp
		if cfg.EnableEnvironmentVariableAllowList {
			allowedEnvironmentVariables = append(allowedEnvironmentVariables, buildkiteSetEnvironmentVariables...)

			for _, v := range cfg.AllowedEnvironmentVariables {
				re, err := regexp.Compile(v)
				if err != nil {
					l.Fatalf("Regex %s in allowed-environment-variables failed to compile: %v", v, err)
				}

				allowedEnvironmentVariables = append(allowedEnvironmentVariables, re)
			}
		}

		// AgentConfiguration is the runtime configuration for an agent
		agentConf := agent.AgentConfiguration{
			BootstrapScript:                         cfg.BootstrapScript,
			BuildPath:                               cfg.BuildPath,
			SocketsPath:                             cfg.SocketsPath,
			GitAcceleratorURL:                       cfg.GitAcceleratorURL,
			GitAcceleratorHosts:                     cfg.GitAcceleratorHosts,
			GitMirrorsPath:                          cfg.GitMirrorsPath,
			GitMirrorCheckoutMode:                   cfg.GitMirrorCheckoutMode,
			GitMirrorsLockTimeout:                   cfg.GitMirrorsLockTimeout,
			GitMirrorsSkipUpdate:                    cfg.GitMirrorsSkipUpdate,
			GitMirrorsLFSCache:                      cfg.GitMirrorsLFSCache,
			HooksPath:                               cfg.HooksPath,
			AdditionalHooksPaths:                    cfg.AdditionalHooksPaths,
			PluginsPath:                             cfg.PluginsPath,
			GitCheckoutFlags:                        cfg.GitCheckoutFlags,
			GitCheckoutTimeout:                      cfg.GitCheckoutTimeout,
			GitCloneFlags:                           cfg.GitCloneFlags,
			GitCloneMirrorFlags:                     cfg.GitCloneMirrorFlags,
			GitCleanFlags:                           cfg.GitCleanFlags,
			GitCommitVerification:                   cfg.GitCommitVerification,
			GitFetchFlags:                           cfg.GitFetchFlags,
			GitSparseCheckoutPaths:                  cfg.GitSparseCheckoutPaths,
			GitSparseCheckoutMode:                   sparseCheckoutMode,
			GitSubmodules:                           !cfg.NoGitSubmodules,
			GitSubmoduleCloneConfig:                 cfg.GitSubmoduleCloneConfig,
			SkipCheckout:                            cfg.SkipCheckout,
			GitSkipFetchExistingCommits:             cfg.GitSkipFetchExistingCommits,
			GitFetchBaseBranch:                      cfg.GitFetchBaseBranch,
			CheckoutOverrideMode:                    checkoutMode,
			CheckoutAttempts:                        cfg.CheckoutAttempts,
			SSHKeyscan:                              !cfg.NoSSHKeyscan,
			CommandEval:                             !cfg.NoCommandEval,
			PluginsEnabled:                          !cfg.NoPlugins,
			ProgramStatusEnabled:                    cfg.programStatusEnabled(noProgramStatusSet),
			PluginValidation:                        !cfg.NoPluginValidation,
			PluginsAlwaysCloneFresh:                 cfg.PluginsAlwaysCloneFresh,
			LocalHooksEnabled:                       !cfg.NoLocalHooks,
			AllowedEnvironmentVariables:             allowedEnvironmentVariables,
			ProtectedEnvironmentVariables:           cfg.ProtectedEnvironmentVariables,
			ProtectDangerousGitEnvironmentVariables: cfg.ProtectDangerousGitEnvironmentVariables,
			StrictSingleHooks:                       cfg.StrictSingleHooks,
			RunInPty:                                !cfg.NoPTY,
			DisconnectAfterJob:                      cfg.DisconnectAfterJob,
			DisconnectAfterIdleTimeout:              time.Duration(cfg.DisconnectAfterIdleTimeout) * time.Second,
			DisconnectAfterUptime:                   time.Duration(cfg.DisconnectAfterUptime) * time.Second,
			CancelSignalTimeout:                     cfg.CancelSignalTimeout,
			CancelCleanupTimeout:                    cfg.CancelCleanupTimeout,
			PreBootstrapTimeout:                     cfg.PreBootstrapTimeout,
			PostBootstrapTimeout:                    cfg.PostBootstrapTimeout,
			EnableJobLogTmpfile:                     cfg.EnableJobLogTmpfile,
			JobLogPath:                              cfg.JobLogPath,
			WriteJobLogsToStdout:                    cfg.WriteJobLogsToStdout,
			JobLogsOTLP:                             cfg.JobLogsOTLP,
			NoJobTimings:                            cfg.NoJobTimings,
			LogFormat:                               cfg.LogFormat,
			Shell:                                   cfg.Shell,
			HooksShell:                              cfg.HooksShell,
			RedactedVars:                            cfg.RedactedVars,
			AcquireJob:                              cfg.AcquireJob,
			OpenTelemetryTracing:                    cfg.OpenTelemetryTracing,
			TelemetryServiceName:                    cfg.TelemetryServiceName,
			AllowMultipartArtifactUpload:            !cfg.NoMultipartArtifactUpload,
			ArtifactUploadConcurrency:               cfg.ArtifactUploadConcurrency,
			ObjectAttributes:                        cfg.ObjectAttributes,
			Executor:                                cfg.Executor,
			SmolVMParent:                            cfg.ExecutorSmolVMParent,
			KubernetesContainerStartTimeout:         cfg.KubernetesContainerStartTimeout,
			JobContextDir:                           cfg.JobContextDir,
			PingMode:                                cfg.PingMode,

			SigningJWKSFile:        cfg.SigningJWKSFile,
			SigningJWKSKeyID:       cfg.SigningJWKSKeyID,
			SigningAWSKMSKey:       cfg.SigningAWSKMSKey,
			SigningGCPKMSKey:       cfg.SigningGCPKMSKey,
			SigningVaultTransitKey: cfg.SigningVaultTransitKey,
			DebugSigning:           cfg.DebugSigning,

			VerificationJWKS:             verificationJWKS,
			VerificationFailureBehaviour: cfg.VerificationFailureBehavior,

			DisableWarningsFor: cfg.DisableWarningsFor,
		}

		if configFile != nil {
			agentConf.ConfigPath = configFile.Path
		}

		if cfg.LogFormat == "text" {
			welcomeMessage := "\n" +
				"%s   _           _ _     _ _    _ _                                _\n" +
				"  | |         (_) |   | | |  (_) |                              | |\n" +
				"  | |__  _   _ _| | __| | | ___| |_ ___    __ _  __ _  ___ _ __ | |_\n" +
				"  | '_ \\| | | | | |/ _` | |/ / | __/ _ \\  / _` |/ _` |/ _ \\ '_ \\| __|\n" +
				"  | |_) | |_| | | | (_| |   <| | ||  __/ | (_| | (_| |  __/ | | | |_\n" +
				"  |_.__/ \\__,_|_|_|\\__,_|_|\\_\\_|\\__\\___|  \\__,_|\\__, |\\___|_| |_|\\__|\n" +
				"                                                 __/ |\n" +
				" https://buildkite.com/agent                    |___/\n%s\n"

			if !cfg.NoColor {
				fmt.Fprintf(os.Stderr, welcomeMessage, "\x1b[38;5;48m", "\x1b[0m")
			} else {
				fmt.Fprintf(os.Stderr, welcomeMessage, "", "")
			}
		} else if cfg.LogFormat != "json" {
			// TODO If/when cli is upgraded to v2, choice validation can be done with per-argument Actions.
			return fmt.Errorf("invalid log format %q; only 'text' or 'json' are allowed", cfg.LogFormat)
		}

		l.Noticef("Starting buildkite-agent v%s with PID: %s", version.Version(), strconv.Itoa(os.Getpid()))
		l.Noticef("The agent source code can be found here: https://github.com/buildkite/agent")
		l.Noticef("For questions and support, email us at: hello@buildkite.com")

		l.Debugf("Bootstrap command: %s", agentConf.BootstrapScript)
		l.Debugf("Build path: %s", agentConf.BuildPath)
		l.Debugf("Hooks directory: %s", agentConf.HooksPath)
		l.Debugf("Additional hooks directories: %v", agentConf.AdditionalHooksPaths)
		l.Debugf("Plugins directory: %s", agentConf.PluginsPath)

		if exps := experiments.KnownAndEnabled(ctx); len(exps) > 0 {
			l.WithFields(logger.StringField("experiments", fmt.Sprintf("%v", exps))).Infof("Experiments are enabled")
		}

		if cfg.Endpoint != DefaultEndpoint {
			l.Infof("Connecting to custom endpoint %s", redact.URLCredentials(cfg.Endpoint))
		}

		warnIfVerificationKeysWeakened(l, verificationJWKS)

		if !agentConf.SSHKeyscan {
			l.Infof("Strict SSH host key checking has been enabled")
		}

		if !agentConf.CommandEval {
			l.Infof("Evaluating console commands has been disabled")
		}

		if !agentConf.PluginsEnabled {
			l.Infof("Plugins have been disabled")
		}

		if !agentConf.RunInPty {
			l.Infof("Running builds within a pseudoterminal (PTY) has been disabled")
		}

		if agentConf.DisconnectAfterJob {
			l.Infof("Agents will disconnect after a job run has completed")
		}

		if agentConf.DisconnectAfterIdleTimeout > 0 {
			l.Infof("Agents will disconnect after %v of inactivity", agentConf.DisconnectAfterIdleTimeout)
		}

		if agentConf.DisconnectAfterUptime > 0 {
			l.Infof("Agents will disconnect after %v of uptime and shut down after any running jobs complete", agentConf.DisconnectAfterUptime)
		}

		if len(cfg.AllowedRepositories) > 0 {
			agentConf.AllowedRepositories = make([]*regexp.Regexp, 0, len(cfg.AllowedRepositories))
			for _, v := range cfg.AllowedRepositories {
				r, err := regexp.Compile(v)
				if err != nil {
					l.Fatalf("Regex %s is allowed-repositories failed to compile: %v", v, err)
				}
				agentConf.AllowedRepositories = append(agentConf.AllowedRepositories, r)
			}
			l.Infof("Allowed repositories patterns: %q", agentConf.AllowedRepositories)
		}

		if len(cfg.AllowedPlugins) > 0 {
			agentConf.AllowedPlugins = make([]*regexp.Regexp, 0, len(cfg.AllowedPlugins))
			for _, v := range cfg.AllowedPlugins {
				r, err := regexp.Compile(v)
				if err != nil {
					l.Fatalf("Regex %s in allowed-plugins failed to compile: %v", v, err)
				}
				agentConf.AllowedPlugins = append(agentConf.AllowedPlugins, r)
			}
			l.Infof("Allowed plugins patterns: %q", agentConf.AllowedPlugins)
		}

		cancelSig, err := process.ParseSignal(cfg.CancelSignal)
		if err != nil {
			return fmt.Errorf("failed to parse cancel-signal: %w", err)
		}

		if cfg.Executor == agent.ExecutorDocker {
			agentConf.DockerExecutor, err = dockerexec.Prepare(ctx, l, dockerExecutorConfig(cfg, cancelSig))
			if err != nil {
				return fmt.Errorf("preparing the docker executor: %w", err)
			}
			if cfg.ExecutorDockerMountSocket {
				l.Warnf("Docker executor job containers can control this host through its Docker socket; use --executor-docker-mount-socket=false to disable the mount")
			}
		}

		tags, err := agent.FetchTags(ctx, l, agent.FetchTagsConfig{
			Tags:                      cfg.Tags,
			TagsFromK8s:               cfg.Executor == agent.ExecutorKubernetes,
			TagsFromEC2MetaData:       cfg.TagsFromEC2MetaData,
			TagsFromEC2MetaDataPaths:  cfg.TagsFromEC2MetaDataPaths,
			TagsFromEC2Tags:           cfg.TagsFromEC2Tags,
			TagsFromECSMetaData:       cfg.TagsFromECSMetaData,
			TagsFromGCPMetaData:       cfg.TagsFromGCPMetaData,
			TagsFromGCPMetaDataPaths:  cfg.TagsFromGCPMetaDataPaths,
			TagsFromGCPLabels:         cfg.TagsFromGCPLabels,
			TagsFromHost:              cfg.TagsFromHost,
			FailOnMissingTags:         cfg.FailOnMissingTags,
			WaitForEC2TagsTimeout:     cfg.WaitForEC2TagsTimeout,
			WaitForEC2MetaDataTimeout: cfg.WaitForEC2MetaDataTimeout,
			WaitForECSMetaDataTimeout: cfg.WaitForECSMetaDataTimeout,
			WaitForGCPLabelsTimeout:   cfg.WaitForGCPLabelsTimeout,
		})
		if err != nil {
			l.Fatalf("%v", err)
		}

		// Munge the value from --queue (if it exists) into the tags slice
		if cfg.Queue != "" {
			i := slices.IndexFunc(tags, func(s string) bool {
				return strings.HasPrefix(strings.TrimSpace(s), "queue=")
			})
			if i != -1 {
				l.Fatalf("Queue must be present in only one of the --tags or the --queue flags")
			}
			tags = append(tags, "queue="+cfg.Queue)
		}

		// confirm the BuildPath is exists. The bootstrap is going to write to it when a job executes,
		// so we may as well check that'll work now and fail early if it's a problem
		if !osutil.FileExists(agentConf.BuildPath) {
			l.Infof("Build Path doesn't exist, creating it (%s)", agentConf.BuildPath)
			// Actual file permissions will be reduced by umask, and won't be 0o777 unless the user has manually changed the umask to 000
			if err := os.MkdirAll(agentConf.BuildPath, 0o777); err != nil {
				return fmt.Errorf("failed to create builds path: %w", err)
			}
		}

		// Create the API apiClient
		apiClient := api.NewClient(l, loadAPIClientConfig(cfg, "Token"))
		var registerClient core.APIClient = apiClient
		if workloadIdentity != nil {
			registerClient = workloadIdentityRegisterClient{Client: apiClient, source: workloadIdentity}
		}
		client := &core.Client{APIClient: registerClient, Logger: l}

		// The registration request for all agents
		registerReq := api.AgentRegisterRequest{
			Name:              cfg.Name,
			Priority:          cfg.Priority,
			ScriptEvalEnabled: !cfg.NoCommandEval,
			Tags:              tags,
			// We only want this agent to be ignored in Buildkite
			// dispatches if it's being booted to acquire a
			// specific job.
			IgnoreInDispatches:          cfg.AcquireJob != "",
			Features:                    cfg.Features(ctx),
			StartPausedTimeoutInMinutes: cfg.StartPausedTimeoutInMinutes,
		}

		if cfg.SpawnPerCPU > 0 {
			if cfg.Spawn > 1 {
				return errors.New("you can't specify spawn and spawn-per-cpu at the same time")
			}
			cfg.Spawn = runtime.NumCPU() * cfg.SpawnPerCPU
		}

		// Spawning multiple agents doesn't work if the agent is being
		// booted in acquisition mode
		if cfg.AcquireJob != "" {
			if cfg.Spawn != 1 {
				return errors.New("you can't spawn multiple agents and acquire a job at the same time")
			}
		} else { // not acquire-job mode
			if cfg.Spawn < 1 {
				return fmt.Errorf("invalid spawn %d, must be at least 1", cfg.Spawn)
			}
		}

		// Create register requests.
		regReqs := make([]api.AgentRegisterRequest, 0, cfg.Spawn)

		for i := range cfg.Spawn {
			index := i + 1
			if cfg.Spawn == 1 {
				l.Infof("Registering agent with Buildkite...")
			} else {
				l.Infof("Registering agent %d of %d with Buildkite...", index, cfg.Spawn)
			}

			// Handle per-spawn name interpolation, replacing %spawn with the spawn index
			registerReq.Name = strings.ReplaceAll(cfg.Name, "%spawn", strconv.Itoa(index))

			var priority string
			switch cfg.SpawnWithPriority {
			case "static":
				priority = cfg.Priority

			case "ascending":
				priority = strconv.Itoa(index)

			case "descending":
				priority = strconv.Itoa(-index)

			default:
				return fmt.Errorf("unknown spawn-with-priority value %s", cfg.SpawnWithPriority)
			}

			if priority != "" {
				l.Debugf("Assigning priority %s for agent %d", priority, index)
				registerReq.Priority = priority
			}

			regReqs = append(regReqs, registerReq)
		}

		// The operator's explicit local tracing choices always win over any
		// control-plane tracing policy in the registration responses below.
		localTracing := agent.LocalTracingConfig{
			EnabledSet:              localTracingSet,
			PropagateTraceparentSet: localPropagateTraceparentSet,
			OTLPDestinationSet:      agent.HasLocalOTLPDestination(env.OTLPDestinationVars),
		}
		localJobLogs := agent.LocalJobLogsConfig{
			EnabledSet:         localJobLogsSet,
			OTLPDestinationSet: agent.HasLocalOTLPDestination(env.OTLPLogsDestinationVars),
		}

		// Spawned workers register separately but get the same warnings, so
		// only log each one once.
		var loggedWarnings sync.Map

		// Send register requests.
		workers, err := concurrently.Map(ctx, regReqs, func(ctx context.Context, i int, regReq api.AgentRegisterRequest) (*agent.AgentWorker, error) {
			// Register the agent with the buildkite API
			reg, err := client.Register(ctx, regReq)
			if err != nil {
				if cfg.StartPausedTimeoutInMinutes > 0 {
					return nil, fmt.Errorf("startup pause registration failed; agent will not connect or accept work: %w", err)
				}
				return nil, err
			}

			if cfg.StartPausedTimeoutInMinutes > 0 {
				if reg.StartPausedAt.IsZero() || reg.StartPausedUntil.IsZero() ||
					reg.StartPausedUntil.Sub(reg.StartPausedAt) != time.Duration(cfg.StartPausedTimeoutInMinutes)*time.Minute {
					return nil, errors.New("server did not acknowledge the requested timed startup pause; agent will not connect or accept work. Check server support/deployment")
				}
				l.Infof("Agent %q startup pause accepted from %s until %s; expiry permits work even if the host has not been repaired", reg.Name, reg.StartPausedAt.Format(time.RFC3339Nano), reg.StartPausedUntil.Format(time.RFC3339Nano))
			}

			for _, w := range reg.Warnings {
				if _, logged := loggedWarnings.LoadOrStore(w.Message, struct{}{}); !logged {
					l.Warnf("%s", w.Message)
				}
			}

			wl := l.WithFields(logger.StringField("agent", reg.Name))

			// Each worker registers independently and gets its own copy of
			// the agent configuration with any control-plane tracing policy
			// merged in; the shared agentConf is never mutated.
			workerConf := agentConf
			agent.ApplyControlPlaneOTel(wl, &workerConf, reg, localTracing, localJobLogs)

			// Create an agent worker to run the agent
			return agent.NewAgentWorker(
				wl,
				reg,
				mc,
				apiClient,
				agent.AgentWorkerConfig{
					AgentConfiguration: workerConf,
					CancelSignal:       cancelSig,
					SignalGracePeriod:  cfg.CancelSignalTimeout,
					Debug:              cfg.Debug,
					DebugHTTP:          cfg.DebugHTTP,
					SpawnIndex:         i + 1,
					AgentStdout:        os.Stdout,
				},
			), nil
		})
		if errors.Is(err, core.ErrJobAcquisitionRejected) {
			return cli.Exit(err, acquisitionFailedExitCode)
		}
		if err != nil {
			return err
		}

		// Setup the agent pool that spawns agent workers
		pool, err := agent.NewAgentPool(workers, &agentConf)
		if err != nil {
			return err
		}

		// Agent-wide shutdown hook. Once per agent, for all workers on the agent.
		defer agentShutdownHook(l, cfg, workers)

		// Once the shutdown hook has been setup, trigger the startup hook.
		if err := agentStartupHook(l, cfg, workers); err != nil {
			return fmt.Errorf("failed to run startup hook: %w", err)
		}

		// Handle process signals
		poolSigs := &poolSignals{
			log:               l,
			pool:              pool,
			cancelGracePeriod: cfg.CancelSignalTimeout + cfg.CancelCleanupTimeout,
			// Under Kubernetes, there is no user interactively signalling us,
			// so on SIGTERM, stop un-gracefully.
			skipGraceful: cfg.Executor == agent.ExecutorKubernetes,
		}
		signals := poolSigs.handle(ctx)
		defer close(signals)

		l.Infof("Starting %d Agent(s)", cfg.Spawn)
		l.Infof("You can press Ctrl-C to stop the agents")

		// Determine the health check listening address and port for this agent
		if cfg.HealthCheckAddr != "" {
			pool.StartStatusServer(ctx, l, cfg.HealthCheckAddr)
		}

		var exit core.ProcessExit
		switch err := pool.Start(ctx); {
		case errors.Is(err, core.ErrJobAcquisitionRejected):
			// If the agent tried to acquire a job, but it couldn't because the job was already taken, we should exit with a
			// specific exit code so that the caller can know that this job can't be acquired.

			return cli.Exit(err, acquisitionFailedExitCode)

		case errors.Is(err, core.ErrJobLocked):
			// If the agent tried to acquire a job, but it couldn't because the job is locked (waiting for dependencies),
			// we should exit with a specific exit code so that the caller can know that this job is locked.

			const jobLockedExitCode = 28
			return cli.Exit(err, jobLockedExitCode)

		case errors.As(err, &exit):
			if cfg.ReflectExitStatus {
				// If the agent acquired a job and it failed or was cancelled,
				// then report its exit code as our own.
				return cli.Exit(err, exit.Status)
			}
			// The job ran. Even though it failed, the agent did its job.
			return nil

		default:
			return err
		}
	},
}

func parseAndValidateJWKS(_ context.Context, keysetType, path string) (jwk.Set, error) {
	jwksBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read job %s keyset: %w", keysetType, err)
	}

	jwks, err := jwk.Parse(jwksBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse job %s keyset: %w", keysetType, err)
	}

	if jwks.Len() == 0 {
		return nil, fmt.Errorf("job %s keyset is empty", keysetType)
	}

	for i := range jwks.Len() {
		key, _ := jwks.Key(i)
		if _, ok := key.Algorithm(); !ok {
			return nil, fmt.Errorf("job %s keyset contains a key without an algorithm at index %d. all keys used for signing and verification in the agent must have their `alg` key set", keysetType, i)
		}
	}

	return jwks, nil
}

type poolSignals struct {
	log               logger.Logger
	pool              *agent.AgentPool
	cancelGracePeriod time.Duration
	skipGraceful      bool
}

func (ps *poolSignals) handle(ctx context.Context) chan os.Signal {
	signals := make(chan os.Signal, 1)
	signal.Notify(
		signals,
		os.Interrupt,
		syscall.SIGHUP,
		syscall.SIGTERM,
		syscall.SIGINT,
		syscall.SIGQUIT,
	)

	go ps.handleLoop(ctx, signals)
	return signals
}

func (ps *poolSignals) handleLoop(ctx context.Context, signals chan os.Signal) {
	_, setStatus, done := status.AddSimpleItem(ctx, "Handle Pool Signals")
	defer done()
	setStatus("⏳ Waiting for a signal")

	interruptCount := 0
	if ps.skipGraceful {
		interruptCount = 1
	}

	ungracefulStop := func() {
		// We shouldn't block the signal handler loop either by waiting
		// for the jobs to cancel or by waiting for the cancel grace
		// period to expire.
		go ps.pool.StopUngracefully() // one last chance to stop
		go func() {
			// Assuming cancelling jobs takes the full cancel grace period,
			// allow 1 second to send agent disconnects.
			time.Sleep(ps.cancelGracePeriod + 1*time.Second)
			// We get here if the main goroutine hasn't returned yet.
			ps.log.Infof("Timed out waiting for agents to exit; exiting immediately with status 1")
			os.Exit(1)
		}()
	}

	for sig := range signals {
		ps.log.Debugf("Received signal `%v`", sig)
		setStatus(fmt.Sprintf("Received signal `%v`", sig))

		switch sig {
		case syscall.SIGQUIT:
			ungracefulStop()

		case syscall.SIGTERM, syscall.SIGINT:
			interruptCount++
			switch interruptCount {
			case 1:
				ps.log.Infof("Received CTRL-C, send again to forcefully kill the agent(s)")
				ps.pool.StopGracefully()

			case 2:
				ps.log.Infof("Forcefully stopping running jobs and stopping the agent(s) in %v", ps.cancelGracePeriod)
				if !ps.skipGraceful {
					ps.log.Infof("Press Ctrl-C one more time to exit immediately without disconnecting - note that agents will be considered lost!")
				}
				ungracefulStop()

			case 3:
				ps.log.Infof("Exiting immediately with status 1")
				os.Exit(1)
			}

		default:
			ps.log.Debugf("Ignoring signal `%s`", sig.String())
		}
	}
}

func agentStartupHook(log logger.Logger, cfg AgentStartConfig, workers []*agent.AgentWorker) error {
	return agentLifecycleHook("agent-startup", log, cfg, agentLifecycleHookEnv(workers))
}

func agentLifecycleHookEnv(workers []*agent.AgentWorker) *env.Environment {
	environ := env.New()
	agentIDs := make([]string, 0, len(workers))
	agentNames := make([]string, 0, len(workers))
	for _, worker := range workers {
		agentIDs = append(agentIDs, worker.AgentID())
		agentNames = append(agentNames, worker.AgentName())
	}

	environ.Set("BUILDKITE_AGENT_IDS", strings.Join(agentIDs, ","))
	environ.Set("BUILDKITE_AGENT_NAMES", strings.Join(agentNames, ","))

	return environ
}

func agentShutdownHook(log logger.Logger, cfg AgentStartConfig, workers []*agent.AgentWorker) {
	_ = agentLifecycleHook("agent-shutdown", log, cfg, agentLifecycleHookEnv(workers))
}

// agentLifecycleHook looks for a hook script in the hooks path
// and executes it if found. Output (stdout + stderr) is streamed into the main
// agent logger. Exit status failure is logged and returned for the caller to handle
func agentLifecycleHook(hookName string, log logger.Logger, cfg AgentStartConfig, hookEnv *env.Environment) error {
	// search for hook (including .bat & .ps1 files on Windows)
	hooks := []string{}
	p, err := hook.Find(nil, cfg.HooksPath, hookName)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Errorf("Error finding %q hook: %v", hookName, err)
			return err
		}
	} else {
		hooks = append(hooks, p)
	}

	// also search for hook in any additionally provided locations
	for _, h := range cfg.AdditionalHooksPaths {
		p, err = hook.Find(nil, h, hookName)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Errorf("Error finding %q hook: %v", hookName, err)
			}
		} else {
			hooks = append(hooks, p)
		}
	}

	if len(hooks) == 0 {
		return nil
	}

	// pipe from hook output to logger
	r, w := io.Pipe()
	sh, err := shell.New(
		shell.WithStdout(w),
		shell.WithLogger(shell.NewWriterLogger(w, !cfg.NoColor, nil)), // for Promptf
	)
	if err != nil {
		log.Errorf("creating shell for %q hook: %v", hookName, err)
		return err
	}
	sh.Env.Merge(hookEnv)

	var wg sync.WaitGroup
	wg.Go(func() {
		scan := bufio.NewScanner(r) // log each line separately
		log = log.WithFields(logger.StringField("hook", hookName))
		for scan.Scan() {
			log.Infof("%s", scan.Text())
		}
	})
	defer func() {
		_ = w.Close() // closing the writer ends scan.Scan and lets wg.Wait return
		wg.Wait()
	}()

	// run hooks
	for _, p = range hooks {
		script, err := sh.Script(p, cfg.HooksShell)
		if err != nil {
			log.Errorf("%q hook: %v", hookName, err)
			return err
		}
		// For these hooks, hide the interpreter from the "prompt".
		sh.Promptf("%s", p)
		if err := script.Run(context.TODO(), shell.ShowPrompt(false)); err != nil {
			log.Errorf("%q hook: %v", hookName, err)
			return err
		}
	}
	return nil
}

func defaultSocketsPath() string {
	home, err := osutil.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "buildkite-sockets")
	}

	return filepath.Join(home, ".buildkite-agent", "sockets")
}

// runAgentAPI runs an API socket that can be used to interact with this
// (top-level) agent. It returns a shutdown function.
func runAgentAPI(ctx context.Context, l logger.Logger, socketsPath string) (func(), error) {
	path := agentapi.DefaultSocketPath(socketsPath)
	// There should be only one Agent API socket per agent process.
	// If a previous agent crashed and left behind a socket, we can
	// remove it.
	_ = os.Remove(path)

	svr, err := agentapi.NewServer(path, l)
	if err != nil {
		return nil, fmt.Errorf("couldn't create Agent API server: %w", err)
	}

	if err := svr.Start(); err != nil {
		return nil, fmt.Errorf("couldn't start Agent API server: %w", err)
	}

	// Try to be the leader - no worries if this fails.
	leaderPath := agentapi.LeaderPath(socketsPath)
	if err := os.Symlink(path, leaderPath); err == nil {
		l.Infof("Agent API: This agent became leader")
	}

	// Whoever the leader is, ping them every so often as a health-check.
	go leaderPinger(ctx, l, path, leaderPath)

	return func() {
		if err := svr.Shutdown(ctx); err != nil {
			l.Warnf("Agent API: error shutting down server: %v", err)
		}
		if d, err := os.Readlink(leaderPath); err == nil && d == path {
			_ = os.Remove(leaderPath)
		}
	}, nil
}

// leaderPinger pings the leader socket for liveness, and takes over if it
// fails.
func leaderPinger(ctx context.Context, l logger.Logger, path, leaderPath string) {
	// Reuse one client (and its connection) while the leader stays the same.
	// Creating a client on every tick leaks a connection each time.
	var (
		cl       *agentapi.Client
		clTarget string
	)
	resetClient := func() {
		if cl != nil {
			cl.Close()
		}
		cl, clTarget = nil, ""
	}
	defer resetClient()

	pingLeader := func() error {
		d, err := os.Readlink(leaderPath)
		if err != nil {
			// Not a symlink?
			return err
		}
		if d == path {
			// It's me! Don't bother pinging.
			resetClient()
			return nil
		}

		ctx, canc := context.WithTimeout(ctx, 100*time.Millisecond)
		defer canc()

		if cl == nil || clTarget != d {
			resetClient()
			// Dial the resolved target, so that a reused connection always
			// belongs to the leader that the client was created for.
			target := d
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(leaderPath), target)
			}
			c, err := agentapi.NewClient(ctx, target)
			if err != nil {
				return err
			}
			cl, clTarget = c, d
		}
		if err := cl.Ping(ctx); err != nil {
			resetClient()
			return err
		}
		return nil
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := pingLeader(); err != nil {
			if ctx.Err() != nil {
				// The agent is shutting down, so the leader is not at fault.
				return
			}
			l.Warnf("Agent API: Leader ping failed, staging coup: %v", err)
			l.Warnf("Agent API: Leader state (locks) has been lost!")
			_ = os.Remove(leaderPath)
			if err := os.Symlink(path, leaderPath); err != nil {
				l.Warnf("Agent API: Failed to become leader: %v", err)
			}
		}
	}
}

func envHasKey(key string) bool {
	_, ok := os.LookupEnv(key)
	return ok
}
