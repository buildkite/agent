package clicommand

import "github.com/urfave/cli/v3"

const OptionsHelpTemplate = `{{range .VisibleFlagCategories}}
{{or .Name "Options"}}:

{{range .Flags}}  {{.}}
{{end}}{{else}}{{with .VisibleFlags}}
Options:

{{range .}}  {{.}}
{{end}}{{end}}{{end}}`

const (
	categoryJobCommands = "Commands that can be run within a Buildkite job"
	categoryInternal    = "Internal commands, not intended to be run by users"
)

var BuildkiteAgentCommands = []*cli.Command{
	// These commands are special. The have a different lifecycle to the others
	AgentStartCommand,
	BootstrapCommand,
	KubernetesBootstrapCommand,

	// These are in alphabetical order
	AcknowledgementsCommand,
	AnnotateCommand,
	{
		Name:     "annotation",
		Category: categoryJobCommands,
		Usage:    "Make changes to annotations on the currently running build",
		Commands: []*cli.Command{
			AnnotationRemoveCommand,
		},
	},
	{
		Name:     "api",
		Category: categoryJobCommands,
		Usage:    "Interact with the Buildkite API",
		Commands: []*cli.Command{
			APIRequestTokenCommand,
		},
	},
	{
		Name:     "artifact",
		Category: categoryJobCommands,
		Usage:    "Upload/download artifacts from Buildkite jobs",
		Commands: []*cli.Command{
			ArtifactUploadCommand,
			ArtifactDownloadCommand,
			ArtifactSearchCommand,
			ArtifactShasumCommand,
		},
	},
	{
		Name:     "bazel",
		Category: categoryJobCommands,
		Usage:    "Configure Bazel on Buildkite hosted agents (preview)",
		Hidden:   true,
		Commands: []*cli.Command{BazelSetupCommand},
	},
	{
		Name:     "build",
		Category: categoryJobCommands,
		Usage:    "Interact with a Buildkite build",
		Commands: []*cli.Command{
			BuildCancelCommand,
		},
	},
	{
		Name:     "image",
		Category: categoryJobCommands,
		Usage:    "Optimize custom agent images for Linux Buildkite hosted agents",
		Commands: []*cli.Command{ImageOptimizeCommand},
	},
	{
		Name:     "job",
		Category: categoryJobCommands,
		Usage:    "Interact with a Buildkite job",
		Commands: []*cli.Command{
			JobUpdateCommand,
			JobPromiseFailureCommand,
			JobCaptureErrorCommand,
		},
	},
	{
		Name:     "cache",
		Category: categoryJobCommands,
		Usage:    "Manage build caches",
		Commands: []*cli.Command{
			CacheSaveCommand,
			CacheRestoreCommand,
			CacheExecCommand,
		},
	},
	{
		Name:     "env",
		Category: categoryJobCommands,
		Usage:    "Interact with the environment of the currently running build",
		Commands: []*cli.Command{
			EnvDumpCommand,
			EnvGetCommand,
			EnvSetCommand,
			EnvUnsetCommand,
		},
	},
	GitCredentialsHelperCommand,
	{
		Name:     "lock",
		Category: categoryJobCommands,
		Usage:    "Lock or unlock resources for the currently running build",
		Commands: []*cli.Command{
			LockAcquireCommand,
			LockDoCommand,
			LockDoneCommand,
			LockGetCommand,
			LockReleaseCommand,
		},
	},
	{
		Name:     "redactor",
		Category: categoryJobCommands,
		Usage:    "Redact sensitive information from logs",
		Commands: []*cli.Command{
			RedactorAddCommand,
		},
	},
	{
		Name:     "meta-data",
		Category: categoryJobCommands,
		Usage:    "Get/set metadata from Buildkite jobs",
		Commands: []*cli.Command{
			MetaDataSetCommand,
			MetaDataSetBatchCommand,
			MetaDataGetCommand,
			MetaDataExistsCommand,
			MetaDataKeysCommand,
		},
	},
	{
		Name:     "oidc",
		Category: categoryJobCommands,
		Usage:    "Interact with Buildkite OpenID Connect (OIDC)",
		Commands: []*cli.Command{
			OIDCRequestTokenCommand,
		},
	},
	AgentPauseCommand,
	PhaseCommand,
	{
		Name:     "pipeline",
		Category: categoryJobCommands,
		Usage:    "Make changes to the pipeline of the currently running build",
		Commands: []*cli.Command{
			PipelineUploadCommand,
		},
	},
	AgentResumeCommand,
	{
		Name:     "secret",
		Category: categoryJobCommands,
		Usage:    "Interact with Pipelines Secrets",
		Commands: []*cli.Command{
			SecretGetCommand,
		},
	},
	{
		Name:     "step",
		Category: categoryJobCommands,
		Usage:    "Get or update an attribute of a build step, or cancel unfinished jobs for a step",
		Commands: []*cli.Command{
			StepGetCommand,
			StepUpdateCommand,
			StepCancelCommand,
		},
	},
	AgentStopCommand,
	{
		Name:  "tool",
		Usage: "Utilities for working with the Buildkite Agent",
		Commands: []*cli.Command{
			ToolKeygenCommand,
			ToolSignCommand,
		},
	},
	{
		Name:     "workdir",
		Category: categoryJobCommands,
		Usage:    "Interact with the working directory of the currently running job",
		Commands: []*cli.Command{
			WorkdirSetCommand,
		},
	},
}
