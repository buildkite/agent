package jobapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/buildkite/agent/v4/internal/socket"
)

// createCacheSave records a cache save to run after the command, if the
// command succeeds (see Server.TakeCacheSaves).
func (s *Server) createCacheSave(w http.ResponseWriter, r *http.Request) {
	var req CacheSaveRequest
	defer func() { _ = r.Body.Close() }()
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if err := socket.WriteError(w, fmt.Errorf("failed to decode request body: %w", err), http.StatusBadRequest); err != nil {
			s.Logger.Errorf("Job API: couldn't write error: %v", err)
		}
		return
	}

	if !filepath.IsAbs(req.Dir) {
		if err := socket.WriteError(w, fmt.Sprintf("dir must be an absolute path, got %q", req.Dir), http.StatusUnprocessableEntity); err != nil {
			s.Logger.Errorf("Job API: couldn't write error: %v", err)
		}
		return
	}

	s.mtx.Lock()
	s.cacheSaves = append(s.cacheSaves, req)
	s.mtx.Unlock()

	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(req); err != nil {
		s.Logger.Errorf("Job API: couldn't encode or write response: %v", err)
	}
}
