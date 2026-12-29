package clicommand

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/buildkite/agent/v4/internal/awslib"
	"github.com/buildkite/agent/v4/internal/bkgql"
	awssigner "github.com/buildkite/agent/v4/internal/cryptosigner/aws"
	gcpsigner "github.com/buildkite/agent/v4/internal/cryptosigner/gcp"
	vaultsigner "github.com/buildkite/agent/v4/internal/cryptosigner/vault"
	"github.com/buildkite/agent/v4/internal/stdin"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/jwkutil"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/buildkite/go-pipeline/warning"
	"github.com/buildkite/interpolate"
	"github.com/urfave/cli/v3"
	"gopkg.in/yaml.v3"
)

type ToolSignConfig struct {
	GlobalConfig

	PipelineFile string `cli:"arg:0" label:"pipeline file"`

	// These change the behaviour
	GraphQLToken string `cli:"graphql-token"`
	Update       bool   `cli:"update"`
	NoConfirm    bool   `cli:"no-confirm"`

	// Used for signing
	JWKSFile  string `cli:"jwks-file"`
	JWKSKeyID string `cli:"jwks-key-id"`

	// AWS KMS key used for signing pipelines
	AWSKMSKeyID string `cli:"signing-aws-kms-key"`

	// GCP KMS key used for signing pipelines
	GCPKMSKeyID string `cli:"signing-gcp-kms-key"`

	SigningVaultTransitKey string `cli:"signing-vault-transit-key"`

	// Enable debug logging for pipeline signing, this depends on debug logging also being enabled
	DebugSigning bool `cli:"debug-signing"`

	// Needed for to use GraphQL API
	OrganizationSlug string `cli:"organization-slug"`
	PipelineSlug     string `cli:"pipeline-slug"`
	GraphQLEndpoint  string `cli:"graphql-endpoint"`

	// Added to signature
	Repository string `cli:"repo"`
}

const yamlIndent = 2

var (
	ErrNoPipeline = errors.New("no pipeline file found")
	ErrUseGraphQL = errors.New(
		"either provide the pipeline YAML, and the repository URL, " +
			"or provide a GraphQL token to allow them to be retrieved from Buildkite",
	)
	ErrNotFound = errors.New("pipeline not found")
)

var ToolSignCommand = &cli.Command{
	Name:  "sign",
	Usage: "Sign pipeline steps",
	Description: `Usage:

    buildkite-agent tool sign [options...] [pipeline-file]

Description:

This command takes a pipeline in YAML format as input, and annotates the appropriate parts of
the pipeline with signatures. This can then be input into the YAML steps editor in the Buildkite
UI so that the agents running these steps can verify the signatures.

If a token is provided using the ′graphql-token′ flag, the tool will attempt to retrieve the
pipeline definition and repo using the Buildkite GraphQL API. If ′update′ is also set, it will
update the pipeline definition with the signed version using the GraphQL API too.

Examples:

Retrieving the pipeline from the GraphQL API and signing it:

    $ buildkite-agent tool sign \
        --graphql-token <graphql token> \
        --organization-slug <your org slug> \
        --pipeline-slug <slug of the pipeline whose steps you want to sign \
        --jwks-file /path/to/private/key.json \
        --update

Signing a pipeline from a file:

    $ buildkite-agent tool sign pipeline.yml \
        --jwks-file /path/to/private/key.json \
        --repo <repo url for your pipeline>
    # or
    $ cat pipeline.yml | buildkite-agent tool sign \
        --jwks-file /path/to/private/key.json \
        --repo <repo url for your pipeline>`,
	Flags: append(globalFlags(),
		&cli.StringFlag{
			Name:    "graphql-token",
			Usage:   "A token for the buildkite graphql API. This will be used to populate the value of the repository URL, and download the pipeline definition. Both ′repo′ and ′pipeline-file′ will be ignored in preference of values from the GraphQL API if the token in provided.",
			Sources: cli.EnvVars("BUILDKITE_GRAPHQL_TOKEN"),
		},
		&cli.BoolFlag{
			Name:    "update",
			Usage:   "Update the pipeline using the GraphQL API after signing it. This can only be used if ′graphql-token′ is provided (default: false)",
			Sources: cli.EnvVars("BUILDKITE_TOOL_SIGN_UPDATE"),
		},
		&cli.BoolFlag{
			Name:    "no-confirm",
			Usage:   "Show confirmation prompts before updating the pipeline with the GraphQL API (default: false)",
			Sources: cli.EnvVars("BUILDKITE_TOOL_SIGN_NO_CONFIRM"),
		},

		// Used for signing
		&cli.StringFlag{
			Name:    "jwks-file",
			Usage:   "Path to a file containing a JWKS.",
			Sources: cli.EnvVars("BUILDKITE_AGENT_JWKS_FILE"),
		},
		&cli.StringFlag{
			Name:    "jwks-key-id",
			Usage:   "The JWKS key ID to use when signing the pipeline. If none is provided and the JWKS file contains only one key, that key will be used.",
			Sources: cli.EnvVars("BUILDKITE_AGENT_JWKS_KEY_ID"),
		},
		&cli.StringFlag{
			Name:    "signing-aws-kms-key",
			Usage:   "The AWS KMS key identifier which is used to sign pipelines.",
			Sources: cli.EnvVars("BUILDKITE_AGENT_AWS_KMS_KEY"),
		},
		&cli.StringFlag{
			Name: "signing-gcp-kms-key",
			Usage: "The GCP KMS key identifier which is used to sign pipelines. " +
				"This should be in the format projects/*/locations/*/keyRings/*/cryptoKeys/*/cryptoKeyVersions/*",
			Sources: cli.EnvVars("BUILDKITE_AGENT_GCP_KMS_KEY"),
		},
		vaultTransitSigningFlag(),
		&cli.BoolFlag{
			Name:    "debug-signing",
			Usage:   "Enable debug logging for pipeline signing. This can potentially leak secrets to the logs as it prints each step in full before signing. Requires debug logging to be enabled (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_DEBUG_SIGNING"),
		},

		// These are required for GraphQL
		&cli.StringFlag{
			Name:    "organization-slug",
			Usage:   "The organization slug. Required to connect to the GraphQL API.",
			Sources: cli.EnvVars("BUILDKITE_ORGANIZATION_SLUG"),
		},
		&cli.StringFlag{
			Name:    "pipeline-slug",
			Usage:   "The pipeline slug. Required to connect to the GraphQL API.",
			Sources: cli.EnvVars("BUILDKITE_PIPELINE_SLUG"),
		},
		&cli.StringFlag{
			Name:    "graphql-endpoint",
			Usage:   "The endpoint for the Buildkite GraphQL API. This is only needed if you are using the the graphql-token flag, and is mostly useful for development purposes",
			Value:   bkgql.DefaultEndpoint,
			Sources: cli.EnvVars("BUILDKITE_GRAPHQL_ENDPOINT"),
		},

		// Added to signature
		&cli.StringFlag{
			Name:    "repo",
			Usage:   "The URL of the pipeline's repository, which is used in the pipeline signature. If the GraphQL token is provided, this will be ignored.",
			Sources: cli.EnvVars("BUILDKITE_REPO"),
		},
	),

	Action: func(ctx context.Context, c *cli.Command) error {
		ctx, cfg, l, _, done := setupLoggerAndConfig[ToolSignConfig](ctx, c)
		defer done()

		if err := checkVaultTransitSigningConflict(cfg.SigningVaultTransitKey, cfg.JWKSFile, cfg.AWSKMSKeyID, cfg.GCPKMSKeyID); err != nil {
			return err
		}

		var (
			key signature.Key
			err error
		)

		switch {
		case cfg.SigningVaultTransitKey != "":
			key, err = vaultsigner.New(ctx, cfg.SigningVaultTransitKey)
			if err != nil {
				return fmt.Errorf("couldn't create Vault Transit signer: %w", err)
			}

		case cfg.AWSKMSKeyID != "":
			// load the AWS SDK V2 config
			awscfg, err := awslib.GetConfigV2(ctx)
			if err != nil {
				return err
			}

			// assign a crypto signer which uses the KMS key to sign the pipeline
			key, err = awssigner.NewKMS(kms.NewFromConfig(awscfg), cfg.AWSKMSKeyID)
			if err != nil {
				return fmt.Errorf("couldn't create AWS KMS signer: %w", err)
			}

		case cfg.GCPKMSKeyID != "":
			// assign a crypto signer which uses the GCP KMS key to sign the pipeline
			key, err = gcpsigner.NewKMS(ctx, cfg.GCPKMSKeyID)
			if err != nil {
				return fmt.Errorf("couldn't create GCP KMS signer: %w", err)
			}

		default:
			key, err = jwkutil.LoadKey(cfg.JWKSFile, cfg.JWKSKeyID)
			if err != nil {
				return fmt.Errorf("couldn't read the signing key file: %w", err)
			}

		}

		if err := checkSigningKey(key); err != nil {
			return err
		}

		warnIfSigningKeyWeakened(l, key)

		sign := signWithGraphQL
		if cfg.GraphQLToken == "" {
			sign = signOffline
		}

		err = sign(ctx, c, l, key, &cfg)
		if err != nil {
			return fmt.Errorf("Error signing pipeline: %w", err)
		}

		return nil
	},
}

// mergePipelineSecretsIntoSteps merges pipeline-level secrets into every
// command step, including those nested inside group steps, mirroring the
// recursion signature.SignSteps uses to reach and sign those same steps.
//
// The merge is needed only so the signature covers secrets a step inherits
// from the pipeline. It returns a restore function that puts each step's
// original Secrets back afterwards; callers that serialize or upload the
// pipeline once it's signed should call restore first, so an inherited
// pipeline-level secret isn't persisted as an explicit step-level one (which
// the backend can reject as an env/secrets conflict).
func mergePipelineSecretsIntoSteps(steps pipeline.Steps, pipelineSecrets pipeline.Secrets) (restore func()) {
	type original struct {
		step    *pipeline.CommandStep
		secrets pipeline.Secrets
	}
	var originals []original

	var merge func(steps pipeline.Steps)
	merge = func(steps pipeline.Steps) {
		for _, step := range steps {
			switch step := step.(type) {
			case *pipeline.CommandStep:
				originals = append(originals, original{step: step, secrets: step.Secrets})
				step.Secrets = mergeSecretsStepFirst(step.Secrets, pipelineSecrets)
			case *pipeline.GroupStep:
				merge(step.Steps)
			}
		}
	}
	merge(steps)

	return func() {
		for _, o := range originals {
			o.step.Secrets = o.secrets
		}
	}
}

// mergeSecretsStepFirst merges step-level secrets with pipeline-level
// secrets, deduplicating by EnvironmentVariable so each environment
// variable is backed by exactly one secret: step-level secrets always win,
// and among the pipeline-level secrets the first one declared for a given
// environment variable wins.
//
// This doesn't use pipeline.Secrets.MergeWith, which short-circuits to
// returning one side verbatim, with no deduplication at all, whenever the
// other side is empty (as it usually is here: most steps have no
// step-level secrets). That means duplicate pipeline-level secrets for the
// same environment variable would both get signed, even though the
// backend only honours one of them, so the signature would cover a value
// that's never actually enforced.
func mergeSecretsStepFirst(stepSecrets, pipelineSecrets pipeline.Secrets) pipeline.Secrets {
	seen := make(map[string]bool, len(stepSecrets)+len(pipelineSecrets))
	merged := make(pipeline.Secrets, 0, len(stepSecrets)+len(pipelineSecrets))

	for _, secrets := range [2]pipeline.Secrets{stepSecrets, pipelineSecrets} {
		for _, secret := range secrets {
			if secret.EnvironmentVariable == "" || seen[secret.EnvironmentVariable] {
				continue
			}
			seen[secret.EnvironmentVariable] = true
			merged = append(merged, secret)
		}
	}

	if len(merged) == 0 {
		return nil
	}
	return merged
}

func validateNoInterpolations(pipelineString string) error {
	expansions, err := interpolate.Identifiers(pipelineString)
	if err != nil {
		return fmt.Errorf("discovering interpolation expansions: %w", err)
	}

	if len(expansions) > 0 {
		for i, e := range expansions {
			// in interpolate, the identifiers of expansions don't have the $ prefix, and escaped expansions only have one
			expansions[i] = "$" + e
		}

		return fmt.Errorf("pipeline contains environment interpolations, which are only supported when dynamically "+
			"uploading a pipeline, and not when statically signing pipelines using this tool. "+
			"Please remove the following interpolation directives: %s", strings.Join(expansions, ", "))
	}

	return nil
}

func signOffline(ctx context.Context, c *cli.Command, l logger.Logger, key signature.Key, cfg *ToolSignConfig) error {
	if cfg.Repository == "" {
		return ErrUseGraphQL
	}

	// Find the pipeline either from STDIN or the first argument
	var (
		input    io.Reader
		filename string
	)

	switch {
	case cfg.PipelineFile != "":
		l.Infof("Reading pipeline config from %q", cfg.PipelineFile)

		file, err := os.Open(cfg.PipelineFile)
		if err != nil {
			return fmt.Errorf("failed to read file: %w", err)
		}
		defer func() { _ = file.Close() }()

		input = file
		filename = cfg.PipelineFile

	case stdin.IsReadable():
		l.Infof("Reading pipeline config from STDIN")

		input = os.Stdin
		filename = "(stdin)"

	default:
		return ErrNoPipeline
	}

	pipelineBytes, err := io.ReadAll(input)
	if err != nil {
		return fmt.Errorf("couldn't read pipeline: %w", err)
	}

	err = validateNoInterpolations(string(pipelineBytes))
	if err != nil {
		return err
	}

	parsedPipeline, err := pipeline.Parse(bytes.NewReader(pipelineBytes))
	if err != nil {
		w := warning.As(err)
		if w == nil {
			return fmt.Errorf("pipeline parsing of %q failed: %w", filename, err)
		}
		l.Warnf("There were some issues with the pipeline input - signing will be attempted but might not succeed:\n%v", w)
	}

	if cfg.Debug {
		var buf strings.Builder
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(yamlIndent)
		if err := enc.Encode(parsedPipeline); err != nil {
			return fmt.Errorf("couldn't encode pipeline: %w", err)
		}
		l.Debugf("Pipeline parsed successfully:\n%s", buf.String())
	}

	// Merge pipeline-level secrets with step-level secrets before signing
	restoreSecrets := mergePipelineSecretsIntoSteps(parsedPipeline.Steps, parsedPipeline.Secrets)

	err = signature.SignSteps(
		ctx,
		parsedPipeline.Steps,
		key,
		cfg.Repository,
		signature.WithEnv(parsedPipeline.Env.ToMap()),
		signature.WithLogger(logger.DeprecatedLogger{Logger: l}),
		signature.WithDebugSigning(cfg.DebugSigning),
		signature.WithArtifactPathsSigning(true),
	)
	if err != nil {
		return fmt.Errorf("couldn't sign pipeline: %w", err)
	}

	restoreSecrets()

	enc := yaml.NewEncoder(c.Root().Writer)
	enc.SetIndent(yamlIndent)
	return enc.Encode(parsedPipeline)
}

func signWithGraphQL(ctx context.Context, c *cli.Command, l logger.Logger, key signature.Key, cfg *ToolSignConfig) error {
	orgPipelineSlug := fmt.Sprintf("%s/%s", cfg.OrganizationSlug, cfg.PipelineSlug)
	debugL := l.WithFields(logger.StringField("orgPipelineSlug", orgPipelineSlug))

	l.Infof("Retrieving pipeline from the GraphQL API")

	client := bkgql.NewClient(cfg.GraphQLEndpoint, cfg.GraphQLToken)

	resp, err := bkgql.GetPipeline(ctx, client, orgPipelineSlug)
	if err != nil {
		return fmt.Errorf("couldn't retrieve pipeline: %w", err)
	}

	if resp.Pipeline.Id == "" {
		return fmt.Errorf(
			"%w: organization-slug: %s, pipeline-slug: %s",
			ErrNotFound,
			cfg.OrganizationSlug,
			cfg.PipelineSlug,
		)
	}

	debugL.Debugf("Pipeline retrieved successfully: %#v", resp)

	pipelineString := resp.Pipeline.Steps.Yaml
	err = validateNoInterpolations(pipelineString)
	if err != nil {
		return err
	}

	parsedPipeline, err := pipeline.Parse(strings.NewReader(pipelineString))
	if err != nil {
		w := warning.As(err)
		if w == nil {
			return fmt.Errorf("pipeline parsing failed: %w", err)
		}
		l.Warnf("There were some issues with the pipeline input - signing will be attempted but might not succeed:\n%v", w)
	}

	if cfg.Debug {
		var buf strings.Builder
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(yamlIndent)
		if err := enc.Encode(parsedPipeline); err != nil {
			return fmt.Errorf("couldn't encode pipeline: %w", err)
		}
		debugL.Debugf("Pipeline parsed successfully:\n%s", buf.String())
	}

	// Merge pipeline-level secrets with step-level secrets before signing
	restoreSecrets := mergePipelineSecretsIntoSteps(parsedPipeline.Steps, parsedPipeline.Secrets)

	err = signature.SignSteps(
		ctx,
		parsedPipeline.Steps,
		key,
		resp.Pipeline.Repository.Url,
		signature.WithEnv(parsedPipeline.Env.ToMap()),
		signature.WithLogger(logger.DeprecatedLogger{Logger: debugL}),
		signature.WithDebugSigning(cfg.DebugSigning),
		signature.WithArtifactPathsSigning(true),
	)
	if err != nil {
		return fmt.Errorf("couldn't sign pipeline: %w", err)
	}

	// The signature now covers any inherited pipeline-level secrets; restore
	// each step's original secrets before this gets serialized and sent back
	// to GraphQL, so they aren't persisted as explicit step-level secrets.
	restoreSecrets()

	if !cfg.Update {
		enc := yaml.NewEncoder(c.Root().Writer)
		enc.SetIndent(yamlIndent)
		return enc.Encode(parsedPipeline)
	}

	signedPipelineYamlBuilder := &strings.Builder{}
	enc := yaml.NewEncoder(signedPipelineYamlBuilder)
	enc.SetIndent(yamlIndent)
	if err := enc.Encode(parsedPipeline); err != nil {
		return fmt.Errorf("couldn't encode signed pipeline: %w", err)
	}

	signedPipelineYaml := strings.TrimSpace(signedPipelineYamlBuilder.String())
	l.Infof("Replacing pipeline with signed version:\n%s", signedPipelineYaml)

	updatePipeline, err := promptConfirm(
		c, cfg, "\n\x1b[1mAre you sure you want to update the pipeline? This may break your builds!\x1b[0m",
	)
	if err != nil {
		return fmt.Errorf("couldn't read user input: %w", err)
	}

	if !updatePipeline {
		l.Infof("Aborting without updating pipeline")
		return nil
	}

	_, err = bkgql.UpdatePipeline(ctx, client, resp.Pipeline.Id, signedPipelineYaml)
	if err != nil {
		return err
	}

	l.Infof("Pipeline updated successfully")

	return nil
}

func promptConfirm(c *cli.Command, cfg *ToolSignConfig, message string) (bool, error) {
	if cfg.NoConfirm {
		return true, nil
	}

	if _, err := fmt.Fprintf(c.Root().Writer, "%s [y/N]: ", message); err != nil {
		return false, err
	}

	var input string
	if _, err := fmt.Fscanln(os.Stdin, &input); err != nil {
		return false, err
	}
	input = strings.ToLower(input)

	switch input {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}
