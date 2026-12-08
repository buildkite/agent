package integration

import (
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/bintest/v3"
	"github.com/buildkite/osc7501"
	"github.com/google/go-cmp/cmp"
)

func TestRedactorRedactsAgentToken(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "The agent token is: %s\n", c.GetEnv("BUILDKITE_AGENT_ACCESS_TOKEN"))
		c.Exit(0)
	})

	err = tester.Run(t)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	if !strings.Contains(tester.Output, "The agent token is: [REDACTED]") {
		t.Fatalf("expected agent token to be redacted, but it wasn't. Full output: %s", tester.Output)
	}
}

func TestRedactorRedactsBuildkiteTokensByPrefix(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// A made-up job acquisition token in the shape of a real one (a JWT). It
	// is not in the job environment, so it can only be redacted by prefix.
	// The scenario is `ps` output showing the agent's own command line.
	const token = "bkjat_eyJhbGciOiJIUzUxMiJ9.eyJqb2JfaWQiOiIwMTkwMDAwMC0wMDAwLTAwMDAtMDAwMC0wMDAwMDAwMDAwMDAifQ.c2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJl"
	const truncated = "bkjat_eyJhbGciOiJIUzUxMiJ9.eyJqb2JfaWQ"

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stdout, "stdout: 1 tini -- buildkite-agent bootstrap --acquire-job %s --job 0190\n", token)
		_, _ = fmt.Fprintf(c.Stderr, "stderr: 1 tini -- buildkite-agent bootstrap --acquire-job %s --job 0190\n", token)
		_, _ = fmt.Fprintf(c.Stdout, "truncated: tini -- buildkite-agent bootstrap --acquire-job %s\n", truncated)
		_, _ = fmt.Fprintf(c.Stdout, "placeholder: %s\n", "bkjat_encoded-token")
		c.Exit(0)
	})

	err = tester.Run(t)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// Line endings vary (a PTY converts \n to \r\n), so check line content
	// only.
	for _, want := range []string{
		"stdout: 1 tini -- buildkite-agent bootstrap --acquire-job [REDACTED] --job 0190",
		"stderr: 1 tini -- buildkite-agent bootstrap --acquire-job [REDACTED] --job 0190",
		"truncated: tini -- buildkite-agent bootstrap --acquire-job [REDACTED]",
		"placeholder: bkjat_encoded-token",
	} {
		if !strings.Contains(tester.Output, want) {
			t.Errorf("expected output to contain %q, but it didn't. Full output: %s", want, tester.Output)
		}
	}
	// No part of a token should survive, e.g. the tail of a token after
	// [REDACTED].
	for _, part := range []string{truncated, "eyJqb2JfaWQ", "c2lnbmF0dXJl"} {
		if strings.Contains(tester.Output, part) {
			t.Errorf("expected tokens to be redacted, but %q was in the output. Full output: %s", part, tester.Output)
		}
	}
}

func TestRedactorDoesNotRedactAgentToken_WhenNotInRedactedVars(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		_, _ = fmt.Fprintf(c.Stderr, "The agent token is: %s\n", c.GetEnv("BUILDKITE_AGENT_ACCESS_TOKEN"))
		c.Exit(0)
	})

	err = tester.Run(t, `BUILDKITE_REDACTED_VARS=""`)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	if !strings.Contains(tester.Output, "The agent token is: test-token-please-ignore") {
		t.Fatalf("expected agent token to be printed in full, but it wasn't. Full output: %s", tester.Output)
	}
}

func TestRedactorAdd_RedactsVarsAfterUse(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	secret := "hunter2"
	tester.ExpectGlobalHook("command").AndCallFunc(redactionTestCommandHook(t, secret))

	err = tester.Run(t)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// verify that the secret was echoed prior to calling RedactionCreate
	if !strings.Contains(tester.Output, fmt.Sprintf("The secret is: %s", secret)) {
		t.Fatalf("expected secret to be echoed prior to redaction, but it wasn't. Full output: %s", tester.Output)
	}

	// now check that the string got redacted after the call to RedactionCreate
	if !strings.Contains(tester.Output, "There should be a redacted here: [REDACTED]") {
		t.Fatalf("expected secret to be redacted after RedactionCreate, but it wasn't. Full output: %s", tester.Output)
	}
}

// this is a regression test - prior to https://github.com/buildkite/agent/pull/2794, when the executor was provided with
// an empty list of redacted vars, it would not initialise the redactors at all, meaning that later redactions (ie with
// the `buildkite-agent redactor add` command, or automatically when using `buildkite-agent secret get`) would not occur
func TestRegression_TestRedactorAdd_StillWorksWhenNoInitialRedactedVarsAreProvided(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	secret := "hunter2"
	tester.ExpectGlobalHook("command").AndCallFunc(redactionTestCommandHook(t, secret))

	err = tester.Run(t, `BUILDKITE_REDACTED_VARS=""`)
	if err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// verify that the secret was echoed prior to calling RedactionCreate
	if !strings.Contains(tester.Output, fmt.Sprintf("The secret is: %s", secret)) {
		t.Fatalf("expected secret to be echoed prior to redaction, but it wasn't. Full output: %s", tester.Output)
	}

	// now check that the string is still unredacted after the call to RedactionCreate
	if !strings.Contains(tester.Output, "There should be a redacted here: [REDACTED]") {
		t.Fatalf("expected secret to be echoed without redaction after RedactionCreate, but it wasn't. Full output: %s", tester.Output)
	}
}

func redactionTestCommandHook(t *testing.T, secret string) func(c *bintest.Call) {
	t.Helper()

	return func(c *bintest.Call) {
		socketPath := c.GetEnv("BUILDKITE_AGENT_JOB_API_SOCKET")
		if socketPath == "" {
			t.Errorf("Expected BUILDKITE_AGENT_JOB_API_SOCKET to be set")
			c.Exit(1)
			return
		}

		socketToken := c.GetEnv("BUILDKITE_AGENT_JOB_API_TOKEN")
		if socketToken == "" {
			t.Errorf("Expected BUILDKITE_AGENT_JOB_API_TOKEN to be set")
			c.Exit(1)
			return
		}

		client, err := jobapi.NewClient(mainCtx, socketPath, socketToken)
		if err != nil {
			t.Errorf("creating Job API client: %v", err)
			c.Exit(1)
			return
		}

		_, _ = fmt.Fprintf(c.Stderr, "The secret is: %s\n", secret)
		time.Sleep(time.Second) // let the log line be written before we add it to the redactor

		_, err = client.RedactionCreate(mainCtx, secret)
		if err != nil {
			t.Errorf("creating redaction: %v", err)
			c.Exit(1)
			return
		}

		_, _ = fmt.Fprintf(c.Stderr, "There should be a redacted here: %s\n", secret)
		c.Exit(0)
	}
}

func TestRedactorRedactsProgramStatusMessages(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("setting up executor tester: %v", err)
	}
	defer tester.Close()

	// A made-up API token, which can only be redacted by its prefix, and a
	// secret added through the Job API while the command runs.
	const (
		apiToken  = "bkua_0123456789abcdefghijklmnopqrstuvwxyzABCD"
		jobSecret = "hunter2-added-later"
	)
	var secrets []string // agent token, apiToken and jobSecret
	tester.ExpectGlobalHook("command").AndCallFunc(func(c *bintest.Call) {
		agentToken := c.GetEnv("BUILDKITE_AGENT_ACCESS_TOKEN")
		secrets = []string{agentToken, apiToken, jobSecret}
		report := func(title, msg string) {
			r := osc7501.Report{State: "error", ID: "deploy", App: "bk", Title: title, Msg: msg}
			_, _ = c.Stderr.Write(r.Encode())
		}

		client, err := jobapi.NewClient(mainCtx, c.GetEnv("BUILDKITE_AGENT_JOB_API_SOCKET"), c.GetEnv("BUILDKITE_AGENT_JOB_API_TOKEN"))
		if err != nil {
			t.Errorf("creating Job API client: %v", err)
			c.Exit(1)
			return
		}
		if _, err := client.RedactionCreate(mainCtx, jobSecret); err != nil {
			t.Errorf("creating redaction: %v", err)
			c.Exit(1)
			return
		}

		report("Deploying", "Nothing secret here")
		report("deploy "+apiToken, "token "+agentToken)
		report("Deploying", "password "+jobSecret)
		c.Exit(0)
	})

	if err := tester.Run(t); err != nil {
		t.Fatalf("running executor tester: %v", err)
	}

	// The reports stay in the log with their redacted title and message,
	// for anything that reads reports from the log.
	var got []string
	scanner := osc7501.Scanner{W: io.Discard, OnReport: func(r osc7501.Report) {
		if r.App == "bk" {
			got = append(got, r.Title+" | "+r.Msg)
		}
	}}
	_, _ = scanner.Write([]byte(tester.Output))
	want := []string{
		"Deploying | Nothing secret here",
		"deploy [REDACTED] | token [REDACTED]",
		"Deploying | password [REDACTED]",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("program status reports (-want +got):\n%s\nFull output: %s", diff, tester.Output)
	}

	for _, line := range []string{
		`# Program status: state=error id=deploy app=bk title="Deploying" msg="Nothing secret here"`,
		`# Program status: state=error id=deploy app=bk title="deploy [REDACTED]" msg="token [REDACTED]"`,
		`# Program status: state=error id=deploy app=bk title="Deploying" msg="password [REDACTED]"`,
	} {
		if !strings.Contains(tester.Output, line) {
			t.Errorf("expected output to contain %q, but it didn't. Full output: %s", line, tester.Output)
		}
	}

	if len(secrets) != 3 || secrets[0] == "" {
		t.Fatalf("secrets = %q, want the agent token, API token and Job API secret", secrets)
	}
	for _, secret := range secrets {
		for _, leak := range []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawStdEncoding.EncodeToString([]byte(secret))} {
			if strings.Contains(tester.Output, leak) {
				t.Errorf("expected output not to contain %q. Full output: %s", leak, tester.Output)
			}
		}
	}
	for _, text := range []string{"deploy " + apiToken, "token " + secrets[0], "password " + jobSecret} {
		if leak := base64.StdEncoding.EncodeToString([]byte(text)); strings.Contains(tester.Output, leak) {
			t.Errorf("expected output not to contain %q, the encoded %q. Full output: %s", leak, text, tester.Output)
		}
	}
}
