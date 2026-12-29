package process

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFormatCommandTruncate(t *testing.T) {
	t.Parallel()

	t.Run("exact limit with invalid UTF-8 does not panic", func(t *testing.T) {
		t.Parallel()
		arg := strings.Repeat("a", 118) + " \xff" // len == 120
		got := FormatCommand("echo", []string{arg})
		if got == "" {
			t.Fatal("FormatCommand() returned empty string")
		}
	})

	t.Run("exact limit without truncation", func(t *testing.T) {
		t.Parallel()
		arg := strings.Repeat("a", 119) + " " // len == 120
		got := FormatCommand("echo", []string{arg})
		if strings.Contains(got, "...") {
			t.Errorf("FormatCommand() truncated exact-limit arg: %q", got)
		}
	})

	t.Run("multi-byte UTF-8 rune boundary preserved", func(t *testing.T) {
		t.Parallel()
		// 118 ASCII + space (byte 118) + 4-byte emoji (bytes 119..122) + tail
		arg := strings.Repeat("a", 118) + " 🚀tail"
		got := FormatCommand("echo", []string{arg})
		if !utf8.ValidString(got) {
			t.Errorf("FormatCommand() produced invalid UTF-8: %q", got)
		}
	})
}
