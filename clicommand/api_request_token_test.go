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
	"os/exec"
	"path/filepath"
	"runtime"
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
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
	"github.com/urfave/cli/v3"
)

func baseAPIRequestTokenConfig(agentURL, oauthURL string) APIRequestTokenConfig {
	return APIRequestTokenConfig{
		AgentAccessToken: "bkaa_" + "MTIzNDU.4hZfF3sRNuRUMZm5m9xGcH2xWCqzHzSHEeq6onKMDAtY",
		Endpoint:         agentURL,
		ClientID:         "0123456789abcdef0123",
		Format:           "default",
		Job:              "01900000-5555-6666-7777-888888888888",
		OAuthEndpoint:    oauthURL,
		SkipRedaction:    true,
	}
}

func TestDefaultOIDCAudience(t *testing.T) {
	t.Parallel()

	const orgID = "01900000-1111-2222-3333-444444444444"
	if got, want := defaultOIDCAudience("https://buildkite.com/oauth/token", orgID), "https://api.buildkite.com/v2/organizations/"+orgID; got != want {
		t.Errorf("prod audience = %q, want %q", got, want)
	}
	if got, want := defaultOIDCAudience("http://buildkite.localhost:3000/oauth/token", orgID), "http://api.buildkite.localhost:3000/v2/organizations/"+orgID; got != want {
		t.Errorf("dev audience = %q, want %q", got, want)
	}
	if got, want := defaultOIDCAudience("https://staging.buildkite.com/oauth/token", orgID), "https://api.staging.buildkite.com/v2/organizations/"+orgID; got != want {
		t.Errorf("staging audience = %q, want %q", got, want)
	}
	if got, want := defaultOIDCAudience("https://api.buildkite.com/oauth/token", orgID), "https://api.buildkite.com/v2/organizations/"+orgID; got != want {
		t.Errorf("api-prefixed audience = %q, want %q", got, want)
	}
	if got, want := defaultOIDCAudience("http://127.0.0.1:45678/oauth/token", orgID), "https://api.buildkite.com/v2/organizations/"+orgID; got != want {
		t.Errorf("loopback IP audience = %q, want %q", got, want)
	}
	if got, want := defaultOIDCAudience("http://localhost:3000/oauth/token", orgID), "https://api.buildkite.com/v2/organizations/"+orgID; got != want {
		t.Errorf("localhost audience = %q, want %q", got, want)
	}
}

func TestAPIRequestTokenDefaultJobOIDCFlow(t *testing.T) {
	const (
		orgID          = "01900000-1111-2222-3333-444444444444"
		jobID          = "01900000-5555-6666-7777-888888888888"
		mintedJWT      = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJqdGkiOiJqdGktMSIsInN1YiI6ImpvYiJ9.sig1"
		mintedAPIToken = "bkwi_" + "MTIzNDU.9kLmN2pQrStUvWxYz0123456789abcdefABCDEF0123"
	)

	var (
		oidcRequests  atomic.Int32
		oauthRequests atomic.Int32
		gotOIDCBody   map[string]any
		gotOAuthForm  url.Values
	)

	agentServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		oidcRequests.Add(1)
		if req.URL.Path != "/jobs/"+jobID+"/oidc/tokens" {
			http.Error(rw, "unexpected path "+req.URL.Path, http.StatusNotFound)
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
		oauthRequests.Add(1)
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

	t.Run("requires explicit opt out when redaction cannot be set up", func(t *testing.T) {
		t.Setenv("BUILDKITE_AGENT_JOB_API_SOCKET", "")
		t.Setenv("BUILDKITE_AGENT_JOB_API_TOKEN", "")

		cfg := baseAPIRequestTokenConfig(agentServer.URL, oauthServer.URL+"/oauth/token")
		cfg.SkipRedaction = false

		var out bytes.Buffer
		err := apiRequestToken(t.Context(), cfg, nil, &out, logger.NewBuffer())
		if err == nil {
			t.Fatal("apiRequestToken() error = nil, want non-nil")
		}
		if out.String() != "" {
			t.Fatalf("output = %q, want empty", out.String())
		}
		if oidcRequests.Load() != 0 || oauthRequests.Load() != 0 {
			t.Errorf("requests = (%d oidc, %d oauth), want (0, 0) before redaction setup", oidcRequests.Load(), oauthRequests.Load())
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

		cfg := baseAPIRequestTokenConfig(agentServer.URL, oauthServer.URL+"/oauth/token")
		cfg.SkipRedaction = false
		cfg.Scopes = []string{"read_builds", "write_builds", "read_organizations"}
		cfg.Lifetime = 900

		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), cfg, nil, &out, logger.NewBuffer()); err != nil {
			t.Fatalf("apiRequestToken() error = %v", err)
		}
		if want := mintedAPIToken + "\n"; out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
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
			"client_id":             {cfg.ClientID},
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
		cfg := baseAPIRequestTokenConfig(agentServer.URL, oauthServer.URL+"/oauth/token")
		cfg.Format = "json"

		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), cfg, nil, &out, logger.NewBuffer()); err != nil {
			t.Fatalf("apiRequestToken() error = %v", err)
		}
		want := fmt.Sprintf("{\"access_token\":%q,\"token_type\":\"Bearer\",\"expires_in\":900,\"scope\":\"read_builds write_builds<test>&more\"}\n", mintedAPIToken)
		if out.String() != want {
			t.Errorf("output = %q, want %q", out.String(), want)
		}
	})
}

func TestAPIRequestTokenWithExplicitOIDCTokenSources(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "")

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

	externalCfg := func(oidcToken string) APIRequestTokenConfig {
		return APIRequestTokenConfig{
			ClientID:      "fedcba9876543210fedc",
			OIDCToken:     oidcToken,
			Format:        "default",
			OAuthEndpoint: oauthServer.URL + "/oauth/token",
			SkipRedaction: true,
		}
	}

	t.Run("literal JWT", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJsaXRlcmFsIn0.sig"
		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), externalCfg(jwt), nil, &out, logger.NewBuffer()); err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out.String() != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out.String(), wantAPIToken+"\n")
		}
	})

	t.Run("file reference", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJmaWxlIn0.sig"
		path := filepath.Join(t.TempDir(), "oidc.jwt")
		if err := os.WriteFile(path, []byte(jwt+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), externalCfg("file://"+path), nil, &out, logger.NewBuffer()); err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out.String() != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out.String(), wantAPIToken+"\n")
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

		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), externalCfg("fd://"+strconv.FormatUint(uint64(fd), 10)), nil, &out, logger.NewBuffer()); err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out.String() != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out.String(), wantAPIToken+"\n")
		}
	})

	t.Run("stdin reference", func(t *testing.T) {
		const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzdGRpbiJ9.sig"
		var out bytes.Buffer
		if err := apiRequestToken(t.Context(), externalCfg("-"), strings.NewReader(jwt+"\n"), &out, logger.NewBuffer()); err != nil {
			t.Fatalf("error = %v", err)
		}
		if gotAssertion != jwt {
			t.Errorf("client_assertion = %q, want %q", gotAssertion, jwt)
		}
		if out.String() != wantAPIToken+"\n" {
			t.Errorf("out = %q, want %q", out.String(), wantAPIToken+"\n")
		}
	})
}

func TestAPIRequestTokenMintsFreshJobOIDCTokenOnRetry(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "org-123")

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
			_, _ = fmt.Fprint(rw, `{"error":"invalid_client","error_description":"jti already consumed"}`)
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

	var out bytes.Buffer
	err := apiRequestToken(t.Context(), baseAPIRequestTokenConfig(agentServer.URL, oauthServer.URL+"/oauth/token"), nil, &out, logger.NewBuffer())
	if err != nil {
		t.Fatalf("apiRequestToken() error = %v", err)
	}
	if out.String() != wantAPIToken+"\n" {
		t.Errorf("output = %q, want %q", out.String(), wantAPIToken+"\n")
	}
	if got := oidcCalls.Load(); got != 2 {
		t.Errorf("oidcCalls = %d, want 2", got)
	}
}

func TestAPIRequestTokenRefusalExits77AndCapturesError(t *testing.T) {
	reports := startAgentErrorTestServer(t)
	var oauthCalls atomic.Int32
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		oauthCalls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(rw, `{"error":"invalid_client","error_description":"Client assertion has expired"}`)
	}))
	defer oauthServer.Close()

	cfg := APIRequestTokenConfig{
		ClientID:      "0123456789abcdef0123",
		OIDCToken:     "-",
		Format:        "default",
		OAuthEndpoint: oauthServer.URL + "/oauth/token",
	}

	err := apiRequestToken(t.Context(), cfg, strings.NewReader("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJleHBpcmVkIn0.sig\n"), io.Discard, logger.NewBuffer())
	if err == nil {
		t.Fatal("apiRequestToken() error = nil, want refusal")
	}

	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code() != OIDCTokenRefusedExitStatus {
		t.Fatalf("err = %v (%T), want ExitError(%d)", err, err, OIDCTokenRefusedExitStatus)
	}
	if got := oauthCalls.Load(); got != 1 {
		t.Errorf("oauthCalls = %d, want 1", got)
	}
	if !strings.Contains(err.Error(), "Client assertion has expired") {
		t.Errorf("error = %q, want containing error_description", err.Error())
	}

	if len(*reports) != 1 {
		t.Fatalf("reports = %+v, want 1 report", *reports)
	}
	report := (*reports)[0]
	if report.Code != "buildkite.api_token_request_failed" || !strings.Contains(report.Message, "Client assertion has expired") {
		t.Errorf("report = %+v, want buildkite.api_token_request_failed containing server error", report)
	}
}

func TestAPIRequestTokenCLIFlags(t *testing.T) {
	t.Setenv("BUILDKITE_AGENT_DEBUG_HTTP", "true")

	const wantAPIToken = "bkwi_" + "MTIzNDU.cliFlagIntegrationToken0123456789abcdef"
	var gotScope string
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		gotScope = form.Get("scope")
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":600,"scope":"read_builds write_builds"}`, wantAPIToken)
	}))
	defer oauthServer.Close()

	runCLI := func(stdin io.Reader, args ...string) (string, error) {
		cmd := *APIRequestTokenCommand
		var out bytes.Buffer
		app := &cli.Command{
			Name:      "buildkite-agent",
			Commands:  []*cli.Command{{Name: "api", Commands: []*cli.Command{&cmd}}},
			Reader:    stdin,
			Writer:    &out,
			ErrWriter: io.Discard,
		}
		err := app.Run(t.Context(), append([]string{"buildkite-agent", "api", "request-token"}, args...))
		return out.String(), err
	}

	stderr := captureFile(t, &os.Stderr)
	out, err := runCLI(
		strings.NewReader("eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJjbGkifQ.sig\n"),
		"--client-id", "0123456789abcdef0123",
		"--oidc-token", "-",
		"--scope", "read_builds,write_builds",
		"--oauth-endpoint", oauthServer.URL+"/oauth/token",
		"--skip-redaction",
		"--debug",
	)
	if err != nil {
		t.Fatalf("runCLI() error = %v", err)
	}
	if out != wantAPIToken+"\n" {
		t.Errorf("output = %q, want %q", out, wantAPIToken+"\n")
	}
	if gotScope != "read_builds write_builds" {
		t.Errorf("scope = %q, want %q", gotScope, "read_builds write_builds")
	}
	if logs := stderr(); strings.Contains(logs, wantAPIToken) {
		t.Errorf("stderr leaked token with BUILDKITE_AGENT_DEBUG_HTTP=true: %q", logs)
	}

	if _, err := runCLI(nil, "--client-id", "0123456789abcdef0123", "extra"); err == nil || !strings.Contains(err.Error(), "positional arguments") {
		t.Errorf("positional arg error = %v, want positional arguments error", err)
	}
	if _, err := runCLI(nil, "--client-id", "0123456789abcdef0123", "--audience", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Errorf("--audience error = %v, want undefined flag error", err)
	}
	if _, err := runCLI(nil, "--client-id", "0123456789abcdef0123", "--claim", "val"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Errorf("--claim error = %v, want undefined flag error", err)
	}
}

func TestAPIRequestTokenValidation(t *testing.T) {
	t.Setenv("BUILDKITE_ORGANIZATION_ID", "org-123")

	cfg := baseAPIRequestTokenConfig("http://127.0.0.1:1", "http://127.0.0.1:1/oauth/token")

	noClient := cfg
	noClient.ClientID = ""
	if err := apiRequestToken(t.Context(), noClient, nil, io.Discard, logger.NewBuffer()); err == nil || !strings.Contains(err.Error(), "client-id") {
		t.Errorf("empty client-id error = %v, want client-id error", err)
	}

	badLifetime := cfg
	badLifetime.Lifetime = 3601
	if err := apiRequestToken(t.Context(), badLifetime, nil, io.Discard, logger.NewBuffer()); err == nil || !strings.Contains(err.Error(), "between 0 and 3600") {
		t.Errorf("lifetime 3601 error = %v, want range error", err)
	}

	badFormat := cfg
	badFormat.Format = "env"
	if err := apiRequestToken(t.Context(), badFormat, nil, io.Discard, logger.NewBuffer()); err == nil || !strings.Contains(err.Error(), "Supported values are 'default' and 'json'") {
		t.Errorf("format env error = %v, want format error", err)
	}

	t.Setenv("BUILDKITE_ORGANIZATION_ID", "")
	if err := apiRequestToken(t.Context(), cfg, nil, io.Discard, logger.NewBuffer()); err == nil || !strings.Contains(err.Error(), "BUILDKITE_ORGANIZATION_ID") {
		t.Errorf("missing org ID error = %v, want BUILDKITE_ORGANIZATION_ID error", err)
	}
}

func TestAPIRequestTokenReexecScrubsOIDCTokenFromCmdline(t *testing.T) {
	if os.Getenv("TEST_API_REQUEST_TOKEN_SUBPROCESS") == "1" {
		var cliArgs []string
		for i, a := range os.Args {
			if a == "--" {
				cliArgs = append([]string{"buildkite-agent"}, os.Args[i+1:]...)
				break
			}
		}
		cmd := *APIRequestTokenCommand
		app := &cli.Command{
			Name:      "buildkite-agent",
			Commands:  []*cli.Command{{Name: "api", Commands: []*cli.Command{&cmd}}},
			Writer:    os.Stdout,
			ErrWriter: os.Stderr,
		}
		if err := app.Run(t.Context(), cliArgs); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	if runtime.GOOS == "windows" {
		t.Skip("re-exec scrubbing only runs on Unix")
	}

	const (
		secretJWT    = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJyZWV4ZWMtc2VjcmV0In0.sig"
		wantAPIToken = "bkwi_" + "MTIzNDU.reexecVerifiedToken0123456789abcdefABCDEF"
	)

	var (
		childPID     atomic.Int32
		gotAssertion string
		gotCmdline   string
	)
	oauthServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		gotAssertion = form.Get("client_assertion")
		if runtime.GOOS == "linux" {
			if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", childPID.Load())); err == nil {
				gotCmdline = string(data)
			}
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":600,"scope":"read_builds"}`, wantAPIToken)
	}))
	defer oauthServer.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sub := exec.CommandContext(t.Context(), exe,
		"-test.run=^TestAPIRequestTokenReexecScrubsOIDCTokenFromCmdline$",
		"--",
		"api", "request-token",
		"--client-id", "0123456789abcdef0123",
		"--oidc-token", secretJWT,
		"--oauth-endpoint", oauthServer.URL+"/oauth/token",
		"--skip-redaction",
	)
	sub.Env = append(os.Environ(), "TEST_API_REQUEST_TOKEN_SUBPROCESS=1")
	var stdout, stderr bytes.Buffer
	sub.Stdout = &stdout
	sub.Stderr = &stderr
	if err := sub.Start(); err != nil {
		t.Fatal(err)
	}
	childPID.Store(int32(sub.Process.Pid))
	if err := sub.Wait(); err != nil {
		t.Fatalf("subprocess failed: %v (stderr: %s)", err, stderr.String())
	}

	if gotAssertion != secretJWT {
		t.Errorf("client_assertion = %q, want %q", gotAssertion, secretJWT)
	}
	if stdout.String() != wantAPIToken+"\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), wantAPIToken+"\n")
	}
	if runtime.GOOS == "linux" {
		if strings.Contains(gotCmdline, secretJWT) {
			t.Errorf("/proc/pid/cmdline still contained literal JWT: %q", gotCmdline)
		}
		if !strings.Contains(gotCmdline, "fd://") {
			t.Errorf("/proc/pid/cmdline = %q, want fd:// replacement", gotCmdline)
		}
	}
}
