package clicommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/buildkite/agent/v4/api"
)

// workloadIdentityTokenPrefix tells the Agent API that the registration token
// is an external OIDC token to verify against an agent trust policy.
const workloadIdentityTokenPrefix = "bkawi_"

// workloadIdentityTokenPath checks that exactly one registration credential is
// configured, and returns the token file path when it's a workload identity.
// It doesn't open either file.
func workloadIdentityTokenPath(token, workloadIdentity string) (string, error) {
	switch {
	case token != "" && workloadIdentity != "":
		return "", errors.New("--token (BUILDKITE_AGENT_TOKEN, config token) and --workload-identity-source (BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE, config workload-identity-source) can't be used together; remove one")
	case token == "" && workloadIdentity == "":
		return "", errors.New("missing registration credential: set --token (BUILDKITE_AGENT_TOKEN, config token) or --workload-identity-source (BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE, config workload-identity-source)")
	case token != "":
		return "", nil
	}

	path, ok := strings.CutPrefix(workloadIdentity, "file://")
	if !ok || path == "" {
		return "", fmt.Errorf("invalid --workload-identity-source %q: only file://PATH is supported", workloadIdentity)
	}

	return path, nil
}

// readWorkloadIdentityToken reads the OIDC token from path. Errors never
// include the file's contents.
func readWorkloadIdentityToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("couldn't read workload identity token: %w", err)
	}
	defer f.Close() //nolint:errcheck // File is only read.

	b, err := io.ReadAll(io.LimitReader(f, maxTokenFileSize+1))
	if err != nil {
		return "", fmt.Errorf("couldn't read workload identity token from %s: %w", path, err)
	}

	if len(b) > maxTokenFileSize {
		return "", fmt.Errorf("workload identity token file %s is larger than %d bytes", path, maxTokenFileSize)
	}

	token := strings.TrimSpace(string(b))
	switch {
	case token == "":
		return "", fmt.Errorf("workload identity token file %s is empty", path)
	case strings.HasPrefix(token, workloadIdentityTokenPrefix):
		return "", fmt.Errorf("workload identity token file %s starts with %q; write the issuer's JWT unchanged", path, workloadIdentityTokenPrefix)
	}

	return token, nil
}

// workloadIdentityRegisterClient registers with a workload identity token.
// It reads the token file on every attempt, so retries and spawned agents
// pick up a token that the issuer has rotated.
type workloadIdentityRegisterClient struct {
	*api.Client
	tokenPath string
}

func (c workloadIdentityRegisterClient) Register(ctx context.Context, req *api.AgentRegisterRequest) (*api.AgentRegisterResponse, *api.Response, error) {
	token, err := readWorkloadIdentityToken(c.tokenPath)
	if err != nil {
		return nil, nil, err
	}

	conf := c.Config()
	conf.Token = workloadIdentityTokenPrefix + token
	return c.New(conf).Register(ctx, req)
}
