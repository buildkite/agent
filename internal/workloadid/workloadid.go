// Package workloadid gets OIDC tokens from the environment the agent runs in,
// for registering with an agent trust policy instead of an agent token.
package workloadid

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/buildkite/agent/v4/internal/awslib"
)

// A Source returns an OIDC token: the issuer's compact JWT, unchanged.
// Token is safe for concurrent use.
type Source interface {
	Token(ctx context.Context) (string, error)
}

// A Kind is a way of getting a workload identity token.
type Kind int

const (
	// File reads the token from a file that something else keeps current,
	// such as a Kubernetes projected service account token.
	File Kind = iota + 1

	// AWSSTS gets the token from AWS STS GetWebIdentityToken.
	AWSSTS

	// GCPMetadata gets the token from the GCP metadata server.
	GCPMetadata
)

// Config says which kind of workload identity token to get.
type Config struct {
	Kind Kind

	// Path is the token file, for File.
	Path string

	// Audience is the agent trust policy URN to request a token for, for
	// AWSSTS and GCPMetadata. A file's issuer sets its token's audience.
	Audience string
}

// New returns a Source for cfg. For AWSSTS, it loads AWS credentials and
// region the same way as the rest of the agent: from the environment, shared
// config files, container credentials or the EC2 instance profile.
func New(ctx context.Context, cfg Config) (Source, error) {
	switch cfg.Kind {
	case File:
		if cfg.Path == "" {
			return nil, errors.New("missing token file path")
		}

		return fileSource{path: cfg.Path}, nil

	case AWSSTS:
		if err := validateAudience(cfg.Audience); err != nil {
			return nil, err
		}

		awsCfg, err := awslib.GetConfigV2(ctx)
		if err != nil {
			return nil, fmt.Errorf("couldn't load AWS configuration; outside EC2, set AWS_REGION: %w", err)
		}

		return newAWSSTS(awsCfg, cfg.Audience), nil

	case GCPMetadata:
		if err := validateAudience(cfg.Audience); err != nil {
			return nil, err
		}

		return newGCPMetadata(cfg.Audience), nil

	default:
		return nil, fmt.Errorf("unknown workload identity kind %d", cfg.Kind)
	}
}

var audiencePattern = regexp.MustCompile(`\Aurn:buildkite:agent:organization:[0-9a-f-]{36}:trust-policy:[0-9a-f-]{36}\z`)

// validateAudience reports whether audience is an agent trust policy URN.
// Buildkite rejects tokens for any other audience with a generic error, so
// checking first gives a clearer one.
func validateAudience(audience string) error {
	if !audiencePattern.MatchString(audience) {
		return fmt.Errorf("%q isn't an agent trust policy URN; copy it from the trust policy's page, such as urn:buildkite:agent:organization:<org UUID>:trust-policy:<policy UUID>", audience)
	}

	return nil
}
