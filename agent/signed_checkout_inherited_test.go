package agent

import (
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/google/go-cmp/cmp"
)

func TestSignedCheckoutInheritedSecretsPrecedence(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	step := checkoutTestStep(t, `{"checkout":{"ssh_secret":"GitKey"},"secrets":[{"key":"explicit","environment_variable":"TOKEN"}]}`, nil)
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			r := checkoutTestRunner(t, step, nil, nil, goos)
			r.conf.Job.InheritedSecrets = pipeline.Secrets{
				{Key: "shadowSSH", EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY"},
				{Key: "shadowExplicit", EnvironmentVariable: "TOKEN"},
				{Key: "inherited", EnvironmentVariable: "OTHER"},
				{Key: "duplicate", EnvironmentVariable: "OTHER"},
			}
			if goos == "windows" {
				r.conf.Job.InheritedSecrets[0].EnvironmentVariable = "buildkite_git_ssh_key"
				r.conf.Job.InheritedSecrets[1].EnvironmentVariable = "token"
			}
			if err := r.verifyJob(t.Context(), keys); err != nil {
				t.Fatal(err)
			}
			got, err := r.executionSecrets()
			if err != nil {
				t.Fatal(err)
			}
			want := pipeline.Secrets{{Key: "GitKey", EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY"}, {Key: "explicit", EnvironmentVariable: "TOKEN"}, {Key: "inherited", EnvironmentVariable: "OTHER"}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatal(diff)
			}
			r.conf.Job.SecretsDisabled = true
			got, err = r.executionSecrets()
			if err != nil || len(got) != 0 {
				t.Fatalf("optout: %v, %v", got, err)
			}
		})
	}
}

func TestLegacyJobIgnoresInheritedSecretsTransport(t *testing.T) {
	r := checkoutTestRunner(t, pipeline.CommandStep{}, nil, nil, "linux")
	r.conf.Job.InheritedSecrets = pipeline.Secrets{{Key: "ignored", EnvironmentVariable: "TOKEN"}}
	if got, err := r.executionSecrets(); err != nil || len(got) != 0 {
		t.Fatalf("legacy transport changed execution: %v, %v", got, err)
	}
}
