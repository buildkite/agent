package clicommand

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/internal/redact"
	"github.com/buildkite/agent/v4/internal/replacer"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/google/go-cmp/cmp"
	"github.com/urfave/cli/v3"
)

func cloneCommandFlags(flags []cli.Flag) []cli.Flag {
	cloned := make([]cli.Flag, len(flags))
	for i, flag := range flags {
		switch f := flag.(type) {
		case *cli.StringFlag:
			cloned[i] = &cli.StringFlag{
				Name:     f.Name,
				Aliases:  f.Aliases,
				Usage:    f.Usage,
				Value:    f.Value,
				Sources:  f.Sources,
				Required: f.Required,
			}
		case *cli.StringSliceFlag:
			cloned[i] = &cli.StringSliceFlag{
				Name:     f.Name,
				Aliases:  f.Aliases,
				Usage:    f.Usage,
				Value:    f.Value,
				Sources:  f.Sources,
				Required: f.Required,
			}
		case *cli.IntFlag:
			cloned[i] = &cli.IntFlag{
				Name:     f.Name,
				Aliases:  f.Aliases,
				Usage:    f.Usage,
				Value:    f.Value,
				Sources:  f.Sources,
				Required: f.Required,
			}
		case *cli.BoolFlag:
			cloned[i] = &cli.BoolFlag{
				Name:     f.Name,
				Aliases:  f.Aliases,
				Usage:    f.Usage,
				Value:    f.Value,
				Sources:  f.Sources,
				Required: f.Required,
			}
		default:
			cloned[i] = flag
		}
	}
	return cloned
}

func runAPIRequestTokenApp(t *testing.T, stdin io.Reader, args ...string) (string, error) {
	t.Helper()

	cmd := *APIRequestTokenCommand
	cmd.Flags = cloneCommandFlags(cmd.Flags)

	var out bytes.Buffer
	app := &cli.Command{
		Name: "buildkite-agent",
		Commands: []*cli.Command{
			{
				Name:     "api",
				Commands: []*cli.Command{&cmd},
			},
		},
		Reader:    stdin,
		Writer:    &out,
		ErrWriter: io.Discard,
	}

	err := app.Run(t.Context(), append([]string{"buildkite-agent", "api", "request-token"}, args...))
	return out.String(), err
}

func TestAPIRequestTokenDefaultJobOIDCFlow(t *testing.T) {
	const (
		orgID            = "01900000-1111-2222-3333-444444444444"
		jobID            = "01900000-5555-6666-7777-888888888888"
		agentAccessToken = "bkaa_" + "MTIzNDU.4hZfF3sRNuRUMZm5m9xGcH2xWCqzHzSHEeq6onKMDAtY"
		clientID         = "0123456789abcdef0123"
		mintedJWT        = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJqdGkiOiJqdGktMSIsInN1YiI6ImpvYiJ9.sig1"
		mintedAPIToken   = "bkwi_" + "MTIzNDU.9kLmN2pQrStUvWxYz0123456789abcdefABCDEF0123"
	)

	var gotOIDCBody map[string]any
	var gotOAuthForm url.Values

	agentServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/jobs/"+jobID+"/oidc/tokens" {
			http.Error(rw, "unexpected path "+req.URL.Path, http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Token "+agentAccessToken {
			http.Error(rw, "unexpected auth "+got, http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(req.Body).Decode(&gotOIDCBody); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"token":%q}`, mintedJWT)
	}))
	defer agentServer.Close()

	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/oauth/token" {
			http.Error(rw, "unexpected path "+req.URL.Path, http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "" {
			http.Error(rw, "unexpected Authorization header", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		gotOAuthForm, err = url.ParseQuery(string(body))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":900,"scope":"read_builds write_builds<test>&more"}`, mintedAPIToken)
	}))
	defer oauthServer.Close()

	t.Setenv("BUILDKITE_ORGANIZATION_ID", orgID)
	t.Setenv("BUILDKITE_JOB_ID", jobID)
	t.Setenv("BUILDKITE_AGENT_ACCESS_TOKEN", agentAccessToken)
	t.Setenv("BUILDKITE_AGENT_ENDPOINT", agentServer.URL)
	t.Setenv("BUILDKITE_OAUTH_ENDPOINT", oauthServer.URL+"/oauth/token")
	t.Setenv("BUILDKITE_OIDC_TOKEN_CLAIMS", "organization_id")
	t.Setenv("BUILDKITE_OIDC_TOKEN_SUBJECT_CLAIM", "pipeline_id")

	t.Run("requires explicit opt out when redaction cannot be set up", func(t *testing.T) {
		t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
		t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")

		out, err := runAPIRequestTokenApp(t, nil, "--client-id", clientID)
		if err == nil {
			t.Fatal("runAPIRequestTokenApp() error = nil, want non-nil")
		}
		if out != "" {
			t.Fatalf("output = %q, want empty", out)
		}
		for _, want := range []string{
			"automatic API token redaction requires the Job API",
			"could leak in logs without redaction",
			"--skip-redaction",
			"BUILDKITE_AGENT_API_REQUEST_TOKEN_SKIP_TOKEN_REDACTION=true",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want containing %q", err.Error(), want)
			}
		}
	})

	t.Run("redacts both OIDC JWT and access_token before printing raw token", func(t *testing.T) {
		var redactedLog bytes.Buffer
		rd := redact.New(&redactedLog, nil)
		socketPath, err := jobapi.NewSocketPath(os.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		jobServer, sockToken, err := jobapi.NewServer(shell.TestingLogger{T: t}, socketPath, nil, replacer.NewMux(rd))
		if err != nil {
			t.Fatal(err)
		}
		if err := jobServer.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = jobServer.Stop() })
		t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", socketPath)
		t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", sockToken)

		out, err := runAPIRequestTokenApp(t, nil,
			"--client-id", clientID,
			"--scope", "read_builds,write_builds",
			"--scope", "read_organizations",
			"--lifetime", "900",
		)
		if err != nil {
			t.Fatalf("runAPIRequestTokenApp() error = %v", err)
		}
		if want := mintedAPIToken + "\n"; out != want {
			t.Errorf("output = %q, want %q", out, want)
		}

		wantOIDC := map[string]any{
			"audience": "https://api.buildkite.com/v2/organizations/" + orgID,
			"lifetime": float64(3600),
		}
		if diff := cmp.Diff(gotOIDCBody, wantOIDC); diff != "" {
			t.Errorf("OIDC request body diff (-got +want):\n%s", diff)
		}

		wantForm := url.Values{
			"grant_type":            {"client_credentials"},
			"client_id":             {clientID},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
			"client_assertion":      {mintedJWT},
			"scope":                 {"read_builds write_builds read_organizations"},
			"expires_in":            {"900"},
		}
		if diff := cmp.Diff(gotOAuthForm, wantForm); diff != "" {
			t.Errorf("OAuth form diff (-got +want):\n%s", diff)
		}

		if _, err := fmt.Fprintf(rd, "jwt=%s api=%s\n", mintedJWT, mintedAPIToken); err != nil {
			t.Fatal(err)
		}
		if err := rd.Flush(); err != nil {
			t.Fatal(err)
		}
		if got, want := redactedLog.String(), "jwt=[REDACTED] api=[REDACTED]\n"; got != want {
			t.Errorf("redacted log = %q, want %q", got, want)
		}
	})

	t.Run("prints unescaped JSON with --format json", func(t *testing.T) {
		t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
		t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")
		t.Setenv("BUILDKITE_AGENT_API_REQUEST_TOKEN_SKIP_TOKEN_REDACTION", "true")

		out, err := runAPIRequestTokenApp(t, nil, "--client-id", clientID, "--format", "json")
		if err != nil {
			t.Fatalf("runAPIRequestTokenApp() error = %v", err)
		}
		want := fmt.Sprintf("{\"access_token\":%q,\"token_type\":\"Bearer\",\"expires_in\":900,\"scope\":\"read_builds write_builds<test>&more\"}\n", mintedAPIToken)
		if out != want {
			t.Errorf("output = %q, want %q", out, want)
		}
	})

	t.Run("never logs plaintext tokens when BUILDKITE_AGENT_DEBUG_HTTP=true", func(t *testing.T) {
		t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
		t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")
		t.Setenv("BUILDKITE_AGENT_DEBUG_HTTP", "true")

		stderr := captureFile(t, &os.Stderr)
		out, err := runAPIRequestTokenApp(t, nil, "--client-id", clientID, "--skip-redaction", "--debug")
		if err != nil {
			t.Fatalf("runAPIRequestTokenApp() error = %v", err)
		}
		if want := mintedAPIToken + "\n"; out != want {
			t.Errorf("output = %q, want %q", out, want)
		}
		logs := stderr()
		if strings.Contains(logs, mintedJWT) || strings.Contains(logs, mintedAPIToken) {
			t.Errorf("stderr leaked token: %q", logs)
		}
	})
}

func TestAPIRequestTokenWithExplicitOIDCTokenSources(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "")
	t.Setenv("BUILDKITE_JOB_ID", "")
	t.Setenv("BUILDKITE_AGENT_ACCESS_TOKEN", "")
	t.Setenv("BUILDKITE_AGENT_ENDPOINT", "")
	t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
	t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")

	const wantAPIToken = "bkwi_" + "MTIzNDU.externalCallerToken0123456789abcdefABCDEF"

	var gotAssertion string
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		gotAssertion = form.Get("client_assertion")
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":600,"scope":"read_builds"}`, wantAPIToken)
	}))
	defer oauthServer.Close()

	t.Run("literal JWT", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJsaXRlcmFsIn0.sig"
		out, err := runAPIRequestTokenApp(t, nil,
			"--client-id", "fedcba9876543210fedc",
			"--oidc-token", jwt,
			"--oauth-endpoint", oauthServer.URL+"/oauth/token",
			"--skip-redaction",
		)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out, wantAPIToken+"\n")
		}
	})

	t.Run("file reference", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJmaWxlIn0.sig"
		path := filepath.Join(t.TempDir(), "oidc.jwt")
		if err := os.WriteFile(path, []byte(jwt+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runAPIRequestTokenApp(t, nil,
			"--client-id", "fedcba9876543210fedc",
			"--oidc-token", "file://"+path,
			"--oauth-endpoint", oauthServer.URL+"/oauth/token",
			"--skip-redaction",
		)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out, wantAPIToken+"\n")
		}
	})

	t.Run("fd reference", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJmZCJ9.sig"
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString(jwt + "\n"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		fd := dupFd(t, r)
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}

		out, err := runAPIRequestTokenApp(t, nil,
			"--client-id", "fedcba9876543210fedc",
			"--oidc-token", "fd://"+strconv.FormatUint(uint64(fd), 10),
			"--oauth-endpoint", oauthServer.URL+"/oauth/token",
			"--skip-redaction",
		)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out, wantAPIToken+"\n")
		}
	})

	t.Run("stdin reference", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzdGRpbiJ9.sig"
		out, err := runAPIRequestTokenApp(t, strings.NewReader(jwt+"\n"),
			"--client-id", "fedcba9876543210fedc",
			"--oidc-token", "-",
			"--oauth-endpoint", oauthServer.URL+"/oauth/token",
			"--skip-redaction",
		)
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out, wantAPIToken+"\n")
		}
	})
}

func TestAPIRequestTokenMintsFreshJobOIDCTokenOnRetry(t *testing.T) {
	t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
	t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "org-123")
	t.Setenv("BUILDKITE_JOB_ID", "job-123")
	t.Setenv("BUILDKITE_AGENT_ACCESS_TOKEN", "agent-token")

	var oidcCalls atomic.Int32
	agentServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		n := oidcCalls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"token":"eyJhbGciOiJSUzI1NiJ9.eyJqdGkiOiJqdGkt%dIn0.sig"}`, n)
	}))
	defer agentServer.Close()

	var (
		mu             sync.Mutex
		seenAssertions = map[string]bool{}
		oauthCalls     int
		firstAttemptAt time.Time
	)
	const wantAPIToken = "bkwi_" + "MTIzNDU.freshRetryToken0123456789abcdefABCDEF0123"
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		assertion := form.Get("client_assertion")

		mu.Lock()
		oauthCalls++
		callNum := oauthCalls
		reused := seenAssertions[assertion]
		seenAssertions[assertion] = true
		if callNum == 1 {
			firstAttemptAt = time.Now()
		}
		elapsed := time.Since(firstAttemptAt)
		mu.Unlock()

		if reused {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(rw, `{"error":"invalid_grant","error_description":"jti already consumed"}`)
			return
		}

		if callNum == 1 {
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("RateLimit-WorkloadIdentityTokenExchange-Reset", "2")
			rw.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(rw, `{"error":"rate_limit_exceeded","error_description":"slow down"}`)
			return
		}

		if elapsed < 2*time.Second {
			t.Errorf("retried after %s, want at least 2s from RateLimit-WorkloadIdentityTokenExchange-Reset", elapsed)
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":1200,"scope":"read_builds"}`, wantAPIToken)
	}))
	defer oauthServer.Close()

	out, err := runAPIRequestTokenApp(t, nil,
		"--client-id", "0123456789abcdef0123",
		"--endpoint", agentServer.URL,
		"--oauth-endpoint", oauthServer.URL+"/oauth/token",
		"--skip-redaction",
	)
	if err != nil {
		t.Fatalf("runAPIRequestTokenApp() error = %v", err)
	}
	if out != wantAPIToken+"\n" {
		t.Errorf("output = %q, want %q", out, wantAPIToken+"\n")
	}
	if got := oidcCalls.Load(); got != 2 {
		t.Errorf("oidcCalls = %d, want 2", got)
	}
}

func TestAPIRequestTokenRefusalExits77AndCapturesSanitizedError(t *testing.T) {
	const (
		leakedJWT      = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJsZWFrZWQifQ.signature"
		leakedAPIToken = "bkwi_" + "MTIzNDU.leakedWorkloadToken0123456789abcdefABCDEF"
	)

	reports := startAgentErrorTestServer(t)
	var oauthCalls atomic.Int32
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		oauthCalls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(rw, `{"error":"invalid_grant","error_description":"rejected assertion %s and token %s"}`, leakedJWT, leakedAPIToken)
	}))
	defer oauthServer.Close()

	_, err := runAPIRequestTokenApp(t, nil,
		"--client-id", "0123456789abcdef0123",
		"--oidc-token", leakedJWT,
		"--oauth-endpoint", oauthServer.URL+"/oauth/token",
	)
	if err == nil {
		t.Fatal("runAPIRequestTokenApp() error = nil, want refusal")
	}

	var exitErr *ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("err = %v (%T), want *ExitError", err, err)
	}
	if got := exitErr.Code(); got != OIDCTokenRefusedExitStatus {
		t.Errorf("exitErr.Code() = %d, want %d", got, OIDCTokenRefusedExitStatus)
	}
	if got := oauthCalls.Load(); got != 1 {
		t.Errorf("oauthCalls = %d, want 1 (refusals must not retry)", got)
	}

	if strings.Contains(err.Error(), leakedJWT) || strings.Contains(err.Error(), leakedAPIToken) {
		t.Errorf("error leaked secret: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("error = %q, want containing invalid_grant", err.Error())
	}

	if len(*reports) != 1 {
		t.Fatalf("reports = %+v, want 1 report", *reports)
	}
	report := (*reports)[0]
	if report.Code != "buildkite.api_token_request_failed" {
		t.Errorf("report.Code = %q, want buildkite.api_token_request_failed", report.Code)
	}
	if strings.Contains(report.Message, leakedJWT) || strings.Contains(report.Message, leakedAPIToken) {
		t.Errorf("captured report leaked secret: %q", report.Message)
	}
	if !strings.Contains(report.Message, "Buildkite refused the request") {
		t.Errorf("report.Message = %q, want refusal guidance", report.Message)
	}
}

func TestAPIRequestTokenJobOIDCRefusalExits77(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "org-123")
	t.Setenv("BUILDKITE_JOB_ID", "job-123")
	t.Setenv("BUILDKITE_AGENT_ACCESS_TOKEN", "agent-token")

	reports := startAgentErrorTestServer(t)
	var oidcCalls atomic.Int32
	agentServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		oidcCalls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(rw, `{"message":"OIDC tokens disabled"}`)
	}))
	defer agentServer.Close()

	_, err := runAPIRequestTokenApp(t, nil,
		"--client-id", "0123456789abcdef0123",
		"--endpoint", agentServer.URL,
	)
	if err == nil {
		t.Fatal("runAPIRequestTokenApp() error = nil, want refusal")
	}

	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code() != OIDCTokenRefusedExitStatus {
		t.Fatalf("err = %v (%T), want ExitError(%d)", err, err, OIDCTokenRefusedExitStatus)
	}
	if got := oidcCalls.Load(); got != 1 {
		t.Errorf("oidcCalls = %d, want 1", got)
	}
	if len(*reports) != 1 || (*reports)[0].Code != "buildkite.api_token_request_failed" {
		t.Errorf("reports = %+v, want one buildkite.api_token_request_failed", *reports)
	}
}

func TestAPIRequestTokenValidationErrors(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "org-123")
	t.Setenv("BUILDKITE_JOB_ID", "job-123")
	t.Setenv("BUILDKITE_AGENT_ACCESS_TOKEN", "agent-token")

	t.Run("missing client-id", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil)
		if err == nil || !strings.Contains(err.Error(), "client-id") {
			t.Fatalf("error = %v, want missing client-id", err)
		}
	})

	t.Run("blank client-id", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "   ")
		if err == nil || !strings.Contains(err.Error(), "client-id") {
			t.Fatalf("error = %v, want blank client-id error", err)
		}
	})

	t.Run("positional arguments rejected", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "read_builds")
		if err == nil || !strings.Contains(err.Error(), "positional arguments") {
			t.Fatalf("error = %v, want positional arguments error", err)
		}
	})

	t.Run("negative lifetime rejected", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--lifetime", "-1")
		if err == nil || !strings.Contains(err.Error(), "between 0 and 3600") {
			t.Fatalf("error = %v, want lifetime range error", err)
		}
	})

	t.Run("lifetime over 3600 rejected", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--lifetime", "3601")
		if err == nil || !strings.Contains(err.Error(), "between 0 and 3600") {
			t.Fatalf("error = %v, want lifetime range error", err)
		}
	})

	t.Run("invalid format rejected", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--format", "env")
		if err == nil || !strings.Contains(err.Error(), "Supported values are 'default' and 'json'") {
			t.Fatalf("error = %v, want format error", err)
		}
	})

	t.Run("blank scope flag rejected instead of widening to all scopes", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--scope", " , ")
		if err == nil || !strings.Contains(err.Error(), "scope must not be empty") {
			t.Fatalf("error = %v, want empty scope error", err)
		}
	})

	t.Run("blank oidc-token flag rejected instead of falling back to job OIDC", func(t *testing.T) {
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--oidc-token", "")
		if err == nil || !strings.Contains(err.Error(), "oidc-token must not be empty") {
			t.Fatalf("error = %v, want empty oidc-token error", err)
		}
	})

	t.Run("file oidc-token error redacts accidental JWT path", func(t *testing.T) {
		const accidentalJWT = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJhY2NpZGVudCJ9.signature"
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--oidc-token", "file://"+accidentalJWT)
		if err == nil {
			t.Fatal("error = nil, want file error")
		}
		if strings.Contains(err.Error(), accidentalJWT) {
			t.Fatalf("error echoed JWT: %q", err.Error())
		}
	})

	t.Run("missing BUILDKITE_ORGANIZATION_ID when --oidc-token omitted", func(t *testing.T) {
		t.Setenv("BUILDKITE_ORGANIZATION_ID", "")
		_, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123")
		if err == nil || !strings.Contains(err.Error(), "BUILDKITE_ORGANIZATION_ID") {
			t.Fatalf("error = %v, want BUILDKITE_ORGANIZATION_ID error", err)
		}
	})

	t.Run("unsupported OIDC customization flags are rejected", func(t *testing.T) {
		if _, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--audience", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Errorf("--audience error = %v, want undefined flag error", err)
		}
		if _, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--subject-claim", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Errorf("--subject-claim error = %v, want undefined flag error", err)
		}
		if _, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--claim", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Errorf("--claim error = %v, want undefined flag error", err)
		}
		if _, err := runAPIRequestTokenApp(t, nil, "--client-id", "0123456789abcdef0123", "--env-var", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Errorf("--env-var error = %v, want undefined flag error", err)
		}
	})
}
