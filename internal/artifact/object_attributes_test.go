package artifact

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/logger"
)

func TestObjectAttributeConfiguration(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, destination, raw string
		unset                  bool
		want                   map[string]string
		wantError              bool
	}{
		{name: "unset", unset: true},
		{name: "S3 tags", destination: "s3://bucket", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "GCS contexts", destination: "gs://bucket", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "Azure tags", destination: "https://account.blob.core.windows.net/container/", raw: `{"team":"payments","Team":"search"}`, want: map[string]string{"team": "payments", "Team": "search"}},
		{name: "clear inherited map", destination: "s3://bucket", raw: `{}`},
		{name: "hosted empty", raw: `{}`},
		{name: "Artifactory empty", destination: "rt://repo", raw: `{}`},
		{name: "hosted nonempty", raw: `{"team":"payments"}`, wantError: true},
		{name: "Artifactory nonempty", destination: "rt://repo", raw: `{"team":"payments"}`, wantError: true},
		{name: "hosted invalid", raw: "invalid", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf := UploaderConfig{Destination: test.destination}
			if !test.unset {
				conf.ObjectAttributes = &test.raw
			}
			got, err := conf.resolveObjectAttributes()
			if (err != nil) != test.wantError {
				t.Fatalf("resolveObjectAttributes() error = %v, want error %v", err, test.wantError)
			}
			if !test.wantError && !maps.Equal(got, test.want) {
				t.Errorf("attributes = %v, want %v", got, test.want)
			}
		})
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
			_, err := conf.resolveObjectAttributes()
			if (err != nil) != test.wantError {
				t.Errorf("resolveObjectAttributes() error = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestUploadAttributesValidateAfterCollectionBeforeRegistration(t *testing.T) {
	t.Parallel()
	for _, destination := range []string{"s3://bucket", "gs://bucket", "https://account.blob.core.windows.net/container/", "", "rt://repo"} {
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
