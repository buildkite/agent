package process

import (
	"regexp"
	"testing"
)

func FuzzLineBreakEnd(f *testing.F) {
	for _, s := range []string{"", "K", "[K", "\x1b[K", "\x1b[0K", "\x1b[1K", "\x1b[2K\n", "\x1b[3K", "\xff\n\x1b[K", "\x1b[01K", "\x1b[2"} {
		f.Add([]byte(s))
	}
	re := regexp.MustCompile(`\n|\x1b\[[012]?K`)
	f.Fuzz(func(t *testing.T, data []byte) {
		want := -1
		if match := re.FindIndex(data); match != nil {
			want = match[1]
		}
		if got := lineBreakEnd(data); got != want {
			t.Errorf("lineBreakEnd(%q) = %d, want %d", data, got, want)
		}
	})
}
