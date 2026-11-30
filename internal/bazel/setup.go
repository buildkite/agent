package bazel

import (
	"context"
	_ "crypto/sha256" // Register SHA-256 for container reference validation.
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/distribution/reference"
)

// Setup writes a job-local Bazel configuration using the hosted runtime's credentials.
func Setup(ctx context.Context, rcPath, image, computeType, registry string) error {
	return setup(ctx, rcPath, image, computeType, registry, func(ctx context.Context, args ...string) error {
		// Do not forward provider output: it can contain credentials.
		return exec.CommandContext(ctx, "nsc", args...).Run()
	})
}

func setup(ctx context.Context, rcPath, image, computeType, registry string, run func(context.Context, ...string) error) error {
	if runtime.GOOS != "linux" || computeType != "hosted" || registry == "" {
		return errors.New("Bazel remote execution setup is only available on Linux Buildkite hosted agents")
	}
	if strings.TrimSpace(rcPath) == "" || strings.ContainsRune(rcPath, 0) || filepath.Base(rcPath) == "." || filepath.Base(rcPath) == ".." || strings.HasSuffix(rcPath, string(filepath.Separator)) {
		return errors.New("--bazelrc must be a file path")
	}
	if info, err := os.Lstat(rcPath); err == nil && !info.Mode().IsRegular() {
		return errors.New("--bazelrc must name a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking --bazelrc path: %w", err)
	}

	parsed, err := reference.Parse(image)
	pinned, ok := parsed.(reference.Canonical)
	if err != nil || !ok || pinned.Digest().Algorithm() != "sha256" {
		return errors.New("pass --image as <registry>/<repository>@sha256:<digest>, or pin the job's configured image to a SHA-256 digest")
	}
	if !strings.HasPrefix(pinned.Name(), strings.TrimSuffix(registry, "/")+"/") {
		return errors.New("the worker image must be in this cluster's internal container registry (BUILDKITE_HOSTED_REGISTRY_URL)")
	}

	// Keep the provider's output private and leave any existing rc intact on failure.
	dir, err := os.MkdirTemp(filepath.Dir(rcPath), ".buildkite-bazel-")
	if err != nil {
		return fmt.Errorf("creating a temporary Bazel configuration directory: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // Best-effort cleanup of a private temporary directory.
	generated := filepath.Join(dir, "remote.bazelrc")
	if err := run(ctx, "bazel", "setup", "--bazelrc="+generated); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("Bazel remote execution setup interrupted: %w", ctx.Err())
		}
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("Bazel remote execution setup is only available on Linux Buildkite hosted agents with the hosted CLI on PATH; run it outside any Docker plugin container")
		}
		return fmt.Errorf("Bazel remote execution setup failed (%w); check that your hosted cluster has access to Bazel remote execution and that its hosted CLI supports Bazel setup", err)
	}

	file, err := os.OpenFile(generated, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("opening the generated Bazel configuration: %w", err)
	}
	writeErr := file.Chmod(0o600)
	if writeErr == nil {
		_, writeErr = fmt.Fprintf(file, "\nbuild --remote_default_exec_properties=container-image=%s\n", pinned.String())
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("writing the generated Bazel configuration: %w", err)
	}
	if err := os.Rename(generated, rcPath); err != nil {
		return fmt.Errorf("installing the generated Bazel configuration: %w", err)
	}
	return nil
}
