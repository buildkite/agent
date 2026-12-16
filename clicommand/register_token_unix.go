//go:build unix

package clicommand

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// reexecToScrubToken checks whether a plaintext token was passed via the given
// command-line flag or environment variable, and if so, re-execs the process
// with the token passed over a pipe (as --<flag> fd://N) instead.
//
// On success this function never returns. It returns nil when no re-exec is
// needed, and an error if the re-exec was attempted but failed (in which case
// the caller may continue running with the token exposed).
func reexecToScrubToken(flag, envVar string) error {
	argToken, argFound := tokenFromArgs(os.Args, flag)
	var envToken string
	if envVar != "" {
		envToken = os.Getenv(envVar)
	}

	argPlain := argFound && argToken != "" && argToken != "-" && !isIndirectToken(argToken)
	envPlain := envToken != "" && !isIndirectToken(envToken)

	if !argPlain && !envPlain {
		return nil
	}

	var secret string
	switch {
	case argPlain:
		secret = argToken
	case !argFound:
		secret = envToken
	}

	args := os.Args
	var tokenPipe *os.File

	if secret != "" {
		r, w, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("creating token pipe: %w", err)
		}
		tokenPipe = r

		if _, err := w.WriteString(secret); err != nil {
			return fmt.Errorf("writing token to pipe: %w", err)
		}
		if err := w.Close(); err != nil {
			return fmt.Errorf("closing token pipe: %w", err)
		}

		if _, err := unix.FcntlInt(r.Fd(), unix.F_SETFD, 0); err != nil {
			return fmt.Errorf("clearing CLOEXEC on token pipe: %w", err)
		}

		ref := fmt.Sprintf("fd://%d", r.Fd())
		if argFound {
			args = replaceTokenInArgs(args, flag, ref)
		} else {
			args = append(append([]string{}, args...), "--"+flag, ref)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding executable: %w", err)
	}

	environ := os.Environ()
	if envVar != "" {
		environ = scrubTokenFromEnviron(environ, envVar)
	}

	err = syscall.Exec(exe, args, environ)
	if err != nil {
		tokenPipe.Close() //nolint:errcheck // best-effort cleanup
		return fmt.Errorf("re-exec %q: %w", exe, err)
	}

	return nil // unreachable
}
