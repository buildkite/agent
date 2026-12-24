package clicommand

import (
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
)

func TestEnvUnsetStdin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		format    string
		input     string
		wantUnset []string
		wantErr   bool
	}{
		{name: "multiline JSON array", format: "json", input: "[\n  \"LLAMA\",\n  \"ALPACA\"\n]\n", wantUnset: []string{"ALPACA", "LLAMA"}},
		{name: "one JSON array per line", format: "json", input: "[\"LLAMA\"]\n[\"ALPACA\"]\n", wantUnset: []string{"ALPACA", "LLAMA"}},
		{name: "plain", format: "plain", input: "LLAMA\nALPACA\n", wantUnset: []string{"ALPACA", "LLAMA"}},
		{name: "malformed JSON", format: "json", input: "[\"LLAMA\"]\n[", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobEnv := env.FromMap(map[string]string{"LLAMA": "Kuzco", "ALPACA": "Geronimo", "VICUNA": "Ingrid"})
			setupEnvCommandTest(t, tc.input, jobEnv)

			cmd := *EnvUnsetCommand
			err := cmd.Run(t.Context(), []string{"unset", "--input-format=" + tc.format, "--output-format=quiet", "-"})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "couldn't parse input") {
					t.Fatalf("env unset error = %v, want parse error", err)
				}
				if len(jobEnv.Dump()) != 3 {
					t.Errorf("env after failed unset = %v, want no variables unset", jobEnv.Dump())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var unset []string
			for _, name := range []string{"ALPACA", "LLAMA", "VICUNA"} {
				if _, exists := jobEnv.Get(name); !exists {
					unset = append(unset, name)
				}
			}
			if !slices.Equal(unset, tc.wantUnset) {
				t.Errorf("unset variables = %v, want %v", unset, tc.wantUnset)
			}
		})
	}
}

func TestEnvUnsetInvalidInputFormat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		args  []string
	}{
		{name: "direct arg", args: []string{"unset", "--input-format=yaml", "LLAMA"}},
		{name: "stdin", input: "LLAMA\n", args: []string{"unset", "--input-format=yaml", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobEnv := env.FromMap(map[string]string{"LLAMA": "Kuzco"})
			setupEnvCommandTest(t, tc.input, jobEnv)

			cmd := *EnvUnsetCommand
			err := cmd.Run(t.Context(), tc.args)
			if err == nil || !strings.Contains(err.Error(), `invalid input format "yaml"`) {
				t.Fatalf("env unset error = %v, want invalid input format error", err)
			}
			if _, exists := jobEnv.Get("LLAMA"); !exists {
				t.Error("LLAMA was unset despite invalid input format")
			}
		})
	}
}

func TestEnvUnsetInvalidOutputFormat(t *testing.T) {
	jobEnv := env.FromMap(map[string]string{"LLAMA": "Kuzco"})
	setupEnvCommandTest(t, "", jobEnv)

	cmd := *EnvUnsetCommand
	err := cmd.Run(t.Context(), []string{"unset", "--output-format=invalido", "LLAMA"})
	if err == nil || err.Error() != `invalid output format "invalido"` {
		t.Fatalf("env unset error = %v; want invalid output format error", err)
	}
	if _, exists := jobEnv.Get("LLAMA"); !exists {
		t.Error("LLAMA was unset despite invalid output format")
	}
}
