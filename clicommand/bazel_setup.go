package clicommand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/urfave/cli/v3"
)

const bazelSetupDescription = `Usage:

    buildkite-agent bazel setup --bazelrc <path>

Description:

Writes a Bazel configuration for remote execution and remote caching on
Linux Buildkite hosted agents. Pass it to Bazel with --bazelrc:

    $ buildkite-agent bazel setup --bazelrc .buildkite.bazelrc
    $ bazel --bazelrc=.buildkite.bazelrc build //...

Actions run on the default worker image. To use your own, set the
container-image execution property in your Bazel configuration.

The file contains short-lived credentials. Don't print it, commit it, or upload
it as an artifact.`

type BazelSetupConfig struct {
	GlobalConfig

	BazelRC string `cli:"bazelrc"`
}

var BazelSetupCommand = &cli.Command{
	Name:        "setup",
	Usage:       "Write a Bazel configuration for remote execution on Buildkite hosted agents",
	Description: bazelSetupDescription,
	Flags: append(globalFlags(),
		&cli.StringFlag{
			Name:      "bazelrc",
			Required:  true,
			TakesFile: true,
			Usage:     "Path to write the Bazel configuration to",
		},
	),
	Action: func(ctx context.Context, c *cli.Command) error {
		if c.Args().Present() {
			return errors.New("bazel setup doesn't accept positional arguments")
		}

		ctx, cfg, _, _, done := setupLoggerAndConfig[BazelSetupConfig](ctx, c)
		defer done()

		if cfg.BazelRC == "" {
			return errors.New("--bazelrc must be a file path")
		}
		if runtime.GOOS != "linux" || os.Getenv("BUILDKITE_COMPUTE_TYPE") != "hosted" {
			return errors.New("bazel setup is only available on Linux Buildkite hosted agents")
		}

		// nsc writes the file atomically with mode 0600. Its stdout can repeat
		// the configuration, so only its stderr reaches the job log.
		cmd := exec.CommandContext(ctx, "nsc", "bazel", "setup", "--bazelrc="+cfg.BazelRC)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return errors.New("bazel setup can't reach Bazel remote execution from this environment; " +
					"is this job running in a container started by the Docker plugin? Run bazel setup outside the container")
			}
			return fmt.Errorf("setting up Bazel remote execution: %w", err)
		}
		return nil
	},
}
