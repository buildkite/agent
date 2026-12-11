package job

import (
	"context"

	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/agent/v4/tracetools"
)

// cacheSavePhase runs the cache saves requested by cache restore
// --save-on-success, if the command and post-command hooks succeeded.
func (e *Executor) cacheSavePhase(ctx context.Context, hooksSucceeded bool) (err error) {
	if e.jobAPI == nil {
		return nil
	}
	saves := e.jobAPI.TakeCacheSaves()
	if len(saves) == 0 {
		return nil
	}
	if status, _ := e.shell.Env.Get("BUILDKITE_COMMAND_EXIT_STATUS"); status != "0" || !hooksSucceeded {
		e.shell.Commentf("Not saving caches requested with --save-on-success, as the command or a hook failed")
		return nil
	}

	span, ctx := tracetools.StartSpanFromContext(ctx, "cache-save", e.TracingBackend)
	defer func() { tracetools.FinishWithError(span, err) }()

	for _, save := range saves {
		// Like cache save itself, a cache problem doesn't fail the job unless
		// it was asked to with --cache-fail-on-error.
		sh, err := e.shell.InDir(save.Dir)
		if err != nil {
			e.shell.Warningf("Not saving caches requested with --save-on-success from %s: %v", save.Dir, err)
			continue
		}
		sh.Env = sh.Env.Copy()
		for name, value := range save.Env {
			sh.Env.Set(name, value)
		}
		args := append([]string{"cache", "save"}, save.Args...)
		if err := sh.Command(self.Path(ctx), args...).Run(ctx); err != nil {
			return err
		}
	}
	return nil
}
