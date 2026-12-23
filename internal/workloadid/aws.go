package workloadid

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

const (
	// awsTokenLifetime is how long STS tokens last. Registration only needs a
	// token for a few seconds, and the server allows at most an hour.
	awsTokenLifetime = 300

	// awsMinRemaining is how much life a cached token needs to be reused, so
	// it doesn't expire on the way to Buildkite.
	awsMinRemaining = time.Minute
)

type awsSTSSource struct {
	client   *sts.Client
	audience string
	now      func() time.Time

	// mu is held while fetching, so concurrent callers share one fetch.
	mu      sync.Mutex
	token   string
	expires time.Time
}

// newAWSSTS returns a Source that gets tokens from STS GetWebIdentityToken for
// audience, signed with ES384, using cfg's credentials and region. The AWS
// account must have outbound identity federation enabled. A token is reused
// until it has less than a minute left, and concurrent callers share one
// fetch, so many spawned agents make one STS call.
func newAWSSTS(cfg aws.Config, audience string) *awsSTSSource {
	return &awsSTSSource{
		client:   sts.NewFromConfig(cfg),
		audience: audience,
		now:      time.Now,
	}
}

func (s *awsSTSSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token != "" && s.expires.Sub(s.now()) > awsMinRemaining {
		return s.token, nil
	}

	out, err := s.client.GetWebIdentityToken(ctx, &sts.GetWebIdentityTokenInput{
		Audience:         []string{s.audience},
		SigningAlgorithm: aws.String("ES384"),
		DurationSeconds:  aws.Int32(awsTokenLifetime),
	})
	if err != nil {
		return "", awsTokenError(err)
	}

	if out.WebIdentityToken == nil || *out.WebIdentityToken == "" || out.Expiration == nil {
		return "", errors.New("STS GetWebIdentityToken returned no token")
	}

	s.token, s.expires = *out.WebIdentityToken, *out.Expiration
	return s.token, nil
}

// awsTokenError adds a fix to the errors an operator can act on.
func awsTokenError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "OutboundWebIdentityFederationDisabled":
			return fmt.Errorf("couldn't get an AWS STS identity token: outbound identity federation is disabled for this AWS account; enable it with `aws iam enable-outbound-web-identity-federation`: %w", err)
		case "AccessDenied", "AccessDeniedException":
			return fmt.Errorf("couldn't get an AWS STS identity token: the agent's AWS identity needs permission for sts:GetWebIdentityToken with this audience: %w", err)
		}
	}

	return fmt.Errorf("couldn't get an AWS STS identity token: %w", err)
}
