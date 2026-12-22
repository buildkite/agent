package workloadid

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/go-cmp/cmp"
)

const testAudience = "urn:buildkite:agent:organization:b58a0a6a-587e-4057-bfc5-d4a68b95b3c0:trust-policy:01a23004-ccf9-7e82-b151-b097e6a7d42e"

// fakeSTS serves GetWebIdentityToken in the AWS Query protocol, returning
// token-1, token-2 and so on, each expiring at expires.
func fakeSTS(t *testing.T, expires time.Time, forms chan<- url.Values) (*awsSTSSource, *atomic.Int32) {
	t.Helper()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if forms != nil {
			forms <- r.PostForm
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<GetWebIdentityTokenResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <GetWebIdentityTokenResult>
    <WebIdentityToken>token-%d</WebIdentityToken>
    <Expiration>%s</Expiration>
  </GetWebIdentityTokenResult>
</GetWebIdentityTokenResponse>`, n, expires.UTC().Format(time.RFC3339))
	}))
	t.Cleanup(server.Close)

	source := newAWSSTS(testAWSConfig(server.URL), testAudience)
	return source, &calls
}

func testAWSConfig(endpoint string) aws.Config {
	return aws.Config{
		Region:           "us-east-1",
		BaseEndpoint:     aws.String(endpoint),
		Credentials:      credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		RetryMaxAttempts: 1,
	}
}

func TestAWSSTSRequest(t *testing.T) {
	forms := make(chan url.Values, 1)
	source, _ := fakeSTS(t, time.Now().Add(5*time.Minute), forms)

	token, err := source.Token(t.Context())
	if err != nil {
		t.Fatalf("Token() error = %v", err)
	}
	if token != "token-1" {
		t.Errorf("Token() = %q, want token-1", token)
	}

	form := <-forms
	got := map[string]string{}
	for k := range form {
		got[k] = form.Get(k)
	}
	want := map[string]string{
		"Action":            "GetWebIdentityToken",
		"Version":           "2011-06-15",
		"Audience.member.1": testAudience,
		"SigningAlgorithm":  "ES384",
		"DurationSeconds":   "300",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("STS request (-want +got):\n%s", diff)
	}
}

func TestAWSSTSReusesTokenUntilAMinuteRemains(t *testing.T) {
	expires := time.Now().Add(5 * time.Minute)
	source, calls := fakeSTS(t, expires, nil)

	for _, tc := range []struct {
		remaining time.Duration
		want      string
	}{
		{remaining: 5 * time.Minute, want: "token-1"},
		{remaining: 61 * time.Second, want: "token-1"},
		{remaining: 59 * time.Second, want: "token-2"},
	} {
		source.now = func() time.Time { return expires.Add(-tc.remaining) }
		got, err := source.Token(t.Context())
		if err != nil {
			t.Fatalf("Token() with %v remaining error = %v", tc.remaining, err)
		}
		if got != tc.want {
			t.Errorf("Token() with %v remaining = %q, want %q", tc.remaining, got, tc.want)
		}
	}

	if got := calls.Load(); got != 2 {
		t.Errorf("STS calls = %d, want 2", got)
	}
}

func TestAWSSTSConcurrentCallersShareOneFetch(t *testing.T) {
	source, calls := fakeSTS(t, time.Now().Add(5*time.Minute), nil)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := source.Token(t.Context()); err != nil {
				t.Errorf("Token() error = %v", err)
			}
		})
	}
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Errorf("STS calls = %d, want 1", got)
	}
}

func TestAWSSTSErrors(t *testing.T) {
	for _, tc := range []struct {
		code string
		want string
	}{
		{code: "OutboundWebIdentityFederationDisabled", want: "aws iam enable-outbound-web-identity-federation"},
		{code: "AccessDenied", want: "needs permission for sts:GetWebIdentityToken"},
		{code: "JWTPayloadSizeExceeded", want: "JWTPayloadSizeExceeded"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprintf(w, `<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>nope</Message></Error></ErrorResponse>`, tc.code)
			}))
			defer server.Close()

			_, err := newAWSSTS(testAWSConfig(server.URL), testAudience).Token(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Token() error = %v, want %q", err, tc.want)
			}
		})
	}
}
