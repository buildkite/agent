package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/buildkite/agent/v4/api"
	agentedgev1 "github.com/buildkite/agent/v4/api/proto/gen"
	"github.com/buildkite/agent/v4/core"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/agent/v4/metrics"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

var dummyBootstrap = "/bin/sh -c true"

func init() {
	if runtime.GOOS == "windows" {
		dummyBootstrap = "cmd.exe /c VER>NUL"
	}
}

func TestDisconnect(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/disconnect":
			rw.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(rw, `{"id": "fakeuuid", "connection_state": "disconnected"}`)
		default:
			t.Errorf("Unknown endpoint %s %s", req.Method, req.URL.Path)
			http.Error(rw, "Not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewBuffer()
	client := &core.Client{
		APIClient: apiClient,
		Logger:    l,
		RetrySleepFunc: func(time.Duration) {
			t.Errorf("unexpected retrier sleep")
		},
	}

	worker := &AgentWorker{
		logger:                 l,
		agent:                  nil,
		apiClient:              apiClient,
		client:                 client,
		agentConfiguration:     AgentConfiguration{},
		reportGracefulStopDone: make(chan struct{}),
	}

	err := worker.Disconnect(t.Context())
	if err != nil {
		t.Fatalf("worker.Disconnect(t.Context()) error = %v, want nil", err)
	}

	if diff := cmp.Diff(l.Messages, []string{"[info] Disconnecting...", "[info] Disconnected"}); diff != "" {
		t.Errorf("l.Messages diff (-got +want):\n%s", diff)
	}
}

func TestDisconnectRetry(t *testing.T) {
	t.Parallel()

	tries := 0
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/disconnect":
			if tries < 2 { // three failures before success
				rw.WriteHeader(http.StatusInternalServerError)
				tries++
			} else {
				rw.WriteHeader(http.StatusOK)
				fmt.Fprintf(rw, `{"id": "fakeuuid", "connection_state": "disconnected"}`) //nolint:errcheck // The test should still fail
			}
		default:
			t.Errorf("Unknown endpoint %s %s", req.Method, req.URL.Path)
			http.Error(rw, "Not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewBuffer()
	retrySleeps := make([]time.Duration, 0)
	retrySleepFunc := func(d time.Duration) {
		retrySleeps = append(retrySleeps, d)
	}
	client := &core.Client{
		APIClient:      apiClient,
		Logger:         l,
		RetrySleepFunc: retrySleepFunc,
	}

	worker := &AgentWorker{
		logger:                 l,
		agent:                  nil,
		apiClient:              apiClient,
		client:                 client,
		agentConfiguration:     AgentConfiguration{},
		reportGracefulStopDone: make(chan struct{}),
	}

	err := worker.Disconnect(t.Context())
	if err != nil {
		t.Errorf("worker.Disconnect(t.Context()) error = %v, want nil", err)
	}

	// 2 failed attempts sleep 1 second each
	if diff := cmp.Diff(retrySleeps, []time.Duration{1 * time.Second, 1 * time.Second}); diff != "" {
		t.Errorf("retrySleeps diff (-got +want):\n%s", diff)
	}

	if got, want := len(l.Messages), 4; got != want {
		t.Fatalf("len(l.Messages) = %d, want %d", got, want)
	}
	if got, want := l.Messages[0], "[info] Disconnecting..."; got != want {
		t.Errorf("l.Messages[0] = %q, want %q", got, want)
	}
	if got, want := l.Messages[1], regexp.MustCompile(`\[warn\] POST http.*/disconnect: 500 Internal Server Error \(Attempt 1/4`); !want.MatchString(got) {
		t.Errorf("l.Messages[1] = %q, want string matching %v", got, want)
	}
	if got, want := l.Messages[2], regexp.MustCompile(`\[warn\] POST http.*/disconnect: 500 Internal Server Error \(Attempt 2/4`); !want.MatchString(got) {
		t.Errorf("l.Messages[2] = %q, want string matching %v", got, want)
	}
	if got, want := l.Messages[3], "[info] Disconnected"; got != want {
		t.Errorf("l.Messages[3] = %q, want %q", got, want)
	}
}

func TestAcquireJobReturnsWrappedError_WhenServerResponds422(t *testing.T) {
	t.Parallel()

	jobID := "some-uuid"

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case fmt.Sprintf("/jobs/%s/acquire", jobID):
			rw.WriteHeader(http.StatusUnprocessableEntity)
			return

		default:
			http.Error(rw, "Not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	worker := &AgentWorker{
		logger:    logger.Discard,
		agent:     nil,
		apiClient: apiClient,
		client: &core.Client{
			APIClient: apiClient,
			Logger:    logger.Discard,
		},
		agentConfiguration: AgentConfiguration{},
	}

	err := worker.AcquireAndRunJob(t.Context(), jobID)
	if !errors.Is(err, core.ErrJobAcquisitionRejected) {
		t.Fatalf("expected worker.AcquireAndRunJob(%q) = core.ErrJobAcquisitionRejected, got %v", jobID, err)
	}
}

func TestAcquireAndRunJobWaiting(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/jobs/waitinguuid/acquire":
			if req.Header.Get("X-Buildkite-Lock-Acquire-Job") != "1" {
				http.Error(rw, "Expected X-Buildkite-Lock-Acquire-Job to be set to 1", http.StatusUnprocessableEntity)
				return
			}

			backoff_seq, err := strconv.ParseFloat(req.Header.Get("X-Buildkite-Backoff-Sequence"), 64)
			if err != nil {
				backoff_seq = 0
			}
			delay := math.Pow(2, backoff_seq)

			rw.Header().Set("Retry-After", fmt.Sprintf("%f", delay))
			rw.WriteHeader(http.StatusLocked)
			_, _ = fmt.Fprintf(rw, `{"message": "Job waitinguuid is not yet eligible to be assigned"}`)
		default:
			http.Error(rw, "Not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	retrySleeps := []time.Duration{}
	retrySleepFunc := func(d time.Duration) {
		retrySleeps = append(retrySleeps, d)
	}
	client := &core.Client{
		APIClient:      apiClient,
		Logger:         logger.Discard,
		RetrySleepFunc: retrySleepFunc,
	}

	worker := &AgentWorker{
		logger:             logger.Discard,
		agent:              nil,
		apiClient:          apiClient,
		client:             client,
		agentConfiguration: AgentConfiguration{},
	}

	err := worker.AcquireAndRunJob(t.Context(), "waitinguuid")
	if want := "423"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("worker.AcquireAndRunJob(t.Context(), %q) error = %v, want error containing %q", "waitinguuid", err, want)
	}

	if !errors.Is(err, core.ErrJobLocked) {
		t.Fatalf("expected worker.AcquireAndRunJob(%q) = core.ErrJobLocked, got %v", "waitinguuid", err)
	}

	// the last Retry-After is not recorded as the retries loop exits before using it
	expectedSleeps := make([]time.Duration, 0, 6)
	for d := 1; d <= 1<<5; d *= 2 {
		expectedSleeps = append(expectedSleeps, time.Duration(d)*time.Second)
	}
	if diff := cmp.Diff(retrySleeps, expectedSleeps); diff != "" {
		t.Errorf("retrySleeps diff (-got +want):\n%s", diff)
	}
}

func TestAgentWorker_Start_AcquireJob_JobAcquisitionRejected(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/jobs/waitinguuid/acquire":
			if req.Header.Get("X-Buildkite-Lock-Acquire-Job") != "1" {
				http.Error(rw, "Expected X-Buildkite-Lock-Acquire-Job to be set to 1", http.StatusUnprocessableEntity)
				return
			}

			rw.WriteHeader(http.StatusUnprocessableEntity)
		default:
			http.Error(rw, "Not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	// Pre-register the agent.
	const agentSessionToken = "alpacas"

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	jobToken := uuid.New().String()
	jobID := "waitinguuid"
	job := &FakeJob{
		Job: &api.Job{
			ID:                 jobID,
			Token:              jobToken,
			ChunksMaxSizeBytes: 1024,
			Env: map[string]string{
				"BUILDKITE_COMMAND": "echo echo",
			},
		},
	}

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript: "./dummy_bootstrap.sh",
				BuildPath:       filepath.Join(os.TempDir(), t.Name(), "build"),
				HooksPath:       filepath.Join(os.TempDir(), t.Name(), "hooks"),
				AcquireJob:      job.Job.ID,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	// we expect the worker to try to acquire the job, but fail with ErrJobAcquisitionRejected
	// because the server returns a 422 Unprocessable Entity.
	err := worker.Start(t.Context(), nil)
	if !errors.Is(err, core.ErrJobAcquisitionRejected) {
		t.Fatalf("expected worker.AcquireAndRunJob(%q) = core.ErrJobAcquisitionRejected, got %v", jobID, err)
	}
}

func TestAgentWorker_Start_AcquireJob_Pause_Unpause(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer()
	defer server.Close()

	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo echo",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			return api.Ping{
				Action:  "pause",
				Message: "Agent is now paused",
			}, nil

		case 1:
			return api.Ping{}, nil // now idle

		default:
			return api.Ping{}, errors.New("too many pings")
		}
	}

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript: dummyBootstrap,
				BuildPath:       buildPath,
				HooksPath:       hooksPath,
				AcquireJob:      job.Job.ID,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 2; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
	if got, want := job.State, JobStateFinished; got != want {
		t.Errorf("job.State = %q, want %q", got, want)
	}
}

func TestAgentWorker_DisconnectAfterJob_Start_Pause_Unpause(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer()
	defer server.Close()

	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo echo",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			return api.Ping{
				Job: job.Job,
			}, nil

		case 1:
			return api.Ping{
				Action:  "pause",
				Message: "Agent is now paused",
			}, nil

		case 2:
			return api.Ping{}, nil // now idle

		default:
			return api.Ping{}, errors.New("too many pings")
		}
	}

	server.Assign(agent, job)

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       "alpacas",
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript:    dummyBootstrap,
				BuildPath:          buildPath,
				HooksPath:          hooksPath,
				DisconnectAfterJob: true,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 3; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
	if got, want := agent.IgnoreInDispatches, true; got != want {
		t.Errorf("agent.IgnoreInDispatches = %t, want %t", got, want)
	}
	if got, want := job.State, JobStateFinished; got != want {
		t.Errorf("job.State = %q, want %q", got, want)
	}
}

func TestAgentWorker_DisconnectAfterUptime(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer()
	defer server.Close()

	// Create a job that the agent could potentially accept
	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo hello",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)

	pingCount := 0
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		pingCount++
		// Always offer the job to test that the agent stops accepting jobs after max lifetime
		return api.Ping{
			Job: job.Job,
		}, nil
	}

	server.Assign(agent, job)

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript:       dummyBootstrap,
				BuildPath:             buildPath,
				HooksPath:             hooksPath,
				DisconnectAfterUptime: 1 * time.Second, // max uptime
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	// Record start time
	startTime := time.Now()

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	// Check that the agent disconnected after approximately 1 second
	elapsed := time.Since(startTime)
	if elapsed < 900*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("Agent should have disconnected after ~1 second, but took %v", elapsed)
	}

	// The agent may not get around to pinging before the uptime is exceeded.
	// The important thing is that the agent disconnected properly with the
	// uptime check, which we verified above.
}

func TestAgentWorker_SetEndpointDuringRegistration(t *testing.T) {
	// The registration request is made in clicommand.AgentStartCommand, and the response
	// is passed into agent.NewAgentWorker(...), so we'll just test the response handling.
	t.Parallel()

	server := NewFakeAPIServer()
	defer server.Close()
	targetEndpoint := server.URL

	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			t.Log("server ping: disconnect")
			return api.Ping{Action: "disconnect"}, nil
		default:
			return api.Ping{}, errors.New("too many pings")
		}
	}

	// Create a listener without an HTTP server; hitting this would cause a network error/timeout.
	// This is a bit neater than using a random host/port and hoping nothing is listening on it.
	registrationServer, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("creating broken endpoint listener: %v", err)
	}
	defer registrationServer.Close() //nolint:errcheck // Best-effort cleanup
	registrationEndpoint := fmt.Sprintf("http://%s/", registrationServer.Addr())

	// Create API client with the _old_ endpoint that it would have used for registration,
	// but that it should not connect to again.
	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: registrationEndpoint, // should not be connected to again
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          targetEndpoint, // should be used from now on
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient, // at this stage, apiClient still has the old register endpoint
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 1; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_UpdateEndpointDuringPing(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	// the first endpoint, to be redirected from
	endpointA := NewFakeAPIServer()
	defer endpointA.Close()
	agentA := endpointA.AddAgent(agentSessionToken)

	// the second endpoint, to be redirected to
	endpointB := NewFakeAPIServer()
	defer endpointB.Close()
	agentB := endpointB.AddAgent(agentSessionToken)

	pingSequence := []string{}

	agentA.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agentA.Pings {
		case 0:
			pingSequence = append(pingSequence, "A")
			t.Log("endpointA ping: idle")
			return api.Ping{Action: "idle"}, nil

		case 1:
			pingSequence = append(pingSequence, "A")
			endpoint := endpointB.URL
			t.Logf("endpointA ping: idle, Endpoint: %s (endpointB)", endpoint)
			return api.Ping{Action: "idle", Endpoint: endpoint}, nil

		default:
			return api.Ping{}, fmt.Errorf("endpointA unexpected ping #%d", agentA.Pings)
		}
	}

	agentB.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agentB.Pings {
		case 0:
			pingSequence = append(pingSequence, "B")
			t.Log("endpointB ping: idle")
			return api.Ping{Action: "idle"}, nil

		case 1:
			pingSequence = append(pingSequence, "B")
			t.Log("endpointB ping: disconnect")
			return api.Ping{Action: "disconnect"}, nil

		default:
			return api.Ping{}, fmt.Errorf("endpointB unexpected ping #%d", agentB.Pings)
		}
	}

	// start on endpointA, expect to be redirected to endpointB
	endpoint := endpointA.URL

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       "alpacas",
			Endpoint:          endpoint,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(l, api.Config{
			Endpoint: endpoint,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	want, got := []string{"A", "A", "B", "B"}, pingSequence
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unexpected ping sequence (-want +got):\n%s", diff)
	}
}

type redirectTransport struct {
	t       *testing.T
	probing chan struct{}
}

func (tr redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close() //nolint:errcheck // Test request body.
	}
	body := `{}`
	switch req.URL.String() {
	case "https://a.test/ping":
		body = `{"endpoint":"https://b.test"}`
	case "https://b.test/ping":
		close(tr.probing)
	default:
		if req.URL.Host != "b.test" {
			tr.t.Errorf("request after redirect went to %s", req.URL)
		}
		if strings.HasSuffix(req.URL.Path, "/StreamPings") {
			return nil, errors.New("stream unavailable")
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestAgentWorker_UpdateEndpointDuringPing_ConcurrentRequests(t *testing.T) {
	t.Parallel()

	for _, request := range []string{"heartbeat", "stop", "stream"} {
		t.Run(request, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				probing := make(chan struct{})
				client := api.NewClient(logger.Discard, api.Config{HTTPClient: &http.Client{Transport: redirectTransport{t, probing}}})
				reg := &api.AgentRegisterResponse{Endpoint: "https://a.test"}
				worker := NewAgentWorker(logger.Discard, reg, nil, client, AgentWorkerConfig{})
				ctx := t.Context()
				go func() {
					if _, _, err := worker.Ping(ctx); err != nil {
						t.Errorf("Ping: %v", err)
					}
				}()
				select {
				case <-probing:
				case <-time.After(time.Second):
					t.Fatal("Ping did not probe the new endpoint")
				}
				// Virtual time advances only when Ping has finished, but unlike
				// waiting for its return, Sleep creates no happens-before edge.
				time.Sleep(time.Millisecond)
				switch request {
				case "heartbeat":
					if err := worker.Heartbeat(ctx); err != nil {
						t.Errorf("Heartbeat: %v", err)
					}
				case "stop":
					worker.reportGracefulStopToAPI()
				case "stream":
					state := streamLoopState{AgentWorker: worker, setStat: func(string) {}, outCh: make(chan actionMessage, 1)}
					if err := state.startStream(ctx, ctx); err != nil {
						t.Errorf("startStream: %v", err)
					}
				}
			})
		})
	}
}

func TestAgentWorker_UpdateEndpointDuringPing_FailAndRevert(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	// A working endpoint for the original ping
	endpointA := NewFakeAPIServer()
	defer endpointA.Close()

	// A broken endpoint, to redirect the ping to
	endpointB, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("creating broken endpoint listener: %v", err)
	}
	defer endpointB.Close() //nolint:errcheck // Best-effort cleanup

	agent := endpointA.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			t.Log("endpointA ping: idle")
			return api.Ping{Action: "idle"}, nil

		case 1:
			endpoint := fmt.Sprintf("http://%s/v3", endpointB.Addr().String())
			t.Logf("endpointA ping: idle, Endpoint: %s (endpointB; broken)", endpoint)
			return api.Ping{Action: "idle", Endpoint: endpoint}, nil

		case 2:
			t.Log("endpointA ping: idle")
			return api.Ping{Action: "idle"}, nil

		case 3:
			t.Log("endpointA ping: disconnect")
			return api.Ping{Action: "disconnect"}, nil

		default:
			return api.Ping{}, fmt.Errorf("endpointA unexpected ping #%d", agent.Pings)
		}
	}

	// start on endpointA, expect to be redirected to endpointB
	endpoint := endpointA.URL

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       "alpacas",
			Endpoint:          endpoint,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(l, api.Config{
			Endpoint: endpoint,
			Token:    "llamas",
			Timeout:  10 * time.Millisecond,
		}),
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 4; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_SetRequestHeadersDuringRegistration(t *testing.T) {
	t.Parallel()

	const headerKey = "Buildkite-Hello"
	const headerValue = "world"

	const agentSessionToken = "alpacas"
	server := NewFakeAPIServer()
	defer server.Close()
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(req *http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			if want, got := headerValue, req.Header.Get(headerKey); want != got {
				t.Errorf("req.Header.Get(%q) = %q, wanted %q", headerKey, got, want)
			}
			t.Log("server ping: disconnect")
			return api.Ping{Action: "disconnect"}, nil
		default:
			return api.Ping{}, fmt.Errorf("unexpected ping #%d", agent.Pings)
		}
	}
	server.AddRegistration("llamas", &api.AgentRegisterResponse{
		UUID:              uuid.New().String(),
		Name:              "agent-1",
		AccessToken:       agentSessionToken,
		PingInterval:      1,
		JobStatusInterval: 5,
		HeartbeatInterval: 60,
		RequestHeaders:    map[string]string{headerKey: headerValue},
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	// The registration request is made in clicommand.AgentStartCommand, and we're not testing that
	// here, so we'll emulate what it does...
	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})
	client := &core.Client{APIClient: apiClient, Logger: l}
	// the underlying api.Client will capture & store the server-specified request headers here...
	reg, err := client.Register(t.Context(), api.AgentRegisterRequest{})
	if err != nil {
		t.Fatalf("failed to register: %v", err)
	}

	// here we pass in the register response
	worker := NewAgentWorker(
		l,
		reg, // the AgentRegisterResponse
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient, // the api.Client which stored requestHeaders during Register
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 1; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_UpdateRequestHeadersDuringPing(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"
	const headerKey = "Buildkite-Hello"
	const headerValue = "world"

	server := NewFakeAPIServer()
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(req *http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0: // no action
			if len(req.Header.Values(headerKey)) != 0 {
				t.Errorf("unexpected header: %s: %q", headerKey, req.Header.Get(headerKey))
			}
			t.Log("server ping: idle")
			return api.Ping{Action: "idle"}, nil
		case 1:
			if len(req.Header.Values(headerKey)) != 0 {
				t.Errorf("unexpected header: %s: %q", headerKey, req.Header.Get(headerKey))
			}
			t.Log("server ping: idle, set RequestHeaders")
			return api.Ping{
				Action:         "idle",
				RequestHeaders: map[string]string{headerKey: headerValue},
			}, nil
		case 2:
			if want, got := headerValue, req.Header.Get(headerKey); want != got {
				t.Errorf("req.Header.Get(%q) = %q, wanted %q", headerKey, got, want)
			}
			t.Log("server ping: idle")
			return api.Ping{Action: "idle"}, nil
		case 3:
			if want, got := headerValue, req.Header.Get(headerKey); want != got {
				t.Errorf("req.Header.Get(%q) = %q, wanted %q", headerKey, got, want)
			}
			t.Log("server ping: idle, set empty RequestHeaders")
			return api.Ping{Action: "idle", RequestHeaders: map[string]string{}}, nil
		case 4:
			if len(req.Header.Values(headerKey)) != 0 {
				t.Errorf("unexpected header: %s: %q", headerKey, req.Header.Get(headerKey))
			}
			t.Log("server ping: disconnect")
			return api.Ping{Action: "disconnect"}, nil
		default:
			return api.Ping{}, fmt.Errorf("unexpected ping #%d", agent.Pings)
		}
	}

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 5; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_UnrecoverableErrorInPing(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	server := NewFakeAPIServer()
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(req *http.Request) (api.Ping, error) {
		// Invalidate the token to trigger an unrecoverable error on
		// subsequent pings.
		server.DeleteAgent(agentSessionToken)
		return api.Ping{}, nil
	}

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); !isUnrecoverable(err) {
		t.Errorf("worker.Start() = %v, want an unrecoverable error", err)
	}

	if got, want := agent.Pings, 1; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_UnrecoverableErrorInHeartbeatStopsAutoPingMode(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	defer close(agent.PingStream)
	agent.HeartbeatHandler = func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(rw, encodeMsg("agent not found"))
	}

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "llamas",
	})

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})
	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 1,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		apiClient,
		AgentWorkerConfig{
			AgentConfiguration: AgentConfiguration{PingMode: PingModeAuto},
		},
	)

	done := make(chan error, 1)
	go func() {
		done <- worker.Start(t.Context(), nil)
	}()

	select {
	case err := <-done:
		if !isUnrecoverable(err) {
			t.Errorf("worker.Start() = %v, want an unrecoverable error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker.Start() did not return after an unrecoverable heartbeat error")
	}
}

func TestAgentWorker_Streaming_Disconnect(t *testing.T) {
	t.Parallel()

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}
	go func() {
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Disconnect{},
		}
		close(agent.PingStream)
	}()

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() error = %v, want nil", err)
	}
	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_Streaming_RequestHeadersRestartStream(t *testing.T) {
	t.Parallel()

	const (
		agentSessionToken = "alpacas"
		headerKey         = "Buildkite-Hello"
		headerValue       = "world"
	)

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}

	var connections atomic.Int32
	agent.PingStreamHandler = func(ctx context.Context, req *connect.Request[agentedgev1.StreamPingsRequest], resp *connect.ServerStream[agentedgev1.StreamPingsResponse]) error {
		switch connection := connections.Add(1); connection {
		case 1:
			if got := req.Header().Get(headerKey); got != "" {
				t.Errorf("first stream header = %q, want empty", got)
			}
			return resp.Send(&agentedgev1.StreamPingsResponse{
				Action: &agentedgev1.StreamPingsResponse_Resume{},
				RequestHeaders: &agentedgev1.RequestHeaders{
					Values: map[string]string{headerKey: headerValue},
				},
			})

		case 2:
			if got := req.Header().Get(headerKey); got != headerValue {
				t.Errorf("second stream header = %q, want %q", got, headerValue)
			}
			// Repeating the current headers must not restart the stream before
			// the following message clears them.
			if err := resp.Send(&agentedgev1.StreamPingsResponse{
				Action: &agentedgev1.StreamPingsResponse_Resume{},
				RequestHeaders: &agentedgev1.RequestHeaders{
					Values: map[string]string{headerKey: headerValue},
				},
			}); err != nil {
				return err
			}
			return resp.Send(&agentedgev1.StreamPingsResponse{
				Action:         &agentedgev1.StreamPingsResponse_Resume{},
				RequestHeaders: &agentedgev1.RequestHeaders{},
			})

		case 3:
			if got := req.Header().Get(headerKey); got != "" {
				t.Errorf("third stream header = %q, want empty", got)
			}
			return resp.Send(&agentedgev1.StreamPingsResponse{
				Action: &agentedgev1.StreamPingsResponse_Disconnect{},
			})

		default:
			return connect.NewError(connect.CodeInternal, fmt.Errorf("unexpected stream connection %d", connection))
		}
	}

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})
	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() error = %v, want nil", err)
	}
	if got, want := connections.Load(), int32(3); got != want {
		t.Errorf("stream connections = %d, want %d", got, want)
	}
	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_Streaming_LogsOnlyHealthChanges(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, nil
	}

	resume := &agentedgev1.StreamPingsResponse{Action: &agentedgev1.StreamPingsResponse_Resume{}}
	streamBlocked := make(chan struct{})
	var connections atomic.Int32
	agent.PingStreamHandler = func(ctx context.Context, req *connect.Request[agentedgev1.StreamPingsRequest], resp *connect.ServerStream[agentedgev1.StreamPingsResponse]) error {
		connection := connections.Add(1)
		switch connection {
		case 1:
			// A routine reconnect: the stream is still healthy.
			if err := resp.Send(resume); err != nil {
				return err
			}
			return connect.NewError(connect.CodeDeadlineExceeded, errors.New("stream lifetime reached"))

		case 2, 4:
			if err := resp.Send(resume); err != nil {
				return err
			}
			return connect.NewError(connect.CodeUnavailable, errors.New("blip"))

		case 3:
			// Failing again while already unhealthy shouldn't log again.
			return connect.NewError(connect.CodeUnavailable, errors.New("still down"))

		case 5:
			return resp.Send(resume)

		case 6:
			// Stopping the agent cancels a healthy stream, which isn't an outage.
			if err := resp.Send(resume); err != nil {
				return err
			}
			close(streamBlocked)
			<-ctx.Done()
			return ctx.Err()

		default:
			return connect.NewError(connect.CodeInternal, fmt.Errorf("unexpected stream connection %d", connection))
		}
	}

	l := logger.NewBuffer()
	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{
			AgentConfiguration: AgentConfiguration{PingMode: PingModeAuto},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	// Wait for the stopping goroutine before reading the logs, because it
	// still logs after the worker has stopped.
	startDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-streamBlocked:
			worker.StopUngracefully()
		case <-startDone:
		}
	})

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() error = %v, want nil", err)
	}
	close(startDone)
	wg.Wait()

	duration := regexp.MustCompile(`for \S+$`)
	var got []string
	for _, msg := range l.Messages {
		if strings.HasPrefix(msg, "[info] Ping stream") {
			got = append(got, duration.ReplaceAllString(msg, "for <duration>"))
		}
	}
	want := []string{
		"[info] Ping stream unavailable, polling for instructions until it connects: unavailable: blip",
		"[info] Ping stream connected after polling for <duration>",
		"[info] Ping stream unavailable, polling for instructions until it connects: unavailable: blip",
		"[info] Ping stream connected after polling for <duration>",
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("ping stream info logs diff (-got +want):\n%s", diff)
	}
}

func TestAgentWorker_Streaming_Pause_Resume_Disconnect(t *testing.T) {
	t.Parallel()

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}
	go func() {
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Pause{
				Pause: &agentedgev1.PauseAction{
					Reason: "Agent has been paused",
				},
			},
		}
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Resume{},
		}
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Disconnect{},
		}
		close(agent.PingStream)
	}()

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() error = %v, want nil", err)
	}
	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_Streaming_NonActionsPreservePause(t *testing.T) {
	t.Parallel()

	unknown := new(agentedgev1.StreamPingsResponse)
	if err := proto.Unmarshal(protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), nil), unknown); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}

	for _, tt := range []struct {
		name string
		msg  *agentedgev1.StreamPingsResponse
	}{
		{name: "unknown action", msg: unknown},
		{
			name: "stream keepalive",
			msg: &agentedgev1.StreamPingsResponse{
				Action: &agentedgev1.StreamPingsResponse_Keepalive{Keepalive: &agentedgev1.KeepaliveAction{}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			server := NewFakeAPIServer(WithStreaming)
			defer server.Close()

			const agentSessionToken = "alpacas"
			agent := server.AddAgent(agentSessionToken)
			agent.PingHandler = func(*http.Request) (api.Ping, error) {
				return api.Ping{}, errors.New("unexpected polling ping")
			}

			var resumed atomic.Bool
			agent.PingStreamHandler = func(ctx context.Context, _ *connect.Request[agentedgev1.StreamPingsRequest], stream *connect.ServerStream[agentedgev1.StreamPingsResponse]) error {
				if err := stream.Send(&agentedgev1.StreamPingsResponse{
					Action: &agentedgev1.StreamPingsResponse_Pause{Pause: &agentedgev1.PauseAction{}},
				}); err != nil {
					return err
				}

				if err := stream.Send(tt.msg); err != nil {
					return err
				}

				// Stay paused longer than the idle timeout before genuinely resuming.
				select {
				case <-time.After(250 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}

				resumed.Store(true)
				if err := stream.Send(&agentedgev1.StreamPingsResponse{
					Action: &agentedgev1.StreamPingsResponse_Resume{Resume: &agentedgev1.ResumeAction{}},
				}); err != nil {
					return err
				}

				<-ctx.Done()
				return ctx.Err()
			}

			worker := NewAgentWorker(
				logger.Discard,
				&api.AgentRegisterResponse{
					UUID:              uuid.New().String(),
					Name:              "agent-1",
					AccessToken:       agentSessionToken,
					Endpoint:          server.URL,
					PingInterval:      1,
					HeartbeatInterval: 60,
				},
				metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
				api.NewClient(logger.Discard, api.Config{Endpoint: server.URL}),
				AgentWorkerConfig{},
			)
			worker.noWaitBetweenPingsForTesting = true

			if err := worker.Start(ctx, NewIdleMonitor(ctx, 1, 50*time.Millisecond)); err != nil {
				t.Fatalf("worker.Start: %v", err)
			}

			if err := ctx.Err(); err != nil {
				t.Fatalf("agent didn't disconnect after the explicit resume: %v", err)
			}

			if !resumed.Load() {
				t.Error("agent disconnected while paused, before a real resume")
			}

			if agent.Pings != 0 {
				t.Errorf("polling pings = %d, want 0", agent.Pings)
			}
		})
	}
}

func TestAgentWorker_Streaming_Start_AcquireJob_Pause_Unpause(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo echo",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}
	go func() {
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Pause{},
		}
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Resume{},
		}
		close(agent.PingStream)
	}()

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript: dummyBootstrap,
				BuildPath:       buildPath,
				HooksPath:       hooksPath,
				AcquireJob:      job.Job.ID,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
	if got, want := job.State, JobStateFinished; got != want {
		t.Errorf("job.State = %q, want %q", got, want)
	}
}

func TestAgentWorker_Streaming_DisconnectAfterJob_Start_Pause_Unpause(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo echo",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}
	go func() {
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_JobAssigned{
				JobAssigned: &agentedgev1.JobAssignedAction{
					Job: &agentedgev1.Job{
						Id: job.Job.ID,
					},
				},
			},
		}
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Pause{},
		}
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_Resume{},
		}
		close(agent.PingStream)
	}()

	server.Assign(agent, job)

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       "alpacas",
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript:    dummyBootstrap,
				BuildPath:          buildPath,
				HooksPath:          hooksPath,
				DisconnectAfterJob: true,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v", err)
	}

	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
	if got, want := agent.IgnoreInDispatches, true; got != want {
		t.Errorf("agent.IgnoreInDispatches = %t, want %t", got, want)
	}
	if got, want := job.State, JobStateFinished; got != want {
		t.Errorf("job.State = %q, want %q", got, want)
	}
}

func TestAgentWorker_Streaming_DisconnectAfterJob_PromptDisconnect(t *testing.T) {
	t.Parallel()

	buildPath := filepath.Join(os.TempDir(), t.Name(), "build")
	hooksPath := filepath.Join(os.TempDir(), t.Name(), "hooks")
	if err := errors.Join(os.MkdirAll(buildPath, 0o777), os.MkdirAll(hooksPath, 0o777)); err != nil {
		t.Fatalf("Couldn't create directories: %v", err)
	}
	t.Cleanup(func() {
		os.RemoveAll(filepath.Join(os.TempDir(), t.Name())) //nolint:errcheck // Best-effort cleanup
	})

	server := NewFakeAPIServer(WithStreaming)
	t.Cleanup(server.Close)

	job := server.AddJob(map[string]string{
		"BUILDKITE_COMMAND": "echo echo",
	})

	// Pre-register the agent.
	const agentSessionToken = "alpacas"
	agent := server.AddAgent(agentSessionToken)
	// Unblock the fake server's stream handler at the end of the test.
	// (Registered after server.Close so that it runs first.)
	t.Cleanup(func() { close(agent.PingStream) })
	agent.PingHandler = func(*http.Request) (api.Ping, error) {
		return api.Ping{}, errors.New("too many pings")
	}
	go func() {
		// Send the job, then nothing else: the agent shouldn't depend on
		// receiving another stream message to disconnect after the job.
		agent.PingStream <- &agentedgev1.StreamPingsResponse{
			Action: &agentedgev1.StreamPingsResponse_JobAssigned{
				JobAssigned: &agentedgev1.JobAssignedAction{
					Job: &agentedgev1.Job{
						Id: job.Job.ID,
					},
				},
			},
		}
	}()

	server.Assign(agent, job)

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       "alpacas",
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 1,
			HeartbeatInterval: 10,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{
			SpawnIndex: 1,
			AgentConfiguration: AgentConfiguration{
				BootstrapScript:    dummyBootstrap,
				BuildPath:          buildPath,
				HooksPath:          hooksPath,
				DisconnectAfterJob: true,
			},
		},
	)
	worker.noWaitBetweenPingsForTesting = true

	done := make(chan error, 1)
	go func() {
		done <- worker.Start(t.Context(), nil)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("worker.Start() = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("worker.Start() did not return: disconnect-after-job stalled waiting for the next stream message")
	}

	if got, want := agent.Pings, 0; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
	if got, want := agent.IgnoreInDispatches, true; got != want {
		t.Errorf("agent.IgnoreInDispatches = %t, want %t", got, want)
	}
	if got, want := job.State, JobStateFinished; got != want {
		t.Errorf("job.State = %q, want %q", got, want)
	}
}

func TestAgentWorker_Streaming_UnrecoverableError_Fallback(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	agent.PingHandler = func(req *http.Request) (api.Ping, error) {
		switch agent.Pings {
		case 0:
			return api.Ping{Action: "disconnect"}, nil
		default:
			return api.Ping{}, fmt.Errorf("unexpected ping #%d", agent.Pings)
		}
	}
	agent.PingStreamHandler = func(ctx context.Context, r *connect.Request[agentedgev1.StreamPingsRequest], ss *connect.ServerStream[agentedgev1.StreamPingsResponse]) error {
		return connect.NewError(connect.CodePermissionDenied, errors.New("flagrant system error"))
	}

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v, want nil", err)
	}

	if got, want := agent.Pings, 1; got != want {
		t.Errorf("agent.Pings = %d, want %d", got, want)
	}
}

func TestAgentWorker_Streaming_RecoverableError_Fallback_Resume(t *testing.T) {
	t.Parallel()

	const agentSessionToken = "alpacas"

	server := NewFakeAPIServer(WithStreaming)
	defer server.Close()

	agent := server.AddAgent(agentSessionToken)
	// Default ping handler - idle

	connections := 0
	agent.PingStreamHandler = func(ctx context.Context, req *connect.Request[agentedgev1.StreamPingsRequest], resp *connect.ServerStream[agentedgev1.StreamPingsResponse]) error {
		connections++
		switch connections {
		case 1:
			return connect.NewError(connect.CodeUnavailable, errors.New("demure system error"))
		case 2:
			return resp.Send(&agentedgev1.StreamPingsResponse{
				Action: &agentedgev1.StreamPingsResponse_Disconnect{},
			})
		default:
			return connect.NewError(connect.CodeInternal, errors.New("too many connections"))
		}
	}

	l := logger.NewConsoleLogger(logger.NewTestPrinter(t), func(int) {})

	worker := NewAgentWorker(
		l,
		&api.AgentRegisterResponse{
			UUID:              uuid.New().String(),
			Name:              "agent-1",
			AccessToken:       agentSessionToken,
			Endpoint:          server.URL,
			PingInterval:      1,
			JobStatusInterval: 5,
			HeartbeatInterval: 60,
		},
		metrics.NewCollector(logger.Discard, metrics.CollectorConfig{}),
		api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL,
			Token:    "llamas",
		}),
		AgentWorkerConfig{},
	)
	worker.noWaitBetweenPingsForTesting = true

	if err := worker.Start(t.Context(), nil); err != nil {
		t.Errorf("worker.Start() = %v, want nil", err)
	}

	if connections != 2 {
		t.Errorf("StreamPings connections = %d, want %d", connections, 2)
	}
}
