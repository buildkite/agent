package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/internal/self"
	"github.com/buildkite/agent/v4/internal/shell"
)

// configureGitCredentialHelper sets up the agent to use a git credential helper
// that asks the Buildkite Agent API for repository credentials.
func (e *Executor) configureGitCredentialHelper(ctx context.Context) error {
	// credential.useHttpPath is a git config setting that tells git to tell the credential helper the full URL of the repo
	// this means that we can pass the repo being cloned up to the BK API, which can then choose (or not, if it's not permitted)
	// to return a token for that repo.
	//
	// This is important for the case where a user clones multiple repos in a step - ie, if we always crammed
	// os.Getenv("BUILDKITE_REPO") into credential helper, we'd only ever get a token for the repo that the step is running
	// in, and not for any other repos that the step might clone.
	err := e.setGlobalGitConfig(ctx, "credential.useHttpPath", "true")
	if err != nil {
		return fmt.Errorf("enabling git credential.useHttpPath: %w", err)
	}

	helper := gitCredentialHelperCommand(ctx)
	err = e.setGlobalGitConfig(ctx, "credential.helper", helper)
	if err != nil {
		return fmt.Errorf("configuring git credential.helper: %w", err)
	}

	return nil
}

func gitCredentialHelperCommand(ctx context.Context) string {
	// Git executes a leading-! helper through a shell. Use POSIX single-quote
	// escaping here: shellwords.Quote can leave backslash escapes inside double
	// quotes, changing executable paths that contain shell metacharacters.
	path := "'" + strings.ReplaceAll(self.Path(ctx), "'", `'\''`) + "'"
	return fmt.Sprintf(`!%s git-credentials-helper`, path)
}

// configureHTTPSInsteadOfSSH configures GitHub SSH URLs to use HTTPS.
func (e *Executor) configureHTTPSInsteadOfSSH(ctx context.Context) error {
	return e.setGlobalGitConfig(ctx, "url.https://github.com/.insteadOf", "git@github.com:")
}

// setGlobalGitConfig sets a value in the global Git config, skipping the
// write when the value is already set. Jobs that share a home directory
// (for example --spawn agents) can start at the same moment and would
// otherwise race on the ~/.gitconfig lock, failing setup with exit status
// 255 even though every job writes the same values. A bounded retry on
// that lock failure covers the first write, before any job has set the
// value; between attempts another job may have written it, which the
// re-check then sees.
func (e *Executor) setGlobalGitConfig(ctx context.Context, key, value string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
			}
		}

		if e.globalGitConfigIsSet(ctx, key, value) {
			return nil
		}

		err = e.shell.Command("git", "config", "--global", key, value).Run(ctx, shell.ShowPrompt(false))
		if err == nil || shell.ExitCode(err) != 255 {
			return err
		}
	}
	return err
}

func (e *Executor) globalGitConfigIsSet(ctx context.Context, key, value string) bool {
	current, err := e.shell.Command("git", "config", "--global", "--get-all", key).RunAndCaptureStdout(ctx, shell.ShowStderr(false))
	if err != nil {
		return false
	}
	values := strings.Split(strings.TrimSuffix(strings.TrimSuffix(current, "\n"), "\r"), "\n")
	return len(values) == 1 && values[0] == value
}

// prepareGitSSHKey materialises the configured GitSSHKey into a private
// directory next to the build checkout and points GIT_SSH_COMMAND at it for
// the duration of the checkout phase. It returns the path to the key file, a
// cleanup function that removes the key and restores any previous
// GIT_SSH_COMMAND, and an error. If no key is configured both the path and
// cleanup are zero.
//
// Only the default checkout phase invokes this; custom checkout hooks must
// arrange their own credentials.
func (a *gitCheckoutAttempt) prepareGitSSHKey() (sshKeyPath string, cleanup func() error, retErr error) {
	if a.GitSSHKey == "" {
		return "", nil, nil
	}

	if a.checkoutPath == "" {
		return "", nil, errors.New("BUILDKITE_BUILD_CHECKOUT_PATH is not set")
	}

	parentDir := filepath.Dir(a.checkoutPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("creating ssh key parent directory %q: %w", parentDir, err)
	}

	pattern := ".buildkite-ssh-key-"
	if a.PipelineSlug != "" {
		pattern += badCharsRE.ReplaceAllString(a.PipelineSlug, "-") + "-"
	}

	// os.MkdirTemp creates the directory with mode 0o700 on Unix, keeping the
	// key file in its own private directory instead of beside the checkout.
	sshKeyDir, err := os.MkdirTemp(parentDir, pattern)
	if err != nil {
		return "", nil, fmt.Errorf("creating ssh key directory: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = os.RemoveAll(sshKeyDir)
		}
	}()

	sshKeyPath = filepath.Join(sshKeyDir, "id")
	// Most SSH key parsers require a trailing newline; tolerate either form
	// of input and always write a single one.
	keyBytes := []byte(strings.TrimRight(a.GitSSHKey, "\n") + "\n")
	if err := os.WriteFile(sshKeyPath, keyBytes, 0o600); err != nil {
		return "", nil, fmt.Errorf("writing ssh key file: %w", err)
	}

	previousGitSSHCommand, hadPreviousGitSSHCommand := a.shell.Env.Get("GIT_SSH_COMMAND")
	a.shell.Env.Set("GIT_SSH_COMMAND", gitSSHCommandForKeyFile(sshKeyPath, previousGitSSHCommand))

	cleanup = func() error {
		if hadPreviousGitSSHCommand {
			a.shell.Env.Set("GIT_SSH_COMMAND", previousGitSSHCommand)
		} else {
			a.shell.Env.Remove("GIT_SSH_COMMAND")
		}
		if err := os.RemoveAll(sshKeyDir); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	return sshKeyPath, cleanup, nil
}

func gitSSHCommandForKeyFile(path, previous string) string {
	// Git executes GIT_SSH_COMMAND through its bundled POSIX-style shell
	// (MSYS2 sh.exe on Windows too), not cmd.exe. Use POSIX single-quote
	// escaping here: shellwords.Quote picks cmd.exe-style quoting on Windows,
	// which does not escape backslashes and corrupts Windows key file paths.
	quotedPath := "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	keyOptions := fmt.Sprintf("-i %s -o IdentitiesOnly=yes", quotedPath)
	if previous == "" {
		return "ssh " + keyOptions
	}
	return strings.TrimSpace(previous) + " " + keyOptions
}
