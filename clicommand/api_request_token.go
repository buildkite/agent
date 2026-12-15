package clicommand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/api"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/agent/v4/logger"
	"github.com/buildkite/roko"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otel"
)

type APIRequestTokenConfig struct {
	GlobalConfig

	AgentAccessToken string `cli:"agent-access-token"`
	Endpoint         string `cli:"endpoint"`
	NoHTTP2          bool   `cli:"no-http2"`
	TraceHTTP        bool   `cli:"trace-http"`

	ClientID      string   `cli:"client-id"`
	OIDCToken     string   `cli:"oidc-token"`
	Scopes        []string `cli:"scope"          normalize:"list"`
	Lifetime      int      `cli:"lifetime"`
	Format        string   `cli:"format"`
	Job           string   `cli:"job"`
	OAuthEndpoint string   `cli:"oauth-endpoint"`
	SkipRedaction bool     `cli:"skip-redaction"`
}

const apiRequestTokenDescription = `Usage:

    buildkite-agent api request-token --client-id <client-id> [options...]

Description:

Exchanges an OIDC token for a short-lived Buildkite API access token using a
workload identity. When --oidc-token is omitted, requests a Buildkite job OIDC
token for the current organization first. Both the OIDC token and the minted
API access token are redacted from job logs unless --skip-redaction is set.

Examples:

    # Request a Buildkite API access token with the workload identity's default scopes
    $ buildkite-agent api request-token --client-id 0123456789abcdef0123

    # Request specific scopes, a custom lifetime, and JSON output
    $ buildkite-agent api request-token \
        --client-id 0123456789abcdef0123 \
        --scope read_builds,write_builds \
        --lifetime 600 \
        --format json

    # Exchange a pre-minted OIDC token with custom claims
    $ buildkite-agent oidc request-token \
        --audience "https://api.buildkite.com/v2/organizations/${BUILDKITE_ORGANIZATION_ID}" \
        --claim pipeline_id | \
        buildkite-agent api request-token --client-id 0123456789abcdef0123 --oidc-token -

Exit statuses:

- 0: the token was obtained and printed.
- 77: Buildkite refused to issue the token (a 400, 401, 403, 404, 410, or 422
  response, such as an unauthorized workload or disallowed scope). Retrying
  will not succeed.
- 1: any other failure, including invalid flags, missing redaction setup, or
  transient API or network errors (timeouts, 429, 5xx) after exhausting
  retries.`

var APIRequestTokenCommand = &cli.Command{
	Name:        "request-token",
	Usage:       "Exchange an OIDC token for a short-lived Buildkite API access token",
	Description: apiRequestTokenDescription,
	Flags: slices.Concat(globalFlags(), []cli.Flag{
		AgentAccessTokenFlag,
		EndpointFlag,
		NoHTTP2Flag,
		TraceHTTPFlag,
		&cli.StringFlag{
			Name:     "client-id",
			Required: true,
			Usage:    "The Client ID of the Buildkite workload identity",
		},
		&cli.StringFlag{
			Name:  "oidc-token",
			Usage: "A pre-minted OIDC token to exchange instead of requesting a Buildkite job OIDC token. Prefix with file:// to read from a file, fd:// to read from an inherited file descriptor, or pass - to read from standard input",
		},
		&cli.StringSliceFlag{
			Name:  "scope",
			Value: nil,
			Usage: "API token scopes to request (subset of the workload identity's grantable scopes). May be specified multiple times or as a comma-separated list",
		},
		&cli.IntFlag{
			Name:  "lifetime",
			Usage: "The time (in seconds) the API token will be valid for before expiry (0 to 3600). If omitted or 0, the workload identity's maximum token lifetime is used",
		},
		&cli.StringFlag{
			Name:  "format",
			Value: "default",
			Usage: "The format to output the token in. Supported values are 'default' and 'json'",
		},
		&cli.StringFlag{
			Name:    "job",
			Usage:   "Buildkite Job ID used to request a job OIDC token when --oidc-token is omitted",
			Sources: cli.EnvVars("BUILDKITE_JOB_ID"),
		},
		&cli.StringFlag{
			Name:    "oauth-endpoint",
			Value:   "https://buildkite.com/oauth/token",
			Usage:   "The Buildkite OAuth token endpoint",
			Sources: cli.EnvVars("BUILDKITE_OAUTH_ENDPOINT"),
		},
		&cli.BoolFlag{
			Name:    "skip-redaction",
			Usage:   "Skip redacting the OIDC and API tokens from the logs. Then, the command will print the token to the Job's logs if called directly (default: false)",
			Sources: cli.EnvVars("BUILDKITE_AGENT_API_REQUEST_TOKEN_SKIP_TOKEN_REDACTION"),
		},
	}),
	Action: func(ctx context.Context, c *cli.Command) error {
		if c.Args().Present() {
			return errors.New("api request-token does not accept positional arguments")
		}
		ctx, cfg, l, _, done := setupLoggerAndConfig[APIRequestTokenConfig](ctx, c)
		defer done()
		ctx, span := otel.Tracer("buildkite-agent").Start(ctx, "api-request-token")
		defer span.End()
		return apiRequestToken(ctx, cfg, c.Root().Reader, c.Root().Writer, l)
	},
}

func apiRequestToken(ctx context.Context, cfg APIRequestTokenConfig, stdin io.Reader, w io.Writer, l logger.Logger) error {
	if cfg.ClientID == "" {
		return errors.New("client-id must not be empty")
	}

	if cfg.Lifetime < 0 || cfg.Lifetime > 3600 {
		return fmt.Errorf("lifetime %d must be between 0 and 3600 seconds", cfg.Lifetime)
	}

	if cfg.Format != "default" && cfg.Format != "json" {
		return fmt.Errorf("format %q is not valid. Supported values are 'default' and 'json'", cfg.Format)
	}

	var (
		oidcTokens  []string
		presetOIDC  string
		agentClient *api.Client
		oidcReq     *api.OIDCTokenRequest
	)

	if cfg.OIDCToken != "" {
		resolved, err := resolveOIDCToken(cfg.OIDCToken, stdin)
		if err != nil {
			return err
		}
		if resolved == "" {
			return errors.New("oidc-token must not be empty")
		}
		presetOIDC = resolved
		oidcTokens = append(oidcTokens, presetOIDC)
	} else {
		if cfg.Job == "" {
			return errors.New("missing job: set --job or $BUILDKITE_JOB_ID, or pass --oidc-token")
		}
		if cfg.AgentAccessToken == "" {
			return errors.New("missing agent-access-token: set --agent-access-token or $BUILDKITE_AGENT_ACCESS_TOKEN, or pass --oidc-token")
		}
		if cfg.Endpoint == "" {
			return errors.New("missing endpoint: set --endpoint or $BUILDKITE_AGENT_ENDPOINT, or pass --oidc-token")
		}
		orgID := os.Getenv("BUILDKITE_ORGANIZATION_ID")
		if orgID == "" {
			return errors.New("missing $BUILDKITE_ORGANIZATION_ID; required when --oidc-token is omitted")
		}

		agentClient = api.NewClient(l, loadAPIClientConfig(cfg, "AgentAccessToken"))
		oidcReq = &api.OIDCTokenRequest{
			Job:      cfg.Job,
			Audience: defaultOIDCAudience(cfg.OAuthEndpoint, orgID),
			Lifetime: 3600,
		}
	}

	oauthConf := loadAPIClientConfig(cfg, "")
	oauthConf.Endpoint = cfg.OAuthEndpoint
	oauthClient := api.NewClient(l, oauthConf)

	r := roko.NewRetrier(
		roko.WithMaxAttempts(maxAttempts),
		roko.WithStrategy(roko.Exponential(backoffSeconds*time.Second, 0)),
	)
	scope := strings.Join(cfg.Scopes, " ")

	oauthToken, _, err := api.Retry(ctx, r, l.Warnf, func(ctx context.Context) (*api.OAuthToken, *api.Response, error) {
		assertion := presetOIDC
		if cfg.OIDCToken == "" {
			minted, oidcResp, err := agentClient.OIDCToken(ctx, oidcReq)
			if err != nil {
				return nil, oidcResp, fmt.Errorf("requesting job OIDC token: %w", err)
			}
			if minted.Token == "" {
				return nil, oidcResp, errors.New("job OIDC token response contained an empty token")
			}
			assertion = minted.Token
			if !slices.Contains(oidcTokens, assertion) {
				oidcTokens = append(oidcTokens, assertion)
			}
		}

		tok, oauthResp, err := oauthClient.ExchangeOIDCToken(ctx, &api.OAuthTokenRequest{
			ClientID:        cfg.ClientID,
			ClientAssertion: assertion,
			Scope:           scope,
			ExpiresIn:       cfg.Lifetime,
		})
		if err != nil {
			return nil, oauthResp, err
		}
		if tok.AccessToken == "" {
			return nil, oauthResp, errors.New("OAuth token response contained an empty access_token")
		}
		return tok, oauthResp, nil
	})
	if err != nil {
		err = fmt.Errorf("could not obtain API token for client %s: %w", cfg.ClientID, err)
		fix := "This looks transient, so the request may succeed if retried."
		if oidcTokenRefused(err) {
			fix = "Buildkite refused the request, so check the workload identity policy, --client-id, --scope, and --lifetime passed to `buildkite-agent api request-token`."
		}
		captureAgentError(ctx, l, "buildkite.api_token_request_failed",
			jobapi.CapturedErrorMessage(err.Error()+". "+fix, "Could not obtain a Buildkite API token. "+fix))
		if oidcTokenRefused(err) {
			return NewExitError(OIDCTokenRefusedExitStatus, err)
		}
		return err
	}

	if !cfg.SkipRedaction {
		jobClient, err := jobapi.NewDefaultClient(ctx)
		if err != nil {
			err = fmt.Errorf("the Job API client could not be created (error: %w)", err)
			if errors.Is(err, jobapi.ErrJobAPIUnavailable) {
				err = fmt.Errorf("the Job API is unavailable on this machine, as it requires Unix domain sockets to function. On Windows, Unix domain sockets require Windows build 17063 or newer (Windows 10 version 1803 / Windows Server 2019 onwards)")
			}
			return fmt.Errorf(
				"automatic API token redaction requires the Job API, but %w. The command failed instead of outputting the token because it could leak in logs without redaction. To output the token anyway, explicitly opt out of redaction with --skip-redaction or BUILDKITE_AGENT_API_REQUEST_TOKEN_SKIP_TOKEN_REDACTION=true",
				err,
			)
		}

		if err := AddToRedactor(ctx, l, jobClient, append(oidcTokens, oauthToken.AccessToken)...); err != nil {
			if cfg.Debug {
				return err
			}
			return errors.New("failed to redact API token")
		}
	}

	switch cfg.Format {
	case "default":
		_, _ = fmt.Fprintln(w, oauthToken.AccessToken)
	case "json":
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(oauthToken); err != nil {
			return fmt.Errorf("failed to write JSON response: %w", err)
		}
	}

	return nil
}

func defaultOIDCAudience(oauthEndpoint, orgID string) string {
	origin := "https://api.buildkite.com"
	if u, err := url.Parse(oauthEndpoint); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		host := u.Hostname()
		if strings.Contains(host, ".") && net.ParseIP(host) == nil {
			if !strings.HasPrefix(host, "api.") {
				host = "api." + host
			}
			if port := u.Port(); port != "" {
				host = net.JoinHostPort(host, port)
			}
			origin = u.Scheme + "://" + host
		}
	}
	return origin + "/v2/organizations/" + url.PathEscape(orgID)
}

func resolveOIDCToken(raw string, stdin io.Reader) (string, error) {
	if raw == "-" {
		b, err := io.ReadAll(io.LimitReader(stdin, maxTokenFileSize+1))
		if err != nil {
			return "", fmt.Errorf("couldn't read token from stdin: %w", err)
		}
		if len(b) > maxTokenFileSize {
			return "", fmt.Errorf("token read from stdin exceeds %d bytes", maxTokenFileSize)
		}
		return strings.TrimSpace(string(b)), nil
	}

	return resolveRegistrationToken(raw)
}
