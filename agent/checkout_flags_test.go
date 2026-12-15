package agent

import "testing"

func TestMergeLimitedCheckoutFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ agentFlags, backendFlags, want string }{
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
		if got, accepted := mergeLimitedCheckoutFlags(tc.agentFlags, tc.backendFlags); !accepted || got != tc.want {
			t.Errorf("mergeLimitedCheckoutFlags(%q, %q) = %q, %v; want %q, true", tc.agentFlags, tc.backendFlags, got, accepted, tc.want)
		}
	}

	for _, backendFlags := range []string{
		"", " ", "--depth", "--depth 1", "--depth=0", "--depth=-1", "--depth=+1", "--depth=2147483648",
		"--depth=1 --depth=2", "--depth=1 --no-tags", "--filter=blob:none extra", "--filter=blob:limit=1",
		"--filter=tree:1", "--filter=tree:00", "--filter tree:0", "--filter=tree:0 --depth=0",
		"--filter=tree:0 --filter=blob:none --tags", "--depth=0 --filter=blob:none --filter=tree:0",
		"--filter=blob:none --depth=x", "--depth=1\n--filter=blob:none", "'--depth=1'", "--dept=1", "--depth=2;",
	} {
		if _, accepted := mergeLimitedCheckoutFlags("-v", backendFlags); accepted {
			t.Errorf("accepted invalid backend flags %q", backendFlags)
		}
	}
	if _, accepted := mergeLimitedCheckoutFlags("--filter=blob:none", "--filter=blob:none --filter=tree:0 --depth=5"); accepted {
		t.Error("accepted treeless request over agent's blobless filter")
	}
	for _, agentFlags := range []string{
		"--depth 2", "--dept=5", "--deepen=5", "--shallow-since=yesterday", "--unshallow",
		"--filter=tree:0", "--no-filter", "--fi blob:limit=5", "--bundle-uri=local", "--", "'",
	} {
		if _, accepted := mergeLimitedCheckoutFlags(agentFlags, "--depth=3 --filter=blob:none"); accepted {
			t.Errorf("accepted backend flags conflicting with agent flags %q", agentFlags)
		}
	}
}
