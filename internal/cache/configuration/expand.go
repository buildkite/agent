package configuration

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrUnsetVariable means a target path refers to an environment variable that
// is unset or empty. The cache is skipped rather than falling back to a literal
// path.
var ErrUnsetVariable = errors.New("unset or empty environment variable")

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ExpandEnv replaces each ${NAME} in s with the variable's value from env (nil
// means the process environment). A $ not followed by { is literal. It fails
// with ErrUnsetVariable if a variable is unset or empty, and with a different
// error if a ${ isn't a well-formed ${NAME}.
func ExpandEnv(s string, env map[string]string) (string, error) {
	return expand(s, func(name string) string { return lookupEnv(env, name) })
}

// checkTemplate reports a ${ in s that isn't a well-formed ${NAME}.
func checkTemplate(s string) error {
	_, err := expand(s, func(string) string { return "x" })
	return err
}

func expand(s string, lookup func(string) string) (string, error) {
	var b strings.Builder
	rest := s
	for {
		start := strings.Index(rest, "${")
		if start < 0 {
			b.WriteString(rest)
			return b.String(), nil
		}
		b.WriteString(rest[:start])
		rest = rest[start+2:]

		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return "", fmt.Errorf("unterminated ${ in %s", s)
		}
		name := rest[:end]
		if !variableName.MatchString(name) {
			return "", fmt.Errorf("invalid variable reference ${%s} in %s: use ${NAME}, with letters, digits and underscores", name, s)
		}
		v := lookup(name)
		if v == "" {
			return "", fmt.Errorf("%w %s in %s", ErrUnsetVariable, name, s)
		}
		b.WriteString(v)
		rest = rest[end+1:]
	}
}
