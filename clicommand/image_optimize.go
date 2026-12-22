package clicommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/urfave/cli/v3"
)

type ImageOptimizeConfig struct {
	GlobalConfig

	PushTag string `cli:"push-tag"`
}

var ImageOptimizeCommand = &cli.Command{
	Name:  "optimize",
	Usage: "Optimize a custom agent image for faster startup on Linux Buildkite hosted agents",
	Description: `Usage:

    buildkite-agent image optimize <image> [--push-tag <tag>]

Description:

Run after pushing an image to your cluster's internal container registry:

    $ buildkite-agent image optimize "${BUILDKITE_HOSTED_REGISTRY_URL}/base:latest"

Pass a tag or a SHA-256 digest. Optimization can take several minutes. Allow
time for it in the step's timeout_in_minutes. The command reports progress
on stderr and prints the digest-pinned reference on stdout after success.
You can keep using the original image URL.`,
	Flags: append(globalFlags(), &cli.StringFlag{
		Name:  "push-tag",
		Usage: "Publish this tag in the same repository after optimization succeeds",
	}),
	Action: func(ctx context.Context, c *cli.Command) error {
		if c.Args().Len() != 1 {
			return errors.New("image optimize requires exactly one image reference")
		}
		ctx, cfg, _, _, done := setupLoggerAndConfig[ImageOptimizeConfig](ctx, c)
		defer done()
		if runtime.GOOS != "linux" || os.Getenv("BUILDKITE_COMPUTE_TYPE") != "hosted" {
			return errors.New("image optimize is only available on Linux Buildkite hosted agents")
		}

		ref, err := reference.ParseNamed(c.Args().First())
		if err != nil || reference.Domain(ref) != "nscr.io" || !strings.Contains(reference.Path(ref), "/") {
			return errors.New("expected an image in the internal container registry, such as ${BUILDKITE_HOSTED_REGISTRY_URL}/base:latest")
		}
		if cfg.PushTag != "" {
			if _, err := reference.WithTag(ref, cfg.PushTag); err != nil {
				return fmt.Errorf("invalid --push-tag: %w", err)
			}
		}
		pinned, err := pinImage(ctx, ref)
		if err != nil {
			return fmt.Errorf("resolving image: %w", err)
		}
		args := []string{"base-image", "optimize", "--image_ref", pinned}
		if cfg.PushTag != "" {
			args = append(args, "--push_tag", cfg.PushTag)
		}
		// nsc reattaches dropped streams, but also exits zero on EOF before DONE.
		var progress bytes.Buffer
		cmd := exec.CommandContext(ctx, "nsc", args...)
		cmd.Stdout = io.MultiWriter(os.Stderr, &progress)
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("optimizing image: %w", err)
		}
		if !bytes.Contains(progress.Bytes(), []byte("Optimization: DONE\n")) {
			return errors.New("image optimization ended without confirming success")
		}
		_, err = fmt.Fprintln(os.Stdout, pinned)
		return err
	},
}

func pinImage(ctx context.Context, ref reference.Named) (string, error) {
	var d digest.Digest
	if pinned, ok := ref.(reference.Digested); ok {
		d = pinned.Digest()
	} else {
		if _, ok := ref.(reference.Tagged); !ok {
			return "", errors.New("specify an image tag or digest")
		}
		cmd := exec.CommandContext(ctx, "nsc", "registry", "describe", ref.String(), "--output", "json")
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return "", err
		}
		var result struct {
			Image struct {
				Digest digest.Digest `json:"digest"`
			} `json:"image"`
		}
		if err := json.Unmarshal(out, &result); err != nil {
			return "", fmt.Errorf("decoding registry response: %w", err)
		}
		d = result.Image.Digest
	}
	if d.Validate() != nil || d.Algorithm() != digest.SHA256 {
		return "", errors.New("expected a SHA-256 image digest")
	}
	return ref.Name() + "@" + d.String(), nil
}
