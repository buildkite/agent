package clicommand

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/buildkite/agent/v4/api"
)

// Regression test for https://linear.app/buildkite/issue/A-1899. urfave/cli
// v3.11.0 trimmed leading/trailing whitespace from positional arguments
// (fixed upstream in urfave/cli#2423, released in v3.12.0), so
// `meta-data set key $'\n* item\n'` would post a value of "* item". The
// value must reach the Agent API byte for byte.
func TestMetaDataSetCommandPreservesValueWhitespace(t *testing.T) {
	var mu sync.Mutex
	var posted api.MetaData
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.RequestURI() != "/jobs/jobid/data/set" {
			t.Errorf("unexpected HTTP request: %s %v", req.Method, req.URL.RequestURI())
		}
		var metaData api.MetaData
		if err := json.NewDecoder(req.Body).Decode(&metaData); err != nil {
			t.Errorf("decoding posted meta-data: %v", err)
		}
		mu.Lock()
		posted = metaData
		mu.Unlock()
		_, _ = rw.Write([]byte(`{}`))
	}))
	defer server.Close()

	args := []string{
		"set",
		"key",
		"\n* item one\n",
		"--agent-access-token", "agentaccesstoken",
		"--endpoint", server.URL,
		"--job", "jobid",
	}

	// Run a copy of the command: urfave/cli mutates the command on Run
	// (adding a generated help subcommand/flag), which would pollute the
	// shared MetaDataSetCommand that the command registry and structural
	// tests use.
	cmd := *MetaDataSetCommand
	if err := cmd.Run(t.Context(), args); err != nil {
		t.Fatalf("MetaDataSetCommand.Run(%q) error = %v", args, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if posted.Value != "\n* item one\n" {
		t.Errorf("posted meta-data value = %q, want %q", posted.Value, "\n* item one\n")
	}
	if posted.Key != "key" {
		t.Errorf("posted meta-data key = %q, want %q", posted.Key, "key")
	}
}

// The command must still reject whitespace-only values, which carry no data.
func TestMetaDataSetCommandRejectsWhitespaceOnlyValue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected HTTP request: %s %v", req.Method, req.URL.RequestURI())
	}))
	defer server.Close()

	args := []string{
		"set",
		"key",
		"  \n\t  ",
		"--agent-access-token", "agentaccesstoken",
		"--endpoint", server.URL,
		"--job", "jobid",
	}

	// Run a copy of the command, see TestMetaDataSetCommandPreservesValueWhitespace.
	cmd := *MetaDataSetCommand
	err := cmd.Run(t.Context(), args)
	if err == nil {
		t.Errorf("MetaDataSetCommand.Run(%q) = nil error, want whitespace-only value error", args)
	}
}

// Regression test for https://linear.app/buildkite/issue/A-2448. Since the
// move to urfave/cli v3, a value starting with "-" is parsed as a flag, so
// `meta-data set key -c` fails. The documented workarounds are "--" and stdin.
func TestMetaDataSetCommandDashPrefixedValue(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		stdin   string
		wantErr string
	}{
		{
			name: "after double dash",
			args: []string{"set", "key", "--job", "jobid", "--", "-c"},
		},
		{
			name:  "from stdin",
			args:  []string{"set", "key", "--job", "jobid"},
			stdin: "-c",
		},
		{
			// Not a supported form; pinned so any future parser change is visible.
			name:    "bare",
			args:    []string{"set", "key", "-c", "--job", "jobid"},
			wantErr: "flag provided but not defined: -c",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posted api.MetaData
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				var metaData api.MetaData
				if err := json.NewDecoder(req.Body).Decode(&metaData); err != nil {
					t.Errorf("decoding posted meta-data: %v", err)
				}
				mu.Lock()
				posted = metaData
				mu.Unlock()
				_, _ = rw.Write([]byte(`{}`))
			}))
			defer server.Close()

			if tc.stdin != "" {
				stdin, err := os.CreateTemp(t.TempDir(), "stdin")
				if err != nil {
					t.Fatalf("os.CreateTemp() error = %v", err)
				}
				if _, err := stdin.WriteString(tc.stdin); err != nil {
					t.Fatalf("stdin.WriteString() error = %v", err)
				}
				if _, err := stdin.Seek(0, io.SeekStart); err != nil {
					t.Fatalf("stdin.Seek() error = %v", err)
				}
				oldStdin := os.Stdin
				os.Stdin = stdin
				t.Cleanup(func() {
					os.Stdin = oldStdin
					_ = stdin.Close()
				})
			}

			// Global options go before the key, so they also precede any "--".
			args := append([]string{
				tc.args[0],
				"--agent-access-token", "agentaccesstoken",
				"--endpoint", server.URL,
			}, tc.args[1:]...)

			// Run a copy of the command, see TestMetaDataSetCommandPreservesValueWhitespace.
			cmd := *MetaDataSetCommand
			cmd.Writer, cmd.ErrWriter = io.Discard, io.Discard // usage errors print help
			err := cmd.Run(t.Context(), args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("MetaDataSetCommand.Run(%q) error = %v, want error containing %q", args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("MetaDataSetCommand.Run(%q) error = %v", args, err)
			}

			mu.Lock()
			defer mu.Unlock()
			if posted.Key != "key" || posted.Value != "-c" {
				t.Errorf("posted meta-data = {Key: %q, Value: %q}, want {Key: %q, Value: %q}", posted.Key, posted.Value, "key", "-c")
			}
		})
	}
}
