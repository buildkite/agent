package clicommand

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/buildkite/agent/v4/jobapi"
	"github.com/urfave/cli/v3"
)

const envUnsetHelpDescription = `Usage:

    buildkite-agent env unset [variables]

Description:

Unsets environment variables in the current job execution environment.
Changes to the job environment variables only apply to subsequent phases of the job.
This command cannot unset Buildkite read-only variables.

To read the new values of variables from within the current phase, use ′env get′.

Examples:

Unsetting the variables ′LLAMA′ and ′ALPACA′:

    $ buildkite-agent env unset LLAMA ALPACA
    Unset:
    - ALPACA
    - LLAMA

Unsetting the variables ′LLAMA′ and ′ALPACA′ with a JSON list supplied over standard input

    $ echo '["LLAMA","ALPACA"]' | \
        buildkite-agent env unset --input-format=json --output-format=quiet -`

type EnvUnsetConfig struct {
	GlobalConfig

	InputFormat  string `cli:"input-format"`
	OutputFormat string `cli:"output-format"`
}

var EnvUnsetCommand = &cli.Command{
	Name:        "unset",
	Usage:       "Unsets variables from the job execution environment",
	Description: envUnsetHelpDescription,
	Flags: append(globalFlags(),
		&cli.StringFlag{
			Name:    "input-format",
			Usage:   "Input format: plain or json",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ENV_UNSET_INPUT_FORMAT"),
			Value:   "plain",
		},
		&cli.StringFlag{
			Name:    "output-format",
			Usage:   "Output format: quiet (no output), plain, json, or json-pretty",
			Sources: cli.EnvVars("BUILDKITE_AGENT_ENV_UNSET_OUTPUT_FORMAT"),
			Value:   "plain",
		},
	),
	Action: envUnsetAction,
}

func envUnsetAction(ctx context.Context, c *cli.Command) error {
	ctx, cfg, _, _, done := setupLoggerAndConfig[EnvUnsetConfig](ctx, c)
	defer done()

	client, err := jobapi.NewDefaultClient(ctx)
	if err != nil {
		return fmt.Errorf(envClientErrMessage, err)
	}

	var del []string

	var parse func(string) error

	switch cfg.InputFormat {
	case "plain":
		parse = func(input string) error {
			del = append(del, input)
			return nil
		}

	case "json":
		parse = func(input string) error {
			// Unmarshal into a fresh slice, because unmarshalling into del
			// would replace the keys collected so far.
			var keys []string
			if err := json.Unmarshal([]byte(input), &keys); err != nil {
				return err
			}
			del = append(del, keys...)
			return nil
		}

	default:
		return fmt.Errorf("invalid input format %q", cfg.InputFormat)
	}

	// Inspect each arg, which could either be "-" for stdin, or "KEY"
	for _, arg := range c.Args().Slice() {
		if arg == "-" {
			// Parse standard input
			if cfg.InputFormat == "json" {
				dec := json.NewDecoder(os.Stdin)
				for {
					var keys []string
					err := dec.Decode(&keys)
					if err == io.EOF {
						break
					}
					if err != nil {
						return fmt.Errorf("couldn't parse input JSON: %w", err)
					}
					del = append(del, keys...)
				}
				continue
			}

			sc := bufio.NewScanner(os.Stdin)
			line := 1
			for sc.Scan() {
				if err := parse(sc.Text()); err != nil {
					return fmt.Errorf("couldn't parse input line %d: %w", line, err)
				}
				line++
			}
			if err := sc.Err(); err != nil {
				return fmt.Errorf("couldn't scan the input buffer: %w", err)
			}
			continue
		}
		// Parse args directly
		if err := parse(arg); err != nil {
			return fmt.Errorf("couldn't parse the command-line argument %q: %w", arg, err)
		}
	}

	switch cfg.OutputFormat {
	case "quiet", "plain", "json", "json-pretty":
	default:
		return fmt.Errorf("invalid output format %q", cfg.OutputFormat)
	}

	unset, err := client.EnvDelete(ctx, del)
	if err != nil {
		return fmt.Errorf("couldn't unset the job executor environment variables: %w", err)
	}

	switch cfg.OutputFormat {
	case "quiet":
		return nil

	case "plain":
		if len(unset) > 0 {
			_, _ = fmt.Fprintln(c.Root().Writer, "Unset:")
			for _, d := range unset {
				_, _ = fmt.Fprintf(c.Root().Writer, "- %s\n", d)
			}
		} else {
			_, _ = fmt.Fprintln(c.Root().Writer, "No variables unset.")
		}

	case "json", "json-pretty":
		enc := json.NewEncoder(c.Root().Writer)
		enc.SetEscapeHTML(false) // HTML escapes may interfere with secret redaction
		if c.String("output-format") == "json-pretty" {
			enc.SetIndent("", "  ")
		}
		if err := enc.Encode(unset); err != nil {
			return fmt.Errorf("error marshalling JSON: %w", err)
		}
	}

	return nil
}
