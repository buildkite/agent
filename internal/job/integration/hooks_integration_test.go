package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buildkite/agent/v4/internal/job"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/bintest/v3"
)

func TestEnvironmentVariablesPassBetweenHooks(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "environment"
	script := []string{
		"#!/usr/bin/env bash",
		"export LLAMAS_ROCK=absolutely",
	}
	if runtime.GOOS == "windows" {
		filename = "environment.bat"
		script = []string{
			"@echo off",
			"set LLAMAS_ROCK=absolutely",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
	}

	git := tester.MustMock(t, "git").PassthroughToLocalCommand().Before(func(i bintest.Invocation) error {
		return bintest.ExpectEnv(t, i.Env, "MY_CUSTOM_ENV=1", "LLAMAS_ROCK=absolutely")
	})

	git.Expect().AtLeastOnce().WithAnyArguments()

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if err := bintest.ExpectEnv(t, c.Env, "MY_CUSTOM_ENV=1", "LLAMAS_ROCK=absolutely"); err != nil {
			_, _ = fmt.Fprintf(c.Stderr, "%v\n", err)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, "MY_CUSTOM_ENV=1")
}

func TestPowershellHookWithSpecialCharactersInTempDir(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell test")
	}

	for _, tc := range []struct {
		name, shell, tempPath string
	}{
		{name: "Windows_PowerShell", tempPath: `$(Set-Content unexpected-command yes)'s [temp] $data`},
		// U+2011's UTF-8 bytes end in a PowerShell quote under Windows code page 1252.
		{name: "Windows_PowerShell_UTF8_path", tempPath: `‑$(Set-Content unexpected-command yes) [temp] $data`},
		{name: "PowerShell_7_left_quote", shell: "pwsh.exe", tempPath: `‘$(Set-Content unexpected-command yes) [temp] $data`},
		{name: "PowerShell_7_right_quote", shell: "pwsh.exe", tempPath: `’$(Set-Content unexpected-command yes) [temp] $data`},
		{name: "PowerShell_7_low_quote", shell: "pwsh.exe", tempPath: `‚$(Set-Content unexpected-command yes) [temp] $data`},
		{name: "PowerShell_7_reversed_quote", shell: "pwsh.exe", tempPath: `‛$(Set-Content unexpected-command yes) [temp] $data`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.shell != "" {
				if _, err := exec.LookPath(tc.shell); err != nil {
					t.Fatalf("PowerShell 7 required for quote regression: %v", err)
				}
			}

			root := t.TempDir()
			marker := filepath.Join(root, "unexpected-command")
			tempDir := filepath.Join(root, tc.tempPath)
			if err := os.MkdirAll(tempDir, 0o700); err != nil {
				t.Fatal(err)
			}

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()

			hookPath := filepath.Join(tester.HooksDir, "environment.ps1")
			if err := os.WriteFile(hookPath, []byte("$env:WRAPPED_HOOK_RAN = 'yes'\n"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(tester.HooksDir, "command.ps1"), []byte("if ($env:WRAPPED_HOOK_RAN -ne 'yes') { throw 'environment hook did not run' }\n"), 0o700); err != nil {
				t.Fatal(err)
			}

			t.Chdir(root)
			env := []string{"BUILDKITE_COMMAND_EVAL=false", "TMP=" + tempDir, "TEMP=" + tempDir}
			if tc.shell != "" {
				env = append(env, "BUILDKITE_HOOKS_SHELL="+tc.shell)
			}
			runErr := tester.Run(t, env...)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("wrapper evaluated a command in TMP: marker stat error = %v", err)
			}
			if runErr != nil {
				t.Fatalf("bootstrap output:\n%s", tester.Output)
			}
			tester.CheckMocks(t)
		})
	}
}

func TestBootstrapIgnoresJobEnvironmentSelfOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tester.Close()

	marker := filepath.Join(t.TempDir(), "unexpected-agent-binary")
	fakeAgent := filepath.Join(t.TempDir(), "fake-agent")
	if err := os.WriteFile(fakeAgent, []byte(fmt.Sprintf("#!/bin/sh\n: > %q\nexit 1\n", marker)), 0o700); err != nil {
		t.Fatal(err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0)
	tester.RunAndCheck(t, "BUILDKITE_OVERRIDE_SELF="+fakeAgent)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("bootstrap executed an environment-selected binary: marker stat error = %v", err)
	}
}

func TestHooksCanUnsetEnvironmentVariables(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	preCmdFile, postCmdFile := "pre-command", "post-command"
	preCommand := []string{
		"#!/usr/bin/env bash",
		"export LLAMAS_ROCK=absolutely",
	}
	postCommand := []string{
		"#!/usr/bin/env bash",
		"unset LLAMAS_ROCK",
	}

	if runtime.GOOS == "windows" {
		preCmdFile, postCmdFile = "pre-command.bat", "post-command.bat"
		preCommand = []string{
			"@echo off",
			"set LLAMAS_ROCK=absolutely",
		}
		postCommand = []string{
			"@echo off",
			"set LLAMAS_ROCK=",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, preCmdFile), []byte(strings.Join(preCommand, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, preCommand, 0o700) = %v", preCmdFile, err)
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, postCmdFile), []byte(strings.Join(postCommand, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, postCommand, 0o700) = %v", postCmdFile, err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if c.GetEnv("LLAMAS_ROCK") != "absolutely" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected command hook to have environment variable LLAMAS_ROCK be %q, got %q\n", "absolutely", c.GetEnv("LLAMAS_ROCK"))
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.ExpectGlobalHook("pre-exit").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if c.GetEnv("LLAMAS_ROCK") != "" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected pre-exit hook to have environment variable LLAMAS_ROCK be empty, got %q\n", c.GetEnv("LLAMAS_ROCK"))
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, "MY_CUSTOM_ENV=1")
}

func TestHooksCanUnsetJobEnvironmentVariables(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "pre-command"
	script := []string{
		"#!/usr/bin/env bash",
		"unset LLAMAS_ROCK",
	}
	if runtime.GOOS == "windows" {
		filename = "pre-command.bat"
		script = []string{
			"@echo off",
			"set LLAMAS_ROCK=",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
	}

	tester.ExpectGlobalHook("command").Once().AndCallFunc(func(c *bintest.Call) {
		if got := c.GetEnv("LLAMAS_ROCK"); got != "" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected command hook to have environment variable LLAMAS_ROCK be empty, got %q\n", got)
			c.Exit(1)
			return
		}
		c.Exit(0)
	})

	tester.RunAndCheck(t, "LLAMAS_ROCK=absolutely")
}

func TestEnvironmentHookCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// An environment hook is a within-job source: the default lets it
	// set checkout vars; only strict blocks it.
	tests := []struct {
		name               string
		envVar             string
		envValue           string
		mode               string // BUILDKITE_CHECKOUT_OVERRIDE_MODE; "" exercises the default
		wantEnv            string
		wantBlockedWarning bool
	}{
		{
			name:     "default_allows_skip_checkout",
			envVar:   "BUILDKITE_SKIP_CHECKOUT",
			envValue: "true",
			wantEnv:  "true",
		},
		{
			name:               "strict_blocks_skip_checkout",
			envVar:             "BUILDKITE_SKIP_CHECKOUT",
			envValue:           "true",
			mode:               "strict",
			wantBlockedWarning: true,
		},
		{
			// Sparse paths is only exercised in the blocked direction: the lock
			// strips it before checkout, so the real checkout is unaffected.
			name:               "strict_blocks_sparse_checkout_paths",
			envVar:             "BUILDKITE_GIT_SPARSE_CHECKOUT_PATHS",
			envValue:           "a/b",
			mode:               "strict",
			wantBlockedWarning: true,
		},
		{
			name:               "strict_blocks_sparse_checkout_mode",
			envVar:             "BUILDKITE_GIT_SPARSE_CHECKOUT_MODE",
			envValue:           "no-cone",
			mode:               "strict",
			wantBlockedWarning: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			filename := "environment"
			script := []string{
				"#!/usr/bin/env bash",
				fmt.Sprintf("export %s=%s", tc.envVar, tc.envValue),
			}
			if runtime.GOOS == "windows" {
				filename = "environment.bat"
				script = []string{
					"@echo off",
					fmt.Sprintf("set %s=%s", tc.envVar, tc.envValue),
				}
			}

			if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
				t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
			}

			tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
				if got, want := c.GetEnv(tc.envVar), tc.wantEnv; got != want {
					_, _ = fmt.Fprintf(c.Stderr, "Expected %s=%q, got %q\n", tc.envVar, want, got)
					c.Exit(1)
					return
				}
				c.Exit(0)
			})

			env := []string{}
			if tc.mode != "" {
				env = append(env, "BUILDKITE_CHECKOUT_OVERRIDE_MODE="+tc.mode)
			}

			tester.RunAndCheck(t, env...)

			containsWarning := strings.Contains(tester.Output, "env vars were blocked") &&
				strings.Contains(tester.Output, tc.envVar)
			if containsWarning != tc.wantBlockedWarning {
				t.Fatalf("blocked warning presence = %t, want %t\noutput: %s", containsWarning, tc.wantBlockedWarning, tester.Output)
			}
		})
	}
}

func TestEnvironmentHookCannotSetCheckoutInfraVars(t *testing.T) {
	t.Parallel()

	// SUBMODULE_CLONE_CONFIG and MIRROR_CHECKOUT_MODE are always agent-
	// authoritative. Unlike the checkout-override-scoped vars, they're blocked
	// from within-job sources regardless of the mode, so run under none (the most
	// permissive mode) to prove the mode can't relax them.
	infraVars := []struct {
		envVar   string
		envValue string
	}{
		{"BUILDKITE_GIT_SUBMODULE_CLONE_CONFIG", "protocol.file.allow=always"},
		{"BUILDKITE_GIT_MIRROR_CHECKOUT_MODE", "dissociate"},
	}

	for _, tc := range infraVars {
		t.Run(tc.envVar, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			filename := "environment"
			script := []string{
				"#!/usr/bin/env bash",
				fmt.Sprintf("export %s=%s", tc.envVar, tc.envValue),
			}
			if runtime.GOOS == "windows" {
				filename = "environment.bat"
				script = []string{
					"@echo off",
					fmt.Sprintf("set %s=%s", tc.envVar, tc.envValue),
				}
			}

			if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
				t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
			}

			tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
				if got := c.GetEnv(tc.envVar); got == tc.envValue {
					_, _ = fmt.Fprintf(c.Stderr, "%s=%q, want the within-job block to strip the hook's value\n", tc.envVar, got)
					c.Exit(1)
					return
				}
				c.Exit(0)
			})

			tester.RunAndCheck(t, "BUILDKITE_CHECKOUT_OVERRIDE_MODE=none")

			if !strings.Contains(tester.Output, "env vars were blocked") || !strings.Contains(tester.Output, tc.envVar) {
				t.Fatalf("output did not report %q as blocked\noutput: %s", tc.envVar, tester.Output)
			}
		})
	}
}

func TestEnvironmentHookCannotRelaxCheckoutOverrideMode(t *testing.T) {
	t.Parallel()

	// A hook must not be able to relax the mode mid-job: exporting
	// BUILDKITE_CHECKOUT_OVERRIDE_MODE=none should be ignored while the agent
	// runs with strict, so a checkout-scoped var the same hook tries to set
	// stays blocked.
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "environment"
	script := []string{
		"#!/usr/bin/env bash",
		"export BUILDKITE_CHECKOUT_OVERRIDE_MODE=none",
		"export BUILDKITE_SKIP_CHECKOUT=true",
	}
	if runtime.GOOS == "windows" {
		filename = "environment.bat"
		script = []string{
			"@echo off",
			"set BUILDKITE_CHECKOUT_OVERRIDE_MODE=none",
			"set BUILDKITE_SKIP_CHECKOUT=true",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got := c.GetEnv("BUILDKITE_SKIP_CHECKOUT"); got == "true" {
			_, _ = fmt.Fprintf(c.Stderr, "BUILDKITE_SKIP_CHECKOUT=%q, want strict to stay on and block it\n", got)
			c.Exit(1)
			return
		}
		c.Exit(0)
	})

	tester.RunAndCheck(t, "BUILDKITE_CHECKOUT_OVERRIDE_MODE=strict")

	// Both the mode var itself and the scoped var should be reported as blocked.
	for _, want := range []string{"BUILDKITE_CHECKOUT_OVERRIDE_MODE", "BUILDKITE_SKIP_CHECKOUT"} {
		if !strings.Contains(tester.Output, "env vars were blocked") || !strings.Contains(tester.Output, want) {
			t.Fatalf("output did not report %q as blocked\noutput: %s", want, tester.Output)
		}
	}
}

func TestEnvironmentHookEnablingLFSSetsSkipSmudge(t *testing.T) {
	t.Parallel()

	// A hook that enables LFS after setUp's skip-smudge decision must still get
	// GIT_LFS_SKIP_SMUDGE set before checkout, so LFS objects go through the
	// controlled fetch/checkout path rather than the automatic smudge filter. The
	// hook also skips checkout so the command hook can assert without git-lfs
	// installed (from-job lets a hook set both vars).
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "environment"
	script := []string{
		"#!/usr/bin/env bash",
		"export BUILDKITE_GIT_LFS_ENABLED=true",
		"export BUILDKITE_SKIP_CHECKOUT=true",
	}
	if runtime.GOOS == "windows" {
		filename = "environment.bat"
		script = []string{
			"@echo off",
			"set BUILDKITE_GIT_LFS_ENABLED=true",
			"set BUILDKITE_SKIP_CHECKOUT=true",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got := c.GetEnv("GIT_LFS_SKIP_SMUDGE"); got != "1" {
			_, _ = fmt.Fprintf(c.Stderr, "GIT_LFS_SKIP_SMUDGE=%q, want \"1\" after a hook enabled LFS\n", got)
			c.Exit(1)
			return
		}
		c.Exit(0)
	})

	// Agent LFS defaults off; the hook is the only thing enabling it.
	tester.RunAndCheck(t)
}

func TestNoCommandEvalFloorsCheckoutOverrideModeToStrict(t *testing.T) {
	t.Parallel()

	// Disabling command-eval floors the mode to strict regardless of the
	// configured mode, so no source can inject git flags to bypass
	// no-command-eval. Even a within-job hook (which from-job would allow) is
	// blocked from setting checkout vars once command-eval is off.
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "environment"
	script := []string{
		"#!/usr/bin/env bash",
		"export BUILDKITE_SKIP_CHECKOUT=true",
	}
	if runtime.GOOS == "windows" {
		filename = "environment.bat"
		script = []string{
			"@echo off",
			"set BUILDKITE_SKIP_CHECKOUT=true",
		}
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o700) = %v", filename, err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if got := c.GetEnv("BUILDKITE_SKIP_CHECKOUT"); got == "true" {
			_, _ = fmt.Fprintf(c.Stderr, "BUILDKITE_SKIP_CHECKOUT=%q, want the command-eval floor to strict to block it\n", got)
			c.Exit(1)
			return
		}
		c.Exit(0)
	})

	tester.RunAndCheck(t, "BUILDKITE_COMMAND_EVAL=false", "BUILDKITE_CHECKOUT_OVERRIDE_MODE=none")

	if !strings.Contains(tester.Output, "env vars were blocked") || !strings.Contains(tester.Output, "BUILDKITE_SKIP_CHECKOUT") {
		t.Fatalf("BUILDKITE_SKIP_CHECKOUT should be blocked once command-eval floors the mode to strict\noutput: %s", tester.Output)
	}
}

func TestDirectoryPassesBetweenHooks(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	if runtime.GOOS == "windows" {
		t.Skip("Not implemented for windows yet")
	}

	script := []string{
		"#!/usr/bin/env bash",
		"mkdir -p ./mysubdir",
		"export MY_CUSTOM_SUBDIR=$(cd mysubdir; pwd)",
		"cd ./mysubdir",
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, "pre-command"), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(pre-command, script, 0o700) = %v", err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if c.GetEnv("MY_CUSTOM_SUBDIR") != c.Dir {
			_, _ = fmt.Fprintf(c.Stderr, "Expected current dir to be %q, got %q\n", c.GetEnv("MY_CUSTOM_SUBDIR"), c.Dir)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, "MY_CUSTOM_ENV=1")
}

func TestDirectoryPassesBetweenHooksIgnoredUnderExit(t *testing.T) {
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	if runtime.GOOS == "windows" {
		t.Skip("Not implemented for windows yet")
	}

	script := []string{
		"#!/usr/bin/env bash",
		"mkdir -p ./mysubdir",
		"export MY_CUSTOM_SUBDIR=$(cd mysubdir; pwd)",
		"cd ./mysubdir",
		"exit 0",
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, "pre-command"), []byte(strings.Join(script, "\n")), 0o700); err != nil {
		t.Fatalf("os.WriteFile(pre-command, script, 0o700) = %v", err)
	}

	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if c.GetEnv("BUILDKITE_BUILD_CHECKOUT_PATH") != c.Dir {
			_, _ = fmt.Fprintf(c.Stderr, "Expected current dir to be %q, got %q\n", c.GetEnv("BUILDKITE_BUILD_CHECKOUT_PATH"), c.Dir)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t, "MY_CUSTOM_ENV=1")
}

func TestBinaryHookCanSetWorkdir(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("Binary hooks set the workdir via the Job API, which behaves the same on all platforms, but this test relies on POSIX-y path handling")
	}

	ctx := mainCtx

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// Build a binary pre-command hook that calls the Job API to set the working
	// directory for subsequent phases. The source is in
	// ./test-binary-hook-workdir/main.go.
	t.Logf("Building test-binary-hook-workdir")
	hookPath := filepath.Join(tester.HooksDir, "pre-command")
	output, err := exec.Command("go", "build", "-o", hookPath, "./test-binary-hook-workdir").CombinedOutput()
	if err != nil {
		t.Fatalf("Failed to build test-binary-hook-workdir: %v, output: %s", err, string(output))
	}

	// The command hook should run in the directory the binary hook requested.
	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if want := c.GetEnv("EXPECTED_WORKDIR"); want != c.Dir {
			_, _ = fmt.Fprintf(c.Stderr, "Expected command hook dir to be %q, got %q\n", want, c.Dir)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	// A subsequent hook should also run in the requested directory, proving the
	// change persists across hooks.
	tester.ExpectGlobalHook("post-command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		if want := c.GetEnv("EXPECTED_WORKDIR"); want != c.Dir {
			_, _ = fmt.Fprintf(c.Stderr, "Expected post-command hook dir to be %q, got %q\n", want, c.Dir)
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t)

	if !strings.Contains(tester.Output, "hi there from the workdir-setting binary hook 📂") {
		t.Fatalf("tester.Output %q does not contain expected output: %q", tester.Output, "hi there from the workdir-setting binary hook 📂")
	}
}

func TestCheckingOutFiresCorrectHooks(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("environment").Once()
	tester.ExpectLocalHook("environment").NotCalled()
	tester.ExpectGlobalHook("pre-checkout").Once()
	tester.ExpectLocalHook("pre-checkout").NotCalled()
	tester.ExpectGlobalHook("post-checkout").Once()
	tester.ExpectLocalHook("post-checkout").Once()
	tester.ExpectGlobalHook("pre-command").Once()
	tester.ExpectLocalHook("pre-command").Once()
	tester.ExpectGlobalHook("command").Once().AndExitWith(0).AndWriteToStdout("Success!\n")
	tester.ExpectGlobalHook("post-command").Once()
	tester.ExpectLocalHook("post-command").Once()
	tester.ExpectGlobalHook("pre-artifact").NotCalled()
	tester.ExpectLocalHook("pre-artifact").NotCalled()
	tester.ExpectGlobalHook("post-artifact").NotCalled()
	tester.ExpectLocalHook("post-artifact").NotCalled()
	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	tester.RunAndCheck(t)
}

func TestRepositoryHooksFollowPostCheckoutWorkingDirectory(t *testing.T) {
	t.Parallel()

	phases := []string{"pre-command", "command", "post-command", "pre-exit"}
	for _, test := range []struct {
		name          string
		servicePhases []string
	}{
		{"service hooks override root", phases},
		{"missing service hooks use root", nil},
		{"each hook falls back independently", []string{"command"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()

			// Keep the service directory in the checkout even when it has no hooks.
			serviceDir := filepath.Join(tester.Repo.Path, "services", "api")
			if err := os.MkdirAll(serviceDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(serviceDir, "test.txt"), []byte("service\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			// A service hook overrides the corresponding root hook. Other hooks
			// continue to run from the root after post-checkout selects the service.
			for _, scope := range []struct{ name, dir string }{
				{"root", "."},
				{"service", "services/api"},
			} {
				for _, phase := range phases {
					serviceHasHook := slices.Contains(test.servicePhases, phase)
					if scope.name == "service" && !serviceHasHook {
						continue
					}
					hooksDir := filepath.Join(tester.Repo.Path, scope.dir, ".buildkite", "hooks")
					if _, err := tester.writeHookScript(tester.hookMock, phase, hooksDir, scope.name, phase); err != nil {
						t.Fatal(err)
					}
					expect := tester.hookMock.Expect(scope.name, phase)
					if scope.name == "root" && serviceHasHook {
						expect.NotCalled()
					} else {
						expect.Once().AndExitWith(0)
					}
				}
			}

			name := "post-checkout"
			script := "#!/bin/sh\nexport BUILDKITE_BUILD_CHECKOUT_PATH=\"$BUILDKITE_BUILD_CHECKOUT_PATH/services/api\"\n"
			if runtime.GOOS == "windows" {
				name += ".bat"
				script = "@echo off\r\nset \"BUILDKITE_BUILD_CHECKOUT_PATH=%BUILDKITE_BUILD_CHECKOUT_PATH%\\services\\api\"\r\n"
			}
			if err := os.WriteFile(filepath.Join(tester.Repo.Path, ".buildkite", "hooks", name), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tester.Repo.Add("."); err != nil {
				t.Fatal(err)
			}
			if err := tester.Repo.Commit("Add root and service hooks"); err != nil {
				t.Fatal(err)
			}

			tester.RunAndCheck(t)
		})
	}
}

func TestRepositoryHooksWithSymlinkedBuildPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell physical directory commands")
	}

	for _, test := range []struct{ name, hook, script, dir string }{
		{
			name:   "pre-command resolves the working directory",
			hook:   "pre-command",
			script: "cd -P .",
			dir:    ".",
		},
		{
			name:   "post-checkout selects a physical service directory",
			hook:   "post-checkout",
			script: "export BUILDKITE_BUILD_CHECKOUT_PATH=\"$(pwd -P)/services/api\"",
			dir:    "services/api",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer tester.Close()

			buildPath := filepath.Join(t.TempDir(), "builds")
			if err := os.Symlink(tester.BuildDir, buildPath); err != nil {
				t.Fatal(err)
			}

			for _, phase := range []string{"command", "post-command", "pre-exit"} {
				hooksDir := filepath.Join(tester.Repo.Path, test.dir, ".buildkite", "hooks")
				if _, err := tester.writeHookScript(tester.hookMock, phase, hooksDir, "local", phase); err != nil {
					t.Fatal(err)
				}
				tester.hookMock.Expect("local", phase).Once().AndExitWith(0)
			}
			if err := os.MkdirAll(filepath.Join(tester.Repo.Path, ".buildkite", "hooks"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tester.Repo.Path, ".buildkite", "hooks", test.hook), []byte("#!/bin/sh\n"+test.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tester.Repo.Add("."); err != nil {
				t.Fatal(err)
			}
			if err := tester.Repo.Commit("Add hooks using physical checkout paths"); err != nil {
				t.Fatal(err)
			}

			tester.RunAndCheck(t, "BUILDKITE_BUILD_PATH="+buildPath)
		})
	}
}

func TestRepositoryHooksWithRelativeCheckoutPath(t *testing.T) {
	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tester.Close)

	for _, phase := range []string{"pre-command", "command", "post-command", "pre-exit"} {
		tester.ExpectLocalHook(phase).Once().AndExitWith(0)
	}

	// Start beside the repository so the relative path also works when the source
	// checkout and the temporary repository are on different Windows drives.
	t.Chdir(filepath.Dir(tester.Repo.Path))

	// Skipping checkout preserves the relative checkout root, while the shell
	// changes to its absolute path. Hooks must still run in the existing checkout.
	tester.RunAndCheck(t,
		"BUILDKITE_SKIP_CHECKOUT=true",
		"BUILDKITE_BUILD_CHECKOUT_PATH="+filepath.Base(tester.Repo.Path),
	)
}

func TestRepositoryHooksWithSeparateCommandPhase(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tester.Close()

	for _, phase := range []string{"pre-command", "command", "post-command", "pre-exit"} {
		tester.ExpectLocalHook(phase).Once().AndExitWith(0)
	}

	// Kubernetes runs the command phase in a separate bootstrap process against
	// an existing checkout. Repository hooks must still be discovered there.
	tester.RunAndCheck(t,
		"BUILDKITE_BOOTSTRAP_PHASES=command",
		"BUILDKITE_BUILD_CHECKOUT_PATH="+tester.Repo.Path,
	)
}

func TestReplacingCheckoutHook(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// run a checkout in our checkout hook, otherwise we won't have local hooks to run
	tester.ExpectGlobalHook("checkout").Once().AndCallFunc(func(c *bintest.Call) {
		out, err := tester.Repo.Execute("clone", "-v", "--", tester.Repo.Path, c.GetEnv("BUILDKITE_BUILD_CHECKOUT_PATH"))
		_, _ = fmt.Fprint(c.Stderr, out)
		if err != nil {
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.ExpectGlobalHook("pre-checkout").Once()
	tester.ExpectGlobalHook("post-checkout").Once()
	tester.ExpectLocalHook("post-checkout").Once()
	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	tester.RunAndCheck(t)
}

func TestReplacingGlobalCommandHook(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("command").Once().AndExitWith(0)

	tester.ExpectGlobalHook("environment").Once()
	tester.ExpectGlobalHook("pre-checkout").Once()
	tester.ExpectGlobalHook("post-checkout").Once()
	tester.ExpectLocalHook("post-checkout").Once()
	tester.ExpectGlobalHook("pre-command").Once()
	tester.ExpectLocalHook("pre-command").Once()
	tester.ExpectGlobalHook("post-command").Once()
	tester.ExpectLocalHook("post-command").Once()
	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	tester.RunAndCheck(t)
}

func TestReplacingLocalCommandHook(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectLocalHook("command").Once().AndExitWith(0)
	tester.ExpectGlobalHook("command").NotCalled()

	tester.ExpectGlobalHook("environment").Once()
	tester.ExpectGlobalHook("pre-checkout").Once()
	tester.ExpectGlobalHook("post-checkout").Once()
	tester.ExpectLocalHook("post-checkout").Once()
	tester.ExpectGlobalHook("pre-command").Once()
	tester.ExpectLocalHook("pre-command").Once()
	tester.ExpectGlobalHook("post-command").Once()
	tester.ExpectLocalHook("post-command").Once()
	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	tester.RunAndCheck(t)
}

func TestPreExitHooksFireAfterCommandFailures(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	if err := tester.Run(t, "BUILDKITE_COMMAND=false"); err == nil {
		t.Fatalf("tester.Run(t, BUILDKITE_COMMAND=false) = %v, want non-nil error", err)
	}

	tester.CheckMocks(t)
}

func TestPreExitHooksDoesNotFireWithoutCommandPhase(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("pre-exit").NotCalled()
	tester.ExpectLocalHook("pre-exit").NotCalled()

	tester.RunAndCheck(t, "BUILDKITE_BOOTSTRAP_PHASES=plugin,checkout")
}

func TestPreExitHooksFireAfterHookFailures(t *testing.T) {
	t.Parallel()

	ctx := mainCtx

	testCases := []struct {
		failingHook         string
		expectGlobalPreExit bool
		expectLocalPreExit  bool
		expectCheckout      bool
		expectArtifacts     bool
	}{
		{
			failingHook:         "environment",
			expectGlobalPreExit: true,
			expectLocalPreExit:  false,
			expectCheckout:      false,
			expectArtifacts:     false,
		},
		{
			failingHook:         "pre-checkout",
			expectGlobalPreExit: true,
			expectLocalPreExit:  false,
			expectCheckout:      false,
			expectArtifacts:     false,
		},
		{
			failingHook:         "post-checkout",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     false,
		},
		{
			failingHook:         "checkout",
			expectGlobalPreExit: true,
			expectLocalPreExit:  false,
			expectCheckout:      false,
			expectArtifacts:     false,
		},
		{
			failingHook:         "pre-command",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     true,
		},
		{
			failingHook:         "command",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     true,
		},
		{
			failingHook:         "post-command",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     true,
		},
		{
			failingHook:         "pre-artifact",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     false,
		},
		{
			failingHook:         "post-artifact",
			expectGlobalPreExit: true,
			expectLocalPreExit:  true,
			expectCheckout:      true,
			expectArtifacts:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.failingHook, func(t *testing.T) {
			t.Parallel()

			tester, err := NewExecutorTester(ctx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			agent := tester.MockAgent(t)

			tester.ExpectGlobalHook(tc.failingHook).
				Once().
				AndWriteToStderr("Blargh\n").
				AndExitWith(1)

			if tc.expectCheckout {
				agent.
					Expect("meta-data", "exists", job.CommitMetadataKey).
					Once().
					AndExitWith(0)
			}

			if tc.expectGlobalPreExit {
				tester.ExpectGlobalHook("pre-exit").Once()
			} else {
				tester.ExpectGlobalHook("pre-exit").NotCalled()
			}

			if tc.expectLocalPreExit {
				tester.ExpectLocalHook("pre-exit").Once()
			} else {
				tester.ExpectGlobalHook("pre-exit").NotCalled()
			}

			if tc.expectArtifacts {
				agent.
					Expect("artifact", "upload", "test.txt").
					AndExitWith(0)
			}

			if err := tester.Run(t, "BUILDKITE_ARTIFACT_PATHS=test.txt"); err == nil {
				t.Fatalf("tester.Run(t, BUILDKITE_ARTIFACT_PATHS=test.txt) = %v, want non-nil error", err)
			}

			tester.CheckMocks(t)
		})
	}
}

func TestNoLocalHooksCalledWhenConfigSet(t *testing.T) {
	t.Parallel()

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.Env = append(tester.Env, "BUILDKITE_NO_LOCAL_HOOKS=true")

	tester.ExpectGlobalHook("pre-command").Once()
	tester.ExpectLocalHook("pre-command").NotCalled()

	if err = tester.Run(t, "BUILDKITE_COMMAND=true"); err == nil {
		t.Fatalf("tester.Run(t, BUILDKITE_COMMAND=true) = %v, want non-nil error", err)
	}

	tester.CheckMocks(t)
}

func TestExitCodesPropagateOutFromGlobalHooks(t *testing.T) {
	t.Parallel()

	ctx := mainCtx

	for _, hook := range []string{
		"environment",
		"pre-checkout",
		"post-checkout",
		"checkout",
		"pre-command",
		"command",
		"post-command",
		"pre-exit",
		// "pre-artifact",
		// "post-artifact",
	} {
		t.Run(hook, func(t *testing.T) {
			tester, err := NewExecutorTester(ctx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()

			tester.ExpectGlobalHook(hook).Once().AndExitWith(5)

			err = tester.Run(t)

			if err == nil {
				t.Fatalf("tester.Run(t) = %v, want non-nil error", err)
			}
			if got, want := shell.ExitCode(err), 5; got != want {
				t.Fatalf("shell.GetExitCode(%v) = %d, want %d", err, got, want)
			}

			tester.CheckMocks(t)
		})
	}
}

func TestPreExitHooksFireAfterCancel(t *testing.T) {
	t.Parallel()

	// TODO: Why is this test skipped on windows and darwin?
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip()
	}

	tester, err := NewExecutorTester(mainCtx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	tester.ExpectGlobalHook("pre-exit").Once()
	tester.ExpectLocalHook("pre-exit").Once()

	commandStarted := make(chan struct{})
	commandFinished := make(chan struct{})
	tester.MustMock(t, "blocking-command").Expect().Once().AndCallFunc(func(*bintest.Call) {
		close(commandStarted)
		<-commandFinished
	})

	runDone := make(chan error, 1)
	go func() {
		runDone <- tester.Run(t, "BUILDKITE_COMMAND=blocking-command")
	}()

	select {
	case <-commandStarted:
	case err := <-runDone:
		close(commandFinished)
		t.Fatalf("tester.Run() finished before command started: %v", err)
	case <-time.After(30 * time.Second):
		close(commandFinished)
		_ = tester.Cancel()
		t.Fatal("timed out waiting for command to start")
	}

	if err := tester.Cancel(); err != nil {
		t.Errorf("tester.Cancel() = %v", err)
	}

	select {
	case err := <-runDone:
		if err == nil {
			t.Error("tester.Run() = nil, want non-nil error")
		}
	case <-time.After(30 * time.Second):
		close(commandFinished)
		t.Fatal("timed out waiting for command to finish after cancel")
	}
	close(commandFinished)

	tester.CheckMocks(t)
}

func TestPolyglotScriptHooksCanBeRun(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("script hooks aren't supported on windows")
	}

	path, err := exec.LookPath("ruby")
	if err != nil {
		t.Fatalf("error finding path to ruby executable: %v", err)
	}

	if path == "" {
		t.Fatalf("ruby not found in $PATH. This test requires ruby to be installed on the host")
	}

	ctx := mainCtx

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	filename := "environment"
	script := []string{
		"#!/usr/bin/env ruby",
		`puts "ohai, it's ruby!"`,
	}

	if err := os.WriteFile(filepath.Join(tester.HooksDir, filename), []byte(strings.Join(script, "\n")), 0o755); err != nil {
		t.Fatalf("os.WriteFile(%q, script, 0o755) = %v", filename, err)
	}

	tester.RunAndCheck(t)

	if !strings.Contains(tester.Output, "ohai, it's ruby!") {
		t.Fatalf("tester.Output %q does not contain expected output: %q", tester.Output, "ohai, it's ruby!")
	}
}

func TestPolyglotBinaryHooksCanBeRun(t *testing.T) {
	t.Parallel()

	ctx := mainCtx

	tester, err := NewExecutorTester(ctx)
	if err != nil {
		t.Fatalf("NewExecutorTester() error = %v", err)
	}
	defer tester.Close()

	// We build a binary as part of this test so that we can produce a binary hook
	// Forgive me for my sins, RSC, but it's better than the alternatives.
	// The code that we're building is in ./test-binary-hook/main.go, it's pretty straightforward.

	t.Logf("Building test-binary-hook")
	hookPath := filepath.Join(tester.HooksDir, "environment")

	if runtime.GOOS == "windows" {
		hookPath += ".exe"
	}

	output, err := exec.Command("go", "build", "-o", hookPath, "./test-binary-hook").CombinedOutput()
	if err != nil {
		t.Fatalf("Failed to build test-binary-hook: %v, output: %s", err, string(output))
	}

	tester.ExpectGlobalHook("post-command").Once().AndExitWith(0).AndCallFunc(func(c *bintest.Call) {
		// Set via ./test-binary-hook/main.go
		if c.GetEnv("OCEAN") != "Pacífico" {
			_, _ = fmt.Fprintf(c.Stderr, "Expected OCEAN to be Pacífico, got %q", c.GetEnv("OCEAN"))
			c.Exit(1)
		} else {
			c.Exit(0)
		}
	})

	tester.RunAndCheck(t)

	if !strings.Contains(tester.Output, "hi there from golang 🌊") {
		t.Fatalf("tester.Output %s does not contain expected output: %q", tester.Output, "hi there from golang 🌊")
	}
}

func TestHookFailuresAreCaptured(t *testing.T) {
	t.Parallel()

	for _, hook := range []string{"environment", "pre-checkout", "pre-command", "post-command", "pre-exit"} {
		t.Run(hook, func(t *testing.T) {
			t.Parallel()
			tester, err := NewExecutorTester(mainCtx)
			if err != nil {
				t.Fatalf("NewExecutorTester() error = %v", err)
			}
			defer tester.Close()
			agentAPI := newJobErrorsAPI(t, nil)

			tester.ExpectGlobalHook(hook).Once().AndExitWith(5)
			if err := tester.Run(t, agentAPI.env()...); err == nil {
				t.Fatalf("tester.Run() = nil, want hook failure")
			}

			report := agentAPI.report(t, "buildkite.hook_failed")
			path := filepath.Join(tester.HooksDir, hookFileName(hook))
			if want := "The agent " + hook + " hook at " + path + " exited with status 5. It is installed on the agent, not in the repository."; report.Message != want {
				t.Errorf("message = %q, want %q", report.Message, want)
			}
		})
	}

	t.Run("output", func(t *testing.T) {
		t.Parallel()
		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()
		agentAPI := newJobErrorsAPI(t, nil)

		tester.ExpectGlobalHook("pre-command").Once().AndCallFunc(func(c *bintest.Call) {
			_, _ = fmt.Fprintln(c.Stdout, "checking the cache")
			_, _ = fmt.Fprintln(c.Stdout, "error: the cache bucket is unreachable")
			c.Exit(3)
		})
		if err := tester.Run(t, agentAPI.env()...); err == nil {
			t.Fatalf("tester.Run() = nil, want hook failure")
		}
		report := agentAPI.report(t, "buildkite.hook_failed")
		if want := "exited with status 3. It is installed on the agent, not in the repository.\n\nLast lines of output:\nchecking the cache\nerror: the cache bucket is unreachable"; !strings.HasSuffix(report.Message, want) {
			t.Errorf("message = %q, want it to end with %q", report.Message, want)
		}
	})

	t.Run("command hook", func(t *testing.T) {
		t.Parallel()
		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()
		agentAPI := newJobErrorsAPI(t, nil)

		tester.ExpectGlobalHook("command").Once().AndExitWith(5)
		if err := tester.Run(t, agentAPI.env()...); err == nil {
			t.Fatalf("tester.Run() = nil, want command hook failure")
		}
		if slices.Contains(agentAPI.codes(), "buildkite.hook_failed") {
			t.Errorf("captured codes = %v, want the command hook left to command capture", agentAPI.codes())
		}
		want := "The agent command hook, which runs instead of the step's command, exited with status 5."
		if report := agentAPI.report(t, "buildkite.command_hook_failed"); !strings.HasPrefix(report.Message, want) {
			t.Errorf("buildkite.command_hook_failed message = %q, want it to start with %q", report.Message, want)
		}
	})

	t.Run("repository hook", func(t *testing.T) {
		t.Parallel()
		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()
		agentAPI := newJobErrorsAPI(t, nil)

		tester.ExpectLocalHook("pre-command").Once().AndExitWith(5)
		if err := tester.Run(t, agentAPI.env()...); err == nil {
			t.Fatalf("tester.Run() = nil, want hook failure")
		}
		report := agentAPI.report(t, "buildkite.hook_failed")
		if want := "The repository pre-command hook at .buildkite/hooks/" + hookFileName("pre-command") + " exited with status 5."; report.Message != want {
			t.Errorf("message = %q, want %q", report.Message, want)
		}
	})

	t.Run("local hooks disabled", func(t *testing.T) {
		t.Parallel()
		tester, err := NewExecutorTester(mainCtx)
		if err != nil {
			t.Fatalf("NewExecutorTester() error = %v", err)
		}
		defer tester.Close()
		agentAPI := newJobErrorsAPI(t, nil)

		tester.ExpectLocalHook("pre-command").NotCalled()
		if err := tester.Run(t, append(agentAPI.env(), "BUILDKITE_NO_LOCAL_HOOKS=true")...); err == nil {
			t.Fatalf("tester.Run() = nil, want local hook refusal")
		}
		report := agentAPI.report(t, "buildkite.local_hook_rejected")
		path := ".buildkite/hooks/" + hookFileName("pre-command")
		if want := "The repository has a pre-command hook at " + path + ", but BUILDKITE_NO_LOCAL_HOOKS disables local hooks, so the job failed. Remove BUILDKITE_NO_LOCAL_HOOKS from the job's environment, or remove the hook from the repository."; report.Message != want {
			t.Errorf("message = %q, want %q", report.Message, want)
		}
	})
}

// hookFileName is the name ExecutorTester gives a mocked hook script.
func hookFileName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".bat"
	}
	return name
}

// Output that a writer holds back at the end of a polyglot hook must reach the
// log before the next section starts, and must not be lost when the hook is
// the last thing the job runs.
func TestPolyglotHookOutputIsFlushed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("script hooks aren't supported on windows")
	}
	if _, err := exec.LookPath("ruby"); err != nil {
		t.Fatalf("ruby not found in $PATH. This test requires ruby to be installed on the host")
	}

	tests := []struct {
		name          string
		programStatus bool
		// out is written with no trailing newline, so a writer holds back its end.
		out  string
		want string
	}{
		{
			// The redactor holds a prefix of the agent token.
			name: "redactor",
			out:  "polyglot tail test-token-please-ign",
			want: "polyglot tail test-token-please-ign",
		},
		{
			name:          "redactor with program status",
			programStatus: true,
			out:           "polyglot tail test-token-please-ign",
			want:          "polyglot tail test-token-please-ign",
		},
		{
			// The program status writer holds an unterminated sequence.
			name:          "program status",
			programStatus: true,
			out:           "polyglot tail \\e]7501;state=wor",
			want:          "polyglot tail \x1b]7501;state=wor",
		},
	}
	for _, tt := range tests {
		for _, hook := range []string{"environment", "pre-exit"} {
			t.Run(tt.name+"/"+hook, func(t *testing.T) {
				t.Parallel()

				tester, err := NewExecutorTester(mainCtx)
				if err != nil {
					t.Fatalf("NewExecutorTester() error = %v", err)
				}
				defer tester.Close()

				script := "#!/usr/bin/env ruby\n$stdout.write(\"" + tt.out + "\")\n"
				if err := os.WriteFile(filepath.Join(tester.HooksDir, hook), []byte(script), 0o755); err != nil {
					t.Fatalf("os.WriteFile(%q) = %v", hook, err)
				}

				// Debug logging writes process lines to stdout after the hook
				// exits, which pushes held bytes through and hides the problem.
				tester.RunAndCheck(t,
					"BUILDKITE_PROGRAM_STATUS=true",
					fmt.Sprintf("BUILDKITE_PROGRAM_STATUS_ENABLED=%t", tt.programStatus),
					"BUILDKITE_AGENT_DEBUG=false",
				)

				// The output belongs in the hook's own section. The next header
				// may follow it on the same line, since the hook printed no newline.
				header := "~~~ Running agent " + hook + " hook"
				start := strings.Index(tester.Output, header)
				if start < 0 {
					t.Fatalf("output doesn't contain %q. Full output: %q", header, tester.Output)
				}
				section := tester.Output[start+len(header):]
				if end := strings.Index(section, "~~~ "); end >= 0 {
					section = section[:end]
				}
				if !strings.Contains(section, tt.want) {
					t.Errorf("%s hook section doesn't contain %q. Full output: %q", hook, tt.want, tester.Output)
				}
			})
		}
	}
}
