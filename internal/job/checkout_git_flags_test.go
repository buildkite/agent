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

	for _, tc := range []struct {
		name string
		cfg  ExecutorConfig
	}{
		{name: "fetch", cfg: ExecutorConfig{GitFetchFlags: "'"}},
		{name: "clone", cfg: ExecutorConfig{GitCloneFlags: "'"}},
		{name: "checkout", cfg: ExecutorConfig{GitCheckoutFlags: "'"}},
		{name: "clean", cfg: ExecutorConfig{GitCleanFlags: "'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := "splitting --git-" + tc.name + "-flags"
			if _, err := parseCheckoutGitFlags(&tc.cfg); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("parseCheckoutGitFlags() error = %v, want error containing %q", err, want)
			}
		})
	}
}
