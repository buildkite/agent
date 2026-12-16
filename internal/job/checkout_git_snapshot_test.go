package job

import "testing"

func TestGitSnapshotFilter(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		flags, want string
		skip        bool
	}{
		{flags: "", want: ""},
		{flags: "-v", want: ""},
		{flags: "-v --filter=tree:0", want: "tree:0"},
		{flags: "--filter tree:0", want: "tree:0"},
		{flags: "--fil=tree:0", want: "tree:0"},
		{flags: "--filter=blob:none -v", want: "blob:none"},
		{flags: "--filter=blob:limit=1m", skip: true},
		{flags: "--filter=tree:0 --filter=blob:none", skip: true},
		{flags: "--filter=tree:0 --no-filter", skip: true},
		{flags: "--filter", skip: true},
		{flags: "'unterminated", skip: true},
		{flags: "--depth=1", skip: true},
		{flags: "-v --depth 1", skip: true},
		{flags: "--filter=tree:0 --shallow-since=2026-01-01", skip: true},
		{flags: "-c core.autocrlf=true", skip: true},
		{flags: "-ccore.autocrlf=true", skip: true},
		{flags: "-vc core.autocrlf=true", skip: true},
		{flags: "--config core.autocrlf=true", skip: true},
		{flags: "--conf=core.autocrlf=true", skip: true},
		{flags: "-b main", want: ""},
		{flags: "-bcanary", want: ""},
	} {
		got, err := gitSnapshotFilter(test.flags)
		if got != test.want || (err != nil) != test.skip {
			t.Errorf("gitSnapshotFilter(%q) = %q, %v; want %q (skip %t)", test.flags, got, err, test.want, test.skip)
		}
	}
}
