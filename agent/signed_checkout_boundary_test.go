package agent

import (
	"errors"
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
)

// Unspecified settings may still come from the build/pipeline environment.
func TestVerifyJobCheckoutUnspecifiedSettings(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, name := range []string{"BUILDKITE_GIT_CLONE_FLAGS", "BUILDKITE_GIT_FETCH_FLAGS", "BUILDKITE_GIT_CHECKOUT_FLAGS", "BUILDKITE_GIT_CLEAN_FLAGS", "BUILDKITE_SKIP_CHECKOUT", "BUILDKITE_GIT_SUBMODULES", "BUILDKITE_GIT_LFS_ENABLED", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS", "BUILDKITE_GIT_COMMIT_VERIFICATION"} {
		t.Run(name, func(t *testing.T) {
			step := checkoutTestStep(t, `{"checkout":{"ssh_secret":"GitKey"}}`, nil)
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
				t.Fatal(err)
			}
			r := checkoutTestRunner(t, step, map[string]string{name: "inherited"}, nil, "linux")
			if err := r.verifyJob(t.Context(), keys); err != nil {
				t.Fatalf("unspecified setting rejected: %v", err)
			}
			step.Env = map[string]string{name: "signed"}
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
				t.Fatal(err)
			}
			r = checkoutTestRunner(t, step, map[string]string{name: "inherited"}, nil, "linux")
			if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
				t.Fatalf("signed setting mismatch accepted: %v", err)
			}
		})
	}
}

func TestVerifyJobCheckoutOuterMatrixLiteral(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	outer := map[string]string{"OUTER": "{{matrix.os}}", "BUILDKITE_GIT_CLONE_FLAGS": "--branch={{matrix.os}}"}
	step := checkoutTestStep(t, `{"matrix":{"setup":{"os":["linux"]}},"checkout":{"depth":2}}`, map[string]string{"STEP": "{{matrix.os}}"})
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
		t.Fatal(err)
	}
	execution := map[string]string{"OUTER": "{{matrix.os}}", "STEP": "linux", "BUILDKITE_GIT_CLONE_FLAGS": "--branch={{matrix.os}} --depth=2", "BUILDKITE_GIT_FETCH_FLAGS": "--depth=2"}
	r := checkoutTestRunner(t, step, execution, outer, "linux")
	r.conf.Job.MatrixPermutation = pipeline.MatrixPermutation{"os": "linux"}
	if err := r.verifyJob(t.Context(), keys); err != nil {
		t.Fatal(err)
	}
	execution["OUTER"] = "linux"
	r = checkoutTestRunner(t, step, execution, outer, "linux")
	r.conf.Job.MatrixPermutation = pipeline.MatrixPermutation{"os": "linux"}
	if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("interpolated outer env accepted: %v", err)
	}
}

func TestCheckoutInvalidSSHBeforeVerification(t *testing.T) {
	for _, name := range []string{"", "invalid-name", "1invalid", "BuildkiteKey", "bKKey"} {
		t.Run(name, func(t *testing.T) {
			r := controlPlaneTestRunner(t, nil, AgentConfiguration{})
			r.conf.Job.Step = pipeline.CommandStep{Signature: &pipeline.Signature{SignedFields: []string{"checkout"}}, Checkout: &pipeline.Checkout{SSHSecret: &name}}
			if _, err := r.createEnvironment(t.Context()); err == nil {
				t.Fatal("invalid SSH descriptor reached execution environment")
			}
		})
	}
}
