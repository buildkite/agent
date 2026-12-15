package agent

import "testing"

func TestLimitedCheckoutFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ operator, request, want string }{
		{"", "--depth=1", "--depth=1"},
		{"-v --prune", "--filter=blob:none", "-v --prune --filter=blob:none"},
		{"-v", "--filter=tree:0", "-v --filter=tree:0"},
		{"-v", "--filter=blob:none --filter=tree:0", "-v --filter=blob:none --filter=tree:0"},
		{"-v", "--filter=tree:0 --filter=blob:none", "-v --filter=tree:0 --filter=blob:none"},
		{"-v", "--depth=5 --filter=blob:none --filter=tree:0", "-v --depth=5 --filter=blob:none --filter=tree:0"},
		{"-v", "--filter=tree:0 --depth=7 --filter=blob:none", "-v --filter=tree:0 --depth=7 --filter=blob:none"},
		{"--filter tree:0", "--filter=tree:0 --depth=5", "--filter tree:0 --depth=5"},
		{"--no-tags", " --depth=007  --filter=blob:none ", "--no-tags --depth=7 --filter=blob:none"},
		{"--depth=5", "--depth=5 --filter=blob:none", "--depth=5 --filter=blob:none"},
		{"--depth 5", "--depth=5 --filter=blob:none", "--depth 5 --filter=blob:none"},
		{"-v", "--depth=3 --depth=3", "-v --depth=3"},
		{"--filter=blob:none", "--depth=3", "--filter=blob:none --depth=3"},
	} {
		if got, ok := limitedCheckoutFlags(tc.operator, tc.request); !ok || got != tc.want {
			t.Errorf("limitedCheckoutFlags(%q, %q) = %q, %v; want %q, true", tc.operator, tc.request, got, ok, tc.want)
		}
	}

	for _, request := range []string{
		"", " ", "--depth", "--depth 1", "--depth=0", "--depth=-1", "--depth=+1", "--depth=2147483648",
		"--depth=1 --depth=2", "--depth=1 --no-tags", "--filter=blob:none extra", "--filter=blob:limit=1",
		"--filter=tree:1", "--filter=tree:00", "--filter tree:0", "--filter=tree:0 --depth=0",
		"--filter=tree:0 --filter=blob:none --tags", "--depth=0 --filter=blob:none --filter=tree:0",
		"--filter=blob:none --depth=x", "--depth=1\n--filter=blob:none", "'--depth=1'", "--dept=1", "--depth=2;",
	} {
		if _, ok := limitedCheckoutFlags("-v", request); ok {
			t.Errorf("accepted invalid request %q", request)
		}
	}
	if _, ok := limitedCheckoutFlags("--filter=blob:none", "--filter=blob:none --filter=tree:0 --depth=5"); ok {
		t.Error("accepted treeless request over operator's blobless filter")
	}
	for _, operator := range []string{
		"--depth 2", "--dept=5", "--deepen=5", "--shallow-since=yesterday", "--unshallow",
		"--filter=tree:0", "--no-filter", "--fi blob:limit=5", "--bundle-uri=local", "--", "'",
	} {
		if _, ok := limitedCheckoutFlags(operator, "--depth=3 --filter=blob:none"); ok {
			t.Errorf("accepted request conflicting with %q", operator)
		}
	}
}
