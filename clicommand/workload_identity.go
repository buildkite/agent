package clicommand

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/internal/workloadid"
)

// workloadIdentityTokenPrefix tells the Agent API that the registration token
// is an external OIDC token to verify against an agent trust policy.
const workloadIdentityTokenPrefix = "bkawi_"

const (
	tokenSetting                  = "--token (BUILDKITE_AGENT_TOKEN, config token)"
	workloadIdentitySourceSetting = "--workload-identity-source (BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE, config workload-identity-source)"
	trustPolicySetting            = "--trust-policy (BUILDKITE_AGENT_TRUST_POLICY, config trust-policy)"
)

// workloadIdentitySource checks that exactly one registration credential is
// configured, and returns the workload identity source to register with, or
// nil when registering with --token. It checks the settings before opening
// any file.
func workloadIdentitySource(ctx context.Context, token, workloadIdentity, trustPolicy string) (workloadid.Source, error) {
	switch {
	case token != "" && workloadIdentity != "":
		return nil, fmt.Errorf("%s and %s can't be used together; remove one", tokenSetting, workloadIdentitySourceSetting)
	case token == "" && workloadIdentity == "":
		return nil, fmt.Errorf("missing registration credential: set %s or %s", tokenSetting, workloadIdentitySourceSetting)
	case token != "":
		if trustPolicy != "" {
			return nil, fmt.Errorf("%s only applies to --workload-identity-source aws-sts or gcp-metadata, not %s", trustPolicySetting, tokenSetting)
		}

		return nil, nil
	}

	var cfg workloadid.Config
	if path, ok := strings.CutPrefix(workloadIdentity, "file://"); ok {
		if path == "" {
			return nil, errors.New("invalid --workload-identity-source \"file://\": give the token file's path, such as file:///var/run/secrets/buildkite/token")
		}

		if trustPolicy != "" {
			return nil, fmt.Errorf("%s can't be used with --workload-identity-source file://: the token's issuer sets its audience", trustPolicySetting)
		}

		cfg = workloadid.Config{Kind: workloadid.File, Path: path}
	} else {
		switch workloadIdentity {
		case "aws-sts":
			cfg.Kind = workloadid.AWSSTS
		case "gcp-metadata":
			cfg.Kind = workloadid.GCPMetadata
		default:
			return nil, fmt.Errorf("invalid --workload-identity-source %q: use file://PATH, aws-sts or gcp-metadata", workloadIdentity)
		}

		if trustPolicy == "" {
			return nil, fmt.Errorf("--workload-identity-source %s needs %s, the URN from the agent trust policy's page", workloadIdentity, trustPolicySetting)
		}

		cfg.Audience = trustPolicy
	}

	source, err := workloadid.New(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("--workload-identity-source %s: %w", workloadIdentity, err)
	}

	return source, nil
}

// workloadIdentityRegisterClient registers with a workload identity token.
// It gets a token on every attempt, so retries and spawned agents pick up a
// token that the issuer has rotated.
type workloadIdentityRegisterClient struct {
	*api.Client
	source workloadid.Source
}

func (c workloadIdentityRegisterClient) Register(ctx context.Context, req *api.AgentRegisterRequest) (*api.AgentRegisterResponse, *api.Response, error) {
	token, err := c.source.Token(ctx)
	if err != nil {
		return nil, nil, err
	}

	conf := c.Config()
	conf.Token = workloadIdentityTokenPrefix + token
	return c.New(conf).Register(ctx, req)
}
