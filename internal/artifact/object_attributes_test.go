package artifact

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/buildkite/agent/v4/logger"
)

func TestObjectAttributeConfiguration(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, destination, raw string
		unset                  bool
		want                   map[string]string
	}{
		{name: "unset", unset: true},
		{name: "S3 tags", destination: "s3://bucket", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "GCS contexts", destination: "gs://bucket", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "Azure tags", destination: "https://account.blob.core.windows.net/container/", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "clear inherited map", destination: "s3://bucket", raw: `{}`},
		{name: "hosted empty", raw: `{}`},
		{name: "Artifactory empty", destination: "rt://repo", raw: `{}`},
		{name: "hosted nonempty", raw: `{"team":"payments"}`},
		{name: "Artifactory nonempty", destination: "rt://repo", raw: `{"team":"payments"}`},
		{name: "hosted invalid", raw: "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := UploaderConfig{Destination: test.destination}
			if !test.unset {
				conf.ObjectAttributes = &test.raw
			}
			got, err := conf.resolveObjectAttributes(logger.Discard)
			if err != nil {
				t.Fatalf("resolveObjectAttributes() error = %v", err)
			}
			if !maps.Equal(got, test.want) {
				t.Errorf("attributes = %v, want %v", got, test.want)
			}
		})
	}
}

func TestUploadIgnoresUnsupportedObjectAttributes(t *testing.T) {
	content, err := os.ReadFile("fixtures/Mr Freeze.jpg")
	if err != nil {
		t.Fatal(err)
	}
	for _, destination := range []string{"", "rt://repo"} {
		for _, raw := range []string{`{}`, `{"team":"private-value"}`, "private-invalid-json"} {
			t.Run(destination+"/"+raw, func(t *testing.T) {
				var uploaded atomic.Int32
				storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var file io.Reader = r.Body
					if destination == "" {
						f, _, err := r.FormFile("file")
						if err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						defer f.Close() //nolint:errcheck // Multipart file is only open for read.
						file = f
					}
					got, err := io.ReadAll(file)
					if err != nil || !bytes.Equal(got, content) {
						t.Errorf("uploaded content differs from artifact: %v", err)
					}
					uploaded.Add(1)
				}))
				defer storage.Close()
				t.Setenv("BUILDKITE_ARTIFACTORY_URL", storage.URL)
				t.Setenv("BUILDKITE_ARTIFACTORY_USER", "test")
				t.Setenv("BUILDKITE_ARTIFACTORY_PASSWORD", "test")
				log := logger.NewBuffer()
				u := NewUploader(log, &progressAPIClient{storageURL: storage.URL}, UploaderConfig{
					JobID: "job", Paths: "fixtures/Mr Freeze.jpg", Destination: destination, ObjectAttributes: &raw,
				})
				if err := u.Upload(t.Context()); err != nil {
					t.Fatalf("Upload() error = %v", err)
				}
				if got := uploaded.Load(); got != 1 {
					t.Errorf("uploaded %d artifacts, want 1", got)
				}
				var warnings int
				for _, message := range log.Messages {
					if strings.Contains(message, "[warn]") && strings.Contains(message, "object-attributes") {
						warnings++
						if strings.Contains(message, "private") {
							t.Errorf("warning exposed customer input: %s", message)
						}
					}
				}
				wantWarnings := 1
				if raw == "{}" {
					wantWarnings = 0
				}
				if warnings != wantWarnings {
					t.Errorf("got %d attribute warnings, want %d", warnings, wantWarnings)
				}
			})
		}
	}
}

func TestObjectAttributeLimits(t *testing.T) {
	t.Parallel()
	many := func(n int) string {
		pairs := make([]string, n)
		for i := range n {
			pairs[i] = fmt.Sprintf(`"k%d":"value"`, i)
		}
		return "{" + strings.Join(pairs, ",") + "}"
	}
	for _, test := range []struct {
		name, provider, raw string
		wantError           bool
	}{
		{"empty input", "s3", "", true},
		{"null map", "s3", "null", true},
		{"null member", "s3", `{"team":null}`, true},
		{"number member", "s3", `{"team":3}`, true},
		{"array", "s3", `[]`, true},
		{"scalar", "s3", `"foo"`, true},
		{"trailing JSON", "s3", `{} {}`, true},
		{"S3 maximum", "s3", many(10), false},
		{"S3 too many", "s3", many(11), true},
		{"S3 encoding characters", "s3", `{"pipeline":"payments/api + jobs=3","empty":""}`, false},
		{"S3 at sign in key and value", "s3", `{"owner@team":"team@example.com"}`, false},
		{"S3 forbidden character", "s3", `{"team":"payments&api"}`, true},
		{"S3 reserved prefix", "s3", `{"aws:team":"payments"}`, true},
		{"S3 empty key", "s3", `{"":"payments"}`, true},
		{"S3 UTF16 key boundary", "s3", `{"` + strings.Repeat("𐐀", 64) + `":"value"}`, false},
		{"S3 UTF16 key overflow", "s3", `{"` + strings.Repeat("𐐀", 65) + `":"value"}`, true},
		{"S3 UTF16 value boundary", "s3", `{"team":"` + strings.Repeat("𐐀", 128) + `"}`, false},
		{"S3 UTF16 value overflow", "s3", `{"team":"` + strings.Repeat("𐐀", 129) + `"}`, true},
		{"GCS maximum", "gcs", many(50), false},
		{"GCS too many", "gcs", many(51), true},
		{"GCS UTF8 boundary", "gcs", `{"` + strings.Repeat("é", 128) + `":"` + strings.Repeat("é", 128) + `"}`, false},
		{"GCS UTF8 key overflow", "gcs", `{"` + strings.Repeat("é", 129) + `":"value"}`, true},
		{"GCS UTF8 value overflow", "gcs", `{"team":"` + strings.Repeat("é", 129) + `"}`, true},
		{"GCS reserved prefix", "gcs", `{"google:team":"payments"}`, true},
		{"GCS slash", "gcs", `{"pipeline":"payments/api"}`, true},
		{"GCS backslash", "gcs", `{"pipeline":"payments\\api"}`, true},
		{"GCS quote", "gcs", `{"pipeline":"payments\"api"}`, true},
		{"GCS empty value", "gcs", `{"team":""}`, true},
		{"GCS nonalphanumeric start", "gcs", `{"team":"-payments"}`, true},
		{"Azure maximum", "azure", many(10), false},
		{"Azure too many", "azure", many(11), true},
		{"Azure key boundary", "azure", `{"` + strings.Repeat("k", 128) + `":"value"}`, false},
		{"Azure key overflow", "azure", `{"` + strings.Repeat("k", 129) + `":"value"}`, true},
		{"Azure value boundary", "azure", `{"team":"` + strings.Repeat("v", 256) + `"}`, false},
		{"Azure value overflow", "azure", `{"team":"` + strings.Repeat("v", 257) + `"}`, true},
		{"Azure ASCII only", "azure", `{"team":"é"}`, true},
		{"Azure no newline", "azure", `{"team":"payments\napi"}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := UploaderConfig{ObjectAttributes: &test.raw}
			switch test.provider {
			case "s3":
				conf.Destination = "s3://bucket"
			case "gcs":
				conf.Destination = "gs://bucket"
			case "azure":
				conf.Destination = "https://account.blob.core.windows.net/container/"
			}
			_, err := conf.resolveObjectAttributes(logger.Discard)
			if (err != nil) != test.wantError {
				t.Errorf("resolveObjectAttributes() error = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestUploadAttributesValidateAfterCollectionBeforeRegistration(t *testing.T) {
	t.Parallel()
	for _, destination := range []string{"s3://bucket", "gs://bucket", "https://account.blob.core.windows.net/container/"} {
		t.Run(destination, func(t *testing.T) {
			for _, matching := range []bool{false, true} {
				paths := filepath.Join(t.TempDir(), "missing-*.txt")
				if matching {
					paths = "fixtures/Mr Freeze.jpg"
				}
				// A nil API client also ensures rejection precedes registration.
				raw := "private-value-not-json"
				u := NewUploader(logger.Discard, nil, UploaderConfig{Paths: paths, Destination: destination, ObjectAttributes: &raw})
				err := u.Upload(t.Context())
				if (err != nil) != matching {
					t.Fatalf("Upload(matching=%v) error = %v", matching, err)
				}
				if err != nil && strings.Contains(err.Error(), "private-value") {
					t.Errorf("error exposed an attribute value: %v", err)
				}
			}
		})
	}
}
