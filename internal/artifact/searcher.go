package artifact

import (
	"context"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/roko"
)

type Searcher struct {
	// The logger instance to use
	logger logger.Logger

	// The APIClient that will be used when uploading jobs
	apiClient APIClient

	// The ID of the Build that these artifacts belong to
	buildID string
}

func NewSearcher(l logger.Logger, ac APIClient, buildID string) *Searcher {
	return &Searcher{
		logger:    l,
		apiClient: ac,
		buildID:   buildID,
	}
}

func (a *Searcher) Search(ctx context.Context, query, scope string, includeRetriedJobs, includeDuplicates bool) ([]*api.Artifact, error) {
	if scope == "" {
		a.logger.Infof("Searching for artifacts: \"%s\"", query)
	} else {
		a.logger.Infof("Searching for artifacts: \"%s\" within step: \"%s\"", query, scope)
	}

	// Retry on transport errors, a failed search will return 0 artifacts
	r := roko.NewRetrier(
		roko.WithMaxAttempts(10),
		roko.WithStrategy(roko.Constant(5*time.Second)),
	)
	artifacts, _, err := api.Retry(ctx, r, a.logger.Warnf, func(ctx context.Context) ([]*api.Artifact, *api.Response, error) {
		return a.apiClient.SearchArtifacts(ctx, a.buildID, &api.ArtifactSearchOptions{
			Query:              query,
			Scope:              scope,
			State:              "finished",
			IncludeRetriedJobs: includeRetriedJobs,
			IncludeDuplicates:  includeDuplicates,
		})
	})
	return artifacts, err
}
