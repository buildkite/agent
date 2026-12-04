package clicommand

import (
	"context"
	"fmt"
	"slices"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/artifact"
	"github.com/buildkite/agent/v4/internal/programstatus"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
)

const uploadHelpDescription = `Usage:

    buildkite-agent artifact upload [options] <pattern> [destination]

Description:

Uploads files to a job as artifacts.

You need to ensure that the paths are surrounded by quotes otherwise the
built-in shell path globbing will provide the files, which is currently not
supported.

You can specify an alternate destination on Amazon S3, Google Cloud Storage,
Azure Blob Storage or Artifactory as per the examples below. This may be specified in the
'destination' argument, or in the 'BUILDKITE_ARTIFACT_UPLOAD_DESTINATION'
environment variable.  Otherwise, artifacts are uploaded to a
Buildkite-managed Amazon S3 bucket.

Example:

    $ buildkite-agent artifact upload "log/**/*.log"

You can also upload directly to Amazon S3 if you'd like to host your own artifacts:

    $ export BUILDKITE_S3_ACCESS_KEY_ID=xxx
    $ export BUILDKITE_S3_SECRET_ACCESS_KEY=yyy
    $ export BUILDKITE_S3_DEFAULT_REGION=eu-central-1 # default is us-east-1
    $ export BUILDKITE_S3_ACL=private # default is public-read
    $ buildkite-agent artifact upload "log/**/*.log" s3://name-of-your-s3-bucket/$BUILDKITE_JOB_ID

You can use Amazon IAM assumed roles by specifying the session token:

    $ export BUILDKITE_S3_SESSION_TOKEN=zzz

To pick a named profile from your shared AWS config or credentials file
(~/.aws/config, ~/.aws/credentials), set BUILDKITE_S3_PROFILE. It takes
precedence over AWS_PROFILE, so you can override an AWS_PROFILE that the
agent's environment already has set for an unrelated purpose:

    $ export BUILDKITE_S3_PROFILE=name-of-your-aws-profile

Or upload directly to Google Cloud Storage:

    $ export BUILDKITE_GS_ACL=private
    $ buildkite-agent artifact upload "log/**/*.log" gs://name-of-your-gs-bucket/$BUILDKITE_JOB_ID

Or upload directly to Artifactory:

    $ export BUILDKITE_ARTIFACTORY_URL=http://my-artifactory-instance.com/artifactory
    $ export BUILDKITE_ARTIFACTORY_USER=carol-danvers
    $ export BUILDKITE_ARTIFACTORY_PASSWORD=xxx
    $ buildkite-agent artifact upload "log/**/*.log" rt://name-of-your-artifactory-repo/$BUILDKITE_JOB_ID

To attach classification attributes to private storage objects, explicitly opt in:

    $ buildkite-agent artifact upload --object-attributes '{"team":"payments"}' "log/**/*.log" s3://my-artifacts

The destination selects S3 object tags, GCS object contexts or Azure blob index
tags. The JSON string-to-string map is also available on agent start, in the
agent config file, or through BUILDKITE_ARTIFACT_UPLOAD_OBJECT_ATTRIBUTES.
An upload CLI flag overrides job environment, which overrides agent defaults.
Maps replace rather than merge; use {} to clear inherited attributes.
Agent config defaults reach uploads through the job environment. Standalone
uploads use the flag or environment variable and do not load agent config files.
Agent start rejects malformed JSON defaults. Provider-specific limits are checked
when uploading to private S3, GCS or Azure storage.

Attributes require additional provider permissions and may incur charges,
including recurring GCS context charges. They are not cloud billing dimensions.
Buildkite-managed storage and Artifactory do not support custom attributes.
Uploads to those destinations warn and ignore attributes, including malformed
job or command values; unset attributes and {} do not warn.

By default, symlinks to directories will not be explored when resolving the glob, but symlinks to
files will be uploaded as the linked files. To ignore symlinks to files use:

    $ buildkite-agent artifact upload --upload-skip-symlinks "log/**/*.log"

Note: uploading symlinks to files without following them is not supported.
If you need to preserve them in a directory, we recommend creating a tar archive:

    $ tar -cvf log.tar log/**/*
    $ buildkite-agent upload log.tar`

type ArtifactUploadConfig struct {
	GlobalConfig
	APIConfig

	UploadPaths string `cli:"arg:0" label:"upload paths" validate:"required"`
	Destination string `cli:"arg:1" label:"destination" env:"BUILDKITE_ARTIFACT_UPLOAD_DESTINATION"`
	Job         string `cli:"job" validate:"required"`
	ContentType string `cli:"content-type"`

	// Uploader flags
	Literal                   bool   `cli:"literal"`
	Delimiter                 string `cli:"delimiter"`
	GlobResolveFollowSymlinks bool   `cli:"glob-resolve-follow-symlinks"`
	UploadSkipSymlinks        bool   `cli:"upload-skip-symlinks"`
	NoMultipartUpload         bool   `cli:"no-multipart-artifact-upload"`
	UploadConcurrency         int    `cli:"concurrency"`
	ObjectAttributes          string `cli:"object-attributes"`
}

var ArtifactUploadCommand = &cli.Command{
	Name:        "upload",
	Usage:       "Uploads files to a job as artifacts",
	Description: uploadHelpDescription,
	Flags: slices.Concat(globalFlags(), apiFlags(), []cli.Flag{
		&cli.StringFlag{
			Name:    "job",
			Value:   "",
			Usage:   "Which job should the artifacts be uploaded to",
			Sources: cli.EnvVars("BUILDKITE_JOB_ID"),
		},
		&cli.StringFlag{
			Name:    "content-type",
			Value:   "",
			Usage:   "A specific Content-Type to set for the artifacts (otherwise detected)",
			Sources: cli.EnvVars("BUILDKITE_ARTIFACT_CONTENT_TYPE"),
		},
		&cli.BoolFlag{
			Name:    "literal",
			Usage:   "Disables parsing of the upload paths as glob patterns; each path will be treated as a single literal file path (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ARTIFACT_LITERAL"),
		},
		&cli.StringFlag{
			Name:    "delimiter",
			Usage:   "Changes the delimiter used to split the upload paths into multiple paths; it can be more than 1 character. When set to the empty string, no splitting occurs",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ARTIFACT_DELIMITER"),
			Value:   ";",
		},
		&cli.BoolFlag{
			Name:    "glob-resolve-follow-symlinks",
			Usage:   "Follow symbolic links to directories while resolving globs. Note: this will not prevent symlinks to files from being uploaded. Use --upload-skip-symlinks to do that (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ARTIFACT_GLOB_RESOLVE_FOLLOW_SYMLINKS"),
		},
		&cli.BoolFlag{
			Name:    "upload-skip-symlinks",
			Usage:   "After the glob has been resolved to a list of files to upload, skip uploading those that are symlinks to files (default: false)",
			Sources: cli.EnvVars("BUILDKITE_ARTIFACT_UPLOAD_SKIP_SYMLINKS"),
		},
		&cli.IntFlag{
			Name:    "concurrency",
			Value:   artifact.DefaultUploadConcurrency(),
			Usage:   "Number of concurrent artifact upload operations",
			Sources: cli.EnvVars(ArtifactUploadConcurrencyEnvVar),
		},
		NoMultipartArtifactUploadFlag,
	}, artifactObjectAttributeFlags()),
	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[ArtifactUploadConfig](ctx, c)
		defer done()

		ctx, span := otel.Tracer("buildkite-agent").Start(ctx, "artifact-upload")
		defer span.End()

		// Create the API client
		client := api.NewClient(l, loadAPIClientConfig(cfg, "AgentAccessToken"))

		status := newUploadStatus(programstatus.FromEnvironment(), "artifact", "No artifacts matched", "Artifact upload failed")

		// Setup the uploader
		uploader := artifact.NewUploader(l, client, artifact.UploaderConfig{
			JobID:             cfg.Job,
			Paths:             cfg.UploadPaths,
			Destination:       cfg.Destination,
			ContentType:       cfg.ContentType,
			DebugHTTP:         cfg.DebugHTTP,
			TraceHTTP:         cfg.TraceHTTP,
			DisableHTTP2:      cfg.NoHTTP2,
			AllowMultipart:    !cfg.NoMultipartUpload,
			Literal:           cfg.Literal,
			Delimiter:         cfg.Delimiter,
			UploadConcurrency: cfg.UploadConcurrency,
			OnProgress:        status.progress,
			ObjectAttributes:  &cfg.ObjectAttributes,

			GlobResolveFollowSymlinks: cfg.GlobResolveFollowSymlinks,
			UploadSkipSymlinks:        cfg.UploadSkipSymlinks,
		})

		// Upload the artifacts
		err := uploader.Upload(ctx)
		status.finish(err)
		if err != nil {
			destination := "Buildkite"
			if cfg.Destination != "" {
				// A destination can carry a credential in its query string,
				// such as an Azure SAS token.
				destination = redact.URLQueriesInText(redact.URLCredentials(cfg.Destination))
			}
			summary := fmt.Sprintf("Failed to upload artifacts matching %q to %s", cfg.UploadPaths, destination)
			message := jobapi.CapturedErrorMessage(summary+": "+uploadErrorText(err),
				jobapi.CapturedErrorMessage(summary+".", "Failed to upload artifacts."))
			captureAgentError(ctx, l, "buildkite.artifact_upload_failed", message)
			return fmt.Errorf("failed to upload artifacts: %w", err)
		}

		return nil
	},
}
