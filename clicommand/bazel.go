package clicommand

import (
	"context"
	"errors"
	"os"

	"github.com/buildkite/agent/v4/internal/bazel"
	"github.com/urfave/cli/v3"
)

type BazelSetupConfig struct {
	GlobalConfig

	BazelRC string `cli:"bazelrc"`
	Image   string `cli:"image"`
}

var BazelSetupCommand = &cli.Command{
	Name:  "setup",
	Usage: "Write a Bazel configuration for remote execution",
	Description: `Run on a Linux Buildkite hosted agent with Bazel remote execution enabled.
The worker image must already be optimized. If the job's configured image is not
pinned to a SHA-256 digest, pass a digest-pinned worker image with --image.

Setup replaces the destination file. It may contain credentials, so do not
print it, commit it, or upload it as an artifact.`,
	Flags: append(globalFlags(),
		&cli.StringFlag{Name: "bazelrc", Required: true, TakesFile: true, Usage: "Path to write the generated Bazel configuration"},
		&cli.StringFlag{Name: "image", Sources: cli.EnvVars("BUILDKITE_IMAGE"), Usage: "Digest-pinned worker image in the cluster's internal container registry"},
	),
	Action: func(ctx context.Context, c *cli.Command) error {
		if c.Args().Present() {
			return errors.New("bazel setup does not accept positional arguments")
		}
		ctx, cfg, _, _, done := setupLoggerAndConfig[BazelSetupConfig](ctx, c)
		defer done()
		return bazel.Setup(ctx, cfg.BazelRC, cfg.Image, os.Getenv("BUILDKITE_COMPUTE_TYPE"), os.Getenv("BUILDKITE_HOSTED_REGISTRY_URL"))
	},
}
