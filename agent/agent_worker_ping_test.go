package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
)

func TestPingLoopInnerTransientErrorSendsNoAction(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"temporary failure"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	apiClient := api.NewClient(logger.Discard, api.Config{
		Endpoint: server.URL,
		Token:    "test-token",
	})
	worker := &AgentWorker{
		logger:    logger.Discard,
		apiClient: apiClient,
		agent:     &api.AgentRegisterResponse{Endpoint: server.URL},
		stop:      make(chan struct{}),
	}

	outCh := make(chan actionMessage, 1)
	state := &pingLoopState{
		AgentWorker: worker,
		bat:         newBaton(),
		outCh:       outCh,
		setStat:     func(string) {},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	t.Cleanup(cancel)

	if err := state.pingLoopInner(ctx); err != nil {
		t.Fatalf("pingLoopInner() error = %v, want nil on transient error", err)
	}

	select {
	case msg := <-outCh:
		t.Fatalf("pingLoopInner() sent unexpected action message %+v on transient ping error", msg)
	default:
	}
}
