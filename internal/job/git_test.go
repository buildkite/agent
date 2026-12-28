package job

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/env"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/google/go-cmp/cmp"
)

func TestParseGittableURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		url, wantParsed, wantHost string
	}{
		{
			url:        "/home/vagrant/repo",
			wantParsed: "file:///home/vagrant/repo",
			wantHost:   "",
		},
		{
			url:        "file:///C:/Users/vagrant/repo",
			wantParsed: "file:///C:/Users/vagrant/repo",
			wantHost:   "",
		},
		{
			url:        "git@github.com:buildkite/agent.git",
			wantParsed: "ssh://git@github.com/buildkite/agent.git",
			wantHost:   "github.com",
		},
		{
			url:        "git@gerrit.example.com:/var/git/project.git",
			wantParsed: "ssh://git@gerrit.example.com/var/git/project.git",
			wantHost:   "gerrit.example.com",
		},
		{
			url:        "git@github.com-alias1:buildkite/agent.git",
			wantParsed: "ssh://git@github.com-alias1/buildkite/agent.git",
			wantHost:   "github.com-alias1",
		},
		{
			url:        "ssh://git@scm.xxx:7999/yyy/zzz.git",
			wantParsed: "ssh://git@scm.xxx:7999/yyy/zzz.git",
			wantHost:   "scm.xxx:7999",
		},
		{
			url:        "ssh://root@git.host.de:4019/var/cache/git/project.git",
			wantParsed: "ssh://root@git.host.de:4019/var/cache/git/project.git",
			wantHost:   "git.host.de:4019",
		},
	}

	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			t.Parallel()
			u, err := parseGittableURL(test.url)
			if err != nil {
				t.Errorf("parseGittableURL(%q) error = %v", test.url, err)
				return
			}
			if got, want := u.String(), test.wantParsed; got != want {
				t.Errorf("parseGittableURL(%q) u.String() = %q, want %q", test.url, got, want)
			}
			if got, want := u.Host, test.wantHost; got != want {
				t.Errorf("parseGittableURL(%q) u.Host = %q, want %q", test.url, got, want)
			}
		})
	}
}

func TestResolveGitSubmoduleURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		superproject string
		submodule    string
		want         string
	}{
		{
			name:         "absolute https submodule is unchanged",
			superproject: "https://gerrit.googlesource.com/gerrit.git",
			submodule:    "https://gerrit.googlesource.com/java-prettify",
			want:         "https://gerrit.googlesource.com/java-prettify",
		},
		{
			name:         "absolute local submodule is unchanged",
			superproject: "/var/git/gerrit",
			submodule:    "/var/git/java-prettify",
			want:         "/var/git/java-prettify",
		},
		{
			name:         "relative https sibling",
			superproject: "https://gerrit.googlesource.com/gerrit.git",
			submodule:    "../java-prettify",
			want:         "https://gerrit.googlesource.com/java-prettify",
		},
		{
			name:         "relative https sibling preserves escaped slash",
			superproject: "https://host/team%2Frepos/main.git",
			submodule:    "../child",
			want:         "https://host/team%2Frepos/child",
		},
		{
			name:         "relative https child",
			superproject: "https://gerrit.googlesource.com/gerrit.git",
			submodule:    "./modules/java-prettify",
			want:         "https://gerrit.googlesource.com/gerrit.git/modules/java-prettify",
		},
		{
			name:         "relative ssh sibling",
			superproject: "ssh://git@gerrit.example.com:29418/gerrit.git",
			submodule:    "../java-prettify",
			want:         "ssh://git@gerrit.example.com:29418/java-prettify",
		},
		{
			name:         "relative scp-like sibling",
			superproject: "git@github.com:buildkite/agent.git",
			submodule:    "../plugins.git",
			want:         "git@github.com:buildkite/plugins.git",
		},
		{
			name:         "relative scp-like absolute path sibling",
			superproject: "git@gerrit.example.com:/var/git/gerrit.git",
			submodule:    "../java-prettify.git",
			want:         "git@gerrit.example.com:/var/git/java-prettify.git",
		},
		{
			name:         "relative absolute local sibling",
			superproject: "/var/git/gerrit",
			submodule:    "../java-prettify",
			want:         "/var/git/java-prettify",
		},
		{
			name:         "relative local child",
			superproject: "/var/git/gerrit",
			submodule:    "./modules/java-prettify",
			want:         "/var/git/gerrit/modules/java-prettify",
		},
		{
			name:         "relative local path is cleaned",
			superproject: "/var/git/projects/gerrit",
			submodule:    "../../plugins/replication",
			want:         "/var/git/plugins/replication",
		},
		{
			name:         "bare repository name is unchanged",
			superproject: "https://gerrit.googlesource.com/gerrit.git",
			submodule:    "java-prettify",
			want:         "java-prettify",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveGitSubmoduleURL(tt.superproject, tt.submodule)
			if err != nil {
				t.Fatalf("resolveGitSubmoduleURL(%q, %q) error = %v", tt.superproject, tt.submodule, err)
			}
			if got != tt.want {
				t.Errorf("resolveGitSubmoduleURL(%q, %q) = %q, want %q", tt.superproject, tt.submodule, got, tt.want)
			}
		})
	}
}

func TestResolveGitSubmoduleURLDoesNotParseURL(t *testing.T) {
	t.Parallel()

	got, err := resolveGitSubmoduleURL("https://example.com/%zz", "./module.git")
	if err != nil {
		t.Fatalf(`resolveGitSubmoduleURL("https://example.com/%%zz", "./module.git") error = %v`, err)
	}
	if want := "https://example.com/%zz/module.git"; got != want {
		t.Errorf(`resolveGitSubmoduleURL("https://example.com/%%zz", "./module.git") = %q, want %q`, got, want)
	}
}

func TestGitRelativeURLInterleavesDotSlashAndDotDotSlash(t *testing.T) {
	t.Parallel()

	got, err := gitRelativeURL("https://host/team/main.git", "./../child", "")
	if err != nil {
		t.Fatalf("gitRelativeURL() error = %v", err)
	}
	if want := "https://host/team/child"; got != want {
		t.Errorf("gitRelativeURL() = %q, want %q", got, want)
	}
}

// These cases match Git core's t/t0060-path-utils.sh.
func TestGitRelativeURLMatchesGitCorePathUtilsCases(t *testing.T) {
	t.Parallel()

	pwd := "/tmp/git-t0060"
	tests := []struct {
		upPath      string
		remoteURL   string
		relativeURL string
		want        string
	}{
		{upPath: "../", remoteURL: "../foo", relativeURL: "../submodule", want: "../../submodule"},
		{upPath: "../", remoteURL: "../foo/bar", relativeURL: "../submodule", want: "../../foo/submodule"},
		{upPath: "../", remoteURL: "../foo/submodule", relativeURL: "../submodule", want: "../../foo/submodule"},
		{upPath: "../", remoteURL: "./foo", relativeURL: "../submodule", want: "../submodule"},
		{upPath: "../", remoteURL: "./foo/bar", relativeURL: "../submodule", want: "../foo/submodule"},
		{upPath: "../../../", remoteURL: "../foo/bar", relativeURL: "../sub/a/b/c", want: "../../../../foo/sub/a/b/c"},
		{upPath: "../", remoteURL: pwd + "/addtest", relativeURL: "../repo", want: pwd + "/repo"},
		{upPath: "../", remoteURL: "foo/bar", relativeURL: "../submodule", want: "../foo/submodule"},
		{upPath: "../", remoteURL: "foo", relativeURL: "../submodule", want: "../submodule"},
		{remoteURL: "../foo/bar", relativeURL: "../sub/a/b/c", want: "../foo/sub/a/b/c"},
		{remoteURL: "../foo/bar", relativeURL: "../sub/a/b/c/", want: "../foo/sub/a/b/c"},
		{remoteURL: "../foo/bar/", relativeURL: "../sub/a/b/c", want: "../foo/sub/a/b/c"},
		{remoteURL: "../foo/bar", relativeURL: "../submodule", want: "../foo/submodule"},
		{remoteURL: "../foo/submodule", relativeURL: "../submodule", want: "../foo/submodule"},
		{remoteURL: "../foo", relativeURL: "../submodule", want: "../submodule"},
		{remoteURL: "./foo/bar", relativeURL: "../submodule", want: "foo/submodule"},
		{remoteURL: "./foo", relativeURL: "../submodule", want: "submodule"},
		{remoteURL: "//somewhere else/repo", relativeURL: "../subrepo", want: "//somewhere else/subrepo"},
		{remoteURL: "//somewhere else/repo", relativeURL: "../../subrepo", want: "//subrepo"},
		{remoteURL: "//somewhere else/repo", relativeURL: "../../../subrepo", want: "/subrepo"},
		{remoteURL: "//somewhere else/repo", relativeURL: "../../../../subrepo", want: "subrepo"},
		{remoteURL: pwd + "/subsuper_update_r", relativeURL: "../subsubsuper_update_r", want: pwd + "/subsubsuper_update_r"},
		{remoteURL: pwd + "/super_update_r2", relativeURL: "../subsuper_update_r", want: pwd + "/subsuper_update_r"},
		{remoteURL: pwd + "/.", relativeURL: "../.", want: pwd + "/."},
		{remoteURL: pwd, relativeURL: "./.", want: pwd + "/."},
		{remoteURL: pwd + "/addtest", relativeURL: "../repo", want: pwd + "/repo"},
		{remoteURL: pwd, relativeURL: "./å äö", want: pwd + "/å äö"},
		{remoteURL: pwd + "/.", relativeURL: "../submodule", want: pwd + "/submodule"},
		{remoteURL: pwd + "/submodule", relativeURL: "../submodule", want: pwd + "/submodule"},
		{remoteURL: pwd + "/home2/../remote", relativeURL: "../bundle1", want: pwd + "/home2/../bundle1"},
		{remoteURL: pwd + "/submodule_update_repo", relativeURL: "./.", want: pwd + "/submodule_update_repo/."},
		{remoteURL: "file:///tmp/repo", relativeURL: "../subrepo", want: "file:///tmp/subrepo"},
		{remoteURL: "foo/bar", relativeURL: "../submodule", want: "foo/submodule"},
		{remoteURL: "foo", relativeURL: "../submodule", want: "submodule"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../subrepo", want: "helper:://hostname/subrepo"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../../subrepo", want: "helper:://subrepo"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../../../subrepo", want: "helper::/subrepo"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../../../../subrepo", want: "helper::subrepo"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../../../../../subrepo", want: "helper:subrepo"},
		{remoteURL: "helper:://hostname/repo", relativeURL: "../../../../../../subrepo", want: ".:subrepo"},
		{remoteURL: "ssh://hostname/repo", relativeURL: "../subrepo", want: "ssh://hostname/subrepo"},
		{remoteURL: "ssh://hostname/repo", relativeURL: "../../subrepo", want: "ssh://subrepo"},
		{remoteURL: "ssh://hostname/repo", relativeURL: "../../../subrepo", want: "ssh:/subrepo"},
		{remoteURL: "ssh://hostname/repo", relativeURL: "../../../../subrepo", want: "ssh:subrepo"},
		{remoteURL: "ssh://hostname/repo", relativeURL: "../../../../../subrepo", want: ".:subrepo"},
		{remoteURL: "ssh://hostname:22/repo", relativeURL: "../subrepo", want: "ssh://hostname:22/subrepo"},
		{remoteURL: "user@host:path/to/repo", relativeURL: "../subrepo", want: "user@host:path/to/subrepo"},
		{remoteURL: "user@host:repo", relativeURL: "../subrepo", want: "user@host:subrepo"},
		{remoteURL: "user@host:repo", relativeURL: "../../subrepo", want: ".:subrepo"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q %q %q", tt.upPath, tt.remoteURL, tt.relativeURL), func(t *testing.T) {
			t.Parallel()

			got, err := gitRelativeURL(tt.remoteURL, tt.relativeURL, tt.upPath)
			if err != nil {
				t.Fatalf("gitRelativeURL(%q, %q, %q) error = %v", tt.remoteURL, tt.relativeURL, tt.upPath, err)
			}
			if got != tt.want {
				t.Errorf("gitRelativeURL(%q, %q, %q) = %q, want %q", tt.remoteURL, tt.relativeURL, tt.upPath, got, tt.want)
			}
		})
	}
}

func TestIsRelativeSubmoduleURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		repository string
		want       bool
	}{
		{repository: "../java-prettify", want: true},
		{repository: "../x:x", want: true},
		{repository: "./modules/java-prettify", want: true},
		{repository: "../../plugins/replication", want: true},
		{repository: "..foo", want: false},
		{repository: "java-prettify", want: false},
		{repository: "/tmp/java-prettify", want: false},
		{repository: "https://gerrit.googlesource.com/java-prettify", want: false},
		{repository: "git@github.com:buildkite/agent.git", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.repository, func(t *testing.T) {
			t.Parallel()

			if got := isRelativeSubmoduleURL(tt.repository); got != tt.want {
				t.Errorf("isRelativeSubmoduleURL(%q) = %t, want %t", tt.repository, got, tt.want)
			}
		})
	}
}

func TestHostFromSSHG(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input   string
		want    string
		wantErr error
	}{
		{
			input: "hostname github.com\nport 22\nuser buildkite\naddressfamily any",
			want:  "github.com",
		},
		{
			input: "\nuser buildkite\naddressfamily any\nhostname blargh-no-alias.com\nport 22\n",
			want:  "blargh-no-alias.com",
		},
		{
			input: "hostname rad-git-host.com\nport 443\nuser cool-admin\naddressfamily any",
			want:  "rad-git-host.com:443",
		},
		{
			input:   "",
			wantErr: errNoHostname,
		},
		{
			input: `unknown option -- G
usage: ssh [-1246AaCfgKkMNnqsTtVvXxYy] [-b bind_address] [-c cipher_spec]
	[-D [bind_address:]port] [-E log_file] [-e escape_char]
	[-F configfile] [-I pkcs11] [-i identity_file]
	[-L [bind_address:]port:host:hostport] [-l login_name] [-m mac_spec]
	[-O ctl_cmd] [-o option] [-p port]
	[-Q cipher | cipher-auth | mac | kex | key]
	[-R [bind_address:]port:host:hostport] [-S ctl_path] [-W host:port]
	[-w local_tun[:remote_tun]] [user@]hostname [command]`,
			wantErr: errNoHostname,
		},
	}

	for _, test := range tests {
		got, err := hostFromSSHG(test.input)
		if !errors.Is(err, test.wantErr) {
			t.Errorf("hostFromSSHG(%q) error = %v, want %v", test.input, err, test.wantErr)
		}
		if got != test.want {
			t.Errorf("hostFromSSHG(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestResolvingGitHostAliasesWithFlagSupport(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Skip("TestResolvingGitHostAliasesWithFlagSupport only meaningful in the prepared Docker container")
	}

	// Use the real SSH bundled in the Go Docker image, with the config
	// .buildkite/build/ssh.conf.

	ctx := t.Context()

	sh := shell.NewTestShell(t)
	sh.Env.Set("PATH", os.Getenv("PATH"))

	tests := []struct {
		alias, want string
	}{
		{alias: "github.com-alias1", want: "github.com"},
		{alias: "blargh-no-alias.com", want: "blargh-no-alias.com"},
		{alias: "cool-alias", want: "rad-git-host.com:443"},
	}

	for _, test := range tests {
		t.Run(test.alias, func(t *testing.T) {
			t.Parallel()
			if got := resolveGitHost(ctx, sh, test.alias); got != test.want {
				t.Errorf("resolveGitHost(ctx, sh, %q) = %q, want %q", test.alias, got, test.want)
			}
		})
	}
}

func TestGitCheckRefFormat(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]bool{
		"hello":          true,
		"hello-world":    true,
		"hello/world":    true,
		"--option":       false,
		" leadingspace":  false,
		"has space":      false,
		"has~tilde":      false,
		"has^caret":      false,
		"has:colon":      false,
		"has\007control": false,
		"has\177del":     false,
		"endswithdot.":   false,
		"two..dots":      false,
		"@":              false,
		"back\\slash":    false,
	} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			if got := gitCheckRefFormat(ref); got != want {
				t.Errorf("gitCheckRefFormat(%q) = %t, want %t", ref, got, want)
			}
		})
	}
}

func TestGitCheckoutValidatesRef(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sh := shell.NewTestShell(t, shell.WithDryRun(true))
	err := gitCheckout(ctx, sh, nil, "--nope")
	if got, want := err.Error(), `"--nope" is not a valid git ref format`; got != want {
		t.Errorf(`gitCheckout(ctx, sh, nil, "--nope") error = %q, want %q`, got, want)
	}
}

func TestGitCheckout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var gotLog [][]string
	sh := shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))

	absoluteGit, err := sh.AbsolutePath("git")
	if err != nil {
		t.Fatalf("sh.AbsolutePath(git) = %v", err)
	}

	if err := gitCheckout(ctx, sh, []string{"-f", "-q"}, "main"); err != nil {
		t.Fatalf(`gitCheckout(ctx, sh, []string{"-f", "-q"}, "main") = %v`, err)
	}

	wantLog := [][]string{{absoluteGit, "-c", "advice.detachedHead=false", "checkout", "-f", "-q", "main"}}
	if diff := cmp.Diff(gotLog, wantLog); diff != "" {
		t.Errorf("executed commands diff (-got +want):\n%s", diff)
	}
}

func TestGitCheckoutSketchyArgs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	sh := shell.NewTestShell(t, shell.WithDryRun(true))
	err := gitCheckout(ctx, sh, []string{"-f", "-q"}, "  --hello")
	if got, want := err.Error(), `"  --hello" is not a valid git ref format`; got != want {
		t.Errorf(`gitCheckout(ctx, sh, []string{"-f", "-q"}, "  --hello") error = %q, want %q`, got, want)
	}
}

func TestGitClone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var gotLog [][]string
	sh := shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))

	absoluteGit, err := sh.AbsolutePath("git")
	if err != nil {
		t.Fatalf("sh.AbsolutePath(git) = %v", err)
	}

	if err := gitClone(ctx, sh,
		[]string{"-c", "credential.helper=/path with spaces/helper"},
		[]string{"-v", "--reference", "url"},
		"repo", "dir",
	); err != nil {
		t.Fatalf(`gitClone(ctx, sh, [-v --reference url], "repo", "dir") = %v`, err)
	}

	wantLog := [][]string{{
		absoluteGit,
		"-c", "credential.helper=/path with spaces/helper",
		"clone", "-v", "--reference", "url", "--", "repo", "dir",
	}}
	if diff := cmp.Diff(gotLog, wantLog); diff != "" {
		t.Errorf("executed commands diff (-got +want):\n%s", diff)
	}
}

func TestGitCloneClassifiesLowSpeedTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	sh := shell.NewTestShell(t)
	binDir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' 'fatal: unable to access mirror: Operation too slow' >&2\nexit 128\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sh.Env.Set("PATH", binDir)

	err := gitClone(t.Context(), sh, nil, nil, "https://mirror.example/repo.git", "repo")
	var gitErr *gitError
	if !errors.As(err, &gitErr) {
		t.Fatalf("gitClone() error = %v, want *gitError", err)
	}
	if gitErr.Type != gitErrorCloneTimeout {
		t.Errorf("gitClone() error type = %d, want gitErrorCloneTimeout", gitErr.Type)
	}
}

func TestHasPartialFilterFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		flags []string
		want  bool
	}{
		{name: "no filter", flags: []string{"-v", "--reference", "mirror"}, want: false},
		{name: "filter blob:none with equals", flags: []string{"-v", "--filter=blob:none"}, want: true},
		{name: "filter blob:none separate arg", flags: []string{"-v", "--filter", "blob:none"}, want: true},
		{name: "filter tree:0 with equals", flags: []string{"-v", "--filter=tree:0"}, want: true},
		{name: "filter tree:0 separate arg", flags: []string{"-v", "--filter", "tree:0"}, want: true},
		{name: "multiple filters with blob:none", flags: []string{"--filter=blob:none", "--filter=tree:0"}, want: true},
		{name: "multiple filters separate args", flags: []string{"--filter", "blob:none", "--filter", "tree:0"}, want: true},
		{name: "filter prefix lookalike", flags: []string{"-v", "--filtered"}, want: false},
		{name: "filter without value", flags: []string{"--filter"}, want: false},
		{name: "empty", flags: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasPartialFilterFlags(tt.flags); got != tt.want {
				t.Errorf("hasPartialFilterFlags(%v) = %t, want %t", tt.flags, got, tt.want)
			}
		})
	}
}

func TestGitClean(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var gotLog [][]string
	sh := shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))

	absoluteGit, err := sh.AbsolutePath("git")
	if err != nil {
		t.Fatalf("sh.AbsolutePath(git) = %v", err)
	}

	if err := gitClean(ctx, sh, []string{"--foo", "--bar"}); err != nil {
		t.Fatalf(`gitClean(ctx, sh, []string{"--foo", "--bar"}) = %v`, err)
	}

	wantLog := [][]string{{absoluteGit, "clean", "--foo", "--bar"}}
	if diff := cmp.Diff(gotLog, wantLog); diff != "" {
		t.Errorf("executed commands diff (-got +want):\n%s", diff)
	}
}

func TestGitCleanSubmodules(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var gotLog [][]string
	sh := shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))

	absoluteGit, err := sh.AbsolutePath("git")
	if err != nil {
		t.Fatalf("sh.AbsolutePath(git) = %v", err)
	}

	if err := gitCleanSubmodules(ctx, sh, []string{"--foo", "--bar"}); err != nil {
		t.Fatalf(`gitCleanSubmodules(ctx, sh, []string{"--foo", "--bar"}) = %v`, err)
	}

	wantLog := [][]string{{absoluteGit, "submodule", "foreach", "--recursive", "git clean --foo --bar"}}
	if diff := cmp.Diff(gotLog, wantLog); diff != "" {
		t.Errorf("executed commands diff (-got +want):\n%s", diff)
	}
}

func TestGitFetch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var gotLog [][]string
	sh := shell.NewTestShell(t, shell.WithDryRun(true), shell.WithCommandLog(&gotLog))

	absoluteGit, err := sh.AbsolutePath("git")
	if err != nil {
		t.Fatalf("sh.AbsolutePath(git) = %v", err)
	}

	if err := gitFetch(ctx, gitFetchArgs{
		Shell:         sh,
		GitFlags:      []string{"-c", "credential.helper=/path with spaces/helper"},
		GitFetchFlags: []string{"--foo", "--bar"},
		Repository:    "repo",
		RefSpecs:      []string{"ref1", "ref2"},
		// Passed through unsplit; an empty entry adds no argument, as it would
		// in RefSpecs, rather than asking git for the remote's HEAD.
		LiteralRefSpecs: []string{"he'll'o", ""},
	}); err != nil {
		t.Fatalf("gitFetch(ctx, ...) = %v", err)
	}

	wantLog := [][]string{{
		absoluteGit,
		"-c", "credential.helper=/path with spaces/helper",
		"fetch", "--foo", "--bar", "--", "repo", "ref1", "ref2", "he'll'o",
	}}
	if diff := cmp.Diff(gotLog, wantLog); diff != "" {
		t.Errorf("executed commands diff (-got +want):\n%s", diff)
	}
}

func TestGitFetchClassifiesRemoteMissingObjectWithoutRetrying(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test git shim is POSIX-only")
	}

	tests := []struct {
		name   string
		stderr string
		exit   int
	}{
		{
			name:   "protocol v2 not our ref",
			stderr: "fatal: remote error: upload-pack: not our ref " + strings.Repeat("a", 40),
			exit:   128,
		},
		{
			name:   "protocol v0 unadvertised object",
			stderr: "error: Server does not allow request for unadvertised object " + strings.Repeat("a", 40),
			exit:   1,
		},
		{
			name:   "protocol v0 unadvertised object over HTTP",
			stderr: "error: Server does not allow request for unadvertised object " + strings.Repeat("a", 40),
			exit:   128,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sh := shell.NewTestShell(t)
			binDir := t.TempDir()
			attempts := filepath.Join(t.TempDir(), "attempts")
			script := "#!/bin/sh\nprintf x >> \"$ATTEMPTS\"\nprintf '%s\\n' \"$FETCH_STDERR\" >&2\nexit \"$FETCH_EXIT\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			sh.Env.Set("PATH", binDir)
			sh.Env.Set("ATTEMPTS", attempts)
			sh.Env.Set("FETCH_STDERR", tc.stderr)
			sh.Env.Set("FETCH_EXIT", fmt.Sprint(tc.exit))

			err := gitFetch(t.Context(), gitFetchArgs{
				Shell:      sh,
				Repository: "https://mirror.example/repo.git",
				Retry:      true,
				RefSpecs:   []string{strings.Repeat("a", 40)},
			})
			var gitErr *gitError
			if !errors.As(err, &gitErr) {
				t.Fatalf("gitFetch() error = %v, want *gitError", err)
			}
			if gitErr.Type != gitErrorFetchRefNotOnRemote {
				t.Errorf("gitFetch() error type = %d, want gitErrorFetchRefNotOnRemote", gitErr.Type)
			}
			gotAttempts, readErr := os.ReadFile(attempts)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if got, want := len(gotAttempts), 1; got != want {
				t.Errorf("git fetch attempts = %d, want %d", got, want)
			}

			if err := os.WriteFile(attempts, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err = gitFetchWithFallback(t.Context(), sh, nil, strings.Repeat("a", 40))
			if err == nil {
				t.Fatal("gitFetchWithFallback() error = nil, want remote-missing error")
			}
			gotAttempts, readErr = os.ReadFile(attempts)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if got, want := len(gotAttempts), 1; got != want {
				t.Errorf("gitFetchWithFallback() git attempts = %d, want %d (no broad fallback)", got, want)
			}
		})
	}
}

func TestHasGitCommit(t *testing.T) {
	t.Parallel()

	for _, filter := range []string{"", "blob:none", "tree:0"} {
		t.Run("filter="+filter, func(t *testing.T) {
			t.Parallel()
			sh := shell.NewTestShell(t)
			sh.Env.Set("GIT_AUTHOR_NAME", "Test")
			sh.Env.Set("GIT_AUTHOR_EMAIL", "test@example.com")
			sh.Env.Set("GIT_COMMITTER_NAME", "Test")
			sh.Env.Set("GIT_COMMITTER_EMAIL", "test@example.com")
			source := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				out, err := sh.Command("git", append([]string{"-C", source}, args...)...).RunAndCaptureStdout(t.Context())
				if err != nil {
					t.Fatalf("git %v: %v", args, err)
				}
				return strings.TrimSpace(out)
			}
			git("init")
			git("config", "uploadpack.allowFilter", "true")
			git("commit", "--allow-empty", "-m", "parent commit")
			if err := os.WriteFile(filepath.Join(source, "file"), []byte("content"), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", "file")
			git("commit", "-m", "present commit")
			present := git("rev-parse", "HEAD")
			tree := git("rev-parse", "HEAD^{tree}")
			clone := filepath.Join(t.TempDir(), "clone")
			args := []string{"clone", "--no-checkout"}
			if filter != "" {
				args = append(args, "--filter="+filter)
			}
			// A file URL uses upload-pack, so Git actually applies the filter.
			sourceURL := url.URL{Scheme: "file", Path: filepath.ToSlash(source)}
			if runtime.GOOS == "windows" {
				sourceURL.Path = "/" + sourceURL.Path
			}
			git(append(args, sourceURL.String(), clone)...)
			git("commit", "--allow-empty", "-m", "missing commit")
			missing := git("rev-parse", "HEAD")
			gitDir := filepath.Join(clone, ".git")
			if filter != "" {
				if got := git("--git-dir", gitDir, "config", "--get", "remote.origin.promisor"); got != "true" {
					t.Fatalf("remote.origin.promisor = %q, want true", got)
				}
			}

			var requests atomic.Int64
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected lazy fetch", http.StatusServiceUnavailable)
			}))
			defer remote.Close()
			git("--git-dir", gitDir, "remote", "set-url", "origin", remote.URL)

			for _, tc := range []struct {
				name, commit string
				want         bool
			}{
				{"present", present, true},
				{"missing", missing, false},
				{"HEAD", "HEAD", false},
				{"abbreviated", present[:12], false},
				{"tree", tree, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					started := time.Now()
					if got := hasGitCommit(t.Context(), sh, gitDir, tc.commit); got != tc.want {
						t.Errorf("hasGitCommit(%q) = %t, want %t", tc.commit, got, tc.want)
					}
					t.Logf("presence check took %s", time.Since(started))
					if got := requests.Load(); got != 0 {
						t.Fatalf("presence check made %d HTTP requests, want 0", got)
					}
				})
			}
		})
	}
}

func TestGitConfigEnvWithCheckoutWorkers(t *testing.T) {
	t.Parallel()

	t.Run("workers <= 1 returns nil", func(t *testing.T) {
		t.Parallel()
		if got := gitConfigEnvWithCheckoutWorkers(env.New(), 1); got != nil {
			t.Fatalf("gitConfigEnvWithCheckoutWorkers(_, 1) = %v, want nil", got)
		}
	})

	t.Run("no existing GIT_CONFIG_COUNT", func(t *testing.T) {
		t.Parallel()
		got := gitConfigEnvWithCheckoutWorkers(env.New(), 6)
		want := map[string]string{
			"GIT_CONFIG_COUNT":   "1",
			"GIT_CONFIG_KEY_0":   "checkout.workers",
			"GIT_CONFIG_VALUE_0": "6",
		}
		if diff := cmp.Diff(want, got.Dump()); diff != "" {
			t.Errorf("extra env diff (-want +got):\n%s", diff)
		}
	})

	t.Run("appends after existing GIT_CONFIG_COUNT", func(t *testing.T) {
		t.Parallel()
		base := env.FromMap(map[string]string{
			"GIT_CONFIG_COUNT":   "2",
			"GIT_CONFIG_KEY_0":   "protocol.version",
			"GIT_CONFIG_VALUE_0": "2",
			"GIT_CONFIG_KEY_1":   "core.autocrlf",
			"GIT_CONFIG_VALUE_1": "false",
		})
		got := gitConfigEnvWithCheckoutWorkers(base, 8)
		want := map[string]string{
			"GIT_CONFIG_COUNT":   "3",
			"GIT_CONFIG_KEY_2":   "checkout.workers",
			"GIT_CONFIG_VALUE_2": "8",
		}
		if diff := cmp.Diff(want, got.Dump()); diff != "" {
			t.Errorf("extra env diff (-want +got):\n%s", diff)
		}
	})

	t.Run("malformed GIT_CONFIG_COUNT fails safe", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"abc", "-1"} {
			base := env.FromMap(map[string]string{"GIT_CONFIG_COUNT": bad})
			if got := gitConfigEnvWithCheckoutWorkers(base, 4); got != nil {
				t.Errorf("gitConfigEnvWithCheckoutWorkers(count=%q) = %v, want nil", bad, got)
			}
		}
	})
}

func TestGitCheckoutWorkersEnv(t *testing.T) {
	// Not parallel: adjusts runtime.GOMAXPROCS to verify capping and the <=1 floor.
	ver, err := gitVersion(t.Context(), shell.NewTestShell(t))
	if err != nil {
		t.Fatalf("gitVersion() error = %v", err)
	}
	if !ver.atLeast(gitVer{2, 32}) {
		t.Skipf("requires git >= 2.32 for GIT_CONFIG_GLOBAL and parallel checkout, got %s", ver)
	}

	prevProcs := runtime.GOMAXPROCS(16)
	t.Cleanup(func() { runtime.GOMAXPROCS(prevProcs) })

	newIsolatedShell := func(t *testing.T, dir, globalConfig string) *shell.Shell {
		t.Helper()
		sh := shell.NewTestShell(t)
		if err := sh.Chdir(dir); err != nil {
			t.Fatalf("sh.Chdir(%q) error = %v", dir, err)
		}
		sh.Env.Set("GIT_CONFIG_GLOBAL", globalConfig)
		sh.Env.Set("GIT_CONFIG_NOSYSTEM", "1")
		sh.Env.Remove("GIT_CONFIG")
		sh.Env.Remove("GIT_CONFIG_COUNT")
		sh.Env.Remove("GIT_CONFIG_PARAMETERS")
		return sh
	}

	emptyGlobal := filepath.Join(t.TempDir(), "empty-gitconfig")
	if err := os.WriteFile(emptyGlobal, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("caps default at maxDefaultGitCheckoutWorkers", func(t *testing.T) {
		runtime.GOMAXPROCS(16)
		sh := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		got := gitCheckoutWorkersEnv(t.Context(), sh, false)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv() = nil, want capped workers env")
		}
		if v, _ := got.Get("GIT_CONFIG_VALUE_0"); v != "8" {
			t.Errorf("GIT_CONFIG_VALUE_0 = %q, want %q", v, "8")
		}
	})

	t.Run("uses GOMAXPROCS when below cap", func(t *testing.T) {
		runtime.GOMAXPROCS(3)
		sh := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		got := gitCheckoutWorkersEnv(t.Context(), sh, false)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv() = nil, want workers=3 env")
		}
		if v, _ := got.Get("GIT_CONFIG_VALUE_0"); v != "3" {
			t.Errorf("GIT_CONFIG_VALUE_0 = %q, want %q", v, "3")
		}
	})

	t.Run("returns nil when GOMAXPROCS is 1", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		sh := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		if got := gitCheckoutWorkersEnv(t.Context(), sh, false); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv() = %v, want nil", got)
		}
	})

	runtime.GOMAXPROCS(4)

	t.Run("respects global git config", func(t *testing.T) {
		globalCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(globalCfg, []byte("[checkout]\n\tworkers = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sh := newIsolatedShell(t, t.TempDir(), globalCfg)
		if got := gitCheckoutWorkersEnv(t.Context(), sh, false); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv() = %v, want nil when global config sets checkout.workers", got)
		}
	})

	t.Run("respects local repo config and isolates fresh clones from parent repo", func(t *testing.T) {
		parent := t.TempDir()
		sh := newIsolatedShell(t, parent, emptyGlobal)
		if err := sh.Command("git", "init").Run(t.Context()); err != nil {
			t.Fatalf("git init error = %v", err)
		}
		if err := sh.Command("git", "config", "--local", "checkout.workers", "2").Run(t.Context()); err != nil {
			t.Fatalf("git config error = %v", err)
		}

		// Inside the repo with includeLocal=true, local config wins.
		if got := gitCheckoutWorkersEnv(t.Context(), sh, true); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv(includeLocal=true) = %v, want nil", got)
		}

		// In an empty subdirectory before a fresh clone (includeLocal=false),
		// GIT_CEILING_DIRECTORIES keeps the parent repo's config from leaking.
		child := filepath.Join(parent, "fresh-checkout")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		childSh := newIsolatedShell(t, child, emptyGlobal)
		got := gitCheckoutWorkersEnv(t.Context(), childSh, false)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv(includeLocal=false) = nil, want default workers env")
		}
		if v, _ := got.Get("GIT_CONFIG_VALUE_0"); v != "4" {
			t.Errorf("GIT_CONFIG_VALUE_0 = %q, want %q", v, "4")
		}
	})

	t.Run("respects GIT_CONFIG_COUNT and GIT_CONFIG_PARAMETERS", func(t *testing.T) {
		sh := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		sh.Env.Set("GIT_CONFIG_COUNT", "1")
		sh.Env.Set("GIT_CONFIG_KEY_0", "checkout.workers")
		sh.Env.Set("GIT_CONFIG_VALUE_0", "1")
		if got := gitCheckoutWorkersEnv(t.Context(), sh, false); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv() = %v, want nil when GIT_CONFIG_COUNT sets checkout.workers", got)
		}

		sh2 := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		sh2.Env.Set("GIT_CONFIG_PARAMETERS", "'checkout.workers=1'")
		if got := gitCheckoutWorkersEnv(t.Context(), sh2, false); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv() = %v, want nil when GIT_CONFIG_PARAMETERS sets checkout.workers", got)
		}

		// Unrelated GIT_CONFIG_COUNT entry is preserved and checkout.workers is appended.
		sh3 := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		sh3.Env.Set("GIT_CONFIG_COUNT", "1")
		sh3.Env.Set("GIT_CONFIG_KEY_0", "protocol.version")
		sh3.Env.Set("GIT_CONFIG_VALUE_0", "2")
		got := gitCheckoutWorkersEnv(t.Context(), sh3, false)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv() = nil, want appended GIT_CONFIG_COUNT")
		}
		if count, _ := got.Get("GIT_CONFIG_COUNT"); count != "2" {
			t.Errorf("GIT_CONFIG_COUNT = %q, want %q", count, "2")
		}
		if key, _ := got.Get("GIT_CONFIG_KEY_1"); key != "checkout.workers" {
			t.Errorf("GIT_CONFIG_KEY_1 = %q, want %q", key, "checkout.workers")
		}
		if val, _ := got.Get("GIT_CONFIG_VALUE_1"); val != "4" {
			t.Errorf("GIT_CONFIG_VALUE_1 = %q, want %q", val, "4")
		}
	})

	t.Run("handles includeIf gitdir safely before and after clone", func(t *testing.T) {
		base := t.TempDir()
		repoDir := filepath.Join(base, "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		resolvedBase, err := filepath.EvalSymlinks(base)
		if err != nil {
			resolvedBase = base
		}

		// Included file sets checkout.workers = 1.
		incWorkers := filepath.Join(t.TempDir(), "inc-workers.gitconfig")
		if err := os.WriteFile(incWorkers, []byte("[checkout]\n\tworkers = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		globalWithWorkers := filepath.Join(t.TempDir(), "global-workers.gitconfig")
		content := fmt.Sprintf("[includeIf \"gitdir:%s/\"]\n\tpath = %s\n", filepath.ToSlash(resolvedBase), filepath.ToSlash(incWorkers))
		if err := os.WriteFile(globalWithWorkers, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		// Before .git exists (includeLocal=false), fail safe so clone honors includeIf.
		preSh := newIsolatedShell(t, repoDir, globalWithWorkers)
		if got := gitCheckoutWorkersEnv(t.Context(), preSh, false); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv(includeLocal=false) = %v, want nil when includeIf is present", got)
		}

		// After .git exists (includeLocal=true), Git evaluates includeIf and finds workers = 1.
		if err := preSh.Command("git", "init").Run(t.Context()); err != nil {
			t.Fatalf("git init error = %v", err)
		}
		if got := gitCheckoutWorkersEnv(t.Context(), preSh, true); got != nil {
			t.Fatalf("gitCheckoutWorkersEnv(includeLocal=true) = %v, want nil when includeIf sets checkout.workers", got)
		}

		// When includeIf does NOT set checkout.workers, includeLocal=true still injects the default.
		incUnrelated := filepath.Join(t.TempDir(), "inc-unrelated.gitconfig")
		if err := os.WriteFile(incUnrelated, []byte("[user]\n\tname = Test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		globalUnrelated := filepath.Join(t.TempDir(), "global-unrelated.gitconfig")
		contentUnrelated := fmt.Sprintf("[includeIf \"gitdir:%s/\"]\n\tpath = %s\n", filepath.ToSlash(resolvedBase), filepath.ToSlash(incUnrelated))
		if err := os.WriteFile(globalUnrelated, []byte(contentUnrelated), 0o600); err != nil {
			t.Fatal(err)
		}
		postSh := newIsolatedShell(t, repoDir, globalUnrelated)
		got := gitCheckoutWorkersEnv(t.Context(), postSh, true)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv(includeLocal=true) = nil, want default when includeIf omits checkout.workers")
		}
		if v, _ := got.Get("GIT_CONFIG_VALUE_0"); v != "4" {
			t.Errorf("GIT_CONFIG_VALUE_0 = %q, want %q", v, "4")
		}
	})

	t.Run("fails safe when ambient GIT_CONFIG is set", func(t *testing.T) {
		unrelated := filepath.Join(t.TempDir(), "unrelated.gitconfig")
		if err := os.WriteFile(unrelated, []byte("[user]\n\tname = Test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, val := range []string{unrelated, ""} {
			sh := newIsolatedShell(t, t.TempDir(), emptyGlobal)
			sh.Env.Set("GIT_CONFIG", val)
			if got := gitCheckoutWorkersEnv(t.Context(), sh, false); got != nil {
				t.Errorf("gitCheckoutWorkersEnv(GIT_CONFIG=%q) = %v, want nil", val, got)
			}
		}
	})

	t.Run("isolates symlinked checkout dir from parent repo config", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		parent := t.TempDir()
		sh := newIsolatedShell(t, parent, emptyGlobal)
		if err := sh.Command("git", "init").Run(t.Context()); err != nil {
			t.Fatalf("git init error = %v", err)
		}
		if err := sh.Command("git", "config", "--local", "checkout.workers", "1").Run(t.Context()); err != nil {
			t.Fatalf("git config error = %v", err)
		}
		realCheckout := filepath.Join(parent, "real-checkout")
		if err := os.MkdirAll(realCheckout, 0o755); err != nil {
			t.Fatal(err)
		}
		linkCheckout := filepath.Join(t.TempDir(), "symlink-checkout")
		if err := os.Symlink(realCheckout, linkCheckout); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}
		linkSh := newIsolatedShell(t, linkCheckout, emptyGlobal)
		got := gitCheckoutWorkersEnv(t.Context(), linkSh, false)
		if got == nil {
			t.Fatal("gitCheckoutWorkersEnv(symlinked checkout) = nil, want default workers env")
		}
		if v, _ := got.Get("GIT_CONFIG_VALUE_0"); v != "4" {
			t.Errorf("GIT_CONFIG_VALUE_0 = %q, want %q", v, "4")
		}
	})

	t.Run("fails safe on broken git config or cancelled context", func(t *testing.T) {
		broken := filepath.Join(t.TempDir(), "broken.gitconfig")
		if err := os.WriteFile(broken, []byte("[checkout\n\tworkers = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sh := newIsolatedShell(t, t.TempDir(), broken)
		if got := gitCheckoutWorkersEnv(t.Context(), sh, false); got != nil {
			t.Errorf("gitCheckoutWorkersEnv(broken config) = %v, want nil", got)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		sh2 := newIsolatedShell(t, t.TempDir(), emptyGlobal)
		if got := gitCheckoutWorkersEnv(ctx, sh2, false); got != nil {
			t.Errorf("gitCheckoutWorkersEnv(cancelled ctx) = %v, want nil", got)
		}
	})
}
