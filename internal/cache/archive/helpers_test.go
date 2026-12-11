package archive

import (
	"os"
	"testing"
)

// setHomeDir overrides the home directory used by os.UserHomeDir() for the
// duration of the test. On unix-like systems os.UserHomeDir() reads $HOME,
// while on Windows it reads %USERPROFILE%; set both so callers don't have
// to care about the host platform.
func setHomeDir(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// workDir returns the process working directory, which tests use as the
// directory relative target paths resolve against.
func workDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd() error = %v", err)
	}
	return dir
}
