package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"testing"

	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/bintest/v3"
)

func TestBootstrapRunsJobAPI(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
		socketPath := c.GetEnv("BUILDKITE_AGENT_JOB_API_SOCKET")
		if socketPath == "" {
			t.Errorf("Expected BUILDKITE_AGENT_JOB_API_SOCKET to be set")
			c.Exit(1)
			return
		}

		socketToken := c.GetEnv("BUILDKITE_AGENT_JOB_API_TOKEN")
		if socketToken == "" {
			t.Errorf("Expected BUILDKITE_AGENT_JOB_API_TOKEN to be set")
			c.Exit(1)
			return
		}

		client := &http.Client{
			Transport: &http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return net.Dial("unix", socketPath)
				},
			},
		}

		req, err := http.NewRequest(http.MethodGet, "http://job-executor/api/current-job/v0/env", nil)
		if err != nil {
			t.Errorf("creating request: %v", err)
			c.Exit(1)
			return
		}

		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", socketToken))

		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("sending request: %v", err)
			c.Exit(1)
			return
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Errorf("expected status 200, got %d, body: %s", resp.StatusCode, body)
			c.Exit(1)
			return
		}

		var envResp jobapi.EnvGetResponse
		err = json.NewDecoder(resp.Body).Decode(&envResp)
		if err != nil {
			t.Errorf("decoding env get response: %v", err)
			c.Exit(1)
			return
		}

		for name, val := range envResp.Env {
			// Skip GIT_SSH_COMMAND, since it is modified by the executor
			if name == "GIT_SSH_COMMAND" {
				continue
			}
			if val != c.GetEnv(name) {
				t.Errorf("expected c.GetEnv(%q) = %s, got %s", name, c.GetEnv(name), val)
				c.Exit(1)
				return
			}
		}

		mtn := "chimborazo"
		b, err := json.Marshal(jobapi.EnvUpdateRequest{Env: map[string]string{"MOUNTAIN": mtn}})
		if err != nil {
			t.Errorf("marshaling env update request: %v", err)
			c.Exit(1)
			return
		}

		req, err = http.NewRequest(http.MethodPatch, "http://job-executor/api/current-job/v0/env", bytes.NewBuffer(b))
		if err != nil {
			t.Errorf("creating patch request: %v", err)
			c.Exit(1)
			return
		}

		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", socketToken))
		resp, err = client.Do(req)
		if err != nil {
			t.Errorf("sending patch request: %v", err)
			c.Exit(1)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Errorf("expected status 200, got %d, body: %s", resp.StatusCode, body)
			c.Exit(1)
			return
		}

		var patchResp jobapi.EnvUpdateResponse
		err = json.NewDecoder(resp.Body).Decode(&patchResp)
		if err != nil {
			t.Errorf("decoding env get response: %v", err)
			c.Exit(1)
			return
		}

		if patchResp.Added[0] != "MOUNTAIN" {
			t.Errorf("expected patchResp.Added[0] = %q, got %s", mtn, patchResp.Added[0])
			c.Exit(1)
			return
		}

		c.Exit(0)
	})

	tester.ExpectGlobalHook("post-command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got, want := c.GetEnv("MOUNTAIN"), "chimborazo"; got != want {
			_, _ = fmt.Fprintf(c.Stderr, "MOUNTAIN = %q, want %q\n", got, want)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t)
}

func TestCacheSavesRunAfterSuccessfulCommand(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		commandExit int
		dirRemoved  bool
		wantSave    bool
	}{
		{name: "command succeeds", commandExit: 0, wantSave: true},
		{name: "command fails", commandExit: 1, wantSave: false},
		{name: "save directory removed", commandExit: 0, dirRemoved: true, wantSave: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			saveDir := t.TempDir()
			tester.ExpectGlobalHook("pre-command").Once().AndCallFunc(func(c *bintest.Call) {
				client, err := jobapi.NewClient(mainCtx, c.GetEnv("BUILDKITE_AGENT_JOB_API_SOCKET"), c.GetEnv("BUILDKITE_AGENT_JOB_API_TOKEN"))
				if err == nil {
					err = client.CacheSaveCreate(mainCtx, saveDir, []string{"--name", "go_modules"}, map[string]string{"CACHE_VERSION": "v1"})
				}
				if err != nil {
					t.Errorf("CacheSaveCreate() error = %v", err)
					c.Exit(1)
					return
				}
				c.Exit(0)
			})
			tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
				if tt.dirRemoved {
					if err := os.Remove(saveDir); err != nil {
						t.Errorf("os.Remove(saveDir) = %v", err)
					}
				}
				c.Exit(tt.commandExit)
			})

			agent := tester.MockAgent(t)
			agent.Expect("meta-data", "exists", job.CommitMetadataKey).Optionally().AndExitWith(0)
			save := agent.Expect("cache", "save", "--name", "go_modules")
			if tt.wantSave {
				save.Once().AndCallFunc(func(c *bintest.Call) {
					if c.Dir != saveDir {
						t.Errorf("cache save ran in %q, want %q", c.Dir, saveDir)
					}
					if got := c.GetEnv("CACHE_VERSION"); got != "v1" {
						t.Errorf("cache save ran with CACHE_VERSION=%q, want %q", got, "v1")
					}
					c.Exit(0)
				})
			} else {
				save.NotCalled()
			}

			err = tester.Run(t)
			if got := tt.commandExit != 0; (err != nil) != got {
				t.Fatalf("tester.Run() error = %v, want error %t", err, got)
			}
			tester.CheckMocks(t)
		})
	}
}
