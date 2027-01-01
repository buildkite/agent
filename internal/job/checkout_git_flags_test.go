package job

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseCheckoutGitFlags(t *testing.T) {
	t.Parallel()

	got, err := parseCheckoutGitFlags(&ExecutorConfig{
		GitFetchFlags:    "-v --prune",
		GitCloneFlags:    "-v",
		GitCheckoutFlags: "-f -q",
		GitCleanFlags:    "-ffxdq",
	})
	if err != nil {
		t.Fatalf("parseCheckoutGitFlags() error = %v", err)
	}
	want := checkoutGitFlags{
		fetch:    []string{"-v", "--prune"},
		clone:    []string{"-v"},
		checkout: []string{"-f", "-q"},
		clean:    []string{"-ffxdq"},
	}
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(checkoutGitFlags{})); diff != "" {
		t.Errorf("parseCheckoutGitFlags() diff (-want +got):\n%s", diff)
	}
}

func TestParseCheckoutGitFlagsInvalid(t *testing.T) {
	t.Parallel()

	const value = "--option='do-not-print-this-value"
	for _, tc := range []struct {
		name string
		cfg  ExecutorConfig
	}{
		{name: "fetch", cfg: ExecutorConfig{GitFetchFlags: value}},
		{name: "clone", cfg: ExecutorConfig{GitCloneFlags: value}},
		{name: "checkout", cfg: ExecutorConfig{GitCheckoutFlags: value}},
		{name: "clean", cfg: ExecutorConfig{GitCleanFlags: value}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := "splitting --git-" + tc.name + "-flags"
			_, err := parseCheckoutGitFlags(&tc.cfg)
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "expected closing quote") {
				t.Fatalf("parseCheckoutGitFlags() error = %v, want %q and the syntax error", err, want)
			}
			if strings.Contains(err.Error(), "do-not-print-this-value") {
				t.Errorf("parseCheckoutGitFlags() error includes the flag value: %v", err)
			}
		})
	}
}

func TestParseCheckoutGitFlagsForFetchHead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		commit       string
		verification string
		flags        string
		wantError    bool
	}{
		{name: "dry run", commit: "HEAD", flags: "--prune --dry-run", wantError: true},
		{name: "dry run abbreviation", commit: "HEAD", flags: "--dr", wantError: true},
		{name: "no fetch head", commit: "HEAD", flags: "--no-write-fetch-head", wantError: true},
		{name: "no fetch head abbreviation", commit: "HEAD", flags: "--no-write-f", wantError: true},
		{name: "write fetch head reenabled", commit: "HEAD", flags: "--no-write-fetch-head --write-fetch-head"},
		{name: "dry run disabled", commit: "HEAD", flags: "--dry-run --no-dry-run"},
		{name: "write fetch head disabled later", commit: "HEAD", flags: "--write-fetch-head --no-write-fetch-head", wantError: true},
		{name: "dry run enabled later", commit: "HEAD", flags: "--no-dry-run --dry-run", wantError: true},
		{name: "dry run despite write fetch head", commit: "HEAD", flags: "--dry-run --write-fetch-head", wantError: true},
		{name: "short no tags", commit: "HEAD", flags: "-n"},
		{name: "negated dry run", commit: "HEAD", flags: "--no-dry-run"},
		{name: "no commit graph", commit: "HEAD", flags: "--no-write-commit-graph"},
		{name: "explicit commit", commit: "123abc", flags: "--no-write-fetch-head"},
		{name: "verified pin", commit: "HEAD", verification: GitCommitVerificationFailClosed, flags: "--no-write-fetch-head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseCheckoutGitFlags(&ExecutorConfig{
				Commit:                tc.commit,
				GitCommitVerification: tc.verification,
				GitFetchFlags:         tc.flags,
			})
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "FETCH_HEAD") {
					t.Fatalf("parseCheckoutGitFlags() error = %v, want FETCH_HEAD configuration error", err)
				}
			} else if err != nil {
				t.Fatalf("parseCheckoutGitFlags() error = %v, want nil", err)
			}
		})
	}
}
