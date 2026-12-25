package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/api"
	envutil "github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/signature"
	"github.com/google/go-cmp/cmp"
	"github.com/lestrrat-go/jwx/v4/jwk"
)

const checkoutTestRepo = "https://example.test/repo.git"

func checkoutTestKey(t *testing.T, algorithm string) (jwk.Key, jwk.Set) {
	t.Helper()
	var raw any = []byte("synthetic-signing-key-with-32-bytes-or-more")
	if algorithm == "EdDSA" {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw = private
	}
	key, err := jwk.Import[jwk.Key](raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set("alg", algorithm); err != nil {
		t.Fatal(err)
	}
	if err := key.Set("kid", "checkout-test"); err != nil {
		t.Fatal(err)
	}
	set := jwk.NewSet()
	if err := set.AddKey(key); err != nil {
		t.Fatal(err)
	}
	return key, set
}

func checkoutTestStep(t *testing.T, config string, env map[string]string) pipeline.CommandStep {
	t.Helper()
	var step pipeline.CommandStep
	if err := json.Unmarshal([]byte(config), &step); err != nil {
		t.Fatal(err)
	}
	step.Command = "echo hello"
	step.Env = env
	return step
}

func checkoutTestRunner(t *testing.T, step pipeline.CommandStep, execution, original map[string]string, goos string) *JobRunner {
	t.Helper()
	data, err := json.Marshal(&step)
	if err != nil {
		t.Fatal(err)
	}
	var copy pipeline.CommandStep
	if err := json.Unmarshal(data, &copy); err != nil {
		t.Fatal(err)
	}
	raw := maps.Clone(execution)
	if raw == nil {
		raw = make(map[string]string)
	}
	raw["BUILDKITE_REPO"] = checkoutTestRepo
	raw["BUILDKITE_COMMAND"] = step.Command
	normalized, err := normalizeJobEnv(raw, goos)
	if err != nil {
		t.Fatal(err)
	}
	return &JobRunner{
		agentLogger: logger.Discard, signedJobEnv: raw, jobEnvGOOS: goos,
		conf: JobRunnerConfig{Job: &api.Job{Step: copy, Env: normalized, SignatureEnv: maps.Clone(original)}},
	}
}

func TestVerifyJobCheckoutOptions(t *testing.T) {
	t.Parallel()
	for _, algorithm := range []string{"HS256", "EdDSA"} {
		t.Run(algorithm, func(t *testing.T) {
			key, keys := checkoutTestKey(t, algorithm)
			for _, tc := range []struct {
				name, config         string
				stepEnv, outer, want map[string]string
			}{
				{name: "booleans true", config: `{"checkout":{"skip":true,"submodules":true,"lfs":true}}`, want: map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true", "BUILDKITE_GIT_SUBMODULES": "true", "BUILDKITE_GIT_LFS_ENABLED": "true"}},
				{
					name: "false overrides env", config: `{"checkout":{"skip":false,"submodules":false,"lfs":false}}`,
					stepEnv: map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true", "BUILDKITE_GIT_SUBMODULES": "true"}, outer: map[string]string{"BUILDKITE_GIT_LFS_ENABLED": "true"},
					want: map[string]string{"BUILDKITE_SKIP_CHECKOUT": "false", "BUILDKITE_GIT_SUBMODULES": "false", "BUILDKITE_GIT_LFS_ENABLED": "false"},
				},
				{
					name: "flags", config: `{"checkout":{"flags":{"clone":"--no-tags","fetch":"--prune","checkout":"--force","clean":"-fdx"}}}`,
					want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags", "BUILDKITE_GIT_FETCH_FLAGS": "--prune", "BUILDKITE_GIT_CHECKOUT_FLAGS": "--force", "BUILDKITE_GIT_CLEAN_FLAGS": "-fdx"},
				},
				{
					name: "empty flags", config: `{"checkout":{"flags":{"clone":"","fetch":"","checkout":"","clean":""}}}`,
					want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "", "BUILDKITE_GIT_FETCH_FLAGS": "", "BUILDKITE_GIT_CHECKOUT_FLAGS": "", "BUILDKITE_GIT_CLEAN_FLAGS": ""},
				},
				{
					name: "step env overrides defaults", config: `{"checkout":{"flags":{"clone":"bad","fetch":"bad","checkout":"bad","clean":"bad"},"commit_verification":"strict","sparse":{"paths":["default"]}}}`,
					stepEnv: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "clone", "BUILDKITE_GIT_FETCH_FLAGS": "fetch", "BUILDKITE_GIT_CHECKOUT_FLAGS": "checkout", "BUILDKITE_GIT_CLEAN_FLAGS": "clean", "BUILDKITE_GIT_COMMIT_VERIFICATION": "off", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "explicit"},
					want:    map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "clone", "BUILDKITE_GIT_FETCH_FLAGS": "fetch", "BUILDKITE_GIT_CHECKOUT_FLAGS": "checkout", "BUILDKITE_GIT_CLEAN_FLAGS": "clean", "BUILDKITE_GIT_COMMIT_VERIFICATION": "off", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "explicit"},
				},
				{name: "depth without base", config: `{"checkout":{"depth":3}}`, want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--depth=3", "BUILDKITE_GIT_FETCH_FLAGS": "--depth=3"}},
				{name: "depth flags base", config: `{"checkout":{"depth":3,"flags":{"clone":"--no-tags","fetch":"--prune"}}}`, want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags --depth=3", "BUILDKITE_GIT_FETCH_FLAGS": "--prune --depth=3"}},
				{name: "depth outer base", config: `{"checkout":{"depth":3}}`, outer: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags", "BUILDKITE_GIT_FETCH_FLAGS": "--prune"}, want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--no-tags --depth=3", "BUILDKITE_GIT_FETCH_FLAGS": "--prune --depth=3"}},
				{
					name: "depth step overrides flags", config: `{"checkout":{"depth":3,"flags":{"clone":"flag","fetch":"flag"}}}`,
					outer: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "outer", "BUILDKITE_GIT_FETCH_FLAGS": "outer"}, stepEnv: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "step", "BUILDKITE_GIT_FETCH_FLAGS": ""},
					want: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "step --depth=3", "BUILDKITE_GIT_FETCH_FLAGS": "--depth=3"},
				},
				{name: "strict", config: `{"checkout":{"commit_verification":"strict"}}`, want: map[string]string{"BUILDKITE_GIT_COMMIT_VERIFICATION": "strict"}},
				{name: "warn", config: `{"checkout":{"commit_verification":"warn"}}`, want: map[string]string{"BUILDKITE_GIT_COMMIT_VERIFICATION": "warn"}},
				{name: "off", config: `{"checkout":{"commit_verification":"off"}}`, want: map[string]string{"BUILDKITE_GIT_COMMIT_VERIFICATION": "off"}},
				{name: "sparse", config: `{"checkout":{"sparse":{"paths":["src","tests"]}}}`, want: map[string]string{"BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "src,tests"}},
				{
					name: "checkout defaults replace outer env", config: `{"checkout":{"flags":{"clone":"checkout","fetch":"checkout","checkout":"checkout","clean":"checkout"},"commit_verification":"strict","sparse":{"paths":["src"]}}}`,
					outer: map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "outer", "BUILDKITE_GIT_FETCH_FLAGS": "outer", "BUILDKITE_GIT_CHECKOUT_FLAGS": "outer", "BUILDKITE_GIT_CLEAN_FLAGS": "outer", "BUILDKITE_GIT_COMMIT_VERIFICATION": "off", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "outer"},
					want:  map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "checkout", "BUILDKITE_GIT_FETCH_FLAGS": "checkout", "BUILDKITE_GIT_CHECKOUT_FLAGS": "checkout", "BUILDKITE_GIT_CLEAN_FLAGS": "checkout", "BUILDKITE_GIT_COMMIT_VERIFICATION": "strict", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "src"},
				},
				{name: "outer env", config: `{"checkout":{"skip":true}}`, outer: map[string]string{"PipelineMixedCase": "value"}, want: map[string]string{"PipelineMixedCase": "value", "BUILDKITE_SKIP_CHECKOUT": "true"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					step := checkoutTestStep(t, tc.config, tc.stepEnv)
					if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(tc.outer)); err != nil {
						t.Fatal(err)
					}
					r := checkoutTestRunner(t, step, tc.want, tc.outer, "linux")
					if err := r.verifyJob(t.Context(), keys); err != nil {
						t.Fatalf("valid checkout: %v", err)
					}
					for name := range tc.want {
						for _, value := range []string{"prefix " + tc.want[name], tc.want[name] + " suffix"} {
							execution := maps.Clone(tc.want)
							execution[name] = value
							r := checkoutTestRunner(t, step, execution, tc.outer, "linux")
							if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
								t.Errorf("tampered %s accepted: %v", name, err)
							}
						}
						execution := maps.Clone(tc.want)
						delete(execution, name)
						r := checkoutTestRunner(t, step, execution, tc.outer, "linux")
						if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
							t.Errorf("missing %s accepted: %v", name, err)
						}
					}
				})
			}
		})
	}
}

func TestVerifyJobCheckoutInvalid(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, config := range []string{
		`{"checkout":{"future":false}}`, `{"checkout":{"flags":{"future":"value"}}}`,
		`{"checkout":{"sparse":{"paths":["src"],"future":false}}}`, `{"checkout":{"sparse":{"paths":[]}}}`,
		`{"checkout":{"depth":0}}`, `{"checkout":{"depth":-1}}`, `{"checkout":{"commit_verification":"unknown"}}`,
		`{"checkout":{"ssh_secret":""}}`, `{"checkout":{"ssh_secret":"invalid-name"}}`, `{"checkout":{"ssh_secret":"1invalid"}}`,
		`{"checkout":{"ssh_secret":"BuildkiteKey"}}`, `{"checkout":{"ssh_secret":"bKKey"}}`,
	} {
		t.Run(config, func(t *testing.T) {
			step := checkoutTestStep(t, config, nil)
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
				t.Fatal(err)
			}
			r := checkoutTestRunner(t, step, nil, nil, "linux")
			if err := signature.VerifyStep(t.Context(), &r.conf.Job.Step, keys, checkoutTestRepo); err != nil {
				t.Fatalf("wire round trip lost signed input: %v", err)
			}
			if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
				t.Fatalf("invalid config: %v", err)
			}
		})
	}
}

func TestVerifyJobCheckoutMatrix(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	step := checkoutTestStep(t, `{"matrix":{"setup":{"os":["linux","windows"]}},"checkout":{"depth":2,"flags":{"clone":"--branch={{matrix.os}}","fetch":"--refmap={{matrix.os}}"},"sparse":{"paths":["src/{{matrix.os}}","tests/{{matrix.os}}"]}}}`, map[string]string{"CUSTOM": "{{matrix.os}}"})
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
		t.Fatal(err)
	}
	execution := map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--branch=linux --depth=2", "BUILDKITE_GIT_FETCH_FLAGS": "--refmap=linux --depth=2", "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS": "src/linux,tests/linux", "CUSTOM": "linux"}
	for _, tamper := range []bool{false, true} {
		r := checkoutTestRunner(t, step, execution, nil, "linux")
		r.conf.Job.MatrixPermutation = pipeline.MatrixPermutation{"os": "linux"}
		if tamper {
			r.conf.Job.Env["BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS"] = "src/{{matrix.os}},tests/{{matrix.os}}"
		}
		err := r.verifyJob(t.Context(), keys)
		if tamper && !errors.Is(err, ErrInvalidJob) || !tamper && err != nil {
			t.Fatalf("tamper=%t: %v", tamper, err)
		}
	}
}

func TestVerifyJobCheckoutSignatureEnv(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	outer := map[string]string{"BUILDKITE_SKIP_CHECKOUT": "true", "UNRELATED": "original"}
	step := checkoutTestStep(t, `{"checkout":{"skip":false}}`, nil)
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
		t.Fatal(err)
	}
	execution := map[string]string{"BUILDKITE_SKIP_CHECKOUT": "false", "UNRELATED": "original"}
	for _, tc := range []struct {
		name   string
		change func(*JobRunner)
		want   error
	}{
		{name: "original overlay"},
		{name: "missing overlay", change: func(r *JobRunner) { r.conf.Job.SignatureEnv = nil }, want: ErrVerificationFailed},
		{name: "tampered original", change: func(r *JobRunner) { r.conf.Job.SignatureEnv["BUILDKITE_SKIP_CHECKOUT"] = "false" }, want: ErrVerificationFailed},
		{name: "boolean tamper", change: func(r *JobRunner) { r.conf.Job.Env["BUILDKITE_SKIP_CHECKOUT"] = "true" }, want: ErrInvalidJob},
		{name: "unrelated tamper", change: func(r *JobRunner) { r.conf.Job.Env["UNRELATED"] = "changed" }, want: ErrInvalidJob},
		{name: "extra overlay ignored", change: func(r *JobRunner) { r.conf.Job.SignatureEnv["BUILDKITE_GIT_CLONE_FLAGS"] = "untrusted" }},
		{name: "checkout stripped", change: func(r *JobRunner) { r.conf.Job.Step.Checkout = nil }, want: ErrVerificationFailed},
		{name: "signed field stripped", change: func(r *JobRunner) {
			fields := r.conf.Job.Step.Signature.SignedFields
			for i, f := range fields {
				if f == "checkout" {
					r.conf.Job.Step.Signature.SignedFields = append(fields[:i], fields[i+1:]...)
					break
				}
			}
		}, want: ErrVerificationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := checkoutTestRunner(t, step, execution, outer, "linux")
			if tc.change != nil {
				tc.change(r)
			}
			err := r.verifyJob(t.Context(), keys)
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestVerifyJobCheckoutWindows(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	outer := map[string]string{"buildkite_git_fetch_flags": "--prune"}
	step := checkoutTestStep(t, `{"checkout":{"depth":2,"skip":false}}`, map[string]string{"buildkite_git_clone_flags": "--no-tags", "buildkite_skip_checkout": "true", "StepMixedCase": "value"})
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
		t.Fatal(err)
	}
	execution := map[string]string{"buildkite_git_clone_flags": "--no-tags --depth=2", "buildkite_git_fetch_flags": "--prune --depth=2", "buildkite_skip_checkout": "false", "StepMixedCase": "value"}
	r := checkoutTestRunner(t, step, execution, outer, "windows")
	if err := r.verifyJob(t.Context(), keys); err != nil {
		t.Fatal(err)
	}
	r = checkoutTestRunner(t, step, execution, outer, "windows")
	r.conf.Job.Env["BUILDKITE_GIT_FETCH_FLAGS"] = "--evil --depth=2"
	if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
		t.Fatal(err)
	}
	step.Env["BUILDKITE_GIT_CLONE_FLAGS"] = "other"
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
		t.Fatal(err)
	}
	r = checkoutTestRunner(t, step, execution, outer, "windows")
	if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
		t.Fatal(err)
	}
}

func TestCreateEnvironmentCheckoutSecrets(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "enabled", true: "disabled"}[disabled], func(t *testing.T) {
			step := checkoutTestStep(t, `{"checkout":{"ssh_secret":"GitKey"},"secrets":[{"key":"ignored","environment_variable":"BUILDKITE_GIT_SSH_KEY"},{"key":"first","environment_variable":"TOKEN"},{"key":"second","environment_variable":"TOKEN"}]}`, nil)
			if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
				t.Fatal(err)
			}
			original := map[string]string{"BUILDKITE_REPO": checkoutTestRepo, "BUILDKITE_COMMAND": step.Command, "BUILDKITE_SECRETS_CONFIG": "injected", "buildkite_secrets_config": "injected-alias"}
			r := controlPlaneTestRunner(t, original, AgentConfiguration{})
			r.signedJobEnv = original
			r.conf.Job.Step = step
			r.conf.Job.SecretsDisabled = disabled
			got, err := r.createEnvironment(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			env := envutil.FromSlice(got)
			// Inspect raw names: env.Exists is case-insensitive on Windows and
			// would also match the legitimate uppercase configuration below.
			for name := range envutil.SeqSlice(got) {
				if strings.EqualFold(name, "BUILDKITE_SECRETS_CONFIG") && name != "BUILDKITE_SECRETS_CONFIG" {
					t.Fatal("job injection alias survived")
				}
			}
			if disabled {
				if env.Exists("BUILDKITE_SECRETS_CONFIG") {
					t.Fatal("disabled secrets survived")
				}
			} else {
				var secrets pipeline.Secrets
				if err := json.Unmarshal([]byte(env.GetString("BUILDKITE_SECRETS_CONFIG", "")), &secrets); err != nil {
					t.Fatal(err)
				}
				want := pipeline.Secrets{{Key: "GitKey", EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY"}, {Key: "first", EnvironmentVariable: "TOKEN"}}
				if diff := cmp.Diff(want, secrets); diff != "" {
					t.Fatal(diff)
				}
			}
			if diff := cmp.Diff(step.Secrets, r.conf.Job.Step.Secrets); diff != "" {
				t.Fatalf("signed input mutated: %s", diff)
			}
			if err := r.verifyJob(t.Context(), keys); err != nil {
				t.Fatal(err)
			}
			r.conf.Job.Step.Secrets[0].Key = "tampered"
			if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrVerificationFailed) {
				t.Fatalf("raw secrets not authenticated: %v", err)
			}
		})
	}
}

func TestCheckoutLegacySecrets(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	step := checkoutTestStep(t, `{"secrets":[{"key":"first","environment_variable":"TOKEN"},{"key":"second","environment_variable":"TOKEN"}]}`, map[string]string{"CUSTOM": "value"})
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
		t.Fatal(err)
	}
	r := checkoutTestRunner(t, step, map[string]string{"CUSTOM": "value"}, map[string]string{"CUSTOM": "evil"}, "linux")
	secrets, err := r.executionSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(step.Secrets, secrets); diff != "" {
		t.Fatal(diff)
	}
	if err := r.verifyJob(t.Context(), keys); err != nil {
		t.Fatal(err)
	}
	r = checkoutTestRunner(t, step, map[string]string{"CUSTOM": "value"}, nil, "linux")
	r.conf.Job.Step.Checkout = &pipeline.Checkout{SSHSecret: new("GitKey")}
	if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("unsigned checkout accepted: %v", err)
	}
}

type checkoutSignedMap map[string]any

func (m checkoutSignedMap) SignedFields() (map[string]any, error)            { return m, nil }
func (m checkoutSignedMap) ValuesForFields([]string) (map[string]any, error) { return m, nil }

func TestVerifyJobCheckoutNoop(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, config := range []string{`{}`, `{"checkout":null}`, `{"checkout":{}}`, `{"checkout":{"flags":{}}}`} {
		t.Run(config, func(t *testing.T) {
			step := checkoutTestStep(t, config, nil)
			var checkout any
			if step.Checkout != nil && !step.Checkout.IsEmpty() {
				checkout = step.Checkout
			}
			fields := checkoutSignedMap{"command": step.Command, "env": nil, "plugins": nil, "matrix": nil, "repository_url": checkoutTestRepo, "checkout": checkout}
			sig, err := signature.Sign(t.Context(), key, fields)
			if err != nil {
				t.Fatal(err)
			}
			step.Signature = sig
			r := checkoutTestRunner(t, step, map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "unsigned"}, nil, "linux")
			if err := r.verifyJob(t.Context(), keys); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckoutSecretsWindowsDedup(t *testing.T) {
	r := &JobRunner{jobEnvGOOS: "windows", conf: JobRunnerConfig{Job: &api.Job{Step: pipeline.CommandStep{
		Signature: &pipeline.Signature{SignedFields: []string{"checkout"}}, Checkout: &pipeline.Checkout{SSHSecret: new("GitKey")},
		Secrets: pipeline.Secrets{{Key: "other", EnvironmentVariable: "buildkite_git_ssh_key"}, {Key: "first", EnvironmentVariable: "token"}, {Key: "second", EnvironmentVariable: "TOKEN"}},
	}}}}
	got, err := r.executionSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Key != "GitKey" || got[1].Key != "first" {
		t.Fatal(got)
	}
}

func TestVerifyJobCheckoutUnsignedDepthPrefix(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	step := checkoutTestStep(t, `{"checkout":{"depth":3}}`, nil)
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
		t.Fatal(err)
	}
	for _, flags := range []string{"--evil --depth=3", "--depth=3 --evil", "--depth=30", " --depth=3", "--depth=3 "} {
		r := checkoutTestRunner(t, step, map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": flags, "BUILDKITE_GIT_FETCH_FLAGS": "--depth=3"}, map[string]string{"BUILDKITE_GIT_CLONE_FLAGS": "--evil"}, "linux")
		if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
			t.Fatalf("unsigned prefix %q accepted: %v", flags, err)
		}
	}
}

func TestVerifyJobCheckoutTrustedOverrides(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, mode := range []envutil.CheckoutOverrideMode{envutil.CheckoutOverrideFromJob, envutil.CheckoutOverrideStrict, envutil.CheckoutOverrideNone} {
		for _, protect := range []bool{false, true} {
			t.Run(string(mode)+map[bool]string{true: " protected", false: ""}[protect], func(t *testing.T) {
				step := checkoutTestStep(t, `{"checkout":{"flags":{"clone":"signed"}}}`, nil)
				if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
					t.Fatal(err)
				}
				original := map[string]string{"BUILDKITE_REPO": checkoutTestRepo, "BUILDKITE_COMMAND": step.Command, "BUILDKITE_GIT_CLONE_FLAGS": "signed"}
				conf := AgentConfiguration{CheckoutOverrideMode: mode, GitCloneFlags: "trusted agent", CommandEval: true}
				if protect {
					conf.ProtectedEnvironmentVariables = []string{"BUILDKITE_GIT_CLONE_FLAGS"}
				}
				r := controlPlaneTestRunner(t, original, conf)
				r.signedJobEnv = original
				r.conf.Job.Step = step
				got, err := r.createEnvironment(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				want := "trusted agent"
				if mode == envutil.CheckoutOverrideNone && !protect {
					want = "signed"
				}
				if actual := envutil.FromSlice(got).GetString("BUILDKITE_GIT_CLONE_FLAGS", ""); actual != want {
					t.Fatalf("execution=%q, want %q", actual, want)
				}
				if err := r.verifyJob(t.Context(), keys); err != nil {
					t.Fatalf("trusted override changed verification: %v", err)
				}
			})
		}
	}
}

func TestVerifyJobCheckoutLegacyOverlayIgnored(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	outer := map[string]string{"CUSTOM": "signed"}
	step := checkoutTestStep(t, `{}`, nil)
	if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
		t.Fatal(err)
	}
	r := checkoutTestRunner(t, step, map[string]string{"CUSTOM": "tampered"}, outer, "linux")
	if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("legacy overlay was trusted: %v", err)
	}
}

func TestCreateEnvironmentCheckoutNoSecretsInjection(t *testing.T) {
	key, _ := checkoutTestKey(t, "HS256")
	for _, disabled := range []bool{false, true} {
		step := checkoutTestStep(t, `{"checkout":{"skip":true}}`, nil)
		if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
			t.Fatal(err)
		}
		r := controlPlaneTestRunner(t, map[string]string{"BUILDKITE_SECRETS_CONFIG": "injected"}, AgentConfiguration{})
		r.conf.Job.Step = step
		r.conf.Job.SecretsDisabled = disabled
		got, err := r.createEnvironment(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if envutil.FromSlice(got).Exists("BUILDKITE_SECRETS_CONFIG") {
			t.Fatal("job injection survived without derived secrets")
		}
	}
}

func TestVerifyJobCheckoutRawTamper(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, config := range []string{`{"checkout":{"skip":false}}`, `{"checkout":{"ssh_secret":"GitKey"}}`, `{"checkout":{"future":false}}`} {
		step := checkoutTestStep(t, config, nil)
		if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo); err != nil {
			t.Fatal(err)
		}
		r := checkoutTestRunner(t, step, nil, nil, "linux")
		c := r.conf.Job.Step.Checkout
		switch {
		case c.Skip != nil:
			*c.Skip = true
		case c.SSHSecret != nil:
			*c.SSHSecret = "DifferentKey"
		default:
			c.RemainingFields["future"] = true
		}
		if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrVerificationFailed) {
			t.Fatalf("raw tamper accepted: %v", err)
		}
	}
}

func TestVerifyJobCheckoutCompatibilityWithoutSignatureEnv(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	for _, config := range []string{`{"checkout":{"ssh_secret":"GitKey"}}`, `{"checkout":{"skip":true}}`} {
		step := checkoutTestStep(t, config, nil)
		outer := map[string]string{"CUSTOM": "signed"}
		if err := signature.SignSteps(t.Context(), pipeline.Steps{&step}, key, checkoutTestRepo, signature.WithEnv(outer)); err != nil {
			t.Fatal(err)
		}
		r := checkoutTestRunner(t, step, map[string]string{"CUSTOM": "signed", "BUILDKITE_SKIP_CHECKOUT": "true", "BUILDKITE_GIT_CLONE_FLAGS": "unsigned setting not covered by checkout"}, nil, "linux")
		if err := r.verifyJob(t.Context(), keys); err != nil {
			t.Fatalf("unchanged env:: should verify without overlay: %v", err)
		}
	}
}

// TestSignedCheckoutBackendResponses uses complete sanitized response contract
// fields from Rails accept/acquire request specs, including real HTTP uploads.
func TestSignedCheckoutBackendResponses(t *testing.T) {
	key, keys := checkoutTestKey(t, "HS256")
	if err := key.Set("kid", "test-key"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"accept-outer", "acquire-outer", "acquire-http", "accept-later", "acquire-later", "acquire-http-later"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("testdata/signed-checkout/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var job api.Job
			if err := json.Unmarshal(data, &job); err != nil {
				t.Fatal(err)
			}
			raw := maps.Clone(job.Env)
			r := controlPlaneTestRunner(t, job.Env, AgentConfiguration{CommandEval: true, CheckoutOverrideMode: envutil.CheckoutOverrideNone})
			// Verification needs no env files. Each execution case creates fresh ones.
			_ = r.envShellFile.Close()
			_ = r.envJSONFile.Close()
			r.signedJobEnv = raw
			r.conf.Job = &job
			wantInvalid := strings.Contains(name, "later")
			err = r.verifyJob(t.Context(), keys)
			if wantInvalid {
				if !errors.Is(err, ErrInvalidJob) {
					t.Fatalf("changed execution environment: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("genuine backend response: %v", err)
			}
			before, err := json.Marshal(r.conf.Job.Step)
			if err != nil {
				t.Fatal(err)
			}
			for _, disabled := range []bool{false, true} {
				files := controlPlaneTestRunner(t, nil, AgentConfiguration{})
				r.envShellFile = files.envShellFile
				r.envJSONFile = files.envJSONFile
				r.conf.Job.SecretsDisabled = disabled
				got, err := r.createEnvironment(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				e := envutil.FromSlice(got)
				if disabled {
					if e.Exists("BUILDKITE_SECRETS_CONFIG") {
						t.Fatal("disabled secrets survived")
					}
				} else {
					var secrets pipeline.Secrets
					if err := json.Unmarshal([]byte(e.GetString("BUILDKITE_SECRETS_CONFIG", "")), &secrets); err != nil {
						t.Fatal(err)
					}
					want := pipeline.Secrets{{Key: "DEPLOY_KEY", EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY"}, {Key: "EXPLICIT_SECRET", EnvironmentVariable: "TOKEN"}, {Key: "INHERITED", EnvironmentVariable: "INHERITED"}}
					if diff := cmp.Diff(want, secrets); diff != "" {
						t.Fatal(diff)
					}
					// Only the child-process assertion needs a POSIX shell; the
					// response and environment checks above run on every platform.
					if runtime.GOOS != "windows" {
						cmd := exec.Command("/bin/sh", "-c", "test \"$BUILDKITE_GIT_CLONE_FLAGS\" = '--quiet --depth=7' && test -n \"$BUILDKITE_SECRETS_CONFIG\"")
						cmd.Env = got
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("bootstrap stand-in: %v: %s", err, out)
						}
					}
				}
				after, err := json.Marshal(r.conf.Job.Step)
				if err != nil {
					t.Fatal(err)
				}
				if string(before) != string(after) {
					t.Fatal("environment creation mutated signed step")
				}
			}
			r.conf.Job.Env["BUILDKITE_GIT_CLONE_FLAGS"] = "--injected"
			if err := r.verifyJob(t.Context(), keys); !errors.Is(err, ErrInvalidJob) {
				t.Fatalf("backend environment injection: %v", err)
			}
		})
	}
}
