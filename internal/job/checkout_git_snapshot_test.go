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

func TestGitFetchFlagsFetchAllTags(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		flags string
		want  bool
	}{
		{flags: "", want: false},
		{flags: "-v --prune", want: false},
		{flags: "-v --prune --tags", want: true},
		{flags: "--tag", want: true},
		{flags: "--t", want: true},
		{flags: "-t", want: true},
		{flags: "-vt", want: true},
		{flags: "-vpt", want: true},
		{flags: "--tags --force", want: false},
		{flags: "--tags --fo", want: false},
		{flags: "--tags -f", want: false},
		{flags: "-tf", want: false},
		{flags: "--force --tags", want: false},
		{flags: "--tags --force --no-force", want: true},
		{flags: "--tags --no-fo", want: true},
		{flags: "-f --no-force -t", want: true},
		{flags: "--tags --no-tags", want: false},
		{flags: "--tags --no-ta", want: false},
		{flags: "-t -n", want: false},
		{flags: "--no-tags --tags", want: true},
		{flags: "-n -t", want: true},
		{flags: "-j4 --tags", want: true},
		{flags: "-jt", want: false},
		{flags: "-ot", want: false},
		{flags: "-o t", want: false},
		{flags: "--prune-tags", want: false},
		{flags: "-P", want: false},
		{flags: "--filter=blob:none", want: false},
		{flags: "--tags -- --force", want: true},
		{flags: "'--tags", want: false},
		{flags: "'--tags'", want: true},
	} {
		if got := gitFetchFlagsFetchAllTags(test.flags); got != test.want {
			t.Errorf("gitFetchFlagsFetchAllTags(%q) = %t, want %t", test.flags, got, test.want)
		}
	}
}
