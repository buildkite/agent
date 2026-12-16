package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/buildkite/roko"
)

func TestIsRetryableError(t *testing.T) {
	t.Parallel()

	http2ConnLost := errors.New("http2: client connection lost")

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "http2 client connection lost",
			err:  http2ConnLost,
			want: true,
		},
		{
			name: "http2 client connection lost wrapped in url.Error",
			err: &url.Error{
				Op:  "Put",
				URL: "https://agent.buildkite.com/v3/jobs/abc/finish",
				Err: http2ConnLost,
			},
			want: true,
		},
		{
			name: "connection refused",
			err:  syscall.ECONNREFUSED,
			want: true,
		},
		{
			name: "use of closed network connection via url.Error",
			err: &url.Error{
				Op:  "Put",
				URL: "https://example.com",
				Err: errors.New("use of closed network connection"),
			},
			want: true,
		},
		{
			name: "non-retryable application error",
			err:  errors.New("something went wrong"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsRetryableError(tt.err); got != tt.want {
				t.Errorf("IsRetryableError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestIsRetryable_HTTP2ClientConnectionLost(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf(`Put "https://agent.buildkite.com/v3/jobs/abc/finish": %w`,
		errors.New("http2: client connection lost"))

	if !IsRetryable(nil, err) {
		t.Fatal("IsRetryable(...) = false, want true for http2: client connection lost")
	}
}

func TestIsRetryable_NonRetryableStatus(t *testing.T) {
	t.Parallel()

	resp := &Response{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity}}

	if IsRetryable(resp, errors.New("unprocessable")) {
		t.Fatal("IsRetryable(...) = true, want false for 422")
	}
}

func TestIsRetryable_NonRetryable4xx(t *testing.T) {
	t.Parallel()

	resp := &Response{Response: &http.Response{StatusCode: http.StatusForbidden}}

	if IsRetryable(resp, errors.New("forbidden")) {
		t.Fatal("IsRetryable(...) = true, want false for 403")
	}
}

func TestRetry(t *testing.T) {
	t.Parallel()

	status := func(code int, header http.Header) *Response {
		return &Response{Response: &http.Response{StatusCode: code, Header: header}}
	}
	errFailed := errors.New("failed")

	tests := []struct {
		name      string
		responses []*Response // one per call; a 2xx succeeds
		opts      []RetryOpt
		wantCalls int
		wantErr   bool
		wantSleep []time.Duration
	}{
		{
			name:      "stops on a 400",
			responses: []*Response{status(400, nil), status(200, nil)},
			wantCalls: 1,
			wantErr:   true,
		},
		{
			name:      "retries a 503 after its Retry-After",
			responses: []*Response{status(503, http.Header{"Retry-After": {"7"}}), status(200, nil)},
			wantCalls: 2,
			wantSleep: []time.Duration{7 * time.Second},
		},
		{
			name:      "retries a 429 on the retrier's schedule without Retry-After",
			responses: []*Response{status(429, nil), status(429, nil), status(200, nil)},
			wantCalls: 3,
			wantSleep: []time.Duration{time.Second, time.Second},
		},
		{
			name:      "gives up when the retrier runs out of attempts",
			responses: []*Response{status(500, nil), status(500, nil), status(500, nil), status(200, nil)},
			wantCalls: 3,
			wantErr:   true,
			wantSleep: []time.Duration{time.Second, time.Second},
		},
		{
			name:      "RetryIf replaces the usual rules",
			responses: []*Response{status(500, nil), status(200, nil)},
			opts:      []RetryOpt{RetryIf(func(*Response, error) bool { return false })},
			wantCalls: 1,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var slept []time.Duration
			r := roko.NewRetrier(
				roko.WithMaxAttempts(3),
				roko.WithStrategy(roko.Constant(time.Second)),
				roko.WithSleepFunc(func(d time.Duration) { slept = append(slept, d) }),
			)

			calls := 0
			got, resp, err := Retry(t.Context(), r, t.Logf, func(context.Context) (int, *Response, error) {
				resp := tt.responses[calls]
				calls++
				if resp.StatusCode >= 300 {
					return 0, resp, errFailed
				}
				return calls, resp, nil
			}, tt.opts...)

			if calls != tt.wantCalls {
				t.Errorf("Retry(...) made %d calls, want %d", calls, tt.wantCalls)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("Retry(...) error = %v, want error: %t", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.wantCalls {
				t.Errorf("Retry(...) = %d, want the last call's result %d", got, tt.wantCalls)
			}
			if resp != tt.responses[calls-1] {
				t.Errorf("Retry(...) response = %v, want the last call's response %v", resp, tt.responses[calls-1])
			}
			if !slices.Equal(slept, tt.wantSleep) {
				t.Errorf("Retry(...) slept %v, want %v", slept, tt.wantSleep)
			}
		})
	}
}

func TestRetry_RetryAfterHTTPDate(t *testing.T) {
	t.Parallel()

	var slept time.Duration
	r := roko.NewRetrier(
		roko.WithMaxAttempts(2),
		roko.WithStrategy(roko.Constant(time.Second)),
		roko.WithSleepFunc(func(d time.Duration) { slept = d }),
	)

	header := http.Header{"Retry-After": {time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}}
	calls := 0
	_, _, err := Retry(t.Context(), r, t.Logf, func(context.Context) (struct{}, *Response, error) {
		calls++
		if calls == 1 {
			return struct{}{}, &Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: header}}, errors.New("unavailable")
		}
		return struct{}{}, &Response{Response: &http.Response{StatusCode: http.StatusOK}}, nil
	})
	if err != nil {
		t.Fatalf("Retry(...) error = %v", err)
	}

	// HTTP dates have whole-second precision, so the wait is just under an hour.
	if slept <= 59*time.Minute || slept > time.Hour {
		t.Errorf("Retry(...) slept %v, want about 1h", slept)
	}
}
