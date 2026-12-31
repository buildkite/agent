package clicommand

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/replacer"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/jobapi"
)

// setupEnvCommandTest replaces os.Stdin with input and starts a Job API
// server for jobEnv that env commands in the test connect to.
func setupEnvCommandTest(t *testing.T, input string, jobEnv *env.Environment) *jobapi.Server {
	t.Helper()

	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close() })
	if _, err := stdin.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	originalStdin := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() { os.Stdin = originalStdin })

	socketPath, err := jobapi.NewSocketPath(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	redactors := replacer.NewMux(redact.New(io.Discard, nil))
	server, token, err := jobapi.NewServer(shell.TestingLogger{T: t}, socketPath, jobEnv, redactors)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", socketPath)
	t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", token)
	return server
}

func TestEnvSetStdin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		format  string
		input   string
		wantErr bool
	}{
		{name: "multiline JSON", format: "json", input: "{\n  \"ALPACA\": \"Geronimo\"\n}\n"},
		{name: "one-line JSON", format: "json", input: "{\"ALPACA\":\"Geronimo\"}\n"},
		{name: "one JSON object per line", format: "json", input: "{\"ALPACA\":\"old\"}\n{\"ALPACA\":\"Geronimo\"}\n"},
		{name: "plain", format: "plain", input: "LLAMA=Kuzco\nALPACA=Geronimo\n"},
		{name: "malformed JSON", format: "json", input: "{\"ALPACA\":\"Geronimo\"}\n{", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobEnv := env.New()
			setupEnvCommandTest(t, tc.input, jobEnv)

			cmd := *EnvSetCommand
			err := cmd.Run(t.Context(), []string{"set", "--input-format=" + tc.format, "--output-format=quiet", "-"})
			got, exists := jobEnv.Get("ALPACA")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "couldn't parse input") || exists {
					t.Fatalf("env set error = %v, ALPACA present = %t; want parse error and no update", err, exists)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !exists || got != "Geronimo" {
				t.Errorf("ALPACA = %q, present = %t; want Geronimo", got, exists)
			}
		})
	}
}

func TestEnvSetOutputFormat(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		jobEnv := env.New()
		setupEnvCommandTest(t, "", jobEnv)

		cmd := *EnvSetCommand
		err := cmd.Run(t.Context(), []string{"set", "--output-format=invalido", "TEST_VAR=value"})
		if err == nil || err.Error() != `invalid output format "invalido"` {
			t.Fatalf("env set error = %v; want invalid output format error", err)
		}
		if got, exists := jobEnv.Get("TEST_VAR"); exists {
			t.Errorf("TEST_VAR = %q; want it to remain unset", got)
		}
	})

	t.Run("quiet", func(t *testing.T) {
		jobEnv := env.New()
		setupEnvCommandTest(t, "", jobEnv)

		cmd := *EnvSetCommand
		if err := cmd.Run(t.Context(), []string{"set", "--output-format=quiet", "TEST_VAR=value"}); err != nil {
			t.Fatal(err)
		}
		if got, exists := jobEnv.Get("TEST_VAR"); !exists || got != "value" {
			t.Errorf("TEST_VAR = %q, present = %t; want value", got, exists)
		}
	})
}
