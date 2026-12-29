package process

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// FormatCommand formats a command and arguments for human reading
func FormatCommand(command string, args []string) string {
	truncate := func(s string, maxBytes int) string {
		if len(s) <= maxBytes {
			return s
		}
		// Step back to a UTF-8 rune boundary so we never split a multi-byte rune.
		n := maxBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		return s[:n] + "..."
	}

	s := []string{command}
	for _, a := range args {
		if strings.Contains(a, "\n") || strings.Contains(a, " ") {
			s = append(s, fmt.Sprintf("%q", truncate(a, 120)))
		} else {
			s = append(s, a)
		}
	}

	return strings.Join(s, " ")
}
