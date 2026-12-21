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

// workloadIdentitySource checks that exactly one registration credential is
// configured, and returns the workload identity source to register with, or
// nil when registering with --token. It checks the settings before opening
// any file.
func workloadIdentitySource(ctx context.Context, token, workloadIdentity, trustPolicy string) (workloadid.Source, error) {
	switch {
	case token != "" && workloadIdentity != "":
		return nil, errors.New("can't use both an agent token and a workload identity source")
	case token == "" && workloadIdentity == "":
		return nil, errors.New("missing an agent token or workload identity source")
	case token != "":
		if trustPolicy != "" {
			return nil, errors.New("a trust policy only applies to the aws-sts and gcp-metadata workload identity sources, not an agent token")
		}

		return nil, nil
	}

	var cfg workloadid.Config
	if path, ok := strings.CutPrefix(workloadIdentity, "file://"); ok {
		if path == "" {
			return nil, errors.New("invalid workload identity source: file:// needs the token file's path")
		}

		if trustPolicy != "" {
			return nil, errors.New("a trust policy can't be used with a workload identity token file, because the token's issuer sets its audience")
		}

		cfg = workloadid.Config{Kind: workloadid.File, Path: path}
	} else {
		switch workloadIdentity {
		case "aws-sts":
			cfg.Kind = workloadid.AWSSTS
		case "gcp-metadata":
			cfg.Kind = workloadid.GCPMetadata
		default:
			return nil, fmt.Errorf("invalid workload identity source %q: use file://PATH, aws-sts or gcp-metadata", workloadIdentity)
		}

		if trustPolicy == "" {
			return nil, fmt.Errorf("the %s workload identity source needs a trust policy", workloadIdentity)
		}

		cfg.Audience = trustPolicy
	}

	source, err := workloadid.New(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid %s workload identity source: %w", workloadIdentity, err)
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
