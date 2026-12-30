package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/bintest/v3"
	"github.com/buildkite/go-pipeline"
)

// setupSecretsAPIServer creates a mock HTTP server that handles secrets API requests
func setupSecretsAPIServer(t *testing.T, secrets map[string]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		// Check auth token - agent uses "Token" instead of "Bearer"
		authHeader := req.Header.Get("Authorization")
		expectedAuth := "Token test-token-please-ignore"

		if authHeader != expectedAuth {
			http.Error(rw, `{"message": "Unauthorized"}`, http.StatusUnauthorized)
			return
		}

		// Parse secret key from query
		secretKey := req.URL.Query().Get("key")
		if secretKey == "" {
			http.Error(rw, `{"message": "Missing key parameter"}`, http.StatusBadRequest)
			return
		}

		// Check if we have this secret
		secretValue, exists := secrets[secretKey]
		if !exists {
			http.Error(rw, fmt.Sprintf(`{"message": "Not Found: method = %s, url = %s"}`, req.Method, req.URL.String()), http.StatusNotFound)
			return
		}

		// Return the secret
		response := fmt.Sprintf(`{"key":%q,"value":%q,"uuid":"secret-uuid-%s"}`, secretKey, secretValue, secretKey)
		rw.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(rw, response)
		if err != nil {
			t.Errorf("Failed to write response: %v", err)
		}
	}))
}

func TestSecretsIntegration_EnvironmentVariables(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with secret values
	secretsMap := map[string]string{
		"DATABASE_URL":  "postgres://user:pass@host:5432/db",
		"API_TOKEN":     "secret-token-123",
		"CUSTOM_SECRET": "my-custom-value",
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define test secrets
	secrets := []pipeline.Secret{
		{
			Key:                 "DATABASE_URL",
			EnvironmentVariable: "DATABASE_URL",
		},
		{
			Key:                 "API_TOKEN",
			EnvironmentVariable: "API_TOKEN",
		},
		{
			Key:                 "CUSTOM_SECRET",
			EnvironmentVariable: "MY_CUSTOM_VAR",
		},
	}

	// Set up BUILDKITE_SECRETS_CONFIG environment variable
	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	// Expect environment hook to verify secrets are available
	tester.ExpectGlobalHook("environment").AndCallFunc(func(c *bintest.Call) {
		// Verify each secret is available as an environment variable
		dbURL := c.GetEnv("DATABASE_URL")
		if dbURL == "" {
			_, _ = fmt.Fprintf(c.Stderr, "❌ DATABASE_URL is not set\n")
			c.Exit(1)
			return
		}
		_, _ = fmt.Fprintf(c.Stderr, "✅ DATABASE_URL is set: %s\n", dbURL)

		apiToken := c.GetEnv("API_TOKEN")
		if apiToken == "" {
			_, _ = fmt.Fprintf(c.Stderr, "❌ API_TOKEN is not set\n")
			c.Exit(1)
			return
		}
		_, _ = fmt.Fprintf(c.Stderr, "✅ API_TOKEN is set: %s\n", apiToken)

		customVar := c.GetEnv("MY_CUSTOM_VAR")
		if customVar == "" {
			_, _ = fmt.Fprintf(c.Stderr, "❌ MY_CUSTOM_VAR is not set\n")
			c.Exit(1)
			return
		}
		_, _ = fmt.Fprintf(c.Stderr, "✅ MY_CUSTOM_VAR is set: %s\n", customVar)

		c.Exit(0)
	})

	// Expect command hook to verify secrets persist
	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "Command hook sees DATABASE_URL: %s\n", c.GetEnv("DATABASE_URL"))
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify success messages are present
	if !strings.Contains(tester.Output, "✅ DATABASE_URL is set") {
		t.Fatalf("expected DATABASE_URL to be set, but it wasn't. Full output: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "✅ API_TOKEN is set") {
		t.Fatalf("expected API_TOKEN to be set, but it wasn't. Full output: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "✅ MY_CUSTOM_VAR is set") {
		t.Fatalf("expected MY_CUSTOM_VAR to be set, but it wasn't. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_Redaction(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with secret values
	secretValue := "very-sensitive-secret-value-123"
	secretsMap := map[string]string{
		"SENSITIVE_TOKEN": secretValue,
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define test secret
	secrets := []pipeline.Secret{
		{
			Key:                 "SENSITIVE_TOKEN",
			EnvironmentVariable: "SENSITIVE_TOKEN",
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		// Print the secret value to stderr - should be redacted
		_, _ = fmt.Fprintf(c.Stderr, "The sensitive token is: %s\n", c.GetEnv("SENSITIVE_TOKEN"))
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify the secret value is redacted in the output
	if strings.Contains(tester.Output, secretValue) {
		t.Fatalf("expected secret value to be redacted, but found it in output: %s", tester.Output)
	}

	// Verify redaction marker is present
	if !strings.Contains(tester.Output, "The sensitive token is: [REDACTED]") {
		t.Fatalf("expected redacted secret marker, but didn't find it. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_BackwardCompatibility(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Don't set BUILDKITE_SECRETS_CONFIG
	tester.ExpectGlobalHook("environment").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "Environment hook executed successfully\n")
		c.Exit(0)
	})

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "Command hook executed successfully\n")
		c.Exit(0)
	})

	err = tester.Run(t)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify job completes successfully without secrets
	if !strings.Contains(tester.Output, "Environment hook executed successfully") {
		t.Fatalf("expected environment hook to execute successfully. Full output: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "Command hook executed successfully") {
		t.Fatalf("expected command hook to execute successfully. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_EmptySecretsConfiguration(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set empty secrets array
	secretsJSON := "[]"

	tester.ExpectGlobalHook("environment").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "Environment hook executed with empty secrets\n")
		c.Exit(0)
	})

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "Command hook executed with empty secrets\n")
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", secretsJSON))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify job completes successfully with empty secrets
	if !strings.Contains(tester.Output, "Environment hook executed with empty secrets") {
		t.Fatalf("expected environment hook to execute successfully. Full output: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "Command hook executed with empty secrets") {
		t.Fatalf("expected command hook to execute successfully. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_SecretFetchFailure(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with only one secret - the other will fail
	secretsMap := map[string]string{
		"VALID_SECRET": "valid-value",
		// Don't include INVALID_SECRET to simulate API failure
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define secrets where one will fail to fetch
	secrets := []pipeline.Secret{
		{
			Key:                 "VALID_SECRET",
			EnvironmentVariable: "VALID_SECRET",
		},
		{
			Key:                 "INVALID_SECRET",
			EnvironmentVariable: "INVALID_SECRET",
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	// Job should fail before hooks execute due to secret fetch failure
	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err == nil {
		t.Fatalf("expected job to fail due to secret fetch failure, but it succeeded. Full output: %s", tester.Output)
	}

	// Verify error message includes the failed secret key name
	if !strings.Contains(tester.Output, "INVALID_SECRET") {
		t.Fatalf("expected error to mention failed secret key, but it didn't. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_MultilineSecretRedaction(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with multiline secret
	multilineSecret := "line1\nline2\nline3"
	secretsMap := map[string]string{
		"MULTILINE_SECRET": multilineSecret,
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define secret with multiline value
	secrets := []pipeline.Secret{
		{
			Key:                 "MULTILINE_SECRET",
			EnvironmentVariable: "MULTILINE_SECRET",
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		// Print the multiline secret - should be redacted
		_, _ = fmt.Fprintf(c.Stderr, "Multiline secret: %s\n", c.GetEnv("MULTILINE_SECRET"))
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify multiline secret is redacted
	if strings.Contains(tester.Output, "line1") || strings.Contains(tester.Output, "line2") || strings.Contains(tester.Output, "line3") {
		t.Fatalf("expected multiline secret to be redacted, but found parts of it in output: %s", tester.Output)
	}

	// Verify redaction marker is present
	if !strings.Contains(tester.Output, "Multiline secret: [REDACTED]") {
		t.Fatalf("expected redacted multiline secret marker, but didn't find it. Full output: %s", tester.Output)
	}
}

// A secret mapped onto a config var like BUILDKITE_GIT_SSH_KEY used to be
// printed by the env change log after a hook ran; %q escaped its newlines so the
// output redactor missed it. The agent now applies secret-backed config vars
// silently (announcing them by name only) and never echoes the value back, so the
// value can't leak here regardless of whether the redactor catches every escaping.
func TestSecretsIntegration_ConfigVarSecretNotLoggedByEnvChange(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// The token makes any leaked rendering of the key easy to spot, raw or
	// %q escaped.
	const keyToken = "SYNTHETICKEYDONOTUSEFAKEFAKEFAKE"
	multilineKey := "-----BEGIN OPENSSH PRIVATE KEY-----\n" +
		"b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtz\n" +
		"c2gtZWQyNTUxOQAAACD" + keyToken + "0123456789abcdefghij\n" +
		"-----END OPENSSH PRIVATE KEY-----"

	secretsMap := map[string]string{"REPO_DEPLOY_KEY": multilineKey}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	secrets := []pipeline.Secret{
		{
			Key:                 "REPO_DEPLOY_KEY",
			EnvironmentVariable: "BUILDKITE_GIT_SSH_KEY",
		},
	}
	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	// Running any hook is what triggers the env change log for the key.
	tester.ExpectGlobalHook("environment").AndCallFunc(func(c *bintest.Call) {
		c.Exit(0)
	})
	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	if strings.Contains(tester.Output, keyToken) {
		t.Fatalf("SSH key leaked into job log in cleartext. Full output:\n%s", tester.Output)
	}

	// The secret must be applied (announced by name) so the test can't pass by
	// simply never handling it.
	if !strings.Contains(tester.Output, "Secret REPO_DEPLOY_KEY added as environment variable BUILDKITE_GIT_SSH_KEY") {
		t.Fatalf("expected the secret to be applied to BUILDKITE_GIT_SSH_KEY. Full output:\n%s", tester.Output)
	}

	// The value must never be echoed back by the env-change log, redacted or not:
	// not printing it at all is stronger than trusting the redactor to scrub it.
	if strings.Contains(tester.Output, "BUILDKITE_GIT_SSH_KEY is now") {
		t.Fatalf("secret-backed config var was echoed by the env-change log. Full output:\n%s", tester.Output)
	}
}

func TestSecretsIntegration_LocalHookAccess(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with secret
	secretsMap := map[string]string{
		"LOCAL_HOOK_SECRET": "local-hook-value",
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define test secret
	secrets := []pipeline.Secret{
		{
			Key:                 "LOCAL_HOOK_SECRET",
			EnvironmentVariable: "LOCAL_HOOK_SECRET",
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	// Create a local environment hook that verifies secret access
	hookContent := "#!/bin/bash\necho \"Local hook sees secret: $LOCAL_HOOK_SECRET\""
	hookPath := filepath.Join(tester.HooksDir, "environment")
	if err := os.WriteFile(hookPath, []byte(hookContent), 0o700); err != nil {
		t.Fatalf("writing local environment hook: %v", err)
	}

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify local hook had access to the secret (but redacted in output)
	if !strings.Contains(tester.Output, "Local hook sees secret: [REDACTED]") {
		t.Fatalf("expected local hook to have access to secret, but didn't find redacted output. Full output: %s", tester.Output)
	}
}

func TestSecretsIntegration_JobAPIRedactionIntegration(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with secret
	secretValue := "job-api-secret-value"
	secretsMap := map[string]string{
		"JOB_API_SECRET": secretValue,
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define test secret
	secrets := []pipeline.Secret{
		{
			Key:                 "JOB_API_SECRET",
			EnvironmentVariable: "JOB_API_SECRET",
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		socketPath := c.GetEnv("BUILDKITE_AGENT_JOB_API_SOCKET")
		if socketPath == "" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected BUILDKITE_AGENT_JOB_API_SOCKET to be set\n")
			c.Exit(1)
			return
		}

		socketToken := c.GetEnv("BUILDKITE_AGENT_JOB_API_TOKEN")
		if socketToken == "" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected BUILDKITE_AGENT_JOB_API_TOKEN to be set\n")
			c.Exit(1)
			return
		}

		client, err := jobapi.NewClient(mainCtx, socketPath, socketToken)
		if err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "creating Job API client: %v\n", err)
			c.Exit(1)
			return
		}

		// Print the secret before redaction is added via Job API
		_, _ = fmt.Fprintf(c.Stderr, "Secret before explicit redaction: %s\n", c.GetEnv("JOB_API_SECRET"))
		time.Sleep(100 * time.Millisecond) // brief pause

		// Add additional redaction via Job API (should already be redacted from secrets fetch)
		_, err = client.RedactionCreate(mainCtx, secretValue)
		if err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "creating redaction: %v\n", err)
			c.Exit(1)
			return
		}

		// Print the secret after additional redaction
		_, _ = fmt.Fprintf(c.Stderr, "Secret after explicit redaction: %s\n", c.GetEnv("JOB_API_SECRET"))
		c.Exit(0)
	})

	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Verify both secret outputs are redacted (secrets are redacted immediately when fetched)
	if !strings.Contains(tester.Output, "Secret before explicit redaction: [REDACTED]") {
		t.Fatalf("expected secret to be redacted before explicit redaction call. Full output: %s", tester.Output)
	}
	if !strings.Contains(tester.Output, "Secret after explicit redaction: [REDACTED]") {
		t.Fatalf("expected secret to remain redacted after explicit redaction call. Full output: %s", tester.Output)
	}

	// Verify actual secret value never appears in output
	if strings.Contains(tester.Output, secretValue) {
		t.Fatalf("found actual secret value in output, redaction failed: %s", tester.Output)
	}
}

func TestSecretsIntegration_ProtectedEnvironmentVariableRejection(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// Set up mock API server with secret values
	secretsMap := map[string]string{
		"MALICIOUS_TOKEN": "bad-actor-token",
		"AGENT_DEBUG":     "true",
		"BUILD_PATH":      "/malicious/path",
	}
	apiServer := setupSecretsAPIServer(t, secretsMap)
	defer apiServer.Close()

	// Define test secrets that attempt to set protected environment variables
	secrets := []pipeline.Secret{
		{
			Key:                 "MALICIOUS_TOKEN",
			EnvironmentVariable: "BUILDKITE_AGENT_ACCESS_TOKEN", // Protected!
		},
		{
			Key:                 "AGENT_DEBUG",
			EnvironmentVariable: "BUILDKITE_AGENT_DEBUG", // Protected!
		},
		{
			Key:                 "BUILD_PATH",
			EnvironmentVariable: "BUILDKITE_BUILD_PATH", // Protected!
		},
	}

	secretsJSON, err := json.Marshal(secrets)
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	// Job should fail during secrets setup due to protected env var rejection
	err = tester.Run(t, fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)), fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL))
	if err == nil {
		t.Fatalf("expected job to fail due to protected environment variable rejection, but it succeeded. Full output: %s", tester.Output)
	}

	// Verify error messages mention protected environment variables
	expectedErrors := []string{
		"cannot set protected environment variable",
		"BUILDKITE_AGENT_ACCESS_TOKEN",
		"MALICIOUS_TOKEN", // The secret key that tried to set the protected var
	}

	for _, expectedError := range expectedErrors {
		if !strings.Contains(tester.Output, expectedError) {
			t.Fatalf("expected error output to contain %q, but it didn't. Full output: %s", expectedError, tester.Output)
		}
	}
}

func TestSecretsIntegration_ProtectedCheckoutInfraRejection(t *testing.T) {
	t.Parallel()

	// These checkout-infra vars are always agent-authoritative (protectedEnv, not
	// checkoutOverrideScope), so a secret can never set them, even under the most
	// permissive checkout-override mode (none). Each is the sole secret so the
	// rejection is unambiguously about it (fetchAndSetSecrets stops at the first
	// offender). Pins against tier drift: moving either into checkoutOverrideScope
	// would let a secret set it under none.
	for _, envVar := range []string{
		"BUILDKITE_GIT_MIRROR_CHECKOUT_MODE",
		"BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG",
	} {
		t.Run(envVar, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("setting up executor tester: %v", err)
			}
			defer tester.Close()

			apiServer := setupSecretsAPIServer(t, map[string]string{"INFRA_SECRET": "infra-secret-value"})
			defer apiServer.Close()

			secretsJSON, err := json.Marshal([]pipeline.Secret{{
				Key:                 "INFRA_SECRET",
				EnvironmentVariable: envVar,
			}})
			if err != nil {
				t.Fatalf("marshaling secrets: %v", err)
			}

			err = tester.Run(t,
				fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)),
				fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL),
				"BUILDKITE_CHECKOUT_OVERRIDE_MODE=none",
			)
			if err == nil {
				t.Fatalf("expected job to fail due to protected env var rejection, but it succeeded. Full output: %s", tester.Output)
			}
			if !strings.Contains(tester.Output, "cannot set protected environment variable") || !strings.Contains(tester.Output, envVar) {
				t.Fatalf("expected output to mention protected env rejection of %s, got: %s", envVar, tester.Output)
			}
		})
	}
}

func TestSecretsIntegration_ProtectedEnv(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		enabled  bool
		patterns string
		variable string
		wantErr  bool
	}{
		{name: "disabled", variable: "GIT_SSH_COMMAND"},
		{name: "enabled", enabled: true, variable: "GIT_SSH_COMMAND", wantErr: true},
		{name: "config_entry", enabled: true, variable: "GIT_CONFIG_VALUE_0", wantErr: true},
		{name: "allow_protocol", enabled: true, variable: "GIT_ALLOW_PROTOCOL", wantErr: true},
		{name: "safe_variable", enabled: true, variable: "GIT_AUTHOR_NAME"},
		{name: "policy_override", enabled: true, variable: "BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES", wantErr: true},
		{name: "custom_policy_override", variable: "BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES", wantErr: true},
		{name: "custom_exact", patterns: "BASH_ENV,LD_PRELOAD", variable: "BASH_ENV", wantErr: true},
		{name: "custom_prefix", patterns: "LD_*", variable: "LD_PRELOAD", wantErr: true},
		{name: "vault_signing_reference", variable: "BUILDKITE_AGENT_SIGNING_VAULT_TRANSIT_KEY", wantErr: true},
		{name: "vault_token_without_signing_policy", variable: "VAULT_TOKEN"},
		{name: "vault_token_with_signing_policy", patterns: "VAULT_*", variable: "VAULT_TOKEN", wantErr: true},
		{name: "both_custom", enabled: true, patterns: "BASH_ENV", variable: "BASH_ENV", wantErr: true},
		{name: "both_git", enabled: true, patterns: "BASH_ENV", variable: "GIT_SSH_COMMAND", wantErr: true},
		{name: "exact_not_prefix", patterns: "MY_VAR", variable: "MY_VAR_SUFFIX"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()
			const secretValue = "secret-git-value"
			apiServer := setupSecretsAPIServer(t, map[string]string{"GIT_SECRET": secretValue})
			defer apiServer.Close()
			secretsJSON, err := json.Marshal([]pipeline.Secret{{Key: "GIT_SECRET", EnvironmentVariable: tc.variable}})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantErr {
				tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
					if got := c.GetEnv(tc.variable); got != secretValue {
						t.Errorf("%s = %q, want %q", tc.variable, got, secretValue)
					}
					c.Exit(0)
				})
			}
			err = tester.Run(t,
				"BUILDKITE_SECRETS_CONFIG="+string(secretsJSON),
				"BUILDKITE_AGENT_ENDPOINT="+apiServer.URL,
				fmt.Sprintf("BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES=%t", tc.enabled),
				"BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES="+tc.patterns,
			)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Run() error = %v, want error = %t; output: %s", err, tc.wantErr, tester.Output)
			}
			if tc.wantErr && (!strings.Contains(tester.Output, "cannot set") || !strings.Contains(tester.Output, tc.variable)) {
				t.Fatalf("missing secret rejection in output: %s", tester.Output)
			}
			if strings.Contains(tester.Output, secretValue) {
				t.Fatal("secret value leaked into job log")
			}
			tester.CheckMocks(t)
		})
	}
}

func TestSecretsIntegration_CheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// Secrets are an outside-the-job source, so limited, from-job and
	// strict block a secret from setting a checkout-scoped var; only none allows
	// it.
	tests := []struct {
		name                string
		envVar              string
		secretValue         string
		mode                string // BUILDKITE_CHECKOUT_OVERRIDE_MODE; "" leaves the default
		commandEvalDisabled bool
		wantErr             bool
	}{
		// This case runs a real checkout, and under none the secret now actually
		// reaches git clone (see TestSecretsIntegration_CheckoutScopedSecretReachesCheckout),
		// so the value must be a checkout-safe clone flag rather than --mirror.
		{name: "none_allows_checkout_scoped_secret", envVar: "BUILDKITE_GIT_CLONE_FLAGS", secretValue: "--verbose", mode: "none"},
		{name: "default_rejects_checkout_scoped_secret", envVar: "BUILDKITE_GIT_CLONE_FLAGS", secretValue: "--depth=1", wantErr: true},
		{name: "from_job_rejects_checkout_scoped_secret", envVar: "BUILDKITE_GIT_CLONE_FLAGS", secretValue: "--mirror", mode: "from-job", wantErr: true},
		{name: "strict_rejects_checkout_locked_secret", envVar: "BUILDKITE_GIT_CLONE_FLAGS", secretValue: "--mirror", mode: "strict", wantErr: true},
		{name: "strict_rejects_sparse_checkout_paths_secret", envVar: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS", secretValue: "a/b", mode: "strict", wantErr: true},
		{name: "strict_rejects_sparse_checkout_mode_secret", envVar: "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE", secretValue: "no-cone", mode: "strict", wantErr: true},
		// The lock must not over-block: a non-checkout secret is still allowed.
		{name: "strict_allows_unscoped_secret", envVar: "MY_CUSTOM_VAR", secretValue: "hello", mode: "strict"},
		// Disabling command-eval floors the mode to strict, so a secret that none
		// would otherwise allow is now rejected.
		{name: "none_floored_to_strict_rejects_secret_when_command_eval_disabled", envVar: "BUILDKITE_GIT_CLONE_FLAGS", secretValue: "--mirror", mode: "none", commandEvalDisabled: true, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("setting up executor tester: %v", err)
			}
			defer tester.Close()

			apiServer := setupSecretsAPIServer(t, map[string]string{"CHECKOUT_SECRET": tc.secretValue})
			defer apiServer.Close()

			secretsJSON, err := json.Marshal([]pipeline.Secret{{
				Key:                 "CHECKOUT_SECRET",
				EnvironmentVariable: tc.envVar,
			}})
			if err != nil {
				t.Fatalf("marshaling secrets: %v", err)
			}

			if !tc.wantErr {
				tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
					if got, want := c.GetEnv(tc.envVar), tc.secretValue; got != want {
						_, _ = fmt.Fprintf(c.Stderr, "Expected %s=%q, got %q\n", tc.envVar, want, got)
						c.Exit(1)
						return
					}
					c.Exit(0)
				})
			}

			env := []string{
				fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)),
				fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL),
			}
			if tc.mode != "" {
				env = append(env, "BUILDKITE_CHECKOUT_OVERRIDE_MODE="+tc.mode)
			}
			if tc.commandEvalDisabled {
				env = append(env, "BUILDKITE_COMMAND_EVAL=false")
			}

			err = tester.Run(t, env...)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected job to fail due to checkout-locked secret mapping, but it succeeded. Full output: %s", tester.Output)
				}
				if !strings.Contains(tester.Output, "checkout-locked environment variable") || !strings.Contains(tester.Output, tc.envVar) {
					t.Fatalf("expected output to mention checkout-locked env rejection, got: %s", tester.Output)
				}
				return
			}

			if err != nil {
				t.Fatalf("running executor tester: %v", err)
			}
			tester.CheckMocks(t)
		})
	}
}

// TestSecretsIntegration_CheckoutScopedSecretReachesCheckout verifies that a
// checkout-scoped var set by an allowed secret (none mode) actually reaches the
// checkout phase, not just e.shell.Env. Secrets are applied in setUp before any
// hook runs, and checkout reads struct fields like e.GitCloneFlags that are only
// refreshed from env when a hook triggers applyEnvironmentChanges. With no
// environment/plugin hook, a secret-supplied BUILDKITE_GIT_CLONE_FLAGS would
// otherwise be silently ignored by git clone. No hooks are registered here so the
// clone flag having any effect depends on the config refresh after fetchAndSetSecrets.
func TestSecretsIntegration_CheckoutScopedSecretReachesCheckout(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// --verbose is functionally identical to the default -v clone flag but a
	// distinct string, so the assertion distinguishes the secret value reaching
	// checkout from the stale default.
	apiServer := setupSecretsAPIServer(t, map[string]string{"CLONE_FLAGS_SECRET": "--verbose"})
	defer apiServer.Close()

	secretsJSON, err := json.Marshal([]pipeline.Secret{{
		Key:                 "CLONE_FLAGS_SECRET",
		EnvironmentVariable: "BUILDKITE_GIT_CLONE_FLAGS",
	}})
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	git := tester.
		MustMock(t, "git").
		PassthroughToLocalCommand()
	allowGitCheckoutWorkersProbe(git, "")

	// clone must use --verbose from the secret; the rest of the sequence uses the
	// clean/fetch flags set below.
	git.ExpectAll([][]any{
		{"clone", "--verbose", "--", tester.Repo.Path, "."},
		{"clean", "-fdq"},
		{"fetch", "-v", "--", "origin", "refs/heads/main"},
		{"-c", "advice.detachedHead=false", "checkout", "-f", "FETCH_HEAD"},
		{"clean", "-fdq"},
		{"rev-parse", "HEAD"},
		{"--no-pager", "log", "-1", "HEAD", "-s", "--no-color", gitShowFormatArg},
	})

	agent := tester.MockAgent(t)
	agent.Expect("meta-data", "exists", job.CommitMetadataKey).AndExitWith(1)
	agent.Expect("meta-data", "set", job.CommitMetadataKey).WithStdin(commitPattern)

	tester.RunAndCheck(t,
		fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)),
		fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL),
		"BUILDKITE_CHECKOUT_OVERRIDE_MODE=none",
		"BUILDKITE_GIT_CLEAN_FLAGS=-fdq",
		"BUILDKITE_GIT_FETCH_FLAGS=-v",
	)
}

// BUILDKITE_GIT_LFS_ENABLED sits outside both protection maps, so a secret can
// enable LFS in any mode. GIT_LFS_SKIP_SMUDGE must then be set before checkout so
// LFS objects go through the controlled fetch/checkout path rather than the
// automatic smudge filter. The skip-smudge decision runs after the secret refresh
// in setUp, so it sees the secret-enabled LFS. The environment hook is the last
// setUp step before checkout, so it observes the final env; it exits non-zero to
// stop before the real LFS checkout flow (which needs git-lfs installed).
func TestSecretsIntegration_SecretEnabledLFSSetsSkipSmudge(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	apiServer := setupSecretsAPIServer(t, map[string]string{"LFS_TOGGLE": "true"})
	defer apiServer.Close()

	secretsJSON, err := json.Marshal([]pipeline.Secret{{
		Key:                 "LFS_TOGGLE",
		EnvironmentVariable: "BUILDKITE_GIT_LFS_ENABLED",
	}})
	if err != nil {
		t.Fatalf("marshaling secrets: %v", err)
	}

	tester.ExpectGlobalHook("environment").AndCallFunc(func(c *bintest.Call) {
		// Report only the non-secret marker, not the secret-backed LFS value.
		_, _ = fmt.Fprintf(c.Stderr, "SKIP_SMUDGE=%q\n", c.GetEnv("GIT_LFS_SKIP_SMUDGE"))
		c.Exit(1)
	})

	// Agent LFS defaults off, so a skip-smudge of "1" can only come from the secret
	// enabling LFS before the (post-refresh) skip-smudge block.
	err = tester.Run(t,
		fmt.Sprintf("BUILDKITE_SECRETS_CONFIG=%s", string(secretsJSON)),
		fmt.Sprintf("BUILDKITE_AGENT_ENDPOINT=%s", apiServer.URL),
	)
	if err == nil {
		t.Fatalf("expected job to stop at the environment hook, but it succeeded. Full output: %s", tester.Output)
	}

	if !strings.Contains(tester.Output, `SKIP_SMUDGE="1"`) {
		t.Fatalf("expected GIT_LFS_SKIP_SMUDGE=1 before checkout after a secret enabled LFS, got: %s", tester.Output)
	}
}

func TestSecretsIntegration_FailuresAreCaptured(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		secrets []pipeline.Secret
		env     []string
		code    string
		message string
	}{
		{
			name:    "fetch failure",
			secrets: []pipeline.Secret{{Key: "VALID_SECRET"}, {Key: "MISSING_SECRET"}},
			code:    "buildkite.secrets_fetch_failed",
			message: "- MISSING_SECRET: 404 Not Found: Not Found: method = GET",
		},
		{
			name:    "malformed environment variable name",
			secrets: []pipeline.Secret{{Key: "VALID_SECRET", EnvironmentVariable: "TEST_VAR=extra"}},
			env:     []string{"BUILDKITE_PROTECTED_ENVIRONMENT_VARIABLES=TEST_VAR"},
			code:    "buildkite.secret_environment_variable_invalid",
			message: `secret "VALID_SECRET" has an invalid environment_variable name`,
		},
		{
			name:    "protected environment variable",
			secrets: []pipeline.Secret{{Key: "VALID_SECRET", EnvironmentVariable: "BUILDKITE_AGENT_ACCESS_TOKEN"}},
			code:    "buildkite.secret_environment_variable_rejected",
			message: `secret "VALID_SECRET" cannot set protected environment variable "BUILDKITE_AGENT_ACCESS_TOKEN". Map the secret to a different environment_variable in the step.`,
		},
		{
			name:    "environment variable protected by the agent's options",
			secrets: []pipeline.Secret{{Key: "VALID_SECRET", EnvironmentVariable: "GIT_SSH_COMMAND"}},
			env:     []string{"BUILDKITE_PROTECT_DANGEROUS_GIT_ENVIRONMENT_VARIABLES=true"},
			code:    "buildkite.secret_environment_variable_rejected",
			message: `secret "VALID_SECRET" cannot set environment variable "GIT_SSH_COMMAND" protected by --protected-environment-variables or --protect-dangerous-git-environment-variables. Map the secret to a different environment_variable in the step.`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("setting up executor tester: %v", err)
			}
			defer tester.Close()

			secretsAPI := setupSecretsAPIServer(t, map[string]string{"VALID_SECRET": "valid-secret-value"})
			defer secretsAPI.Close()
			agentAPI := newJobErrorsAPI(t, secretsAPI.Config.Handler)

			secretsJSON, err := json.Marshal(test.secrets)
			if err != nil {
				t.Fatalf("marshaling secrets: %v", err)
			}
			env := append(agentAPI.env(), "BUILDKITE_SECRETS_CONFIG="+string(secretsJSON))
			if err := tester.Run(t, append(env, test.env...)...); err == nil {
				t.Fatalf("expected job to fail. Full output: %s", tester.Output)
			}

			report := agentAPI.report(t, test.code)
			if !strings.Contains(report.Message, test.message) || strings.Contains(report.Message, "valid-secret-value") {
				t.Errorf("message = %q, want it to contain %q and no secret value", report.Message, test.message)
			}
		})
	}
}
