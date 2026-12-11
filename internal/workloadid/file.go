package workloadid

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
)

// maxFileSize is a sanity limit on token files. JWTs are a few kilobytes.
const maxFileSize = 64 * 1024

// registrationPrefix is what the agent adds to a token before sending it.
// A file that already has it holds the wrong thing.
const registrationPrefix = "bkawi_"

// fileSource reads the token from path on every call, so it follows a token
// the issuer rotates. Errors name the path but never the file's contents.
type fileSource struct {
	path string
}

func (s fileSource) Token(context.Context) (string, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return "", fmt.Errorf("couldn't read workload identity token: %w", err)
	}
	defer f.Close() //nolint:errcheck // File is only read.

	b, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return "", fmt.Errorf("couldn't read workload identity token from %s: %w", s.path, err)
	}

	if len(b) > maxFileSize {
		return "", fmt.Errorf("workload identity token file %s is larger than %d bytes", s.path, maxFileSize)
	}

	token := strings.TrimSpace(string(b))
	switch {
	case token == "":
		return "", fmt.Errorf("workload identity token file %s is empty", s.path)
	case strings.HasPrefix(token, registrationPrefix):
		return "", fmt.Errorf("workload identity token file %s starts with %q; write the issuer's JWT unchanged", s.path, registrationPrefix)
	}

	return token, nil
}
