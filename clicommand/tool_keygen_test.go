package clicommand

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/urfave/cli/v3"
)

// TestKeygenSignVerifyMLDSA drives `tool keygen` and `tool sign` end to end
// with a post-quantum algorithm, then verifies the signed step with the public
// keyset loaded the same way `agent start` loads its verification keyset.
func TestKeygenSignVerifyMLDSA(t *testing.T) {
	// No t.Parallel(): see the comment in TestSignOfflineMergesPipelineLevelSecrets.

	for _, alg := range []string{"ML-DSA-65", "ML-DSA-87"} {
		t.Run(alg, func(t *testing.T) {
			dir := t.TempDir()
			privPath := filepath.Join(dir, "private.json")
			pubPath := filepath.Join(dir, "public.json")

			keygen := *ToolKeygenCommand
			app := &cli.Command{Name: "buildkite-agent", Commands: []*cli.Command{&keygen}, Writer: io.Discard, ErrWriter: io.Discard}
			if err := app.Run(t.Context(), []string{
				"buildkite-agent", "keygen",
				"--alg", alg,
				"--key-id", "pq-key",
				"--private-jwks-file", privPath,
				"--public-jwks-file", pubPath,
			}); err != nil {
				t.Fatalf("tool keygen error = %v, want success", err)
			}

			pipelinePath := filepath.Join(dir, "pipeline.yml")
			if err := os.WriteFile(pipelinePath, []byte("steps:\n  - command: echo hello\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout bytes.Buffer
			sign := *ToolSignCommand
			app = &cli.Command{Name: "buildkite-agent", Commands: []*cli.Command{&sign}, Writer: &stdout, ErrWriter: io.Discard}
			if err := app.Run(t.Context(), []string{
				"buildkite-agent", "sign",
				"--jwks-file", privPath,
				"--repo", "fake-repo",
				pipelinePath,
			}); err != nil {
				t.Fatalf("tool sign error = %v, want success", err)
			}

			signed, err := pipeline.Parse(strings.NewReader(stdout.String()))
			if err != nil {
				t.Fatalf("parsing signed pipeline output: %v\noutput:\n%s", err, stdout.String())
			}
			step, ok := signed.Steps[0].(*pipeline.CommandStep)
			if !ok {
				t.Fatalf("Steps[0] = %T, want *pipeline.CommandStep", signed.Steps[0])
			}
			if step.Signature == nil || step.Signature.Algorithm != alg {
				t.Fatalf("step.Signature = %+v, want algorithm %q", step.Signature, alg)
			}

			verificationJWKS, err := parseAndValidateJWKS(t.Context(), "verification", pubPath)
			if err != nil {
				t.Fatalf("parseAndValidateJWKS(%q) error = %v", pubPath, err)
			}
			if err := signature.VerifyStep(t.Context(), step, verificationJWKS, "fake-repo"); err != nil {
				t.Errorf("signature.VerifyStep() error = %v, want success", err)
			}

			step.Command = "echo tampered"
			if err := signature.VerifyStep(t.Context(), step, verificationJWKS, "fake-repo"); err == nil {
				t.Errorf("signature.VerifyStep() on a tampered step = nil, want an error")
			}
		})
	}
}
