package integration

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/agent/plugin"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/bintest/v3"
)

func TestRunningPlugins(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	pluginMock := tester.MustMock(t, "my-plugin")

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export LLAMAS_ROCK=absolutely",
			pluginMock.Path + " testing",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set LLAMAS_ROCK=absolutely",
				pluginMock.Path + " testing",
			},
		}
	}

	p := createTestPlugin(t, hooks)

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	env := []string{
		"MY_CUSTOM_ENV=1",
		"BUILDKITE_PLUGINS=" + json,
	}

	pluginMock.Expect("testing").Once().AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "MY_CUSTOM_ENV=1", "LLAMAS_ROCK=absolutely"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "MY_CUSTOM_ENV=1", "LLAMAS_ROCK=absolutely"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, env...)
}

func TestPluginEnvironmentHookCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// A plugin's environment hook (e.g. git-clean) is a within-job source: the
	// default lets it set checkout flags; only strict blocks it.
	tests := []struct {
		name        string
		envVar      string
		envValue    string
		mode        string // BUILDKITE_CHECKOUT_OVERRIDE_MODE; "" exercises the default
		wantBlocked bool
	}{
		{name: "default_allows_plugin_to_override_skip_checkout", envVar: "BUILDKITE_SKIP_CHECKOUT", envValue: "true"},
		{name: "strict_blocks_plugin_skip_checkout_override", envVar: "BUILDKITE_SKIP_CHECKOUT", envValue: "true", mode: "strict", wantBlocked: true},
		{name: "strict_blocks_plugin_sparse_checkout_paths_override", envVar: "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS", envValue: "a/b", mode: "strict", wantBlocked: true},
		{name: "strict_blocks_plugin_sparse_checkout_mode_override", envVar: "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE", envValue: "no-cone", mode: "strict", wantBlocked: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			// These scoped vars keep the checkout safe: SKIP_CHECKOUT just skips
			// cloning, and sparse paths is only exercised in the blocked direction
			// where the lock strips it before checkout. Setting a real clone flag
			// in the allowed direction would break the checkout.
			hooks := map[string][]string{
				"environment": {
					"#!/usr/bin/env bash",
					fmt.Sprintf("export %s=%s", tc.envVar, tc.envValue),
				},
			}
			if runtime.GOOS == "windows" {
				hooks = map[string][]string{
					"environment.bat": {
						"@echo off",
						fmt.Sprintf("set %s=%s", tc.envVar, tc.envValue),
					},
				}
			}

			p := createTestPlugin(t, hooks)
			pluginJSON, err := p.ToJSON()
			if err != nil {
				t.Fatalf("testPlugin.ToJSON() error = %v", err)
			}

			tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
				got := c.GetEnv(tc.envVar)
				if tc.wantBlocked && got == tc.envValue {
					_, _ = fmt.Fprintf(c.Stderr, "%s=%q, want the plugin override to be blocked\n", tc.envVar, got)
					c.Exit(1)
					return
				}
				if !tc.wantBlocked && got != tc.envValue {
					_, _ = fmt.Fprintf(c.Stderr, "%s=%q, want %q\n", tc.envVar, got, tc.envValue)
					c.Exit(1)
					return
				}
				c.Exit(0)
			})

			env := []string{"BUILDKITE_PLUGINS=" + pluginJSON}
			if tc.mode != "" {
				env = append(env, "BUILDKITE_CHECKOUT_OVERRIDE_MODE="+tc.mode)
			}

			tester.RunAndCheck(t, env...)

			containsWarning := strings.Contains(tester.Output, "env vars were blocked") &&
				strings.Contains(tester.Output, tc.envVar)
			if containsWarning != tc.wantBlocked {
				t.Fatalf("blocked warning presence = %t, want %t\noutput: %s", containsWarning, tc.wantBlocked, tester.Output)
			}
		})
	}
}

func TestExitCodesPropagateOutFromPlugins(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"exit 5",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"exit 5",
			},
		}
	}

	p := createTestPlugin(t, hooks)

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	env := []string{
		"BUILDKITE_PLUGINS=" + json,
	}

	err = tester.Run(t, env...)

	if err == nil {
		t.Fatalf("tester.Run(t, %v) = %v, want non-nil error", env, err)
	}
	if got, want := shell.ExitCode(err), 5; got != want {
		t.Fatalf("shell.GetExitCode(%v) = %d, want %d", err, got, want)
	}

	tester.CheckMocks(t)
}

func TestMalformedPluginNamesDontCrashBootstrap(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	env := []string{
		`BUILDKITE_PLUGINS=["sdgmdgn.@$!sdf,asdf#llamas"]`,
	}

	if err := tester.Run(t, env...); err == nil {
		t.Fatalf("tester.Run(t, %v) = %v, want non-nil error", env, err)
	}

	tester.CheckMocks(t)
}

// A job may have multiple plugins that provide multiple hooks of a given type.
// For a while (late 2019 / early 2020) we disallowed duplicate checkout and
// command hooks from plugins; only the first would execute.  We since decided
// to roll that back and permit, for example, multiple checkout plugin hooks.
func TestOverlappingPluginHooks(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	var testPlugins []*testPlugin
	var pluginMocks []*bintest.Mock
	setupMock := func(name string, hooks ...string) *bintest.Mock {
		pluginMock := tester.MustMock(t, name)
		fakeHooks := make(map[string][]string)
		for _, hook := range hooks {
			if runtime.GOOS == "windows" {
				fakeHooks[hook+".bat"] = []string{
					"@echo off",
					pluginMock.Path + " " + hook,
				}
			} else {
				fakeHooks[hook] = []string{
					"#!/usr/bin/env bash",
					pluginMock.Path + " " + hook,
				}
			}
		}
		testPlugins = append(testPlugins, createTestPlugin(t, fakeHooks))
		pluginMocks = append(pluginMocks, pluginMock)
		return pluginMock
	}

	mockA := setupMock("plugin-a", "environment")
	mockA.Expect("environment").Once()

	mockB := setupMock("plugin-b", "environment", "checkout")
	mockB.Expect("environment").Once()
	mockB.Expect("checkout").Once()

	mockC := setupMock("plugin-c", "checkout", "command")
	mockC.Expect("checkout").Once() // even though plugin-b already ran checkout
	mockC.Expect("command").Once()

	mockD := setupMock("plugin-d", "command", "post-command")
	mockD.Expect("command").Once() // even though plugin-c already ran command
	mockD.Expect("post-command").Once()

	pluginsJSON, err := json.Marshal(testPlugins)
	if err != nil {
		t.Fatalf("json.Marshal(testPlugins) error = %v", err)
	}

	env := []string{
		"MY_CUSTOM_ENV=1",
		"BUILDKITE_PLUGINS=" + string(pluginsJSON),
	}

	tester.RunAndCheck(t, env...)
}

func TestPluginCloneRetried(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Not passing on windows, needs investigation")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export LLAMAS_ROCK=absolutely",
		},
	}

	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set LLAMAS_ROCK=absolutely",
			},
		}
	}

	p := createTestPlugin(t, hooks)

	callCount := 0

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("exec.LookPath(git) error = %v", err)
	}

	git := tester.MustMock(t, "git")

	git.Expect("clone", "-v", "--recursive", "--", p.Path, bintest.MatchAny()).Exactly(2).AndCallFunc(func(c *bintest.Call) {
		callCount++
		if callCount == 1 {
			c.Exit(1)
			return
		}
		c.Passthrough(realGit)
	})

	git.IgnoreUnexpectedInvocations()

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	env := []string{
		"BUILDKITE_PLUGINS=" + json,
	}

	tester.RunAndCheck(t, env...)
}

// We want to support the situation where a user wants a plugin from a particular Git branch, e.g.,
// org/repo#my-dev-feature.  By default, if the Buildkite agent finds a plugin Git clone that
// matches the org, repo and ref, it will not try to pull or update it in any way, meaning that if
// the ref is a branch, and upstream has new commits, they will not get pulled in.  For that, we're
// introducing the BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH setting, which allows a user to force the
// agent to always make a fresh clone of any plugins.  This integration test and the one after test
// that a plugin modified upstream is treated as expected.  That is, by default, the updates won't
// take effect, but with BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH set, they will.
func TestModifiedPluginNoForcePull(t *testing.T) {
	t.Parallel()

	ctx := mainCtx

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Let's set a fixed location for plugins, otherwise NewExecutorTester() gives us a random new
	// tempdir every time, which defeats our test.  Later we'll use this pluginsDir for the second
	// test run, too.
	pluginsDir, err := os.MkdirTemp("", "bootstrap-plugins")
	if err != nil {
		t.Fatalf(`os.MkdirTemp("", "bootstrap-plugins") error = %v`, err)
	}
	tester.PluginsDir = pluginsDir

	// There's a bit of machinery in replacePluginPathInEnv to modify only the
	// BUILDKITE_PLUGINS_PATH, leaving the rest of the environment variables NewExecutorTester()
	// gave us as-is.
	tester.Env = replacePluginPathInEnv(tester.Env, pluginsDir)

	// Create a test plugin that sets an environment variable.
	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export OSTRICH_EGGS=quite_large",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set OSTRICH_EGGS=quite_large",
			},
		}
	}
	p := createTestPlugin(t, hooks)

	// You may be surprised that we're creating a branch here.  This is so we can test the behaviour
	// when a branch has had new commits added to it.
	err = p.CreateBranch("something-fixed")
	if err != nil {
		t.Fatalf("p.CreateBranch(%q) error = %v, want nil", "something-fixed", err)
	}

	// To test this, we also set our testPlugin to version "something-fixed", so that the agent will
	// check out that ref.
	p.versionTag = "something-fixed"

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	env := []string{
		"BUILDKITE_PLUGINS=" + json,
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "OSTRICH_EGGS=quite_large"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, env...)

	// Now, we want to "repeat" the test build, having modified the plugin's contents.
	tester2, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer func() {
		if err := tester2.CloseErr(); err != nil {
			t.Errorf("tester2.Close() = %v", err)
		}
	}()

	// Same modification of BUILDKITE_PLUGINS_PATH.
	tester2.PluginsDir = pluginsDir
	tester2.Env = replacePluginPathInEnv(tester2.Env, pluginsDir)

	hooks2 := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export OSTRICH_EGGS=huge_actually",
		},
	}
	if runtime.GOOS == "windows" {
		hooks2 = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set OSTRICH_EGGS=huge_actually",
			},
		}
	}
	modifyTestPlugin(t, hooks2, p)

	tester2.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "OSTRICH_EGGS=quite_large"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester2.RunAndCheck(t, env...)
}

// As described above the previous integration test, this time we want to run the build both before
// and after modifying a plugin's source, but this time with BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH
// set to true.  So, we expect the upstream plugin changes to take effect on our second build.
func TestModifiedPluginWithForcePull(t *testing.T) {
	t.Parallel()

	ctx := mainCtx

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Let's set a fixed location for plugins, otherwise it'll be a random new tempdir every time
	// which defeats our test.
	pluginsDir, err := os.MkdirTemp("", "bootstrap-plugins")
	if err != nil {
		t.Fatalf(`os.MkdirTemp("", "bootstrap-plugins") error = %v`, err)
	}

	// Same resetting code for BUILDKITE_PLUGINS_PATH as in the previous test
	tester.PluginsDir = pluginsDir
	tester.Env = replacePluginPathInEnv(tester.Env, pluginsDir)

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export OSTRICH_EGGS=quite_large",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set OSTRICH_EGGS=quite_large",
			},
		}
	}
	p := createTestPlugin(t, hooks)

	// Same branch-name jiggery pokery as in the previous integration test
	if err := p.CreateBranch("something-fixed"); err != nil {
		t.Fatalf("p.CreateBranch(something-fixed) = %v", err)
	}
	p.versionTag = "something-fixed"

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	env := []string{
		"BUILDKITE_PLUGINS=" + json,
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "OSTRICH_EGGS=quite_large"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, env...)

	tester2, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer func() {
		if err := tester2.CloseErr(); err != nil {
			t.Errorf("tester2.Close() = %v", err)
		}
	}()

	tester2.PluginsDir = pluginsDir
	tester2.Env = replacePluginPathInEnv(tester2.Env, pluginsDir)

	// Notice the all-important setting, BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH, being enabled.
	tester2.Env = append(tester2.Env, "BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH=true")

	hooks2 := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export OSTRICH_EGGS=huge_actually",
		},
	}
	if runtime.GOOS == "windows" {
		hooks2 = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set OSTRICH_EGGS=huge_actually",
			},
		}
	}
	modifyTestPlugin(t, hooks2, p)

	// This time, we expect the value of OSTRICH_EGGS to have changed compared to the first test
	// run.
	tester2.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "OSTRICH_EGGS=huge_actually"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester2.RunAndCheck(t, env...)
}

func TestPluginVersionMustBeARevision(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"-q", "--quiet", "hooks"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()

			// The tracked hooks directory is a valid path, but not a revision.
			p := createTestPlugin(t, map[string][]string{"README": {"plugin hooks"}})
			defer p.Close()
			p.versionTag = version
			json, err := p.ToJSON()
			if err != nil {
				t.Fatal(err)
			}
			if err := tester.Run(t, "BUILDKITE_PLUGINS="+json); err == nil || !strings.Contains(tester.Output, "failed to checkout plugin") {
				t.Fatalf("expected plugin checkout to fail for %q, got %v\n%s", version, err, tester.Output)
			}
		})
	}
}

func TestPluginPinnedToFullSHAOlderThanDefaultBranch(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export PLUGIN_REVISION=pinned",
		},
	}
	latestHooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export PLUGIN_REVISION=latest",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set PLUGIN_REVISION=pinned",
			},
		}
		latestHooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set PLUGIN_REVISION=latest",
			},
		}
	}

	// createTestPlugin pins versionTag to the full SHA of the first commit.
	p := createTestPlugin(t, hooks)
	modifyTestPlugin(t, latestHooks, p)

	json, err := p.ToJSON()
	if err != nil {
		t.Fatalf("testPlugin.ToJSON() error = %v", err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "PLUGIN_REVISION=pinned"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, "BUILDKITE_PLUGINS="+json)
}

// Exercise reuse through bootstrap so a wrong checkout is detected by the
// environment hook actually run, not just by inspecting its directory name.
func TestPluginCacheAcrossJobs(t *testing.T) {
	t.Parallel()

	for _, scenario := range []string{
		"colliding repositories", "wrong origin", "wrong commit", "missing ref",
		"unversioned wrong commit", "full commit wrong commit",
		"valid offline cache", "unversioned valid offline cache", "full commit valid offline cache",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()

			hooks := func(value string) map[string][]string {
				if runtime.GOOS == "windows" {
					return map[string][]string{"environment.bat": {"@echo off", "set CACHED_PLUGIN=" + value}}
				}
				return map[string][]string{"environment": {"#!/usr/bin/env bash", "export CACHED_PLUGIN=" + value}}
			}
			requested := createTestPlugin(t, hooks("requested"))
			t.Cleanup(requested.Close)
			goodCommit := strings.TrimSpace(requested.versionTag)
			if _, err := requested.Execute("tag", "v1"); err != nil {
				t.Fatal(err)
			}
			modifyTestPlugin(t, hooks("wrong"), requested)
			wrongCommit, err := requested.RevParse("HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if err := requested.ExecuteAll([][]string{{"tag", "v2"}, {"reset", "--hard", goodCommit}}); err != nil {
				t.Fatal(err)
			}
			requested.versionTag = "v1"
			if strings.HasPrefix(scenario, "unversioned ") {
				requested.versionTag = ""
			} else if strings.HasPrefix(scenario, "full commit ") {
				requested.versionTag = goodCommit
			}

			other := createTestPlugin(t, hooks("wrong"))
			t.Cleanup(other.Close)
			if _, err := other.Execute("tag", "v1"); err != nil {
				t.Fatal(err)
			}
			other.versionTag = "v1"

			// These names collide under the old punctuation-to-hyphens identifier.
			parent := t.TempDir()
			for i, p := range []*testPlugin{requested, other} {
				path := filepath.Join(parent, []string{"foo.bar.git", "foo-bar.git"}[i])
				if err := os.Rename(p.Path, path); err != nil {
					t.Fatal(err)
				}
				p.Path = path
			}

			pluginsDir := t.TempDir()
			run := func(p *testPlugin, want string) {
				t.Helper()
				tester, err := NewExecutorTester(mainCtx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(tester.Close)
				tester.Env = replacePluginPathInEnv(tester.Env, pluginsDir)
				pluginJSON, err := p.ToJSON()
				if err != nil {
					t.Fatal(err)
				}
				tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
					if err := bintest.ExpectEnv(t, c.Env, "CACHED_PLUGIN="+want); err != nil {
						_, _ = fmt.Fprintln(c.Stderr, err)
						c.Exit(1)
						return
					}
					c.Exit(0)
				})
				tester.RunAndCheck(t, "BUILDKITE_PLUGINS="+pluginJSON)
			}

			if scenario == "colliding repositories" {
				run(other, "wrong")
			} else {
				run(requested, "requested")
				pluginJSON, err := requested.ToJSON()
				if err != nil {
					t.Fatal(err)
				}
				plugins, err := plugin.CreateFromJSON(pluginJSON)
				if err != nil {
					t.Fatal(err)
				}
				id, err := plugins[0].Identifier()
				if err != nil {
					t.Fatal(err)
				}
				cached := &gitRepository{Path: filepath.Join(pluginsDir, "test-agent", id)}
				switch scenario {
				case "wrong origin":
					if err := os.RemoveAll(cached.Path); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.Command("git", "clone", "--branch", "v1", other.Path, cached.Path).CombinedOutput(); err != nil {
						t.Fatalf("cloning other plugin: %v\n%s", err, out)
					}
				case "wrong commit", "unversioned wrong commit", "full commit wrong commit", "missing ref":
					if _, err := cached.Execute("checkout", "--detach", strings.TrimSpace(wrongCommit)); err != nil {
						t.Fatal(err)
					}
					if scenario == "missing ref" {
						if _, err := cached.Execute("tag", "-d", "v1"); err != nil {
							t.Fatal(err)
						}
					}
				case "valid offline cache", "unversioned valid offline cache", "full commit valid offline cache":
					if err := os.RemoveAll(requested.Path); err != nil {
						t.Fatal(err)
					}
				}
			}
			run(requested, "requested")
		})
	}
}

type testPlugin struct {
	*gitRepository

	// What version of this mock plugin do we want?  Defaults to `git rev-parse HEAD`
	versionTag string
}

func createTestPlugin(t *testing.T, hooks map[string][]string) *testPlugin {
	t.Helper()

	repo, err := newGitRepository()
	if err != nil {
		t.Fatalf("newGitRepository() error = %v", err)
	}

	if err := os.MkdirAll(filepath.Join(repo.Path, "hooks"), 0o700); err != nil {
		t.Fatalf("os.MkdirAll(hooks, 0o700) = %v", err)
	}

	for hook, lines := range hooks {
		data := []byte(strings.Join(lines, "\n"))
		if err := os.WriteFile(filepath.Join(repo.Path, "hooks", hook), data, 0o600); err != nil {
			t.Fatalf("os.WriteFile(hooks/%s, data, 0o600) = %v", hook, err)
		}
	}

	if err := repo.Add("."); err != nil {
		t.Fatalf("repo.Add(.) = %v", err)
	}

	if err := repo.Commit("Initial commit of plugin hooks"); err != nil {
		t.Fatalf(`repo.Commit("Initial commit of plugin hooks") = %v`, err)
	}

	commitHash, err := repo.RevParse("HEAD")
	if err != nil {
		t.Fatalf(`repo.RevParse("HEAD") error = %v`, err)
	}
	return &testPlugin{repo, commitHash}
}

// modifyTestPlugin applies a change to a plugin's contents and makes a commit.  This is useful for
// testing BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH behaviour.
func modifyTestPlugin(t *testing.T, hooks map[string][]string, testPlugin *testPlugin) {
	t.Helper()

	repo := testPlugin.gitRepository

	for hook, lines := range hooks {
		data := []byte(strings.Join(lines, "\n"))
		if err := os.WriteFile(filepath.Join(repo.Path, "hooks", hook), data, 0o600); err != nil {
			t.Fatalf("os.WriteFile(hooks/%s, data, 0o600) = %v", hook, err)
		}
	}

	if err := repo.Add("."); err != nil {
		t.Fatalf("repo.Add(.) = %v", err)
	}

	if err := repo.Commit("Updating content of plugin"); err != nil {
		t.Fatalf(`repo.Commit("Updating content of plugin") = %v`, err)
	}
}

// ToJSON turns a single testPlugin into a single-item JSON
// array suitable for BUILDKITE_PLUGINS
func (tp *testPlugin) ToJSON() (string, error) {
	data, err := json.Marshal([]*testPlugin{tp})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// MarshalJSON turns a single testPlugin into a JSON object.
// BUILDKITE_PLUGINS expects an array of these, so it would
// generally be used on a []testPlugin slice.
func (tp *testPlugin) MarshalJSON() ([]byte, error) {
	normalizedPath := strings.TrimPrefix(strings.ReplaceAll(tp.Path, "\\", "/"), "/")

	p := map[string]any{
		fmt.Sprintf("file:///%s#%s", normalizedPath, strings.TrimSpace(tp.versionTag)): map[string]string{
			"settings": "blah",
		},
	}
	b, err := json.Marshal(&p)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// replacePluginPathInEnv is useful for modifying the Env blob of a tester created with
// NewExecutorTester().  We need to do that because the tester relies on BUILDKITE_PLUGINS_PATH,
// not on the .PluginsDir field as one might expect.
func replacePluginPathInEnv(originalEnv []string, pluginsDir string) (newEnv []string) {
	newEnv = make([]string, 0, len(originalEnv))
	for _, e := range originalEnv {
		if strings.HasPrefix(e, "BUILDKITE_PLUGINS_PATH=") {
			newEnv = append(newEnv, "BUILDKITE_PLUGINS_PATH="+pluginsDir)
		} else {
			newEnv = append(newEnv, e)
		}
	}
	return newEnv
}

func TestZipPluginFromLocalFile(t *testing.T) {
	t.Parallel()

	// Enable zip plugins experiment
	ctx, _ := experiments.Enable(mainCtx, experiments.ZipPlugins)

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	hooks := map[string][]string{
		"environment": {
			"#!/usr/bin/env bash",
			"export ZIP_PLUGIN_LOADED=yes",
		},
	}
	if runtime.GOOS == "windows" {
		hooks = map[string][]string{
			"environment.bat": {
				"@echo off",
				"set ZIP_PLUGIN_LOADED=yes",
			},
		}
	}

	// Create a zip plugin
	zipPath := createTestZipPlugin(t, hooks)
	defer func() { _ = os.Remove(zipPath) }()

	// Create plugin JSON with zip+file:// URL
	pluginJSON := fmt.Sprintf(`[{"zip+file:///%s": {"config": "value"}}]`,
		filepath.ToSlash(zipPath))

	env := []string{
		"BUILDKITE_PLUGINS=" + pluginJSON,
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "ZIP_PLUGIN_LOADED=yes"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, env...)
}

func TestZipPluginMissingHooksDirectory(t *testing.T) {
	t.Parallel()

	// Enable zip plugins experiment
	ctx, _ := experiments.Enable(mainCtx, experiments.ZipPlugins)

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Create a zip file without hooks directory
	zipPath := createInvalidZipPlugin(t)
	defer func() { _ = os.Remove(zipPath) }()

	// Create plugin JSON with zip+file:// URL
	pluginJSON := fmt.Sprintf(`[{"zip+file:///%s": {}}]`,
		filepath.ToSlash(zipPath))

	env := []string{
		"BUILDKITE_PLUGINS=" + pluginJSON,
	}

	// This should fail because the zip doesn't have a hooks directory
	err = tester.Run(t, env...)
	if err == nil {
		t.Fatalf("tester.Run() should have failed for zip without hooks directory")
	}

	// The job should fail (we got an error), which is what we expect
	// The actual error message will be in the shell output
}

// createTestZipPlugin creates a zip file containing a plugin with the given hooks
func createTestZipPlugin(t *testing.T, hooks map[string][]string) string {
	t.Helper()

	// Create temp directory for plugin content
	tempDir := t.TempDir()
	hooksDir := filepath.Join(tempDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatalf("os.MkdirAll(%q, 0o700) = %v", hooksDir, err)
	}

	// Write hook files
	for hook, lines := range hooks {
		data := []byte(strings.Join(lines, "\n"))
		hookPath := filepath.Join(hooksDir, hook)
		if err := os.WriteFile(hookPath, data, 0o700); err != nil {
			t.Fatalf("os.WriteFile(%q, data, 0o700) = %v", hookPath, err)
		}
	}

	// Create zip file
	zipFile, err := os.CreateTemp("", "test-plugin-*.zip")
	if err != nil {
		t.Fatalf("os.CreateTemp() error = %v", err)
	}
	zipPath := zipFile.Name()

	if err := createZipArchive(tempDir, zipPath); err != nil {
		t.Fatalf("createZipArchive() error = %v", err)
	}

	return zipPath
}

// createInvalidZipPlugin creates a zip file without a hooks directory
func createInvalidZipPlugin(t *testing.T) string {
	t.Helper()

	// Create temp directory without hooks
	tempDir := t.TempDir()

	// Write a dummy file
	dummyPath := filepath.Join(tempDir, "README.md")
	if err := os.WriteFile(dummyPath, []byte("Test plugin"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) = %v", dummyPath, err)
	}

	// Create zip file
	zipFile, err := os.CreateTemp("", "invalid-plugin-*.zip")
	if err != nil {
		t.Fatalf("os.CreateTemp() error = %v", err)
	}
	zipPath := zipFile.Name()

	if err := createZipArchive(tempDir, zipPath); err != nil {
		t.Fatalf("createZipArchive() error = %v", err)
	}

	return zipPath
}

// createZipArchive creates a zip archive from a source directory
func createZipArchive(sourceDir, zipPath string) error {
	// Create zip file
	zipFile, err := os.Create(zipPath)
	if err != nil {
		return err
	}

	// Create zip writer
	zipWriter := zip.NewWriter(zipFile)

	// Walk through source directory and add files to zip
	if err := filepath.Walk(sourceDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Get relative path
		relPath, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}

		// Skip root directory
		if relPath == "." {
			return nil
		}

		// Create header
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}

		// Use forward slashes in zip file
		header.Name = filepath.ToSlash(relPath)

		// Set method to Deflate for better compression
		if !info.IsDir() {
			header.Method = zip.Deflate
		}

		// Create writer for file
		writer, err := zipWriter.CreateHeader(header)
		if err != nil {
			return err
		}

		// If it's a directory, we're done
		if info.IsDir() {
			return nil
		}

		// Copy file content
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()

		_, err = io.Copy(writer, file)
		return err
	}); err != nil {
		_ = zipWriter.Close()
		_ = zipFile.Close()
		return err
	}
	if err := zipWriter.Close(); err != nil {
		_ = zipFile.Close()
		return err
	}
	return zipFile.Close()
}

func TestPluginFailuresAreCaptured(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("plugin fixtures use POSIX shell hooks")
	}

	failingHook := map[string][]string{"environment": {"#!/usr/bin/env bash", "echo 'registry login failed'", "exit 5"}}
	// Parse errors can quote credentials that masking cannot find, so they are
	// left out.
	const invalidPlugins = "The step's plugins could not be parsed. Fix the plugins in the step; the job log has the parse error."

	for _, test := range []struct {
		name     string
		env      func(t *testing.T) []string
		code     string
		message  string
		contains string
		excludes string
	}{
		{
			name: "plugins disabled",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"docker#v5.0.0":{}}]`, "BUILDKITE_PLUGINS_ENABLED=false"}
			},
			code:    "buildkite.plugins_rejected",
			message: "The step uses plugins, but this agent was started with `--no-plugins`, which disables them. Remove the plugins from the step, or run it on agents that allow plugins, such as another queue.",
		},
		{
			name:    "invalid definition",
			env:     func(t *testing.T) []string { return []string{`BUILDKITE_PLUGINS={"not":"a list"}`} },
			code:    "buildkite.plugin_definition_invalid",
			message: invalidPlugins,
		},
		{
			name: "invalid plugin URL",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"https://user:my password@example.com/org/plugin.git#v1":{}}]`}
			},
			code:     "buildkite.plugin_definition_invalid",
			message:  invalidPlugins,
			excludes: "my password",
		},
		{
			name: "configuration that is not a hash",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"https://user:my password@example.com/org/plugin.git#v1":"oops"}]`}
			},
			code:     "buildkite.plugin_definition_invalid",
			message:  invalidPlugins,
			excludes: "my password",
		},
		{
			name: "unknown plugin definition type",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[["https://user:my password@example.com/org/plugin.git#v1"]]`}
			},
			code:     "buildkite.plugin_definition_invalid",
			message:  invalidPlugins,
			excludes: "my password",
		},
		{
			// A password containing "/" is quoted without its URL, so masking cannot find it.
			name: "password containing a slash",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"https://x-access-token:ab12XYsecret/cd34@github.com/org/plugin.git#v1":{}}]`}
			},
			code:     "buildkite.plugin_definition_invalid",
			message:  invalidPlugins,
			excludes: "ab12XYsecret",
		},
		{
			name: "checkout failure",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"file:///does-not-exist/missing-plugin#v1.2.3":{}}]`}
			},
			code:     "buildkite.plugin_checkout_failed",
			message:  "Git could not check out plugin missing-plugin from /does-not-exist/missing-plugin at version \"v1.2.3\". Check that the repository exists, this agent can access it, and the version is a tag, branch, or commit in it.\n\nLast lines of output:\n",
			contains: "fatal: repository '/does-not-exist/missing-plugin' does not exist",
		},
		{
			name: "invalid configuration",
			env: func(t *testing.T) []string {
				return pluginWithDefinition(t, "name: test\nconfiguration:\n  properties:\n    settings:\n      type: integer\n")
			},
			code:     "buildkite.plugin_configuration_invalid",
			contains: `does not match the plugin's schema: /settings: type should be integer, got string. Fix the configuration in the step.`,
			// The schema library cuts values short, so a secret could escape
			// redaction.
			excludes: "blah",
		},
		{
			// maxLength messages include the value, which must be left out.
			name: "invalid configuration with a value-bearing rule",
			env: func(t *testing.T) []string {
				return pluginWithDefinition(t, "name: test\nconfiguration:\n  properties:\n    settings:\n      type: string\n      maxLength: 2\n")
			},
			code:     "buildkite.plugin_configuration_invalid",
			contains: `does not match the plugin's schema: /settings: max length of 2 characters exceeded. Fix the configuration in the step.`,
			excludes: "blah",
		},
		{
			name: "missing requirement",
			env: func(t *testing.T) []string {
				return pluginWithDefinition(t, "name: test\nrequirements:\n  - definitely-not-a-command\n")
			},
			code:     "buildkite.plugin_requirement_not_found",
			contains: `needs commands that are not in this agent's PATH: "definitely-not-a-command". Install them on the agent`,
		},
		{
			name: "vendored plugin missing",
			env: func(t *testing.T) []string {
				return []string{`BUILDKITE_PLUGINS=[{"./.buildkite/plugins/missing":{}}]`}
			},
			code:    "buildkite.vendored_plugin_invalid",
			message: "The step uses vendored plugin missing, but ./.buildkite/plugins/missing is not a directory in the checked-out repository. Commit the plugin at that path, or fix the path in the step.",
		},
		{
			name: "hook failure",
			env: func(t *testing.T) []string {
				json, err := createTestPlugin(t, failingHook).ToJSON()
				if err != nil {
					t.Fatal(err)
				}
				return []string{"BUILDKITE_PLUGINS=" + json}
			},
			code:     "buildkite.hook_failed",
			contains: "/hooks/environment exited with status 5. It is part of the plugin, not the repository.\n\nLast lines of output:\nregistry login failed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()
			agentAPI := newJobErrorsAPI(t, nil)

			if err := tester.Run(t, append(agentAPI.env(), test.env(t)...)...); err == nil {
				t.Fatalf("tester.Run() = nil, want plugin failure")
			}

			report := agentAPI.report(t, test.code)
			if test.message != "" && !strings.HasPrefix(report.Message, test.message) {
				t.Errorf("message = %q, want %q", report.Message, test.message)
			}
			if !strings.Contains(report.Message, test.contains) {
				t.Errorf("message = %q, want it to contain %q", report.Message, test.contains)
			}
			if test.excludes != "" && strings.Contains(report.Message, test.excludes) {
				t.Errorf("message = %q, want it not to contain %q", report.Message, test.excludes)
			}
		})
	}
}

func TestFailingPluginCommandHookIsNamed(t *testing.T) {
	t.Parallel()
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()
	agentAPI := newJobErrorsAPI(t, nil)

	// Without --strict-single-hooks the agent runs every plugin's command
	// hook, so the report must name the one that failed, not the first.
	passing := createTestPlugin(t, map[string][]string{"command": {"#!/usr/bin/env bash", "echo first plugin ran"}})
	failing := createTestPlugin(t, map[string][]string{"command": {"#!/usr/bin/env bash", "echo second plugin failed", "exit 4"}})
	plugins, err := json.Marshal([]*testPlugin{passing, failing})
	if err != nil {
		t.Fatal(err)
	}
	if err := tester.Run(t, append(agentAPI.env(), "BUILDKITE_PLUGINS="+string(plugins))...); err == nil {
		t.Fatalf("tester.Run() = nil, want command hook failure")
	}
	report := agentAPI.report(t, "buildkite.command_hook_failed")
	name := filepath.Base(failing.Path)
	if !strings.Contains(report.Message, name+" plugin's command hook") || strings.Contains(report.Message, filepath.Base(passing.Path)) || !strings.HasSuffix(report.Message, "second plugin failed") {
		t.Errorf("message = %q, want it to name plugin %s and show its output", report.Message, name)
	}
}

// pluginWithDefinition returns the environment for a step using a test plugin
// with the given plugin.yml, validated against the step's configuration.
func pluginWithDefinition(t *testing.T, definition string) []string {
	t.Helper()
	p := createTestPlugin(t, map[string][]string{"environment": {"#!/usr/bin/env bash", "true"}})
	if err := os.WriteFile(filepath.Join(p.Path, "plugin.yml"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Add("."); err != nil {
		t.Fatal(err)
	}
	if err := p.Commit("Add plugin definition"); err != nil {
		t.Fatal(err)
	}
	var err error
	if p.versionTag, err = p.RevParse("HEAD"); err != nil {
		t.Fatal(err)
	}
	json, err := p.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	return []string{"BUILDKITE_PLUGINS=" + json, "BUILDKITE_PLUGIN_VALIDATION=true"}
}
