package workloadid

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGCPMetadata(t *testing.T) {
	var gotPath, gotQuery, gotFlavor string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotFlavor = r.URL.Path, r.URL.RawQuery, r.Header.Get("Metadata-Flavor")
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte("google.jwt.sig"))
	}))
	defer server.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(server.URL, "http://"))

	token, err := newGCPMetadata(testAudience).Token(t.Context())
	if err != nil {
		t.Fatalf("Token() error = %v", err)
	}
	if token != "google.jwt.sig" {
		t.Errorf("Token() = %q, want google.jwt.sig", token)
	}

	if want := "/computeMetadata/v1/instance/service-accounts/default/identity"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	// The URN's colons must be escaped so the metadata server reads one
	// audience parameter.
	if want := "audience=urn%3Abuildkite%3Aagent%3Aorganization%3Ab58a0a6a-587e-4057-bfc5-d4a68b95b3c0%3Atrust-policy%3A01a23004-ccf9-7e82-b151-b097e6a7d42e&format=full"; gotQuery != want {
		t.Errorf("query = %q, want %q", gotQuery, want)
	}
	if gotFlavor != "Google" {
		t.Errorf("Metadata-Flavor = %q, want Google", gotFlavor)
	}
}

func TestGCPMetadataNoServiceAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(server.URL, "http://"))

	_, err := newGCPMetadata(testAudience).Token(t.Context())
	if err == nil || !strings.Contains(err.Error(), "no service account is attached") {
		t.Fatalf("Token() error = %v, want no service account", err)
	}
}
