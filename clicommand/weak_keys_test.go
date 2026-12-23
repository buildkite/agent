package clicommand

import (
	"crypto/rsa"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/agent/v3/logger"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/urfave/cli"
)

func TestKeygenSigningKeys(t *testing.T) {
	t.Setenv("BUILDKITE_AGENT_KEYGEN_ALG", "")
	for _, tc := range []struct {
		alg, want string
		warn      bool
	}{
		{"", "EdDSA", true},
		{"EdDSA", "EdDSA", true},
		{"ES512", "ES512", false},
		{"PS512", "PS512", false},
	} {
		t.Run("alg="+tc.alg, func(t *testing.T) {
			dir := t.TempDir()
			priv := filepath.Join(dir, "private.json")
			pub := filepath.Join(dir, "public.json")
			args := []string{"buildkite-agent", "keygen", "--key-id", "test", "--private-jwks-file", priv, "--public-jwks-file", pub}
			if tc.alg != "" {
				args = append(args, "--alg", tc.alg)
			}

			app := cli.NewApp()
			app.Commands = []cli.Command{ToolKeygenCommand}
			if err := app.Run(args); err != nil {
				t.Fatal(err)
			}

			key, err := jwkutil.LoadKey(priv, "test")
			if err != nil {
				t.Fatal(err)
			}

			if warning := signingKeyWarning(key); (warning != "") != tc.warn {
				t.Errorf("signing warning = %q, want warning: %t", warning, tc.warn)
			}

			keys, err := parseAndValidateJWKS(t.Context(), "verification", pub)
			if err != nil {
				t.Fatal(err)
			}

			if tc.want == "PS512" {
				public, _ := keys.Key(0)
				var raw any
				if err := jwk.Export(public, &raw); err != nil {
					t.Fatal(err)
				}

				if k, ok := raw.(*rsa.PublicKey); !ok || k.N.BitLen() != 4096 {
					t.Fatalf("expected a 4096-bit RSA public key, got %T", raw)
				}
			}

			step := &pipeline.CommandStep{Command: "echo hello"}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{step}, key, "repo"); err != nil {
				t.Fatal(err)
			}

			if step.Signature.Algorithm != tc.want {
				t.Errorf("algorithm = %q, want %q", step.Signature.Algorithm, tc.want)
			}

			if err := signature.VerifyStep(t.Context(), step, keys, "repo"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestVerificationWarningsIdentifyOldKeys(t *testing.T) {
	t.Parallel()
	set := jwk.NewSet()
	// v3's original generator produces 2048-bit PS512 keys.
	for _, alg := range []jwa.SignatureAlgorithm{jwa.PS512(), jwa.EdDSA(), jwa.ES512()} {
		_, pub, err := jwkutil.NewKeyPair("id-"+alg.String(), alg)
		if err != nil {
			t.Fatal(err)
		}

		key, _ := pub.Key(0)
		if err := set.AddKey(key); err != nil {
			t.Fatal(err)
		}
	}

	l := logger.NewBuffer()
	warnIfVerificationKeysWeakened(l, set)
	got := strings.Join(l.Messages, "\n")
	if len(l.Messages) != 2 || !strings.Contains(got, "id-PS512") || !strings.Contains(got, "id-EdDSA") {
		t.Errorf("expected warnings only for the old RSA and EdDSA keys, got %q", got)
	}
}
