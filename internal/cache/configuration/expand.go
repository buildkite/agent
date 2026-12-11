package configuration

import (
	"errors"
	"fmt"
	"os"
)

// ErrUnsetVariable means a target path or checksum pattern refers to an
// environment variable that is unset or empty. The cache is skipped rather than
// falling back to a literal path.
var ErrUnsetVariable = errors.New("unset or empty environment variable")

// ExpandEnv expands $VAR and ${VAR} in s from env (nil means the process
// environment). It fails with ErrUnsetVariable if any variable is unset or empty.
func ExpandEnv(s string, env map[string]string) (string, error) {
	var unset string
	expanded := os.Expand(s, func(name string) string {
		v := lookupEnv(env, name)
		if v == "" && unset == "" {
			unset = name
		}
		return v
	})
	if unset != "" {
		return "", fmt.Errorf("%w %s in %s", ErrUnsetVariable, unset, s)
	}
	return expanded, nil
}
