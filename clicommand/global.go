package clicommand

import (
	"context"
	"fmt"
	"iter"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/cliconfig"
	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/version"
	"github.com/oleiade/reflections"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
)

const (
	DefaultEndpoint                 = "https://agent-edge.buildkite.com/v3"
	ArtifactUploadConcurrencyEnvVar = "BUILDKITE_ARTIFACT_UPLOAD_CONCURRENCY"

	categoryAPI    = "API options"
	categoryGlobal = "Global options"
)

var vaultTransitSigningFlagTemplate = cli.StringFlag{
	Name:    "signing-vault-transit-key",
	Usage:   "The Vault Transit ECDSA P-256 key version used to sign pipelines, in the format <mount>/keys/<name>@<version>. The signing process uses standard Vault connection and authentication settings. Vault signing does not configure verification; on agents that verify these signatures, set --verification-jwks-file to a JWKS containing the public key.",
	Sources: cli.EnvVars("BUILDKITE_AGENT_SIGNING_VAULT_TRANSIT_KEY"),
}

func vaultTransitSigningFlag() *cli.StringFlag {
	// Each command needs its own flag because urfave stores parsing state on it.
	flag := vaultTransitSigningFlagTemplate
	return &flag
}

var (
	AgentAccessTokenFlag = &cli.StringFlag{
		Name:     "agent-access-token",
		Category: categoryAPI,
		Value:    "",
		Usage:    "The access token used to identify the agent",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_ACCESS_TOKEN"),
	}

	AgentRegisterTokenFlag = &cli.StringFlag{
		Name:    "token",
		Value:   "",
		Usage:   "Your cluster token or unclustered registration token. Prefix with file:// to read the token from a file, or fd:// to read it from an inherited file descriptor",
		Sources: cli.EnvVars("BUILDKITE_AGENT_TOKEN"),
	}

	EndpointFlag = &cli.StringFlag{
		Name:     "endpoint",
		Category: categoryAPI,
		Value:    DefaultEndpoint,
		Usage:    "The Agent API endpoint",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_ENDPOINT"),
	}

	NoHTTP2Flag = &cli.BoolFlag{
		Name:     "no-http2",
		Category: categoryAPI,
		Usage:    "Disable HTTP2 when communicating with the Agent API (default: false)",
		Sources:  cli.EnvVars("BUILDKITE_NO_HTTP2"),
	}

	NoJobTimingsFlag = &cli.BoolFlag{
		Name:    "no-job-timings",
		Usage:   "Disable job timing reports to Buildkite (default: false)",
		Sources: cli.EnvVars("BUILDKITE_NO_JOB_TIMINGS"),
	}

	DebugFlag = &cli.BoolFlag{
		Name:     "debug",
		Category: categoryGlobal,
		Usage:    "Enable debug mode. Synonym for ′--log-level debug′. Takes precedence over ′--log-level′ (default: false)",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_DEBUG"),
	}

	LogLevelFlag = &cli.StringFlag{
		Name:     "log-level",
		Category: categoryGlobal,
		Value:    "notice",
		Usage:    "Set the log level for the agent, making logging more or less verbose. Defaults to notice. Allowed values are: debug, info, error, warn, fatal",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_LOG_LEVEL"),
	}

	ProfileFlag = &cli.StringFlag{
		Name:     "profile",
		Category: categoryGlobal,
		Usage:    "Enable a profiling mode, either cpu, memory, mutex or block",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_PROFILE"),
	}

	DebugHTTPFlag = &cli.BoolFlag{
		Name:     "debug-http",
		Category: categoryAPI,
		Usage:    "Enable HTTP debug mode, which dumps all request and response bodies to the log (default: false)",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_DEBUG_HTTP"),
	}

	TraceHTTPFlag = &cli.BoolFlag{
		Name:     "trace-http",
		Category: categoryAPI,
		Usage:    "Enable HTTP trace mode, which logs timings for each HTTP request. Timings are logged at the debug level unless a request fails at the network level in which case they are logged at the error level (default: false)",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_TRACE_HTTP"),
	}

	NoColorFlag = &cli.BoolFlag{
		Name:     "no-color",
		Category: categoryGlobal,
		Usage:    "Don't show colors in logging (default: false)",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_NO_COLOR"),
	}

	StrictSingleHooksFlag = &cli.BoolFlag{
		Name:    "strict-single-hooks",
		Usage:   "Enforces that only one checkout hook, and only one command hook, can be run (default: false)",
		Sources: cli.EnvVars("BUILDKITE_STRICT_SINGLE_HOOKS"),
	}

	KubernetesContainerIDFlag = &cli.IntFlag{
		Name: "kubernetes-container-id",
		Usage: "This is intended to be used only by the Buildkite k8s stack " +
			"(github.com/buildkite/agent-stack-k8s); it sets an ID number " +
			"used to identify this container within the pod",
		Sources: cli.EnvVars("BUILDKITE_CONTAINER_ID"),
	}

	JobContextDirFlag = &cli.StringFlag{
		Name: "job-context-dir",
		Usage: "The directory for files the agent uses to coordinate with the " +
			"processes running the job: the job env files, the job timeout marker " +
			"file, and, in Kubernetes mode, the coordination socket " +
			"(buildkite.sock). With agent-stack-k8s, leave this unset: the stack " +
			"manages the shared /workspace volume that Kubernetes mode defaults " +
			"to. When running --kubernetes-exec under your own orchestration, set " +
			"this on every container to the path where the shared volume is " +
			"mounted in that container. With --executor docker only a private " +
			"per-job subdirectory is mounted into each job container. Otherwise " +
			"it defaults to the system temporary directory and " +
			"rarely needs changing",
		Sources: cli.EnvVars("BUILDKITE_JOB_CONTEXT_DIR"),
	}

	NoMultipartArtifactUploadFlag = &cli.BoolFlag{
		Name:    "no-multipart-artifact-upload",
		Usage:   "For Buildkite-hosted artifacts, disables the use of multipart uploads. Has no effect on uploads to other destinations such as custom cloud buckets (default: false)",
		Sources: cli.EnvVars("BUILDKITE_NO_MULTIPART_ARTIFACT_UPLOAD"),
	}

	AgentArtifactUploadConcurrencyFlag = &cli.IntFlag{
		Name:    "artifact-upload-concurrency",
		Usage:   "Maximum number of concurrent artifact upload operations used by jobs started by this agent. When unset, artifact uploads use their default",
		Sources: cli.EnvVars(ArtifactUploadConcurrencyEnvVar),
	}

	ExperimentsFlag = &cli.StringSliceFlag{
		Name:     "experiment",
		Category: categoryGlobal,
		Value:    nil,
		Usage:    "Enable experimental features within the buildkite-agent",
		Sources:  cli.EnvVars("BUILDKITE_AGENT_EXPERIMENT"),
	}

	RedactedVars = &cli.StringSliceFlag{
		Name:    "redacted-vars",
		Usage:   "Pattern of environment variable names containing sensitive values",
		Sources: cli.EnvVars("BUILDKITE_REDACTED_VARS"),
		Value: []string{
			"*_PASSWORD",
			"*_SECRET",
			"*_TOKEN",
			"*_PRIVATE_KEY",
			"*_SSH_KEY",
			"*_ACCESS_KEY",
			"*_SECRET_KEY",
			// Connection strings frequently contain passwords, e.g.
			// https://user:pass@host/ or Server=foo;Database=my-db;User Id=user;Password=pass;
			"*_CONNECTION_STRING",
			"*_API_KEY",
		},
	}
)

// File path flags shared between agent start and bootstrap
var (
	BuildPathFlag = &cli.StringFlag{
		Name:    "build-path",
		Value:   "",
		Usage:   "Path to where the builds will run from",
		Sources: cli.EnvVars("BUILDKITE_BUILD_PATH"),
	}

	HooksPathFlag = &cli.StringFlag{
		Name:    "hooks-path",
		Value:   "",
		Usage:   "Directory where the hook scripts are found",
		Sources: cli.EnvVars("BUILDKITE_HOOKS_PATH"),
	}

	AdditionalHooksPathsFlag = &cli.StringSliceFlag{
		Name:    "additional-hooks-paths",
		Value:   nil,
		Usage:   "Additional directories to look for agent hooks",
		Sources: cli.EnvVars("BUILDKITE_ADDITIONAL_HOOKS_PATHS"),
	}

	SocketsPathFlag = &cli.StringFlag{
		Name:    "sockets-path",
		Value:   defaultSocketsPath(),
		Usage:   "Directory where the agent will place sockets",
		Sources: cli.EnvVars("BUILDKITE_SOCKETS_PATH"),
	}

	PluginsPathFlag = &cli.StringFlag{
		Name:    "plugins-path",
		Value:   "",
		Usage:   "Directory where the plugins are saved to",
		Sources: cli.EnvVars("BUILDKITE_PLUGINS_PATH"),
	}
)

// gitFetchBaseBranchModes are the accepted --git-fetch-base-branch values,
// strictest first.
var gitFetchBaseBranchModes = []string{
	job.GitFetchBaseBranchStrict,
	job.GitFetchBaseBranchOptimistic,
	job.GitFetchBaseBranchOff,
}

func validateGitFetchBaseBranch(value string) error {
	if !slices.Contains(gitFetchBaseBranchModes, value) {
		return fmt.Errorf(
			"invalid value for --git-fetch-base-branch: %q (must be one of %v)",
			value,
			gitFetchBaseBranchModes,
		)
	}
	return nil
}

// validateGitAcceleratorCloneKit rejects the CloneKit experiment without the
// accelerator it seeds from.
func validateGitAcceleratorCloneKit(ctx context.Context) error {
	if experiments.IsEnabled(ctx, experiments.GitAcceleratorCloneKit) && !experiments.IsEnabled(ctx, experiments.GitAcceleratorMirror) {
		return fmt.Errorf("the %s experiment requires the %s experiment", experiments.GitAcceleratorCloneKit, experiments.GitAcceleratorMirror)
	}
	return nil
}

func validateGitCommitVerification(value string) error {
	if value != job.GitCommitVerificationStrict && value != job.GitCommitVerificationFailClosed && value != job.GitCommitVerificationOff {
		return fmt.Errorf(
			"invalid value for --git-commit-verification: %q (must be %q, %q or %q)",
			value,
			job.GitCommitVerificationStrict,
			job.GitCommitVerificationFailClosed,
			job.GitCommitVerificationOff,
		)
	}
	return nil
}

// Git related flags shared between agent start and bootstrap
var (
	SkipCheckoutFlag = &cli.BoolFlag{
		Name:    "skip-checkout",
		Usage:   "Skip the git checkout phase entirely",
		Sources: cli.EnvVars("BUILDKITE_SKIP_CHECKOUT"),
	}

	CheckoutOverrideModeFlag = &cli.StringFlag{
		Name:    "checkout-override-mode",
		Value:   env.CheckoutOverrideLimited.String(),
		Usage:   fmt.Sprintf("Controls which sources may override the agent's checkout settings; one of %v. ′limited′ (default) extends ′from-job′ by allowing build and pipeline env to add --depth=N (positive integer), --filter=blob:none and --filter=tree:0 to clone and fetch flags in any combination. The remote must support combined filters to use both. Unsupported or conflicting requests leave the agent's flags unchanged. Set ′from-job′ to retain the previous default: hooks, plugins and the Job API can set checkout vars, secrets cannot, and the agent controls Git flags. Both modes allow sparse checkout and toggles left unset by the agent. ′strict′ locks checkout settings against all these sources. ′none′ also permits pipeline/step env and secrets to override settings. Mirror configuration and submodule clone config stay agent-authoritative. The checkout SSH key and Git LFS toggle remain job-settable. Disabling command-eval forces ′strict′.", env.CheckoutOverrideModeNames),
		Sources: cli.EnvVars("BUILDKITE_CHECKOUT_OVERRIDE_MODE"),
	}

	ProtectedEnvironmentVariablesFlag = &cli.StringSliceFlag{
		Name:    "protected-environment-variables",
		Usage:   "A comma-separated list of environment variable names or trailing-* prefixes to protect from job-supplied overrides (for example, 'BASH_ENV,LD_PRELOAD,GIT_CONFIG_*'). Matching job environment values are ignored and pipeline secret mappings are rejected. Agent-inherited values, hooks, plugins and the Job API remain allowed. Empty by default.",
		Sources: cli.EnvVars("BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES"),
	}

	ProtectDangerousGitEnvironmentVariablesFlag = &cli.BoolFlag{
		Name:    "protect-dangerous-git-environment-variables",
		Usage:   fmt.Sprintf("Add the agent's maintained preset to protected-environment-variables to protect against job-supplied overrides. The preset covers Git environment variables that can select executables, inject Git configuration or enable command-running transports: %s. This preset is not exhaustive; use protected-environment-variables to protect additional names or trailing-* prefixes. Disabled by default.", strings.Join(env.DangerousGitEnvPatterns(), ", ")),
		Sources: cli.EnvVars("BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES"),
	}

	GitCheckoutFlagsFlag = &cli.StringFlag{
		Name:    "git-checkout-flags",
		Value:   "-f",
		Usage:   "Flags to pass to \"git checkout\" command",
		Sources: cli.EnvVars("BUILDKITE_GIT_CHECKOUT_FLAGS"),
	}

	GitCloneFlagsFlag = &cli.StringFlag{
		Name:    "git-clone-flags",
		Value:   "-v",
		Usage:   "Flags to pass to \"git clone\" command",
		Sources: cli.EnvVars("BUILDKITE_GIT_CLONE_FLAGS"),
	}

	GitCloneMirrorFlagsFlag = &cli.StringFlag{
		Name:    "git-clone-mirror-flags",
		Value:   "-v",
		Usage:   "Flags to pass to \"git clone\" command when mirroring",
		Sources: cli.EnvVars("BUILDKITE_GIT_CLONE_MIRROR_FLAGS"),
	}

	GitCleanFlagsFlag = &cli.StringFlag{
		Name:    "git-clean-flags",
		Value:   "-ffxdq",
		Usage:   "Flags to pass to \"git clean\" command",
		Sources: cli.EnvVars("BUILDKITE_GIT_CLEAN_FLAGS"),
		// -ff: delete files and directories, including untracked nested git repositories
		// -x: don't use .gitignore rules
		// -d: recurse into untracked directories
		// -q: quiet, only report errors
	}

	GitCommitVerificationFlag = &cli.StringFlag{
		Name:             "git-commit-verification",
		Value:            job.GitCommitVerificationStrict,
		Usage:            "Verify that the commit being built exists on the specified branch; one of strict, fail-closed or off. Strict blocks a confirmed mismatch; fail-closed also blocks unavailable or skipped verification and requires the default checkout in the same bootstrap invocation",
		Sources:          cli.EnvVars("BUILDKITE_GIT_COMMIT_VERIFICATION"),
		ValidateDefaults: true,
		Validator:        validateGitCommitVerification,
	}

	GitFetchFlagsFlag = &cli.StringFlag{
		Name:    "git-fetch-flags",
		Value:   "-v --prune",
		Usage:   "Flags to pass to \"git fetch\" command",
		Sources: cli.EnvVars("BUILDKITE_GIT_FETCH_FLAGS"),
	}

	GitSparseCheckoutPathsFlag = &cli.StringSliceFlag{
		Name:    "git-sparse-checkout-paths",
		Value:   nil,
		Usage:   "Comma-separated list of paths for git sparse checkout. When set, only the listed paths are materialized in the working tree. Paths are interpreted according to --git-sparse-checkout-mode.",
		Sources: cli.EnvVars("BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS"),
	}

	GitSparseCheckoutModeFlag = &cli.StringFlag{
		Name:    "git-sparse-checkout-mode",
		Value:   job.SparseCheckoutModeCone.String(),
		Usage:   fmt.Sprintf("Changes how the sparse checkout paths are interpreted; available modes are %v. ′cone′ treats each path as a directory to include, which is git's default and enables faster pattern matching, but it accepts only directory names. ′no-cone′ treats each path as a gitignore-style pattern, which allows globs and exclusions such as ′!/docs/′, and requires git >= 2.35. Git LFS objects are not scoped to the sparse paths in ′no-cone′ mode.", job.SparseCheckoutModes),
		Sources: cli.EnvVars("BUILDKITE_GIT_SPARSE_CHECKOUT_MODE"),
	}

	GitAcceleratorURLFlag = &cli.StringFlag{
		Name:    "git-accelerator-url",
		Usage:   "HTTPS origin of a Git accelerator to use as an optional checkout source (requires the git-accelerator-mirror experiment)",
		Sources: cli.EnvVars("BUILDKITE_GIT_ACCELERATOR_URL"),
	}

	GitAcceleratorHostsFlag = &cli.StringSliceFlag{
		Name:    "git-accelerator-hosts",
		Usage:   "Comma-separated list of exact upstream repository hostnames the Git accelerator serves (required with --git-accelerator-url)",
		Sources: cli.EnvVars("BUILDKITE_GIT_ACCELERATOR_HOSTS"),
	}

	GitMirrorsPathFlag = &cli.StringFlag{
		Name:    "git-mirrors-path",
		Value:   "",
		Usage:   "Path to where mirrors of git repositories are stored",
		Sources: cli.EnvVars("BUILDKITE_GIT_MIRRORS_PATH"),
	}

	GitMirrorCheckoutModeFlag = &cli.StringFlag{
		Name:    "git-mirror-checkout-mode",
		Value:   "reference",
		Usage:   fmt.Sprintf("Changes how clones of a mirror are made; available modes are %v. In ′dissociate′ mode, clones from a mirror uses the git clone ′--dissociate′ flag, which copies underlying objects from the mirror, making the clone robust to changes in the mirror such as garbage collection, at the expense of additional disk usage and setup time. ′reference′ mode does not pass ′--dissociate′, which causes the clone to directly use objects from the mirror, which is more fragile and can cause the clone to break under entirely normal operation of the mirror, but is slightly faster to clone and uses less disk space.", mirrorCheckoutModes),
		Sources: cli.EnvVars("BUILDKITE_GIT_MIRROR_CHECKOUT_MODE"),
	}

	GitMirrorsLockTimeoutFlag = &cli.IntFlag{
		Name:    "git-mirrors-lock-timeout",
		Value:   300,
		Usage:   "Seconds to lock a git mirror during clone, should exceed your longest checkout",
		Sources: cli.EnvVars("BUILDKITE_GIT_MIRRORS_LOCK_TIMEOUT"),
	}

	GitMirrorsSkipUpdateFlag = &cli.BoolFlag{
		Name:    "git-mirrors-skip-update",
		Usage:   "Skip updating the Git mirror (default: false)",
		Sources: cli.EnvVars("BUILDKITE_GIT_MIRRORS_SKIP_UPDATE"),
	}

	GitMirrorsLFSCacheFlag = &cli.BoolFlag{
		Name:    "git-mirrors-lfs-cache",
		Usage:   "Cache Git LFS objects in the Git mirror when Git LFS is enabled for the checkout. The job's LFS objects are fetched into the mirror while its update lock is held, and each checkout reuses them instead of downloading from the LFS server again. Opt-in because it grows the mirror on disk without pruning, extends the time the mirror lock is held, and may not be faster than downloading from the LFS server when the mirror is on a slow or shared network volume. Requires --git-mirrors-path (default: false)",
		Sources: cli.EnvVars("BUILDKITE_GIT_MIRRORS_LFS_CACHE"),
	}

	GitSubmoduleCloneConfigFlag = &cli.StringSliceFlag{
		Name:    "git-submodule-clone-config",
		Value:   nil,
		Usage:   "Comma separated key=value git config pairs applied before git submodule clone commands such as ′update --init′. If the config is needed to be applied to all git commands, supply it in a global git config file for the system that the agent runs in instead",
		Sources: cli.EnvVars("BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG"),
	}

	GitCheckoutTimeoutFlag = &cli.IntFlag{
		Name:    "git-checkout-timeout",
		Value:   0,
		Usage:   "Seconds to allow for each git checkout attempt before it is killed and retried (0 means no timeout)",
		Sources: cli.EnvVars("BUILDKITE_GIT_CHECKOUT_TIMEOUT"),
	}

	GitSkipFetchExistingCommitsFlag = &cli.BoolFlag{
		Name:    "git-skip-fetch-existing-commits",
		Usage:   "Skip git fetch if the commit already exists in the local git directory (default: false)",
		Sources: cli.EnvVars("BUILDKITE_GIT_SKIP_FETCH_EXISTING_COMMITS"),
	}

	GitFetchBaseBranchFlag = &cli.StringFlag{
		Name:             "git-fetch-base-branch",
		Value:            job.GitFetchBaseBranchOff,
		Usage:            fmt.Sprintf("Also fetch the base branch during checkout, so every command in the job can diff against its current tip; one of %v. ′optimistic′ warns and carries on when the fetch fails, ′strict′ fails the job, and ′off′ (default) skips the fetch. A transient failure is retried briefly under ′optimistic′ and on the same budget as the job's own fetch under ′strict′; a base branch the remote does not have fails without retrying. The base branch is the first non-empty value of {$BUILDKITE_PULL_REQUEST_BASE_BRANCH, $BUILDKITE_PIPELINE_DEFAULT_BRANCH}; nothing is fetched when it is the branch being built, and under ′strict′ a job with neither set fails. ′strict′ also rejects a $BUILDKITE_GIT_FETCH_FLAGS that asks for a fetch writing no ref (--dry-run, --prefetch, --negotiate-only), which git reports as success", gitFetchBaseBranchModes),
		Sources:          cli.EnvVars("BUILDKITE_GIT_FETCH_BASE_BRANCH"),
		ValidateDefaults: true,
		Validator:        validateGitFetchBaseBranch,
	}

	CheckoutAttemptsFlag = &cli.IntFlag{
		Name:    "checkout-attempts",
		Value:   6,
		Usage:   "Number of checkout attempts (including the initial attempt). Failed attempts are retried with exponential backoff (factor of 2, starting at 1s: 1s, 2s, 4s, ...)",
		Sources: cli.EnvVars("BUILDKITE_CHECKOUT_ATTEMPTS"),
	}
)

// GlobalConfig includes very common shared config options for easy inclusion across
// config structs (via embedding).
type GlobalConfig struct {
	Debug       bool     `cli:"debug"`
	LogLevel    string   `cli:"log-level"`
	NoColor     bool     `cli:"no-color"`
	Experiments []string `cli:"experiment" normalize:"list"`
	Profile     string   `cli:"profile"`
}

// APIConfig includes API-related shared options for easy inclusion across
// config structs (via embedding). Subcommands that don't need APIConfig usually
// do something "trivial" (e.g. acknowledgements) or "special" (e.g. start).
type APIConfig struct {
	AgentAccessToken string `cli:"agent-access-token" validate:"required"`
	DebugHTTP        bool   `cli:"debug-http"`
	TraceHTTP        bool   `cli:"trace-http"`
	Endpoint         string `cli:"endpoint" validate:"required"`
	NoHTTP2          bool   `cli:"no-http2"`
}

// resolveCheckoutOverrideMode parses a checkout-override mode value and forces it
// to strict when command-eval is disabled, so a job can't use pipeline/step env
// or secret git flags to bypass no-command-eval. AgentStartConfig and
// BootstrapConfig store the command-eval flag with opposite polarity, so each
// passes the resolved boolean here.
func resolveCheckoutOverrideMode(raw string, commandEvalEnabled bool) (env.CheckoutOverrideMode, error) {
	mode, err := env.ParseCheckoutOverrideMode(raw)
	if err != nil {
		return mode, err
	}
	return mode.RestrictedForCommandEval(commandEvalEnabled), nil
}

func globalFlags() []cli.Flag {
	return []cli.Flag{
		NoColorFlag,
		DebugFlag,
		LogLevelFlag,
		ExperimentsFlag,
		ProfileFlag,
	}
}

func apiFlags() []cli.Flag {
	return []cli.Flag{
		AgentAccessTokenFlag,
		EndpointFlag,
		NoHTTP2Flag,
		DebugHTTPFlag,
		TraceHTTPFlag,
	}
}

func CreateLogger(cfg any) logger.Logger {
	var l logger.Logger
	logFormat := "text"

	// Check the LogFormat config field
	if logFormatCfg, err := reflections.GetField(cfg, "LogFormat"); err == nil {
		if logFormatString, ok := logFormatCfg.(string); ok {
			logFormat = logFormatString
		}
	}

	// Create a logger based on the type
	switch logFormat {
	case "text", "":
		printer := logger.NewTextPrinter(os.Stderr)

		// Show agent fields as a prefix
		printer.IsPrefixFn = func(field logger.Field) bool {
			switch field.Key() {
			case "agent", "hook":
				return true
			default:
				return false
			}
		}

		// Turn off color if a NoColor option is present
		noColor, err := reflections.GetField(cfg, "NoColor")
		if noColor == true && err == nil {
			printer.Colors = false
		} else {
			printer.Colors = true
		}

		l = logger.NewConsoleLogger(printer, os.Exit)
	case "json":
		l = logger.NewConsoleLogger(logger.NewJSONPrinter(os.Stdout), os.Exit)
	default:
		fmt.Printf("Unknown log-format of %q, try text or json\n", logFormat)
		os.Exit(1)
	}

	l.SetLevel(logger.NOTICE)

	err := handleLogLevelFlag(l, cfg)
	if err != nil {
		l.Warnf("Error when setting log level: %v. Defaulting log level to NOTICE", err)
	}

	// Enable debugging if a Debug option is present
	debugI, _ := reflections.GetField(cfg, "Debug")
	if debug, ok := debugI.(bool); ok && debug {
		l.SetLevel(logger.DEBUG)
	}

	return l
}

func HandleProfileFlag(l logger.Logger, cfg any) func() {
	// Enable profiling a profiling mode if Profile is present
	modeField, _ := reflections.GetField(cfg, "Profile")
	if mode, ok := modeField.(string); ok && mode != "" {
		return Profile(l, mode)
	}
	return func() {}
}

func HandleGlobalFlags(ctx context.Context, l logger.Logger, cfg any) (context.Context, func()) {
	// Enable experiments
	experimentNames, err := reflections.GetField(cfg, "Experiments")
	if err != nil {
		return ctx, HandleProfileFlag(l, cfg)
	}

	experimentNamesSlice, ok := experimentNames.([]string)
	if !ok {
		return ctx, HandleProfileFlag(l, cfg)
	}

	for _, name := range experimentNamesSlice {
		nctx, state := experiments.EnableWithWarnings(ctx, l, name)
		if state == experiments.StateKnown {
			l.Debugf("Enabled experiment %q", name)
		}
		ctx = nctx
	}

	// Handle profiling flag
	return ctx, HandleProfileFlag(l, cfg)
}

func handleLogLevelFlag(l logger.Logger, cfg any) error {
	logLevel, err := reflections.GetField(cfg, "LogLevel")
	if err != nil {
		return err
	}

	llStr, ok := logLevel.(string)
	if !ok {
		return fmt.Errorf("log level %v (%T) couldn't be cast to string", logLevel, logLevel)
	}

	level, err := logger.LevelFromString(llStr)
	if err != nil {
		return err
	}

	l.SetLevel(level)
	return nil
}

func allFlagEnvs(c *cli.Command) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, c := range c.Lineage() {
			for _, fl := range c.Flags {
				// use golang reflection to find Sources values on flags
				// because it's not a method of cli.Flag, and the concrete flag
				// types are generic, so we'd have a huge type switch...
				r := reflect.ValueOf(fl)
				sv := reflect.Indirect(r).FieldByName("Sources")
				if !sv.IsValid() {
					continue
				}
				srcs, is := sv.Interface().(cli.ValueSourceChain)
				if !is {
					continue
				}
				for _, s := range srcs.Chain {
					evs, is := s.(cli.EnvValueSource)
					if !is {
						// bit weird, since we're not using anything else, but OK
						continue
					}
					if !yield(evs.Key()) {
						return
					}
				}
			}
		}
	}
}

func UnsetConfigFromEnvironment(c *cli.Command) error {
	for key := range allFlagEnvs(c) {
		_ = os.Unsetenv(key)
	}
	return nil
}

func loadAPIClientConfig(cfg any, tokenField string) api.Config {
	conf := api.Config{
		UserAgent: version.UserAgent(),
	}

	// Enable HTTP debugging
	debugHTTP, err := reflections.GetField(cfg, "DebugHTTP")
	if debugHTTP == true && err == nil {
		conf.DebugHTTP = true
	}

	traceHTTP, err := reflections.GetField(cfg, "TraceHTTP")
	if traceHTTP == true && err == nil {
		conf.TraceHTTP = true
	}

	endpoint, err := reflections.GetField(cfg, "Endpoint")
	if endpoint != "" && err == nil {
		conf.Endpoint = endpoint.(string)
	}

	token, err := reflections.GetField(cfg, tokenField)
	if token != "" && err == nil {
		conf.Token = token.(string)
	}

	noHTTP2, err := reflections.GetField(cfg, "NoHTTP2")
	if err == nil {
		conf.DisableHTTP2 = noHTTP2.(bool)
	}

	return conf
}

func artifactObjectAttributeFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "object-attributes",
			Value:   "{}",
			Usage:   "Object attributes as a JSON string-to-string object, stored as S3 tags, GCS contexts or Azure blob index tags according to the destination; {} clears inherited attributes",
			Sources: cli.EnvVars("BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES"),
		},
	}
}

type configOpts func(*cliconfig.Loader)

func withConfigFilePaths(paths []string) func(*cliconfig.Loader) {
	return func(loader *cliconfig.Loader) {
		loader.DefaultConfigFilePaths = paths
	}
}

// setupLoggerAndConfig populates the given config struct with values from the
// CLI flags and environment variables. It returns the config struct, a logger
// based on the resulting config, a reference to the config file (if any), and
// a function, which must be deferred.
//
// Presently, the returned function will wind down the profiler, which is only
// optionally started, based on the config. However, it may be extended in the
// future to clean up other resources. Importantly, the calling code does not
// need to know or care about what the returned function does, only that it
// must defer it.
func setupLoggerAndConfig[T any](ctx context.Context, c *cli.Command, opts ...configOpts) (
	newCtx context.Context,
	cfg T,
	l logger.Logger,
	f *cliconfig.File,
	done func(),
) {
	loader := cliconfig.Loader{CLI: c, Config: &cfg}

	for _, opt := range opts {
		opt(&loader)
	}

	warnings, err := loader.Load()
	if err != nil {
		_, _ = fmt.Fprintf(c.Root().ErrWriter, "%s\n", err)
		os.Exit(1)
	}

	l = CreateLogger(&cfg)

	if debug, err := reflections.GetField(cfg, "Debug"); err == nil && debug.(bool) {
		l = l.WithFields(logger.StringField("command", c.FullName()))
	}

	l.Debugf("Loaded config")

	// Now that we have a logger, log out the warnings that loading config generated
	for _, warning := range warnings {
		l.Warnf("%s", warning)
	}

	// Setup any global configuration options
	ctx, done = HandleGlobalFlags(ctx, l, cfg)

	// When OpenTelemetry tracing is enabled, always initialize a TracerProvider
	// so that every command (bootstrap or standalone subcommand) can emit spans.
	tracingEnabled, _ := strconv.ParseBool(os.Getenv("BUILDKITE_OPENTELEMETRY_TRACING"))
	if tb, err := reflections.GetField(cfg, "OpenTelemetryTracing"); err == nil {
		if te, ok := tb.(bool); ok {
			tracingEnabled = te
		}
	}

	if tracingEnabled {
		serviceName := os.Getenv("BUILDKITE_TELEMETRY_SERVICE_NAME")
		if sn, err := reflections.GetField(cfg, "TelemetryServiceName"); err == nil {
			if snStr, ok := sn.(string); ok && snStr != "" {
				serviceName = snStr
			}
		}
		// When this process runs within a job (e.g. bootstrap or a subcommand
		// invoked from a hook), attach the job's attributes to the provider
		// resource so that every span inherits them, not just the root span.
		var resourceAttrs []attribute.KeyValue
		if os.Getenv("BUILDKITE_JOB_ID") != "" {
			resourceAttrs = job.OTelResourceAttributesFromEnv(env.FromSlice(os.Environ()))
		}

		traceProvider, err := job.InitOTelTracerProvider(ctx, serviceName, resourceAttrs)
		if err != nil {
			l.Warnf("Failed to initialize tracing: %v", err)
		} else {
			// Extract any incoming trace context so spans created in this process
			// are linked to the parent job's trace.
			carrier := propagation.MapCarrier{}
			if traceParent := os.Getenv("TRACEPARENT"); traceParent != "" {
				carrier["traceparent"] = traceParent
			}
			if traceState := os.Getenv("TRACESTATE"); traceState != "" {
				carrier["tracestate"] = traceState
			}
			if len(carrier) > 0 {
				ctx = otel.GetTextMapPropagator().Extract(ctx, carrier)
			}
			prevDone := done
			done = func() {
				prevDone()
				flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = traceProvider.ForceFlush(flushCtx)
				_ = traceProvider.Shutdown(flushCtx)
			}
		}
	}

	return ctx, cfg, l, loader.File, done
}
