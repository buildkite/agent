package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/tracetools"
	"go.opentelemetry.io/otel/attribute"
)

// checkoutWorkdir prepares a Git clone for one checkout attempt. Git commands
// run in the prepared shell's working directory; clone fallback replaces the
// configured checkout path and refreshes the shared directory root.
type checkoutWorkdir struct {
	shell          *shell.Shell
	directory      *checkoutDirectory
	checkoutPath   string
	repository     string
	commit         string
	mirrorsEnabled bool
	mirrorMode     string
	tracingBackend string
}

// prepare reconciles an existing checkout or clones a fresh one.
func (w checkoutWorkdir) prepare(
	ctx context.Context,
	speculative *speculativeAttempt,
	sparse sparseCheckout,
	mirrorDir string,
	gitCloneFlags []string,
	userSuppliedCloneFilter bool,
) (retErr error) {
	// On mirrors and dissociation:
	//
	// --reference makes the clone reuse objects from the mirror, using the
	// .git/objects/info/alternates file. On its own, it won't copy the objects
	// from the mirror, just refer to them. This becomes a problem if they
	// disappear, which happens during routine normal use of the mirror.
	//
	// --dissociate makes copies of the objects from the mirror, which makes the
	// clone robust against that failure, at the expense of disk space and extra
	// work up front.
	//
	// --dissociate is safer, so it's what we want, but it can be disabled. It
	// is important even when CleanCheckout is enabled, because auto-maintenance
	// can happen on the mirror at any time!

	existingGitDir := filepath.Join(w.shell.Getwd(), ".git")
	if osutil.FileExists(existingGitDir) {
		if _, err := updateRemoteURL(ctx, w.shell, "", w.repository); err != nil {
			return fmt.Errorf("setting origin: %w", err)
		}

		if mirrorDir == "" && w.mirrorsEnabled {
			// A bypassed mirror must not remain reachable through a stale alternate.
			if err := traceOp(ctx, w.tracingBackend, "git.dissociate", func(ctx context.Context) error {
				return w.dissociateIfNeeded(ctx, existingGitDir)
			}); err != nil {
				return fmt.Errorf("dissociating bypassed mirror: %w", err)
			}
		} else if mirrorDir != "" {
			switch w.mirrorMode {
			case "dissociate":
				if err := traceOp(ctx, w.tracingBackend, "git.dissociate", func(ctx context.Context) error {
					return w.dissociateIfNeeded(ctx, existingGitDir)
				}); err != nil {
					return fmt.Errorf("dissociating existing reference clone: %w", err)
				}
			case "reference":
				if err := w.reassociateIfNeeded(existingGitDir, mirrorDir); err != nil {
					return fmt.Errorf("reassociating existing clone: %w", err)
				}
			}
		}
		return nil
	}

	// Copy before appending: the caller's flags are shared by the attempt.
	gitCloneFlags = slices.Clone(gitCloneFlags)
	if mirrorDir != "" {
		gitCloneFlags = append(gitCloneFlags, "--reference", mirrorDir)
		if w.mirrorMode == "dissociate" {
			gitCloneFlags = append(gitCloneFlags, "--dissociate")
		}
	}

	if sparse.active() {
		if slices.Contains(gitCloneFlags, "--sparse") {
			w.shell.Commentf("Sparse checkout is configured and BUILDKITE_GIT_CLONE_FLAGS already contains a --sparse flag (preserving user-supplied sparse checkout).")
		} else {
			gitCloneFlags = append(gitCloneFlags, "--sparse")
		}
		if userSuppliedCloneFilter {
			w.shell.Commentf("Sparse checkout is configured and BUILDKITE_GIT_CLONE_FLAGS already contains a --filter (preserving user-supplied filter).")
		} else if w.shell.Env.GetString("BUILDKITE_KUBERNETES_EXEC", "") != "true" &&
			!usesOnHostReferenceMirror(mirrorDir, w.mirrorMode) {
			// Kubernetes checkout and command phases can run in separate
			// containers, with Git credentials available only during checkout.
			// Avoid creating a promisor clone that may try to fetch missing
			// objects after the checkout container has exited.
			//
			// A reference clone already reads objects from the on-host mirror
			// through alternates. Combining --filter with --reference provides
			// no transfer savings and can make Git repack referenced objects.
			gitCloneFlags = append(gitCloneFlags, "--filter=blob:none")
		}
	}

	cloneSpan, cloneCtx := tracetools.StartSpanFromContext(ctx, "git.clone", w.tracingBackend)
	mirrorMode := "none"
	if mirrorDir != "" {
		mirrorMode = w.mirrorMode
	}
	cloneSpan.SetAttributes(
		attribute.String("git.mirror_mode", mirrorMode),
		attribute.Bool("git.sparse", sparse.active()),
		attribute.Bool("git.blobless_filter", hasPartialFilterFlags(gitCloneFlags)),
	)
	defer func() { tracetools.FinishWithError(cloneSpan, retErr) }()

	cloneCheckout := func(
		gitFlags []string,
		repository string,
		runOpts ...shell.RunCommandOpt,
	) error {
		if mirrorDir != "" && w.mirrorMode == "dissociate" {
			// Git < 2.55.0 fails `git clone --reference <dir> --dissociate` with
			// "fatal: unable to parse commit" when <dir> has a commit-graph file
			// (fixed upstream in git/git@3d8e4004c6). Passing -c on the clone
			// command avoids reading the mirror's commit-graph without persisting
			// core.commitGraph=false into the checkout's .git/config.
			gitFlags = append(slices.Clone(gitFlags), "-c", "core.commitGraph=false")
		}
		return gitClone(cloneCtx, w.shell, gitFlags, gitCloneFlags, repository, ".", runOpts...)
	}
	if speculative.source(speculativePathFreshClone) == speculativeSourceRemoteMirror {
		// A seed only changes how the accelerator supplies the checkout: if
		// it can't be used, clone from the accelerator as usual.
		if seeded, err := w.seedFromAccelerator(cloneCtx, speculative, sparse, mirrorDir, gitCloneFlags); err != nil || seeded {
			return err
		}
		target, result := speculative.plan.remoteMirror, &speculative.result
		started := time.Now()
		// A mirror that cannot serve --filter (no uploadpack.allowFilter) only
		// warns, exits 0 and transfers every object, so a sparse checkout can
		// silently lose the saving. Unlike --depth, this does not fail loudly.
		// Preserve Git's clone semantics and expose the cost through telemetry
		// rather than reconstructing clone capability negotiation.
		gitFlags, extraEnv := target.bulkGitFlags(ctx, w.shell, result)
		cloneErr := cloneCheckout(
			gitFlags,
			target.url,
			shell.AlwaysHidePrompt(),
			shell.WithExtraEnv(extraEnv),
		)
		if cloneErr == nil {
			// Refs and tags from this clone are the mirror's snapshot and may lag
			// canonical; the built commit is still the backend's exact object
			// ID. Durable origin is canonical. If the job is killed before this
			// set-url, the next checkout's remote URL reconciliation repairs it.
			cloneErr = w.shell.Command(
				"git", "remote", "set-url", "origin", w.repository,
			).Run(ctx)
		}
		shallowClone := false
		if cloneErr == nil {
			shallow, err := w.shell.Command(
				"git", "rev-parse", "--is-shallow-repository",
			).RunAndCaptureStdout(ctx)
			if err != nil {
				cloneErr = fmt.Errorf("determining whether mirror clone is shallow: %w", err)
			} else {
				shallowClone = strings.TrimSpace(shallow) == "true"
			}
		}
		hasCommit := false
		if cloneErr == nil {
			hasCommit = hasGitCommit(ctx, w.shell, ".git", w.commit)
		}
		result.duration = time.Since(started)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if cleanupErr := w.directory.remove(w.shell, w.checkoutPath); cleanupErr != nil {
				return errors.Join(ctxErr, cleanupErr)
			}
			return ctxErr
		}
		if cloneErr == nil {
			ambientAlternates, _ := w.shell.Env.Get("GIT_ALTERNATE_OBJECT_DIRECTORIES")
			alternateObjects := ambientAlternates != "" ||
				osutil.FileExists(filepath.Join(w.shell.Getwd(), ".git", "objects", "info", "alternates"))
			if hasCommit && (!shallowClone || !alternateObjects) {
				// A shallow hit keeps the mirror snapshot's shallow boundary even
				// if canonical has advanced, so the build commit's parents may be
				// unavailable where a canonical clone would have them. Re-cloning
				// every hit would discard the optimization for the shallow
				// workloads it targets.
				result.outcome = remoteMirrorOutcomeHit
				return nil
			}
			result.outcome = remoteMirrorOutcomeMiss
			if !shallowClone {
				// Keep the useful mirror clone. fetchSource will fetch only
				// the missing immutable commit from canonical. Fork PR head
				// commits always land here: clone's default refspec does not
				// request refs/pull/*, so they miss even when the mirror has
				// them.
				return nil
			}

			// A canonical fetch into a lagging shallow clone keeps the
			// mirror's old shallow boundary and can expose extra history.
			// Alternates can also make a missing mirror commit look present.
			// Re-clone so canonical owns the shallow boundary in both cases.
			w.shell.Commentf("Remote Git mirror is lagging for a shallow clone; cloning from canonical repository")
			if cleanupErr := w.directory.remove(w.shell, w.checkoutPath); cleanupErr != nil {
				return cleanupErr
			}
			if err := w.directory.create(w.shell, w.checkoutPath); err != nil {
				return err
			}
		} else {
			result.outcome = classifyRemoteMirrorCloneError(cloneErr)
			result.refusal = classifyRemoteMirrorRefusal(cloneErr)
			if cleanupErr := w.directory.remove(w.shell, w.checkoutPath); cleanupErr != nil {
				return errors.Join(cloneErr, cleanupErr)
			}
			if err := w.directory.create(w.shell, w.checkoutPath); err != nil {
				return errors.Join(cloneErr, err)
			}
			w.shell.Commentf("Remote Git mirror clone failed; falling back to canonical repository")
		}
	}

	if err := cloneCheckout(nil, w.repository); err != nil {
		return fmt.Errorf("cloning git repository: %w", err)
	}
	return nil
}

func usesOnHostReferenceMirror(mirrorDir, mirrorMode string) bool {
	return mirrorDir != "" && mirrorMode == "reference"
}

// This is the same thing that git does at the end of clone when it is
// passed --dissociate:
// https://github.com/git/git/blob/6e8d538aab8fe4dd07ba9fb87b5c7edcfa5706ad/builtin/clone.c#L843-L859
// This kind of git surgery is acceptable, because it's how one would dissociate
// a reference clone prior to Git 2.3.
func (w checkoutWorkdir) dissociateIfNeeded(ctx context.Context, gitDir string) error {
	alternates := filepath.Join(gitDir, "objects", "info", "alternates")
	if !osutil.FileExists(alternates) {
		return nil
	}
	w.shell.Commentf("Dissociating existing reference clone because git mirror checkout mode is %q", w.mirrorMode)
	if err := gitRepack(ctx, w.shell, "-a", "-d"); err != nil {
		return fmt.Errorf("cleaning up reference clone: %w", err)
	}
	if err := os.Remove(alternates); err != nil {
		return fmt.Errorf("removing alternates file: %w", err)
	}
	return nil
}

// reassociateIfNeeded writes a new alternates file into gitDir/objects/info,
// referring to mirrorDir/objects. This allows the repo in gitDir to reuse
// objects from mirrorDir, but at the risk of those objects becoming unavailable
// later on.
func (w checkoutWorkdir) reassociateIfNeeded(gitDir, mirrorDir string) error {
	alternates := filepath.Join(gitDir, "objects", "info", "alternates")
	if osutil.FileExists(alternates) {
		return nil
	}
	w.shell.Commentf("Re-associating existing clone because git mirror checkout mode is %q", w.mirrorMode)
	objects := filepath.Join(mirrorDir, "objects")
	if !osutil.FileExists(objects) {
		return fmt.Errorf("objects directory missing from mirror directory %s", mirrorDir)
	}
	objects += "\n"
	if err := os.WriteFile(alternates, []byte(objects), 0o644); err != nil {
		return fmt.Errorf("writing alternates file: %w", err)
	}
	return nil
}
