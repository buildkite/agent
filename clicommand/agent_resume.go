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

const resumeDescription = `Usage:

    buildkite-agent resume [options...]

Description:

Resumes the current agent if it is paused.

Example:

    # Resumes the agent
    $ buildkite-agent resume`

type AgentResumeConfig struct {
	GlobalConfig
	APIConfig
}

var AgentResumeCommand = &cli.Command{
	Name:        "resume",
	Category:    categoryJobCommands,
	Usage:       "Resume the agent",
	Description: resumeDescription,
	Flags:       slices.Concat(globalFlags(), apiFlags()),
	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[AgentResumeConfig](ctx, c)
		defer done()

		return resume(ctx, cfg, l)
	},
}

func resume(ctx context.Context, cfg AgentResumeConfig, l logger.Logger) error {
	// Create the API client
	client := api.NewClient(l, loadAPIClientConfig(cfg, "AgentAccessToken"))

	// Retry the agent resume a few times before giving up
	r := roko.NewRetrier(
		roko.WithMaxAttempts(5),
		roko.WithStrategy(roko.Constant(1*time.Second)),
		roko.WithJitter(),
	)
	if _, _, err := api.Retry(ctx, r, l.Warnf, func(ctx context.Context) (struct{}, *api.Response, error) {
		resp, err := client.Resume(ctx)
		return struct{}{}, resp, err
	}); err != nil {
		return fmt.Errorf("failed to resume agent: %w", err)
	}

	l.Infof("Successfully resumed agent")
	return nil
}
