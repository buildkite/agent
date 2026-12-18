package agent

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/lestrrat-go/jwx/v4/jwk"
)

func TestVerifyJobPreservesSignedMixedCaseEnvNames(t *testing.T) {
	t.Parallel()

	key, err := jwk.Import[jwk.Key]([]byte("synthetic-signing-key-with-32-bytes-or-more"))
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set("alg", "HS256"); err != nil {
		t.Fatal(err)
	}
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	keySet := jwk.NewSet()
	if err := keySet.AddKey(key); err != nil {
		t.Fatal(err)
	}

	const repo = "https://example.test/repo.git"
	step := pipeline.CommandStep{
		Command: "echo hello",
		Env: map[string]string{
			"StepMixedCase": "step-value",
		},
	}
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, repo,
		signature.WithEnv(map[string]string{"PipelineMixedCase": "pipeline-value"})); err != nil {
		t.Fatal(err)
	}

	original := map[string]string{
		"BUILDKITE_REPO":    repo,
		"BUILDKITE_COMMAND": step.Command,
		"StepMixedCase":     "step-value",
		"PipelineMixedCase": "pipeline-value",
	}
	normalized, err := normalizeJobEnv(original, "windows")
	if err != nil {
		t.Fatal(err)
	}
	runner := &JobRunner{
		agentLogger:  logger.Discard,
		signedJobEnv: original,
		conf: JobRunnerConfig{Job: &api.Job{
			Step: step,
			Env:  normalized,
		}},
	}
	if err := runner.verifyJob(t.Context(), keySet); err != nil {
		t.Fatalf("signed mixed-case env rejected after normalization: %v", err)
	}

	// Demonstrate why signature verification needs the exact signed spelling.
	runner.signedJobEnv = normalized
	if err := runner.verifyJob(t.Context(), keySet); err == nil {
		t.Fatal("normalized env unexpectedly verified the mixed-case signature")
	}
}

func TestVerifyJobComparesWindowsPluginAliasWithSignedStep(t *testing.T) {
	t.Parallel()

	key, err := jwk.Import[jwk.Key]([]byte("synthetic-signing-key-with-32-bytes-or-more"))
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set("alg", "HS256"); err != nil {
		t.Fatal(err)
	}
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	keySet := jwk.NewSet()
	if err := keySet.AddKey(key); err != nil {
		t.Fatal(err)
	}

	const repo = "https://example.test/repo.git"
	plugins := pipeline.Plugins{{Source: "github.com/buildkite-plugins/example#v1"}}
	pluginsJSON, err := json.Marshal(plugins)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name        string
		signed      pipeline.Plugins
		jobPlugins  string
		wantInvalid bool
	}{
		{name: "unsigned plugin", jobPlugins: string(pluginsJSON), wantInvalid: true},
		{name: "signed plugin", signed: plugins, jobPlugins: string(pluginsJSON)},
		{name: "no plugins", jobPlugins: "[]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			step := pipeline.CommandStep{Command: "echo hello", Plugins: tt.signed}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, repo); err != nil {
				t.Fatal(err)
			}

			original := map[string]string{
				"BUILDKITE_REPO":    repo,
				"BUILDKITE_COMMAND": step.Command,
				"buildkite_plugins": tt.jobPlugins,
			}
			normalized, err := normalizeJobEnv(original, "windows")
			if err != nil {
				t.Fatal(err)
			}
			runner := &JobRunner{
				agentLogger:  logger.Discard,
				signedJobEnv: original,
				conf: JobRunnerConfig{Job: &api.Job{
					Step: step,
					Env:  normalized,
				}},
			}
			err = runner.verifyJob(t.Context(), keySet)
			if tt.wantInvalid {
				if !errors.Is(err, ErrInvalidJob) {
					t.Fatalf("verifyJob() error = %v, want ErrInvalidJob", err)
				}
			} else if err != nil {
				t.Fatalf("verifyJob() error = %v, want nil", err)
			}
		})
	}
}

func TestVerifyJobBindsSignedArtifactPathsToUpload(t *testing.T) {
	t.Parallel()

	key, err := jwk.Import[jwk.Key]([]byte("synthetic-signing-key-with-32-bytes-or-more"))
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set("alg", "HS256"); err != nil {
		t.Fatal(err)
	}
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	keySet := jwk.NewSet()
	if err := keySet.AddKey(key); err != nil {
		t.Fatal(err)
	}

	const repo = "https://example.test/repo.git"
	for _, tt := range []struct {
		name, jobPaths         string
		signedPaths, stepPaths []string
		legacy                 bool
		wantError              error
	}{
		{name: "matching literal matrix paths", jobPaths: "reports/{{matrix.os}}.txt", signedPaths: []string{"reports/{{matrix.os}}.txt"}, stepPaths: []string{"reports/{{matrix.os}}.txt"}},
		{name: "changed upload source", jobPaths: "reports/linux.txt", signedPaths: []string{"reports/{{matrix.os}}.txt"}, stepPaths: []string{"reports/{{matrix.os}}.txt"}, wantError: ErrInvalidJob},
		{name: "changed step source", jobPaths: "private.txt", signedPaths: []string{"reports/{{matrix.os}}.txt"}, stepPaths: []string{"private.txt"}, wantError: ErrVerificationFailed},
		{name: "no upload source", jobPaths: ""},
		{name: "upload source added", jobPaths: "private.txt", wantError: ErrInvalidJob},
		{name: "old signature remains valid", jobPaths: "private.txt", stepPaths: []string{"private.txt"}, legacy: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			step := pipeline.CommandStep{
				Command:       "echo hello",
				Matrix:        &pipeline.Matrix{Setup: pipeline.MatrixSetup{"os": {"linux", "windows"}}},
				ArtifactPaths: tt.signedPaths,
			}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, repo, signature.WithArtifactPathsSigning(!tt.legacy)); err != nil {
				t.Fatal(err)
			}
			step.ArtifactPaths = tt.stepPaths
			env := map[string]string{
				"BUILDKITE_REPO":           repo,
				"BUILDKITE_COMMAND":        step.Command,
				"BUILDKITE_ARTIFACT_PATHS": tt.jobPaths,
			}
			runner := &JobRunner{
				agentLogger:  logger.Discard,
				signedJobEnv: env,
				conf: JobRunnerConfig{Job: &api.Job{
					Step:              step,
					Env:               env,
					MatrixPermutation: pipeline.MatrixPermutation{"os": "linux"},
				}},
			}
			err := runner.verifyJob(t.Context(), keySet)
			if tt.wantError != nil {
				if !errors.Is(err, tt.wantError) {
					t.Fatalf("verifyJob() error = %v, want %v", err, tt.wantError)
				}
			} else if err != nil {
				t.Fatalf("verifyJob() error = %v, want nil", err)
			}
		})
	}
}

func TestVerifyJobComparesSignedCheckoutWithJobEnv(t *testing.T) {
	t.Parallel()

	key, err := jwk.Import[jwk.Key]([]byte("synthetic-signing-key-with-32-bytes-or-more"))
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set("alg", "HS256"); err != nil {
		t.Fatal(err)
	}
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	keySet := jwk.NewSet()
	if err := keySet.AddKey(key); err != nil {
		t.Fatal(err)
	}

	const repo = "https://example.test/repo.git"
	for _, tt := range []struct {
		name      string
		checkout  *pipeline.Checkout
		jobEnv    map[string]string
		wantError error
	}{
		{
			name:     "skip matches job env",
			checkout: &pipeline.Checkout{Skip: new(true)},
			jobEnv:   map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true"},
		},
		{
			name:     "skip false matches job env",
			checkout: &pipeline.Checkout{Skip: new(false)},
			jobEnv:   map[string]string{"BUILDKITE_SKIP_CHECKOUT": "false"},
		},
		{
			name:      "skip changed in job env",
			checkout:  &pipeline.Checkout{Skip: new(true)},
			jobEnv:    map[string]string{"BUILDKITE_SKIP_CHECKOUT": "false"},
			wantError: ErrInvalidJob,
		},
		{
			name:      "skip missing from job env",
			checkout:  &pipeline.Checkout{Skip: new(true)},
			wantError: ErrInvalidJob,
		},
		{
			name:      "skip not a bool in job env",
			checkout:  &pipeline.Checkout{Skip: new(true)},
			jobEnv:    map[string]string{"BUILDKITE_SKIP_CHECKOUT": "yes"},
			wantError: ErrInvalidJob,
		},
		{
			name:     "submodules and lfs match job env",
			checkout: &pipeline.Checkout{Submodules: new(false), LFS: new(true)},
			jobEnv: map[string]string{
				"BUILDKITE_GIT_SUBMODULES":  "false",
				"BUILDKITE_GIT_LFS_ENABLED": "true",
			},
		},
		{
			name:      "submodules changed in job env",
			checkout:  &pipeline.Checkout{Submodules: new(false)},
			jobEnv:    map[string]string{"BUILDKITE_GIT_SUBMODULES": "true"},
			wantError: ErrInvalidJob,
		},
		{
			name:      "lfs changed in job env",
			checkout:  &pipeline.Checkout{LFS: new(true)},
			jobEnv:    map[string]string{"BUILDKITE_GIT_LFS_ENABLED": "false"},
			wantError: ErrInvalidJob,
		},
		{
			name:      "depth cannot be compared with the job",
			checkout:  &pipeline.Checkout{Depth: new(10)},
			wantError: ErrInvalidJob,
		},
		{
			name:      "sparse cannot be compared with the job",
			checkout:  &pipeline.Checkout{Skip: new(false), Sparse: &pipeline.Sparse{Paths: []string{"src"}}},
			jobEnv:    map[string]string{"BUILDKITE_SKIP_CHECKOUT": "false"},
			wantError: ErrInvalidJob,
		},
		{
			name:      "flags cannot be compared with the job",
			checkout:  &pipeline.Checkout{Flags: &pipeline.CheckoutFlags{Clone: new("--depth=1")}},
			wantError: ErrInvalidJob,
		},
		{
			name:      "unknown checkout keys cannot be compared with the job",
			checkout:  &pipeline.Checkout{Skip: new(true), RemainingFields: map[string]any{"future": true}},
			jobEnv:    map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true"},
			wantError: ErrInvalidJob,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			step := pipeline.CommandStep{Command: "echo hello", Checkout: tt.checkout}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, repo); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(step.Signature.SignedFields, "checkout") {
				t.Fatalf("SignedFields = %v, want checkout to be signed", step.Signature.SignedFields)
			}

			env := map[string]string{
				"BUILDKITE_REPO":    repo,
				"BUILDKITE_COMMAND": step.Command,
			}
			maps.Copy(env, tt.jobEnv)
			runner := &JobRunner{
				agentLogger:  logger.Discard,
				signedJobEnv: env,
				conf: JobRunnerConfig{Job: &api.Job{
					Step: step,
					Env:  env,
				}},
			}
			err := runner.verifyJob(t.Context(), keySet)
			if tt.wantError != nil {
				if !errors.Is(err, tt.wantError) {
					t.Fatalf("verifyJob() error = %v, want %v", err, tt.wantError)
				}
			} else if err != nil {
				t.Fatalf("verifyJob() error = %v, want nil", err)
			}
		})
	}
}
