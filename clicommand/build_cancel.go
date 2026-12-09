package clicommand

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/roko"
	"github.com/urfave/cli/v3"
)

const buildCancelDescription = `Usage:

    buildkite-agent build cancel [options...]

Description:

Cancel a running build.

Example:

    # Cancels the current build
    $ buildkite-agent build cancel`

type BuildCancelConfig struct {
	GlobalConfig
	APIConfig

	Build string `cli:"build" validate:"required"`
}

var BuildCancelCommand = &cli.Command{
	Name:        "cancel",
	Usage:       "Cancel a build",
	Description: buildCancelDescription,
	Flags: slices.Concat(globalFlags(), apiFlags(), []cli.Flag{
		&cli.StringFlag{
			Name:    "build",
			Value:   "",
			Usage:   "The build UUID to cancel",
			Sources: cli.EnvVars("BUILDKITE_BUILD_ID"),
		},
	}),
	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[BuildCancelConfig](ctx, c)
		defer done()

		return cancelBuild(ctx, cfg, l)
	},
}

func cancelBuild(ctx context.Context, cfg BuildCancelConfig, l logger.Logger) error {
	// Create the API client
	client := api.NewClient(l, loadAPIClientConfig(cfg, "AgentAccessToken"))

	// Retry the build cancellation a few times before giving up
	r := roko.NewRetrier(
		roko.WithMaxAttempts(5),
		roko.WithStrategy(roko.Constant(1*time.Second)),
		roko.WithJitter(),
	)
	build, _, err := api.Retry(ctx, r, l.Warnf, func(ctx context.Context) (*api.Build, *api.Response, error) {
		return client.CancelBuild(ctx, cfg.Build)
	})
	if err != nil {
		return fmt.Errorf("failed to cancel build: %w", err)
	}

	l.Infof("Successfully cancelled build %s", build.UUID)
	return nil
}
