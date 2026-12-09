package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/buildkite/roko"
)

var retriableErrorSuffixes = []string{
	syscall.ECONNREFUSED.Error(),
	syscall.ECONNRESET.Error(),
	syscall.ETIMEDOUT.Error(),
	"no such host",
	"remote error: handshake failure",
	io.ErrUnexpectedEOF.Error(),
	io.EOF.Error(),
	// Transient HTTP/2 transport failure when a previously pooled connection
	// has gone away (load balancer idle timeout, server GOAWAY, etc.).
	"http2: client connection lost",
}

// IsRetryableStatus returns true if the response's StatusCode is one that we should retry.
// Success statuses (2xx) are not considered retryable — they are not errors.
func IsRetryableStatus(r *Response) bool {
	switch {
	case r.StatusCode == http.StatusTooManyRequests:
		return true
	case r.StatusCode >= 500:
		return true
	default:
		return false
	}
}

// isUndecodableResponse reports whether err is (or wraps) an
// UndecodableResponseError.
func isUndecodableResponse(err error) bool {
	var undecodable *UndecodableResponseError
	return errors.As(err, &undecodable)
}

// Looks at a bunch of connection related errors, and returns true if the error
// matches one of them.
func IsRetryableError(err error) bool {
	// A response we couldn't decode is usually an error page from a proxy, load
	// balancer, or CDN in front of the API, and it can arrive with any status,
	// including a 2xx. Either way the API's real answer is lost, so the only way
	// to get it is to ask again.
	if isUndecodableResponse(err) {
		return true
	}

	var neterr net.Error
	if errors.As(err, &neterr) {
		if neterr.Timeout() {
			return true
		}
	}

	var urlerr *url.Error
	if errors.As(err, &urlerr) {
		if strings.Contains(urlerr.Error(), "use of closed network connection") {
			return true
		}
	}

	if strings.Contains(err.Error(), "request canceled while waiting for connection") {
		return true
	}

	s := err.Error()
	for _, suffix := range retriableErrorSuffixes {
		if strings.HasSuffix(s, suffix) {
			return true
		}
	}

	return false
}

// IsRetryable reports whether an API call that failed with err (and resp, if
// there was one) is worth retrying. An error is retryable if the response body
// could not be decoded, if the response has a retryable status code (429, 5xx),
// or if there was no response and the error is a retryable network-level error
// (connection reset, timeout, etc.). All other errors, including all non-429
// 4xx status codes, aren't.
func IsRetryable(resp *Response, err error) bool {
	if err == nil {
		return false
	}

	// An undecodable response is retryable whatever status it arrived with, so
	// classify the error before the response.
	if isUndecodableResponse(err) {
		return true
	}

	if resp != nil {
		return IsRetryableStatus(resp)
	}

	return IsRetryableError(err)
}

// RetryOpt configures Retry.
type RetryOpt func(*retryConfig)

type retryConfig struct {
	retryable func(*Response, error) bool
}

// RetryIf replaces IsRetryable as the test for whether a failed call is worth
// retrying. Use it only for calls whose rules differ from the API's usual ones.
func RetryIf(retryable func(*Response, error) bool) RetryOpt {
	return func(c *retryConfig) { c.retryable = retryable }
}

// Retry calls call using r until it succeeds, r runs out of attempts, or the
// call fails in a way that retrying won't change (see IsRetryable). Before
// each retry, it waits as long as the response's Retry-After header asks, if it
// has one, and logs the error with warnf. It returns the results of the last
// call.
//
// API calls that retry should use Retry rather than looping with r themselves,
// so that they don't retry errors such as a 400 that will never succeed.
func Retry[T any](
	ctx context.Context,
	r *roko.Retrier,
	warnf func(format string, v ...any),
	call func(context.Context) (T, *Response, error),
	opts ...RetryOpt,
) (T, *Response, error) {
	cfg := retryConfig{retryable: IsRetryable}
	for _, opt := range opts {
		opt(&cfg)
	}

	var resp *Response
	t, err := roko.DoFunc(ctx, r, func(r *roko.Retrier) (T, error) { //nolint:forbidigo // This is the retry loop everything else uses.
		var (
			t   T
			err error
		)
		t, resp, err = call(ctx)
		if err == nil {
			return t, nil
		}

		if !cfg.retryable(resp, err) {
			r.Break()
			return t, err
		}

		if delay, ok := retryAfter(resp); ok {
			r.SetNextInterval(delay)
		}

		warnf("%s (%s)", err, r)
		return t, err
	})

	return t, resp, err
}

// retryAfter returns how long resp's Retry-After header asks to wait, in either
// of its forms: a number of seconds or an HTTP date.
func retryAfter(resp *Response) (time.Duration, bool) {
	if resp == nil {
		return 0, false
	}

	header := resp.Header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(header, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second, true
	}

	if date, err := http.ParseTime(header); err == nil {
		return max(time.Until(date), 0), true
	}

	return 0, false
}
