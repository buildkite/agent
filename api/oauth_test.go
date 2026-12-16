package api_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/logger"
	"github.com/google/go-cmp/cmp"
)

func TestExchangeOIDCToken(t *testing.T) {
	t.Parallel()

	const wantAssertion = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJqb2ItMTIzIn0.signature"
	wantToken := &api.OAuthToken{
		AccessToken: "bkwi_" + "MTIzNDU.4hZfF3sRNuRUMZm5m9xGcH2xWCqzHzSHEeq6onKMDAtY",
		TokenType:   "Bearer",
		ExpiresIn:   1200,
		Scope:       "read_builds write_builds",
	}

	t.Run("omits optional scope and expires_in and sends no Authorization header", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodPost {
				t.Errorf("Method = %q, want POST", req.Method)
			}
			if req.URL.Path != "/oauth/token" {
				t.Errorf("URL.Path = %q, want /oauth/token", req.URL.Path)
			}
			if auth := req.Header.Get("Authorization"); auth != "" {
				t.Errorf("Authorization = %q, want empty", auth)
			}
			if ct := req.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
				t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", ct)
			}

			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("io.ReadAll(req.Body) = %v", err)
			}
			gotForm, err := url.ParseQuery(string(body))
			if err != nil {
				t.Fatalf("url.ParseQuery(%q) = %v", body, err)
			}
			wantForm := url.Values{
				"grant_type":            {"client_credentials"},
				"client_id":             {"0123456789abcdef0123"},
				"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
				"client_assertion":      {wantAssertion},
			}
			if diff := cmp.Diff(gotForm, wantForm); diff != "" {
				t.Errorf("form diff (-got +want):\n%s", diff)
			}

			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":1200,"scope":"read_builds write_builds"}`, wantToken.AccessToken)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL + "/oauth/token",
		})
		got, resp, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: wantAssertion,
		})
		if err != nil {
			t.Fatalf("ExchangeOIDCToken() error = %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("resp.StatusCode = %d, want 200", resp.StatusCode)
		}
		if diff := cmp.Diff(got, wantToken); diff != "" {
			t.Errorf("token diff (-got +want):\n%s", diff)
		}
	})

	t.Run("sends optional scope and expires_in", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("io.ReadAll(req.Body) = %v", err)
			}
			gotForm, err := url.ParseQuery(string(body))
			if err != nil {
				t.Fatalf("url.ParseQuery(%q) = %v", body, err)
			}
			wantForm := url.Values{
				"grant_type":            {"client_credentials"},
				"client_id":             {"0123456789abcdef0123"},
				"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
				"client_assertion":      {wantAssertion},
				"scope":                 {"read_builds write_builds"},
				"expires_in":            {"600"},
			}
			if diff := cmp.Diff(gotForm, wantForm); diff != "" {
				t.Errorf("form diff (-got +want):\n%s", diff)
			}

			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"access_token":%q,"token_type":"Bearer","expires_in":600,"scope":"read_builds write_builds"}`, wantToken.AccessToken)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{
			Endpoint: server.URL + "/oauth/token",
		})
		got, _, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: wantAssertion,
			Scope:           "read_builds write_builds",
			ExpiresIn:       600,
		})
		if err != nil {
			t.Fatalf("ExchangeOIDCToken() error = %v", err)
		}
		if got.ExpiresIn != 600 {
			t.Errorf("got.ExpiresIn = %d, want 600", got.ExpiresIn)
		}
	})
}

func TestExchangeOIDCTokenErrors(t *testing.T) {
	t.Parallel()

	t.Run("parses RFC 6749 error_description", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(rw, `{"error":"invalid_client","error_description":"Token audience does not match"}`)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL + "/oauth/token"})
		_, resp, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: "assertion",
		})
		if err == nil {
			t.Fatal("ExchangeOIDCToken() error = nil, want non-nil")
		}
		if resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("resp = %v, want 401", resp)
		}

		var errResp *api.ErrorResponse
		if !errors.As(err, &errResp) {
			t.Fatalf("err = %T, want *api.ErrorResponse", err)
		}
		if want := "Token audience does not match"; errResp.Message != want {
			t.Errorf("errResp.Message = %q, want %q", errResp.Message, want)
		}
	})

	t.Run("falls back to RFC 6749 error code when error_description is absent", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(rw, `{"error":"invalid_client"}`)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL + "/oauth/token"})
		_, _, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: "assertion",
		})
		var errResp *api.ErrorResponse
		if !errors.As(err, &errResp) {
			t.Fatalf("err = %T, want *api.ErrorResponse", err)
		}
		if want := "invalid_client"; errResp.Message != want {
			t.Errorf("errResp.Message = %q, want %q", errResp.Message, want)
		}
	})

	t.Run("maps RateLimit-WorkloadIdentityTokenExchange-Reset to Retry-After when Retry-After is absent", func(t *testing.T) {
		t.Parallel()

		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("RateLimit-WorkloadIdentityTokenExchange-Reset", "4")
			rw.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(rw, `{"error":"rate_limit_exceeded","error_description":"Too many token requests"}`)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL + "/oauth/token"})
		_, resp, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: "assertion",
		})
		if err == nil {
			t.Fatal("ExchangeOIDCToken() error = nil, want non-nil")
		}
		if got := resp.Header.Get("Retry-After"); got != "4" {
			t.Errorf("Retry-After = %q, want 4", got)
		}
	})

	t.Run("omits malformed JSON body on 200 response", func(t *testing.T) {
		t.Parallel()

		const secret = "bkwi_supersecrettokenvalue0123456789abcdef"
		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(rw, `{"access_token":%q`, secret)
		}))
		defer server.Close()

		client := api.NewClient(logger.Discard, api.Config{Endpoint: server.URL + "/oauth/token"})
		_, _, err := client.ExchangeOIDCToken(t.Context(), &api.OAuthTokenRequest{
			ClientID:        "0123456789abcdef0123",
			ClientAssertion: "assertion",
		})
		if err == nil {
			t.Fatal("ExchangeOIDCToken() error = nil, want non-nil")
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("err = %q, want secret omitted", err)
		}
	})
}
