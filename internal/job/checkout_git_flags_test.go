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
