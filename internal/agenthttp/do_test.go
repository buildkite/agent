package agenthttp

import (
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"

	"github.com/buildkite/agent/v4/logger"
)

func TestTracerConcurrentCallbacks(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext() error = %v", err)
	}

	tr := &tracer{Logger: logger.Discard}
	req = traceHTTPRequest(req, tr)
	tr.Start()

	trace := httptrace.ContextClientTrace(req.Context())

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			trace.ConnectStart("tcp", "127.0.0.1:443")
			trace.ConnectDone("tcp", "127.0.0.1:443", nil)
			trace.WroteHeaders()
			trace.GotFirstResponseByte()
			trace.PutIdleConn(nil)
			tr.EmitTraceToLog(logger.DEBUG)
		})
	}
	wg.Wait()
}
