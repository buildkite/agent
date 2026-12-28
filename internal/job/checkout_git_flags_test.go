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

func TestHasCheckoutWorkersCloneFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		flags []string
		want  bool
	}{
		{name: "default verbose", flags: []string{"-v"}, want: false},
		{name: "short flag separate", flags: []string{"-v", "-c", "checkout.workers=1"}, want: true},
		{name: "short flag attached", flags: []string{"-ccheckout.workers=4"}, want: true},
		{name: "combined short flags separate", flags: []string{"-vc", "checkout.workers=0"}, want: true},
		{name: "combined short flags attached", flags: []string{"-vccheckout.workers=2"}, want: true},
		{name: "long flag separate", flags: []string{"--config", "checkout.workers=1"}, want: true},
		{name: "long flag equals", flags: []string{"--config=checkout.workers=1"}, want: true},
		{name: "abbreviated long flag case insensitive", flags: []string{"--co=Checkout.Workers=3"}, want: true},
		{name: "different config key", flags: []string{"-c", "checkout.thresholdForParallelism=50"}, want: false},
		{name: "value of -o looks like -c", flags: []string{"-o", "-c", "checkout.workers=1"}, want: false},
		{name: "branch value contains c", flags: []string{"-bcheckout.workers=1"}, want: false},
		{name: "after end of options", flags: []string{"--", "-c", "checkout.workers=1"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasCheckoutWorkersCloneFlag(tt.flags); got != tt.want {
				t.Errorf("hasCheckoutWorkersCloneFlag(%q) = %v, want %v", tt.flags, got, tt.want)
			}
		})
	}
}

func TestHasCheckoutWorkersConfigEntry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		entries []string
		want    bool
	}{
		{name: "empty", entries: nil, want: false},
		{name: "unrelated", entries: []string{"protocol.file.allow=always", "checkout.thresholdForParallelism=1"}, want: false},
		{name: "exact", entries: []string{"protocol.file.allow=always", "checkout.workers=1"}, want: true},
		{name: "case insensitive", entries: []string{"Checkout.Workers=0"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasCheckoutWorkersConfigEntry(tt.entries); got != tt.want {
				t.Errorf("hasCheckoutWorkersConfigEntry(%q) = %v, want %v", tt.entries, got, tt.want)
			}
		})
	}
}
