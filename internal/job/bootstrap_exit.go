package job

import (
	"errors"
	"os"
	"path/filepath"
)

// BootstrapExitStatusFileEnv is the private file path a parent passes to
// bootstrap so it can distinguish a reported 125 from a setup failure.
const (
	BootstrapExitStatusFileEnv = "BUILDKITE_AGENT_BOOTSTRAP_EXIT_STATUS_FILE"
	bootstrapExit125           = "exit-125"
)

func CreateBootstrapExitStatusFile(dir string) (*os.File, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return os.CreateTemp(abs, "bootstrap-exit-*")
}

func RemoveBootstrapExitStatusFile(file *os.File) error {
	if file == nil {
		return nil
	}
	return errors.Join(file.Close(), os.Remove(file.Name()))
}

// BootstrapReportedExit125 reads the original file descriptor. An empty file
// is also what a bootstrap without this protocol leaves behind.
func BootstrapReportedExit125(file *os.File) bool {
	if file == nil {
		return false
	}
	var buf [len(bootstrapExit125)]byte
	_, err := file.ReadAt(buf[:], 0)
	return err == nil && string(buf[:]) == bootstrapExit125
}
