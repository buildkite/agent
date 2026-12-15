package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/agenthttp"
)

type OAuthToken struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
	Scope       string `json:"scope"`
}

type OAuthTokenRequest struct {
	ClientID        string
	ClientAssertion string
	Scope           string
	ExpiresIn       int
}

func (c *Client) ExchangeOIDCToken(ctx context.Context, methodReq *OAuthTokenRequest) (*OAuthToken, *Response, error) {
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {methodReq.ClientID},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {methodReq.ClientAssertion},
	}
	if methodReq.Scope != "" {
		form.Set("scope", methodReq.Scope)
	}
	if methodReq.ExpiresIn > 0 {
		form.Set("expires_in", strconv.Itoa(methodReq.ExpiresIn))
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.conf.Endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}

	httpReq.Header.Set("User-Agent", c.conf.UserAgent)
	if deadline, ok := ctx.Deadline(); ok {
		if ms := time.Until(deadline).Milliseconds(); ms > 0 {
			httpReq.Header.Set("Buildkite-Timeout-Milliseconds", strconv.FormatInt(ms, 10))
		}
	}
	for k, values := range c.requestHeadersSnapshot() {
		for _, v := range values {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	if c.conf.Token != "" {
		conf := c.conf
		conf.Token = ""
		c = c.New(conf)
	}

	resp, err := agenthttp.Do(c.logger, c.client, httpReq,
		agenthttp.WithTraceHTTP(c.conf.TraceHTTP),
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)) }()

	if resp.Header.Get("Retry-After") == "" {
		if reset := resp.Header.Get("RateLimit-WorkloadIdentityTokenExchange-Reset"); reset != "" {
			resp.Header.Set("Retry-After", reset)
		}
	}

	response := newResponse(resp)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, response, checkOAuthResponse(resp)
	}

	head := &headWriter{limit: maxErrorBodySnippet}
	t := &OAuthToken{}
	if err := json.NewDecoder(io.TeeReader(resp.Body, head)).Decode(t); err != nil {
		return nil, response, newUndecodableResponseError(resp, head.String(), err)
	}

	return t, response, nil
}

func checkOAuthResponse(r *http.Response) error {
	contentType := r.Header.Get("Content-Type")
	errorResponse := &ErrorResponse{Response: r, ContentType: contentType}
	data, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil || len(data) == 0 {
		return errorResponse
	}

	var oauthErr struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		Message          string `json:"message"`
	}
	if err := json.Unmarshal(data, &oauthErr); err != nil {
		if !isJSONContent(contentType) {
			errorResponse.Snippet = truncate(string(data), maxErrorBodySnippet)
		}
		return errorResponse
	}

	switch {
	case oauthErr.Error != "" && oauthErr.ErrorDescription != "":
		errorResponse.Message = oauthErr.Error + ": " + oauthErr.ErrorDescription
	case oauthErr.ErrorDescription != "":
		errorResponse.Message = oauthErr.ErrorDescription
	case oauthErr.Error != "":
		errorResponse.Message = oauthErr.Error
	case oauthErr.Message != "":
		errorResponse.Message = oauthErr.Message
	}

	return errorResponse
}
