//go:build !windows

package artifact

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/logger"
)

func TestTargetPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		dlPath, destPath, want string
	}{
		// If the destination ends in /,
		// then no part of destination is stripped
		// before joining with path
		{dlPath: "a", destPath: "a/", want: "a/a"},
		{dlPath: "a/b", destPath: "c/a/", want: "c/a/a/b"},

		// if the last part of destination
		// does not match the first part of path,
		// then just join path to destination
		{dlPath: "a", destPath: ".", want: "a"},
		{dlPath: "a/b/c", destPath: ".", want: "a/b/c"},
		{dlPath: "a/b", destPath: "a/b", want: "a/b/a/b"},

		// If the last part of destination
		// matches the first part of path,
		// then remove the last part of destination
		// before joining with path
		{dlPath: "a", destPath: "a", want: "a"},
		{dlPath: "a/b", destPath: "c/a", want: "c/a/b"},
		{dlPath: "lambda.zip", destPath: "lambda.zip", want: "lambda.zip"},

		// Gotcha: this is not what you want.
		{dlPath: "a/lambda.zip", destPath: "a/lambda.zip", want: "a/lambda.zip/a/lambda.zip"},

		// Test absolute paths
		// no match, no trailing
		{dlPath: "app/a.log", destPath: "/var/logs", want: "/var/logs/app/a.log"},
		// match, no trailing
		{dlPath: "app/a.log", destPath: "/var/logs/app", want: "/var/logs/app/a.log"},
		// match, trailing
		{dlPath: "app/a.log", destPath: "/var/logs/app/", want: "/var/logs/app/app/a.log"},

		// artifact_download documentation examples
		{dlPath: "app/logs/a.log", destPath: "foo/app/", want: "foo/app/app/logs/a.log"},
		{dlPath: "app/logs/a.log", destPath: "foo/app", want: "foo/app/logs/a.log"},
		{dlPath: "app/logs/a.log", destPath: ".", want: "app/logs/a.log"},

		// The download path _cannot_ walk up the destination path
		{dlPath: "../../../../etc/passwd", destPath: "dist/foo", want: "dist/foo/etc/passwd"},
	}

	ctx := t.Context()

	for _, test := range tests {
		got := targetPath(ctx, test.dlPath, test.destPath)
		if got != test.want {
			t.Errorf("targetPath(%q, %q) = %q, want %q", test.dlPath, test.destPath, got, test.want)
		}
	}
}

// A presigned URL's query grants access to the artifact, so it must stay out of
// the job log, which people may read without being allowed to download.
func TestDownloadRedactsURLQueryInLogsAndErrors(t *testing.T) {
	t.Parallel()

	const signature = "X-Amz-Signature=s3cr3tsignature"

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "error status",
			handler: func(rw http.ResponseWriter, _ *http.Request) {
				rw.WriteHeader(http.StatusInternalServerError)
			},
		},
		{
			name: "connection closed",
			handler: func(rw http.ResponseWriter, _ *http.Request) {
				conn, _, err := rw.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("Hijack() error = %v", err)
					return
				}
				conn.Close() //nolint:errcheck // Closing early is the point.
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gotQuery := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				gotQuery <- req.URL.RawQuery
				tc.handler(rw, req)
			}))
			t.Cleanup(server.Close)

			l := logger.NewBuffer()
			err := NewDownload(l, server.Client(), DownloadConfig{
				URL:         server.URL + "/artifact.txt?X-Amz-Expires=3600&" + signature,
				Path:        "artifact.txt",
				Destination: t.TempDir(),
				Retries:     1,
			}).Start(t.Context())
			if err == nil {
				t.Fatal("Download.Start() error = nil, want an error")
			}

			if got, want := <-gotQuery, "X-Amz-Expires=3600&"+signature; got != want {
				t.Errorf("server got query %q, want %q", got, want)
			}
			// Debug output (--debug, --debug-http, --trace-http) is opt-in
			// diagnostics, and agenthttp.Do still logs the full URL there.
			var logs string
			for _, m := range l.Messages {
				if !strings.HasPrefix(m, "[debug] ") {
					logs += m + "\n"
				}
			}
			if strings.Contains(logs, signature) {
				t.Errorf("logs contain the URL signature:\n%s", logs)
			}
			if !strings.Contains(logs, "/artifact.txt?[REDACTED]") {
				t.Errorf("logs don't contain the redacted URL:\n%s", logs)
			}
			if strings.Contains(err.Error(), signature) {
				t.Errorf("Download.Start() error = %q, contains the URL signature", err)
			}
		})
	}
}
