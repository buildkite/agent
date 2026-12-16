package artifact

import (
	"context"
	"iter"
	"slices"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/roko"
)

type BatchCreatorConfig struct {
	// The ID of the Job that these artifacts belong to
	JobID string

	// All the artifacts that need to be created
	Artifacts []*api.Artifact

	// Where the artifacts are being uploaded to on the command line
	UploadDestination string

	// CreateArtifactsTimeout, sets a context.WithTimeout around the CreateArtifacts API.
	// If it's zero, there's no context timeout and the default HTTP timeout will prevail.
	CreateArtifactsTimeout time.Duration

	// Whether to allow multipart uploads to the BK-hosted bucket.
	AllowMultipart bool

	// OnBatchCreated observes successful CreateArtifacts calls.
	OnBatchCreated func(artifactCount int, duration time.Duration)
}

type BatchCreator struct {
	// The creation config
	conf BatchCreatorConfig

	// The logger instance to use
	logger logger.Logger

	// The APIClient that will be used when uploading jobs
	apiClient APIClient
}

func NewArtifactBatchCreator(l logger.Logger, ac APIClient, c BatchCreatorConfig) *BatchCreator {
	return &BatchCreator{
		logger:    l,
		conf:      c,
		apiClient: ac,
	}
}

// Batches yields successive chunks of artifacts after batch-creating them on
// Buildkite (which assigns IDs and upload instructions). Each chunk is created
// immediately before it is yielded, keeping presigned upload URLs fresh.
func (a *BatchCreator) Batches(ctx context.Context) iter.Seq2[[]*api.Artifact, error] {
	return func(yield func([]*api.Artifact, error) bool) {
		const chunkSize = 30
		total := len(a.conf.Artifacts)
		offset := 0

		for theseArtifacts := range slices.Chunk(a.conf.Artifacts, chunkSize) {

			// An ID is required so Buildkite can ensure this create
			// operation is idempotent (if we try and upload the same
			// ID twice, it'll just return the previous data and skip
			// the upload)
			batch := &api.ArtifactBatch{
				ID:                 api.NewUUID(),
				Artifacts:          theseArtifacts,
				UploadDestination:  a.conf.UploadDestination,
				MultipartSupported: a.conf.AllowMultipart,
			}

			a.logger.Infof("Creating (%d-%d)/%d artifacts", offset, offset+len(theseArtifacts), total)
			offset += len(theseArtifacts)

			timeout := a.conf.CreateArtifactsTimeout

			// Retry the batch upload a couple of times
			r := roko.NewRetrier(
				roko.WithMaxAttempts(10),
				roko.WithStrategy(roko.ExponentialSubsecond(500*time.Millisecond)),
			)
			started := time.Now()
			attempt := 0
			creation, resp, err := api.Retry(ctx, r, a.logger.Warnf, func(ctx context.Context) (*api.ArtifactBatchCreateResponse, *api.Response, error) {
				ctxTimeout := ctx
				if timeout != 0 {
					var cancel func()
					ctxTimeout, cancel = context.WithTimeout(ctx, a.conf.CreateArtifactsTimeout)
					defer cancel()
				}

				creation, resp, err := a.apiClient.CreateArtifacts(ctxTimeout, a.conf.JobID, batch)

				// after four attempts (0, 1, 2, 3)...
				if attempt == 3 {
					// The short timeout has given us fast feedback on the first couple of attempts,
					// but perhaps the server needs more time to complete the request, so fall back to
					// the default HTTP client timeout.
					a.logger.Debugf("CreateArtifacts timeout (%s) removed for subsequent attempts", timeout)
					timeout = 0
				}
				attempt++

				return creation, resp, err
			})
			duration := time.Since(started)
			// The server returns a 403 code if the artifact has exceeded the service quota.
			if err != nil && resp != nil && !api.IsRetryable(resp, err) {
				a.logger.Warnf("Artifact creation failed with status code %d, not retrying", resp.StatusCode)
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if a.conf.OnBatchCreated != nil {
				a.conf.OnBatchCreated(len(theseArtifacts), duration)
			}

			for index, id := range creation.ArtifactIDs {
				theseArtifacts[index].ID = id
				theseArtifacts[index].UploadInstructions = creation.InstructionsTemplate
				if specific := creation.PerArtifactInstructions[id]; specific != nil {
					theseArtifacts[index].UploadInstructions = specific
				}
			}

			if !yield(theseArtifacts, nil) {
				return
			}
		}
	}
}
