package agentapi

import "testing"

func TestLockStateCASDeletesEmptyValue(t *testing.T) {
	t.Parallel()

	s := newLockState()
	if got, ok := s.cas("job-1", "", "held"); !ok || got != "held" {
		t.Fatalf("acquire cas() = (%q, %v), want (%q, true)", got, ok, "held")
	}
	if got, ok := s.cas("job-1", "held", ""); !ok || got != "" {
		t.Fatalf("release cas() = (%q, %v), want (%q, true)", got, ok, "")
	}
	if _, exists := s.locks["job-1"]; exists {
		t.Fatalf("s.locks still retains released key %q after setting empty value", "job-1")
	}
	if got := s.load("job-1"); got != "" {
		t.Fatalf("load() = %q, want empty string", got)
	}
}
