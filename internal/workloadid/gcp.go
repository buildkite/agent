package workloadid

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"cloud.google.com/go/compute/metadata"
)

type gcpMetadataSource struct {
	client   *metadata.Client
	audience string
}

// newGCPMetadata returns a Source that gets ID tokens for audience from the
// GCP metadata server, for the service account attached to the instance or
// workload. It requests the full format, which adds the service account's
// email and, on Compute Engine, project and instance claims that trust
// policies can match. It doesn't cache: the metadata server already does.
func newGCPMetadata(audience string) Source {
	return gcpMetadataSource{client: metadata.NewClient(nil), audience: audience}
}

func (s gcpMetadataSource) Token(ctx context.Context) (string, error) {
	query := url.Values{"audience": {s.audience}, "format": {"full"}}
	token, err := s.client.GetWithContext(ctx, "instance/service-accounts/default/identity?"+query.Encode())
	if err != nil {
		var notDefined metadata.NotDefinedError
		if errors.As(err, &notDefined) {
			return "", fmt.Errorf("couldn't get a GCP identity token: no service account is attached: %w", err)
		}

		return "", fmt.Errorf("couldn't get a GCP identity token from the metadata server: %w", err)
	}

	if token == "" {
		return "", errors.New("the GCP metadata server returned an empty identity token")
	}

	return token, nil
}
