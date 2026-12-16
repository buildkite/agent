package configuration

import (
	"errors"
	"testing"
)

func TestExpandEnv(t *testing.T) {
	t.Parallel()

	env := map[string]string{"MODS": "/agent-1/mods", "EMPTY": ""}
	tests := []struct {
		in, want  string
		wantUnset bool
	}{
		{in: "${MODS}/cache", want: "/agent-1/mods/cache"},
		{in: "$MODS/cache", want: "$MODS/cache"},
		{in: "a$${MODS}$", want: "a$/agent-1/mods$"},
		{in: "${MISSING}/cache", wantUnset: true},
		{in: "${MODS}/${EMPTY}", wantUnset: true},
	}
	for _, tt := range tests {
		got, err := ExpandEnv(tt.in, env)
		if tt.wantUnset {
			if !errors.Is(err, ErrUnsetVariable) {
				t.Errorf("ExpandEnv(%q) error = %v, want ErrUnsetVariable", tt.in, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("ExpandEnv(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}
