package artifact

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func findArtifact(artifacts []*api.Artifact, search string) *api.Artifact {
	for _, a := range artifacts {
		if filepath.Base(a.Path) == search {
			return a
		}
	}

	return nil
}

func BenchmarkCollect(b *testing.B) {
	for _, tc := range []struct {
		count, size int
	}{
		{1, 1024},
		{1000, 1024},
		{10000, 1024},
		{8, 1 << 20},
	} {
		b.Run(fmt.Sprintf("%dx%dB", tc.count, tc.size), func(b *testing.B) {
			dir := b.TempDir()
			data := make([]byte, tc.size)
			for i := range tc.count {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.txt", i)), data, 0o644); err != nil {
					b.Fatal(err)
				}
			}
			uploader := NewUploader(logger.Discard, nil, UploaderConfig{Paths: filepath.Join(dir, "*.txt")})
			b.ReportAllocs()
			for b.Loop() {
				artifacts, err := uploader.collect(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				if len(artifacts) != tc.count {
					b.Fatalf("collected %d artifacts, want %d", len(artifacts), tc.count)
				}
			}
		})
	}
}

func TestWorkerChecksums(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := make(chan string, 3)
	payloads := []string{strings.Repeat("x", 32*1024+1), "short", ""}
	for i, data := range payloads {
		path := filepath.Join(dir, fmt.Sprintf("%d.txt", i))
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		files <- path
	}
	close(files)
	c := &artifactCollector{Uploader: NewUploader(logger.Discard, nil, UploaderConfig{}), seenPaths: make(map[string]bool)}
	if err := c.worker(t.Context(), files); err != nil {
		t.Fatal(err)
	}
	if len(c.artifacts) != len(payloads) {
		t.Fatalf("got %d artifacts, want %d", len(c.artifacts), len(payloads))
	}
	for i, a := range c.artifacts {
		data := []byte(payloads[i])
		if a.FileSize != int64(len(data)) || a.Sha1Sum != fmt.Sprintf("%x", sha1.Sum(data)) || a.Sha256Sum != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Errorf("incorrect size or checksum for %s", a.Path)
		}
	}
}

func TestCollect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	root, _ := os.Getwd()

	volumeName := filepath.VolumeName(root)
	rootWithoutVolume := strings.TrimPrefix(root, volumeName)

	testCases := []struct {
		Name         string
		Path         []string
		AbsolutePath string
		FileSize     int64
		Sha1Sum      string
		Sha256Sum    string
		ContentType  string
	}{
		{
			Name:         "Mr Freeze.jpg",
			Path:         []string{"fixtures", "Mr Freeze.jpg"},
			AbsolutePath: filepath.Join(root, "fixtures", "Mr Freeze.jpg"),
			FileSize:     362371,
			Sha1Sum:      "f5bc7bc9f5f9c3e543dde0eb44876c6f9acbfb6b",
			Sha256Sum:    "0c657a363d92093e68224e0716ed8b8b5d4bbc3dfe9b026e32b241fc9b369d47",
			ContentType:  "image/jpeg",
		},
		{
			Name:         "Commando.jpg",
			Path:         []string{"fixtures", "folder", "Commando.jpg"},
			AbsolutePath: filepath.Join(root, "fixtures", "folder", "Commando.jpg"),
			FileSize:     113000,
			Sha1Sum:      "811d7cb0317582e22ebfeb929d601cdabea4b3c0",
			Sha256Sum:    "fcfbe62fd7b6638165a61e8de901ac9df93fc1389906f2772bdefed5de115426",
			ContentType:  "image/jpeg",
		},
		{
			Name:         "The Terminator.jpg",
			Path:         []string{"fixtures", "this is a folder with a space", "The Terminator.jpg"},
			AbsolutePath: filepath.Join(root, "fixtures", "this is a folder with a space", "The Terminator.jpg"),
			FileSize:     47301,
			Sha1Sum:      "ed76566ede9cb6edc975fcadca429665aad8785a",
			Sha256Sum:    "5b4228a4bbef3d9f676e0a2e8cf6ea06759124ef0fbdb27a6c35df8759fcd39d",
			ContentType:  "image/jpeg",
		},
		{
			Name:         "Smile.gif",
			Path:         []string{rootWithoutVolume[1:], "fixtures", "gifs", "Smile.gif"},
			AbsolutePath: filepath.Join(root, "fixtures", "gifs", "Smile.gif"),
			FileSize:     2038453,
			Sha1Sum:      "bd4caf2e01e59777744ac1d52deafa01c2cb9bfd",
			Sha256Sum:    "fc5e8608c7772e4ae834fbc47eec3d902099eb3599f5191e40d9e3d9b3764b0e",
			ContentType:  "image/gif",
		},
	}

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: fmt.Sprintf("%s;%s",
			filepath.Join("fixtures", "**/*.jpg"),
			filepath.Join(root, "fixtures", "**/*.gif"),
		),
		Delimiter: ";",
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}
	if got, want := len(artifacts), 5; got != want {
		t.Errorf("len(artifacts) = %d, want %d", got, want)
	}

	// These test cases uses filepath.ToSlash(), which always emits forward-slashes.
	// this is the behaviour with normalised-upload-paths.
	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			got := findArtifact(artifacts, tc.Name)
			if got == nil {
				t.Fatalf("findArtifact(%q) == nil", tc.Name)
			}

			// Note that the rootWithoutVolume component of some tc.Path values
			// may already have backslashes in them on Windows:
			// []string{"path\to\codebase", "fixtures", "hello"}
			// So forward-slash joining them with path.Join(tc.Path...} isn't enough.
			forwardSlashed := filepath.ToSlash(filepath.Join(tc.Path...))

			want := &api.Artifact{
				Path:         forwardSlashed,
				AbsolutePath: tc.AbsolutePath,
				FileSize:     tc.FileSize,
				Sha1Sum:      tc.Sha1Sum,
				Sha256Sum:    tc.Sha256Sum,
				ContentType:  tc.ContentType,
			}

			if diff := cmp.Diff(got, want); diff != "" {
				t.Errorf("findArtifact diff (-got +want):\n%s", diff)
			}
		})
	}
}

func TestCollectThatDoesntMatchAnyFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("log", "*"),
			filepath.Join("tmp", "capybara", "**", "*"),
			filepath.Join("mkmf.log"),
			filepath.Join("log", "mkmf.log"),
		}, ";"),
		Delimiter: ";",
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	if got, want := len(artifacts), 0; got != want {
		t.Errorf("len(artifacts) = %d, want %d", got, want)
	}
}

func TestCollectWithSomeGlobsThatDontMatchAnything(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("dontmatchanything", "*"),
			filepath.Join("dontmatchanything.zip"),
			filepath.Join("fixtures", "**", "*.jpg"),
		}, ";"),
		Delimiter: ";",
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	if len(artifacts) != 4 {
		t.Errorf("len(artifacts) = %d, want 4", len(artifacts))
	}
}

func TestCollectWithSomeGlobsThatDontMatchAnythingFollowingSymlinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("dontmatchanything", "*"),
			filepath.Join("dontmatchanything.zip"),
			filepath.Join("fixtures", "links", "folder-link", "dontmatchanything", "**", "*.jpg"),
			filepath.Join("fixtures", "**", "*.jpg"),
		}, ";"),
		Delimiter:                 ";",
		GlobResolveFollowSymlinks: true,
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	got := []string{}
	for _, a := range artifacts {
		got = append(got, a.Path)
	}
	slices.Sort(got)
	want := []string{
		"fixtures/Mr Freeze.jpg",
		"fixtures/folder/Commando.jpg",
		"fixtures/links/folder-link/terminator2.jpg",
		"fixtures/links/terminator/terminator2.jpg",
		"fixtures/this is a folder with a space/The Terminator.jpg",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("uploader.collect(ctx) collected paths diff (-got +want):\n%s", diff)
	}
}

func TestCollectWithDuplicateMatches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("fixtures", "**", "*.jpg"),
			filepath.Join("fixtures", "folder", "Commando.jpg"), // dupe
		}, ";"),
		Delimiter: ";",
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	got := []string{}
	for _, a := range artifacts {
		got = append(got, a.Path)
	}
	slices.Sort(got)
	want := []string{
		"fixtures/Mr Freeze.jpg",
		"fixtures/folder/Commando.jpg",
		"fixtures/links/terminator/terminator2.jpg",
		"fixtures/this is a folder with a space/The Terminator.jpg",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("uploader.collect(ctx) collected paths diff (-got +want):\n%s", diff)
	}
}

func TestCollectWithDuplicateMatchesFollowingSymlinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("fixtures", "**", "*.jpg"),
			filepath.Join("fixtures", "folder", "Commando.jpg"), // dupe
		}, ";"),
		Delimiter:                 ";",
		GlobResolveFollowSymlinks: true,
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	got := []string{}
	for _, a := range artifacts {
		got = append(got, a.Path)
	}
	slices.Sort(got)
	want := []string{
		"fixtures/Mr Freeze.jpg",
		"fixtures/folder/Commando.jpg",
		"fixtures/links/folder-link/terminator2.jpg",
		"fixtures/links/terminator/terminator2.jpg",
		"fixtures/this is a folder with a space/The Terminator.jpg",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("uploader.collect(ctx) collected paths diff (-got +want):\n%s", diff)
	}
}

func TestCollectMatchesUploadSymlinks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("fixtures", "**", "*.jpg"),
		}, ";"),
		Delimiter:          ";",
		UploadSkipSymlinks: true,
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	got := []string{}
	for _, a := range artifacts {
		got = append(got, a.Path)
	}
	slices.Sort(got)
	want := []string{
		"fixtures/Mr Freeze.jpg",
		"fixtures/folder/Commando.jpg",
		"fixtures/this is a folder with a space/The Terminator.jpg",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("uploader.collect(ctx) collected paths diff (-got +want):\n%s", diff)
	}
}

func TestCollect_Literal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		Paths: strings.Join([]string{
			filepath.Join("fixtures", "links", "folder-link", "terminator2.jpg"),
			filepath.Join("fixtures", "gifs", "Smile.gif"),
		}, ";"),
		Delimiter: ";",
		Literal:   true,
	})

	artifacts, err := uploader.collect(ctx)
	if err != nil {
		t.Fatalf("uploader.Collect() error = %v", err)
	}

	got := []string{}
	for _, a := range artifacts {
		got = append(got, a.Path)
	}
	want := []string{
		"fixtures/links/folder-link/terminator2.jpg",
		"fixtures/gifs/Smile.gif",
	}
	slices.Sort(got)
	slices.Sort(want)
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("uploader.collect artifact paths diff (-got +want) (-got +want)\n%s", diff)
	}
}

func TestCollect_LiteralPathNotFound(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	uploader := NewUploader(logger.Discard, nil, UploaderConfig{
		// When parsed as a glob, it finds multiple files.
		// When used literally, it finds nothing.
		Paths:   filepath.Join("fixtures", "**", "*.jpg"),
		Literal: true,
	})

	var pathErr *os.PathError
	if _, err := uploader.collect(ctx); !errors.As(err, &pathErr) {
		t.Fatalf("uploader.collect() error = %v, want %T", err, pathErr)
	}
	if pathErr.Op != "open" {
		t.Errorf("uploader.collect() error Op = %q, want open", pathErr.Op)
	}
}

func TestUploadUsesConfiguredConcurrency(t *testing.T) {
	t.Parallel()

	const wantConcurrency int32 = 3

	state := &uploadConcurrencyState{
		want:    wantConcurrency,
		ready:   make(chan struct{}),
		release: make(chan struct{}),
	}
	uploader := NewUploader(logger.Discard, &uploadConcurrencyAPIClient{}, UploaderConfig{
		JobID:             "job-id",
		UploadConcurrency: int(wantConcurrency),
	})
	workCreator := &uploadConcurrencyWorkCreator{state: state}

	artifacts := make([]*api.Artifact, 10)
	for i := range artifacts {
		artifacts[i] = &api.Artifact{
			ID:   fmt.Sprintf("artifact-%d", i),
			Path: fmt.Sprintf("artifact-%d.txt", i),
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	errCh := make(chan struct {
		stats artifactUploadBatchStats
		err   error
	}, 1)
	go func() {
		stats, err := uploader.upload(ctx, artifacts, workCreator)
		errCh <- struct {
			stats artifactUploadBatchStats
			err   error
		}{stats, err}
	}()

	select {
	case <-state.ready:
	case <-time.After(2 * time.Second):
		cancel()
		result := <-errCh
		t.Fatalf("upload did not start %d concurrent workers before timeout: %v", wantConcurrency, result.err)
	}

	close(state.release)

	result := <-errCh
	if result.err != nil {
		t.Fatalf("uploader.upload() error = %v", result.err)
	}

	if got := state.max.Load(); got != wantConcurrency {
		t.Fatalf("max concurrent uploads = %d, want %d", got, wantConcurrency)
	}
	if got, want := result.stats.workUnits, len(artifacts); got != want {
		t.Fatalf("upload stats workUnits = %d, want %d", got, want)
	}
	if got := result.stats.workerCount; got != int(wantConcurrency) {
		t.Fatalf("upload stats workerCount = %d, want %d", got, wantConcurrency)
	}
	if got := result.stats.stateUpdateCount; got != 1 {
		t.Fatalf("upload stats stateUpdateCount = %d, want 1", got)
	}
}

func TestDefaultUploadConcurrencyMatchesExistingWorkerCount(t *testing.T) {
	t.Parallel()

	if got, want := DefaultUploadConcurrency(), runtime.GOMAXPROCS(0); got != want {
		t.Fatalf("DefaultUploadConcurrency() = %d, want %d", got, want)
	}
}

func TestArtifactUploadTimingsSummary(t *testing.T) {
	t.Parallel()

	timings := &artifactUploadTimings{
		collectDuration: 1456 * time.Millisecond,
		createDuration:  82 * time.Millisecond,
		uploadDuration:  334 * time.Millisecond,
		stateDuration:   11 * time.Millisecond,

		artifactCount:    1296,
		artifactBytes:    1296 * 4096,
		batches:          44,
		workUnits:        1296,
		maxWorkerCount:   30,
		stateUpdateCount: 44,
	}

	l := logger.NewBuffer()
	timings.logSummary(l)

	got := strings.Join(l.Messages, "\n")
	for _, want := range []string{
		"Artifact upload timings:",
		"collect=1.456s",
		"create=82ms",
		"upload=334ms",
		"state_update=11ms",
		"artifacts=1296",
		"bytes=5.1 MiB",
		"batches=44",
		"work_units=1296",
		"max_workers=30",
		"state_updates=44",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("timings summary = %q, want substring %q", got, want)
		}
	}
}

func TestArtifactUploadTimingsSpanAttributes(t *testing.T) {
	t.Parallel()

	timings := &artifactUploadTimings{
		collectDuration: 1456 * time.Millisecond,
		createDuration:  82 * time.Millisecond,
		uploadDuration:  334 * time.Millisecond,
		stateDuration:   11 * time.Millisecond,

		artifactCount:    1296,
		artifactBytes:    1296 * 4096,
		batches:          44,
		workUnits:        1296,
		maxWorkerCount:   30,
		stateUpdateCount: 44,
	}

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) }) //nolint:usetesting // t.Context() is cancelled before Cleanup funcs

	ctx, span := provider.Tracer("test").Start(t.Context(), "artifact-upload")
	timings.setSpanAttributes(ctx)
	span.End()

	spans := recorder.Ended()
	if got, want := len(spans), 1; got != want {
		t.Fatalf("ended spans = %d, want %d", got, want)
	}

	got := make(map[string]any)
	for _, attr := range spans[0].Attributes() {
		got[string(attr.Key)] = attr.Value.AsInterface()
	}

	want := map[string]any{
		"artifact.count":              int64(1296),
		"artifact.bytes":              int64(1296 * 4096),
		"artifact.batch_count":        int64(44),
		"artifact.work_unit_count":    int64(1296),
		"artifact.max_workers":        int64(30),
		"artifact.state_update_count": int64(44),
		"artifact.collect_ms":         int64(1456),
		"artifact.create_ms":          int64(82),
		"artifact.upload_ms":          int64(334),
		"artifact.state_update_ms":    int64(11),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("span attributes diff (-want +got):\n%s", diff)
	}
}

type uploadConcurrencyState struct {
	want int32

	active atomic.Int32
	max    atomic.Int32

	readyOnce sync.Once
	ready     chan struct{}
	release   chan struct{}
}

type uploadConcurrencyWorkCreator struct {
	state *uploadConcurrencyState
}

func (u *uploadConcurrencyWorkCreator) URL(*api.Artifact) string {
	return ""
}

func (u *uploadConcurrencyWorkCreator) CreateWork(artifact *api.Artifact) ([]workUnit, error) {
	return []workUnit{&uploadConcurrencyWork{
		artifact: artifact,
		state:    u.state,
	}}, nil
}

type uploadConcurrencyWork struct {
	artifact *api.Artifact
	state    *uploadConcurrencyState
}

func (u *uploadConcurrencyWork) Artifact() *api.Artifact {
	return u.artifact
}

func (u *uploadConcurrencyWork) Description() string {
	return u.artifact.Path
}

func (u *uploadConcurrencyWork) DoWork(ctx context.Context) (*api.ArtifactPartETag, error) {
	active := u.state.active.Add(1)
	for {
		maxActive := u.state.max.Load()
		if active <= maxActive || u.state.max.CompareAndSwap(maxActive, active) {
			break
		}
	}
	if active == u.state.want {
		u.state.readyOnce.Do(func() { close(u.state.ready) })
	}
	defer u.state.active.Add(-1)

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-u.state.release:
		return nil, nil
	}
}

type uploadConcurrencyAPIClient struct{}

func (*uploadConcurrencyAPIClient) CreateArtifacts(context.Context, string, *api.ArtifactBatch) (*api.ArtifactBatchCreateResponse, *api.Response, error) {
	return nil, nil, errors.New("unexpected CreateArtifacts call")
}

func (*uploadConcurrencyAPIClient) SearchArtifacts(context.Context, string, *api.ArtifactSearchOptions) ([]*api.Artifact, *api.Response, error) {
	return nil, nil, errors.New("unexpected SearchArtifacts call")
}

func (*uploadConcurrencyAPIClient) UpdateArtifacts(context.Context, string, []api.ArtifactState) (*api.Response, error) {
	return nil, nil
}

func TestUploadReportsProgress(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(storage.Close)

	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	var got [][2]int
	uploader := NewUploader(logger.Discard, &progressAPIClient{storageURL: storage.URL}, UploaderConfig{
		JobID:             "job-id",
		Paths:             "*.txt",
		UploadConcurrency: 1,
		OnProgress:        func(uploaded, total int) { got = append(got, [2]int{uploaded, total}) },
	})
	if err := uploader.Upload(t.Context()); err != nil {
		t.Fatalf("uploader.Upload() error = %v", err)
	}

	want := [][2]int{{0, 3}, {1, 3}, {2, 3}, {3, 3}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("OnProgress calls diff (-want +got):\n%s", diff)
	}
}

// progressAPIClient creates artifacts that upload to a form at storageURL.
type progressAPIClient struct{ storageURL string }

func (c *progressAPIClient) CreateArtifacts(_ context.Context, _ string, batch *api.ArtifactBatch) (*api.ArtifactBatchCreateResponse, *api.Response, error) {
	resp := &api.ArtifactBatchCreateResponse{
		InstructionsTemplate: &api.ArtifactUploadInstructions{
			Action: api.ArtifactUploadAction{URL: c.storageURL, Method: "POST", FileInput: "file"},
		},
	}
	for i := range batch.Artifacts {
		resp.ArtifactIDs = append(resp.ArtifactIDs, fmt.Sprintf("artifact-%d", i))
	}
	return resp, nil, nil
}

func (*progressAPIClient) SearchArtifacts(context.Context, string, *api.ArtifactSearchOptions) ([]*api.Artifact, *api.Response, error) {
	return nil, nil, errors.New("unexpected SearchArtifacts call")
}

func (*progressAPIClient) UpdateArtifacts(context.Context, string, []api.ArtifactState) (*api.Response, error) {
	return nil, nil
}

func TestUploadCancelledWaitsForProgress(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(storage.Close)

	dir := t.TempDir()
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	// Cancel once the first artifact has uploaded, while the others are still
	// being sent to the single worker.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var returned, statesUpdated atomic.Bool
	client := &slowUpdateAPIClient{progressAPIClient: progressAPIClient{storageURL: storage.URL}, updated: &statesUpdated}
	uploader := NewUploader(logger.Discard, client, UploaderConfig{
		JobID:             "job-id",
		Paths:             "*.txt",
		UploadConcurrency: 1,
		OnProgress: func(uploaded, total int) {
			if returned.Load() {
				t.Errorf("OnProgress(%d, %d) called after Upload returned", uploaded, total)
			}
			if uploaded == 1 {
				cancel()
			}
		},
	})
	err := uploader.Upload(ctx)
	returned.Store(true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("uploader.Upload() error = %v, want %v", err, context.Canceled)
	}

	// The state updater sends the first artifact's state as it stops, so it
	// should have finished before Upload returned.
	if !statesUpdated.Load() {
		t.Error("Upload returned before its state updater finished")
	}
}

// slowUpdateAPIClient is a progressAPIClient whose UpdateArtifacts takes a
// while, then sets updated.
type slowUpdateAPIClient struct {
	progressAPIClient
	updated *atomic.Bool
}

func (c *slowUpdateAPIClient) UpdateArtifacts(context.Context, string, []api.ArtifactState) (*api.Response, error) {
	time.Sleep(100 * time.Millisecond)
	c.updated.Store(true)
	return nil, nil
}
