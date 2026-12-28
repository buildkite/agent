package clicommand

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/buildkite/agent/v4/internal/programstatus"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/osc7501"
	"github.com/urfave/cli/v3"
)

var PhaseCommand = &cli.Command{
	Name:            "phase",
	Hidden:          true,
	HideHelpCommand: true,
	Description:     "Run a named command and report its duration to the local job executor. To cancel, signal the job process group, not the wrapper PID.",
	SkipFlagParsing: true,
	Action: func(ctx context.Context, cmd *cli.Command) error {
		args := cmd.Args().Slice()
		if len(args) < 3 || args[1] != "--" {
			return fmt.Errorf("usage: buildkite-agent phase <name> -- <command> [args...]")
		}
		p := jobapi.Phase{Name: args[0]}
		if !p.ValidName() {
			return fmt.Errorf("phase name must be 1-32 letters, digits, underscores or hyphens")
		}

		status := programstatus.FromEnvironment()
		if status != nil {
			// A closed log pipe must not terminate the wrapper. Notify leaves
			// the executed program's own SIGPIPE disposition alone.
			pipes := make(chan os.Signal, 1)
			signal.Notify(pipes, syscall.SIGPIPE)
			defer signal.Stop(pipes)
			status.OnReport = func(osc7501.Report) { fmt.Fprintln(os.Stderr) }
			var id [8]byte
			rand.Read(id[:])
			p.BookmarkID = fmt.Sprintf("phase/%s/%x", p.Name, id)
			status.Working(p.BookmarkID, -1, "")
		}

		p.StartedAt = time.Now()
		err := cacheExecCommand(args[2:])(os.Stdout, os.Stderr)
		p.DurationUS = time.Since(p.StartedAt).Microseconds()
		p.Failed = err != nil
		status.Finish(p.BookmarkID, err, "", "")

		// Reporting is best effort. Only the command determines the exit status.
		reportCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		if client, err := jobapi.NewDefaultClient(reportCtx); err == nil {
			_ = client.ReportPhase(reportCtx, p)
		}
		return err
	},
}
