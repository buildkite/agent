package clicommand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/artifact"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
)

const downloadHelpDescription = `Usage:

    buildkite-agent artifact download [options] <query> [<query> ...] <destination>

Description:

Downloads artifacts matching any of the queries from Buildkite to the <destination>
directory on the local machine.

Note: You need to ensure that your search query is surrounded by quotes if
using a wild card as the built-in shell path globbing will expand the wild
card and break the query.

If the last path component of <destination> matches the first path component
of your <query>, the last component of <destination> is dropped from the
final path. For example, a query of 'app/logs/*' with a destination of
'foo/app' will write any matched artifact files to 'foo/app/logs/', relative
to the current working directory.

You can also change working directory to the intended destination and use a
<destination> of '.' to always create a directory hierarchy matching the
artifact paths.

Artifact paths may traverse relative directory symlinks only when they stay
within <destination>. Absolute directory symlinks beneath <destination> are
not followed.

Example:

    $ buildkite-agent artifact download "pkg/*.tar.gz" . --build xxx

To download multiple patterns into the same directory, quote each pattern separately:

    $ buildkite-agent artifact download "tmp/rspec.json" "tmp/rspec-*.json" .

Artifacts matching more than one query are downloaded once. The command fails
if none of the queries match.

If you're trying to download a specific file, and there are multiple artifacts from different
jobs, you can target the particular job you want to download the artifact from:

    $ buildkite-agent artifact download "pkg/*.tar.gz" . --step "tests" --build xxx

You can also use the step's jobs id (provided by the environment variable $BUILDKITE_JOB_ID)`

type ArtifactDownloadConfig struct {
	GlobalConfig
	APIConfig

	Paths                 []string `cli:"arg:*"`
	Step                  string   `cli:"step"`
	Build                 string   `cli:"build" validate:"required"`
	IncludeRetriedJobs    bool     `cli:"include-retried-jobs"`
	NoS3MultipartDownload bool     `cli:"no-s3-multipart-download"`
}

var ArtifactDownloadCommand = &cli.Command{
	Name:        "download",
	Usage:       "Downloads artifacts from Buildkite to the local machine",
	Description: downloadHelpDescription,
	Flags: slices.Concat(globalFlags(), apiFlags(), []cli.Flag{
		&cli.StringFlag{
			Name:  "step",
			Value: "",
			Usage: "Scope the search to a particular step. Can be the step's key or label, or a Job ID",
		},
		&cli.StringFlag{
			Name:    "build",
			Value:   "",
			Sources: cli.EnvVars("BUILDKITE_BUILD_ID"),
			Usage:   "The build that the artifacts were uploaded to",
		},
		&cli.BoolFlag{
			Name:    "include-retried-jobs",
			Sources: cli.EnvVars("BUILDKITE_AGENT_INCLUDE_RETRIED_JOBS"),
			Usage:   "Include artifacts from every attempt of retried jobs in the search, not just the latest attempt (default: false)",
		},
		&cli.BoolFlag{
			Name:    "no-s3-multipart-download",
			Sources: cli.EnvVars("BUILDKITE_NO_S3_MULTIPART_DOWNLOAD"),
			Usage:   "Disable multipart download for custom s3 bucket",
		},
	}),
	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[ArtifactDownloadConfig](ctx, c)
		defer done()
		ctx, span := otel.Tracer("buildkite-agent").Start(ctx, "artifact-download")
		defer span.End()

		if len(cfg.Paths) < 2 {
			return errors.New("provide at least one artifact search query and a download destination")
		}
		queries, destination := cfg.Paths[:len(cfg.Paths)-1], cfg.Paths[len(cfg.Paths)-1]
		if destination == "" || slices.Contains(queries, "") {
			return errors.New("artifact search queries and download destination must be non-empty")
		}

		// Create the API client
		client := api.NewClient(l, loadAPIClientConfig(cfg, "AgentAccessToken"))

		// Setup the downloader
		downloader := artifact.NewDownloader(l, client, artifact.DownloaderConfig{
			Queries:            queries,
			Destination:        destination,
			BuildID:            cfg.Build,
			Step:               cfg.Step,
			IncludeRetriedJobs: cfg.IncludeRetriedJobs,
			DebugHTTP:          cfg.DebugHTTP,
			TraceHTTP:          cfg.TraceHTTP,
			DisableHTTP2:       cfg.NoHTTP2,
			AllowS3Multipart:   !cfg.NoS3MultipartDownload,
		})

		// Download the artifacts
		if err := downloader.Download(ctx); err != nil {
			// Name the step and build only when the command chose them.
			where := "the build"
			if cfg.Build != os.Getenv("BUILDKITE_BUILD_ID") {
				where = "build " + cfg.Build
			}
			if cfg.Step != "" {
				where = fmt.Sprintf("step %q of %s", cfg.Step, where)
			}
			quoted := make([]string, len(queries))
			for i, q := range queries {
				quoted[i] = strconv.Quote(q)
			}
			queryList := strings.Join(quoted, ", ")
			summary := fmt.Sprintf("Failed to download artifacts matching %s from %s", queryList, where)
			detail := summary + ": " + storageErrorText(err)
			fallback := jobapi.CapturedErrorMessage(summary+".", "Failed to download artifacts.")
			code := "buildkite.artifact_download_failed"
			if errors.Is(err, artifact.ErrNoArtifactsFound) {
				code = "buildkite.artifact_not_found"
				fix := "Check that the pattern matches the uploaded paths, and that the step uploading them finishes before this one starts, for example by adding depends_on."
				detail = fmt.Sprintf("No artifacts uploaded to %s matched %s. %s", where, queryList, fix)
				fallback = "No uploaded artifacts matched the download pattern. " + fix
			}
			captureAgentError(ctx, l, code, jobapi.CapturedErrorMessage(detail, fallback))
			return fmt.Errorf("failed to download artifacts: %w", err)
		}

		return nil
	},
}
