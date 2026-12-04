package clicommand

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/buildkite/go-pipeline/jwkutil"
	petname "github.com/dustinkirkland/golang-petname"
	"github.com/lestrrat-go/jwx/v4/jwa"
	"github.com/urfave/cli/v3"
)

type ToolKeygenConfig struct {
	GlobalConfig

	Alg             string `cli:"alg"`
	KeyID           string `cli:"key-id"`
	PrivateJWKSFile string `cli:"private-jwks-file" normalize:"filepath"`
	PublicJWKSFile  string `cli:"public-jwks-file" normalize:"filepath"`
}

// TODO: Add docs link when there is one.
var ToolKeygenCommand = &cli.Command{
	Name:  "keygen",
	Usage: "Generate a new JWS key pair, used for signing and verifying jobs in Buildkite",
	Description: `Usage:

    buildkite-agent tool keygen [options...]

Description:

This command generates a new JWS key pair, used for signing and verifying jobs
in Buildkite.

The pair is written as a JSON Web Key Set (JWKS) to two files, a private JWKS
file and a public JWKS file. The private JWKS should be used as for signing,
and the public JWKS for verification.

For more information about JWS, see https://tools.ietf.org/html/rfc7515 and
for information about JWKS, see https://tools.ietf.org/html/rfc7517`,
	Flags: append(globalFlags(),
		&cli.StringFlag{
			Name:    "alg",
			Sources: cli.EnvVars("BUILDKITE_AGENT_KEYGEN_ALG"),
			Usage:   fmt.Sprintf("The JWS signing algorithm to use for the key pair. Defaults to 'ML-DSA-87'. Valid algorithms are: %v. We recommend against 'EdDSA', which recent advances in cryptanalysis may have significantly weakened", jwkutil.ValidSigningAlgorithms),
		},
		&cli.StringFlag{
			Name:    "key-id",
			Sources: cli.EnvVars("BUILDKITE_AGENT_KEYGEN_KEY_ID"),
			Usage:   "The ID to use for the keys generated. If none is provided, a random one will be generated",
		},
		&cli.StringFlag{
			Name:      "private-jwks-file",
			Sources:   cli.EnvVars("BUILDKITE_AGENT_KEYGEN_PRIVATE_JWKS_FILE"),
			Usage:     "The filename to write the private key to. Defaults to a name based on the key id in the current directory",
			TakesFile: true,
		},
		&cli.StringFlag{
			Name:      "public-jwks-file",
			Sources:   cli.EnvVars("BUILDKITE_AGENT_KEYGEN_PUBLIC_JWKS_FILE"),
			Usage:     "The filename to write the public keyset to. Defaults to a name based on the key id in the current directory",
			TakesFile: true,
		},
	),
	Action: func(ctx context.Context, c *cli.Command) error {
		_, cfg, l, _, done := setupLoggerAndConfig[ToolKeygenConfig](ctx, c)
		defer done()

		if cfg.Alg == "" {
			cfg.Alg = jwa.MLDSA87().String()
			l.Infof("No algorithm provided, using %s", cfg.Alg)
		}

		if cfg.KeyID == "" {
			cfg.KeyID = petname.Generate(2, "-")
			l.Infof("No key ID provided, using a randomly generated one: %s", cfg.KeyID)
		}

		sigAlg, ok := jwa.LookupSignatureAlgorithm(cfg.Alg)
		if !ok {
			l.Fatalf("Invalid signing algorithm: %s. Valid signing algorithms are: %s", cfg.Alg, jwkutil.ValidSigningAlgorithms)
		}

		if !slices.Contains(jwkutil.ValidSigningAlgorithms, sigAlg) {
			l.Fatalf("Invalid signing algorithm: %s. Valid signing algorithms are: %s", cfg.Alg, jwkutil.ValidSigningAlgorithms)
		}

		// NewKeyPair generates RSA keys big enough not to be weakened, so the
		// algorithm alone decides this.
		if desc := describeWeakness(sigAlg, jwkutil.KeyWeakness(sigAlg, nil)); desc != "" {
			l.Warnf("The new key will use %s. We recommend %s (the default) for new keys.", desc, jwa.MLDSA87())
		}

		priv, pub, err := jwkutil.NewKeyPair(cfg.KeyID, sigAlg)
		if err != nil {
			l.Fatalf("Failed to generate key pair: %v", err)
		}

		if cfg.PrivateJWKSFile == "" {
			cfg.PrivateJWKSFile = fmt.Sprintf("./%s-%s-private.json", cfg.Alg, cfg.KeyID)
		}

		if cfg.PublicJWKSFile == "" {
			cfg.PublicJWKSFile = fmt.Sprintf("./%s-%s-public.json", cfg.Alg, cfg.KeyID)
		}

		l.Infof("Writing private key set to %s...", cfg.PrivateJWKSFile)
		pKey, err := json.Marshal(priv)
		if err != nil {
			l.Fatalf("Failed to marshal private key: %v", err)
		}

		err = writeIfNotExists(cfg.PrivateJWKSFile, pKey)
		if err != nil {
			l.Fatalf("Failed to write private key file: %v", err)
		}

		l.Infof("Writing public key set to %s...", cfg.PublicJWKSFile)
		pubKey, err := json.Marshal(pub)
		if err != nil {
			l.Fatalf("Failed to marshal private key: %v", err)
		}

		err = writeIfNotExists(cfg.PublicJWKSFile, pubKey)
		if err != nil {
			l.Fatalf("Failed to write private key file: %v", err)
		}

		l.Infof("Done! Enjoy your new keys ^_^")
		return nil
	},
}

func writeIfNotExists(filename string, data []byte) error {
	if _, err := os.Stat(filename); err == nil {
		return fmt.Errorf("file %s already exists", filename)
	}

	return os.WriteFile(filename, data, 0o600)
}
