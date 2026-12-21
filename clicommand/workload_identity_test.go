package clicommand

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/urfave/cli/v3"
)

// runAgentStart runs "agent start" against server with the given config file
// contents, environment and arguments, and returns its error.
func runAgentStart(t *testing.T, server *httptest.Server, config string, env map[string]string, args ...string) error {
	t.Helper()

	// Start from an unset credential environment. This also prevents token
	// scrubbing from re-executing the test process.
	for _, key := range []string{"BUILDKITE_AGENT_TOKEN", "BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE", "BUILDKITE_AGENT_TRUST_POLICY"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range env {
		t.Setenv(key, value)
	}

	configPath := filepath.Join(t.TempDir(), "buildkite-agent.cfg")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	// Clone the command and its flags: Run mutates both.
	cmd := *AgentStartCommand
	cmd.Flags = make([]cli.Flag, len(AgentStartCommand.Flags))
	for i, flag := range AgentStartCommand.Flags {
		copy := reflect.New(reflect.TypeOf(flag).Elem())
		copy.Elem().Set(reflect.ValueOf(flag).Elem())
		cmd.Flags[i] = copy.Interface().(cli.Flag)
	}
	app := &cli.Command{
		Name:           "buildkite-agent",
		Commands:       []*cli.Command{&cmd},
		ExitErrHandler: func(context.Context, *cli.Command, error) {},
	}
	return app.Run(t.Context(), append([]string{
		"buildkite-agent", "start",
		"--config", configPath,
		"--endpoint", server.URL,
		"--build-path", t.TempDir(),
	}, args...))
}

func TestAgentStartWorkloadIdentityCredentials(t *testing.T) {
	const trustPolicy = "urn:buildkite:agent:organization:b58a0a6a-587e-4057-bfc5-d4a68b95b3c0:trust-policy:01a23004-ccf9-7e82-b151-b097e6a7d42e"
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("header.payload.signature"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		args   []string
		env    map[string]string
		config string
		want   string
	}{
		{name: "neither", want: "missing an agent token or workload identity source"},
		{name: "both flags", args: []string{"--token", "abc", "--workload-identity-source", "file://" + tokenFile}, want: "can't use both an agent token and a workload identity source"},
		{name: "both in config", config: "token=abc\nworkload-identity-source=file://" + tokenFile, want: "can't use both an agent token and a workload identity source"},
		{name: "both in env", env: map[string]string{"BUILDKITE_AGENT_TOKEN": "file://" + tokenFile, "BUILDKITE_AGENT_WORKLOAD_IDENTITY_SOURCE": "file://" + tokenFile}, want: "can't use both an agent token and a workload identity source"},
		{name: "token config and identity flag", config: "token=xxx", args: []string{"--workload-identity-source", "file://" + tokenFile}, want: "can't use both an agent token and a workload identity source"},
		{name: "token flag and identity config", args: []string{"--token", "abc"}, config: "workload-identity-source=file://" + tokenFile, want: "can't use both an agent token and a workload identity source"},
		{name: "unknown source", args: []string{"--workload-identity-source", "azure"}, want: `use file://PATH, aws-sts or gcp-metadata`},
		{name: "empty path", args: []string{"--workload-identity-source", "file://"}, want: `file:// needs the token file's path`},
		{name: "source without trust policy", args: []string{"--workload-identity-source", "aws-sts"}, want: "needs a trust policy"},
		{name: "source with malformed trust policy", args: []string{"--workload-identity-source", "gcp-metadata", "--trust-policy", "urn:buildkite:agent:organization:abc"}, want: "isn't an agent trust policy URN"},
		{name: "trust policy with token", args: []string{"--token", "abc"}, env: map[string]string{"BUILDKITE_AGENT_TRUST_POLICY": trustPolicy}, want: "a trust policy only applies to the aws-sts and gcp-metadata"},
		{name: "trust policy with file", args: []string{"--workload-identity-source", "file://" + tokenFile}, config: "trust-policy=" + trustPolicy, want: "the token's issuer sets its audience"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer server.Close()

			err := runAgentStart(t, server, tc.config, tc.env, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// The token file is reread for each registration attempt, so a retry picks up
// a token the issuer rotated in the meantime.
func TestAgentStartWorkloadIdentityRereadsTokenFile(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("first.jwt.sig\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var auths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		attempt := len(auths)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if attempt == 1 {
			// Rotate the token, then ask the agent to retry.
			if err := os.WriteFile(tokenFile, []byte("second.jwt.sig"), 0o600); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"message":"try again"}`)
			return
		}
		// A rejected token is terminal, which ends the run.
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Invalid agent OIDC token"}`)
	}))
	defer server.Close()

	err := runAgentStart(t, server, "", nil, "--workload-identity-source", "file://"+tokenFile)
	if err == nil || !strings.Contains(err.Error(), "Invalid agent OIDC token") {
		t.Fatalf("error = %v, want the server's rejection", err)
	}

	want := []string{"Token bkawi_first.jwt.sig", "Token bkawi_second.jwt.sig"}
	if diff := cmp.Diff(want, auths); diff != "" {
		t.Errorf("Authorization headers (-want +got):\n%s", diff)
	}
}

func TestAgentStartWorkloadIdentityTokenFileErrors(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name     string
		contents string
		want     string
	}{
		{name: "missing", want: "couldn't read workload identity token"},
		{name: "empty", contents: " \n", want: "is empty"},
		{name: "prefixed", contents: "bkawi_secret.jwt.sig", want: "write the issuer's JWT unchanged"},
		{name: "oversized", contents: strings.Repeat("s", maxTokenFileSize+1), want: "larger than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name)
			if tc.contents != "" {
				if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer server.Close()

			err := runAgentStart(t, server, "", nil, "--workload-identity-source", "file://"+path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "sss") {
				t.Errorf("error %q includes the token file's contents", err)
			}
		})
	}
}
