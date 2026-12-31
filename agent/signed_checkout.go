package agent

import (
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
)

func hasSignedCheckout(step *pipeline.CommandStep) bool {
	return step.Signature != nil && slices.Contains(step.Signature.SignedFields, "checkout")
}

func (r *JobRunner) environmentGOOS() string {
	if r.jobEnvGOOS != "" {
		return r.jobEnvGOOS
	}
	return runtime.GOOS
}

// signedCheckoutEnvironment mirrors the backend's environment precedence. Only
// authenticated sources may provide a base for derived values, particularly
// depth flags: accepting any unsigned prefix would allow extra git options.
// Settings absent from authenticated inputs remain outside this comparison,
// matching signed env semantics: inherited build/pipeline configuration and
// trusted agent defaults may still supply them. This authenticates specified
// checkout values, not a closed description of every Git execution setting.
// The step has already been matrix-interpolated by the caller. Pipeline-level
// env values are not matrix-interpolated by the backend.
func (r *JobRunner) signedCheckoutEnvironment(step *pipeline.CommandStep, originalEnv map[string]string) (map[string]string, error) {
	outer := make(map[string]string)
	for _, field := range step.Signature.SignedFields {
		if name, ok := strings.CutPrefix(field, signature.EnvNamespacePrefix); ok {
			outer[name] = originalEnv[name]
		}
	}
	expected, err := normalizeJobEnv(outer, r.environmentGOOS())
	if err != nil {
		return nil, err
	}
	stepEnv, err := normalizeJobEnv(step.Env, r.environmentGOOS())
	if err != nil {
		return nil, err
	}
	c := step.Checkout
	if c != nil {
		if len(c.RemainingFields) > 0 {
			return nil, fmt.Errorf("unknown checkout fields")
		}
		if c.Depth != nil && *c.Depth < 1 {
			return nil, fmt.Errorf("checkout depth must be positive")
		}
		if c.SSHSecret != nil && !validCheckoutSSHSecret(*c.SSHSecret) {
			return nil, fmt.Errorf("invalid checkout SSH secret name")
		}
		if c.Flags != nil {
			if len(c.Flags.RemainingFields) > 0 {
				return nil, fmt.Errorf("unknown checkout flags")
			}
			for name, value := range map[string]*string{
				"BUILDKITE_GIT_CLONE_FLAGS":    c.Flags.Clone,
				"BUILDKITE_GIT_FETCH_FLAGS":    c.Flags.Fetch,
				"BUILDKITE_GIT_CHECKOUT_FLAGS": c.Flags.Checkout,
				"BUILDKITE_GIT_CLEAN_FLAGS":    c.Flags.Clean,
			} {
				if value != nil {
					expected[name] = *value
				}
			}
		}
		if c.CommitVerification != "" {
			if !slices.Contains([]string{"strict", "warn", "off"}, c.CommitVerification) {
				return nil, fmt.Errorf("invalid commit verification mode")
			}
			expected["BUILDKITE_GIT_COMMIT_VERIFICATION"] = c.CommitVerification
		}
		if c.Sparse != nil {
			if len(c.Sparse.RemainingFields) > 0 || len(c.Sparse.Paths) == 0 {
				return nil, fmt.Errorf("invalid or unknown sparse checkout config")
			}
			// go-pipeline interpolates checkout flags, but not sparse paths. Use the
			// same matrix transformer on a temporary env instead of altering signed input.
			sparse := pipeline.CommandStep{Env: map[string]string{"paths": strings.Join(c.Sparse.Paths, ",")}, Matrix: step.Matrix}
			if err := sparse.InterpolateMatrixPermutation(r.conf.Job.MatrixPermutation); err != nil {
				return nil, err
			}
			expected["BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS"] = sparse.Env["paths"]
		}
	}
	// Explicit step env overrides checkout defaults, but not the final booleans
	// and depth transformation, which the backend applies after all env merging.
	for name, value := range stepEnv {
		expected[name] = value
	}
	if c != nil {
		for name, value := range map[string]*bool{
			"BUILDKITE_SKIP_CHECKOUT":   c.Skip,
			"BUILDKITE_GIT_SUBMODULES":  c.Submodules,
			"BUILDKITE_GIT_LFS_ENABLED": c.LFS,
		} {
			if value != nil {
				expected[name] = strconv.FormatBool(*value)
			}
		}
		if c.Depth != nil {
			for _, name := range []string{"BUILDKITE_GIT_CLONE_FLAGS", "BUILDKITE_GIT_FETCH_FLAGS"} {
				depth := fmt.Sprintf("--depth=%d", *c.Depth)
				if base := expected[name]; base != "" {
					depth = base + " " + depth
				}
				expected[name] = depth
			}
		}
	}
	return expected, nil
}

var checkoutSSHSecretName = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_]*$")

func validCheckoutSSHSecret(name string) bool {
	lower := strings.ToLower(name)
	return checkoutSSHSecretName.MatchString(name) && !strings.HasPrefix(lower, "buildkite") && !strings.HasPrefix(lower, "bk")
}

// executionSecrets is deliberately usable before signature verification: the
// constructor builds the executor environment first, including in warn/no-JWKS
// modes. Verification still authenticates the unmodified raw step and secrets.
func (r *JobRunner) executionSecrets() (pipeline.Secrets, error) {
	job := r.conf.Job
	if job.SecretsDisabled {
		return nil, nil
	}
	step := &job.Step
	if !hasSignedCheckout(step) {
		return step.Secrets, nil
	}
	var result pipeline.Secrets
	seen := make(map[string]bool)
	add := func(secret pipeline.Secret) {
		destination := secret.EnvironmentVariable
		if r.environmentGOOS() == "windows" {
			destination = strings.ToUpper(destination)
		}
		if !seen[destination] {
			result = append(result, secret)
			seen[destination] = true
		}
	}
	if c := step.Checkout; c != nil && c.SSHSecret != nil {
		if !validCheckoutSSHSecret(*c.SSHSecret) {
			return nil, fmt.Errorf("invalid checkout SSH secret name")
		}
		add(pipeline.Secret{Key: *c.SSHSecret, EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY"})
	}
	for _, secret := range step.Secrets {
		add(secret)
	}
	// Inherited secrets retain the existing execution precedence. They are not
	// signature inputs and cannot replace destinations claimed by signed inputs.
	for _, secret := range job.InheritedSecrets {
		add(secret)
	}
	return result, nil
}
