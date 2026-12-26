package shell

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/agent/v4/env"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func TestCommandEnv(t *testing.T) {
	t.Parallel()
	base := env.FromMap(map[string]string{"": "drop", "PWD=X": "old", "A": "a=b", "B": "keep"})
	extra := env.FromMap(map[string]string{"A=B": "c", "A": "A", "B": "", "PWD": "/override"})
	sh := &Shell{Env: base, wd: "/work"}
	before, overrides := base.ToSlice(), extra.ToSlice()
	if got, want := sh.commandEnv(t.Context(), nil), []string{"A=a=b", "B=keep", "PWD=/work"}; !slices.Equal(got, want) {
		t.Errorf("base = %q, want %q", got, want)
	}
	if got, want := sh.commandEnv(t.Context(), extra), []string{"A=B=c", "B=", "PWD=/override"}; !slices.Equal(got, want) {
		t.Errorf("overrides = %q, want %q", got, want)
	}
	if !slices.Equal(before, base.ToSlice()) || !slices.Equal(overrides, extra.ToSlice()) {
		t.Error("command setup modified its input environments")
	}
}

func TestCommandEnvTrace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires env")
	}
	old := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(old) })
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	ctx := trace.ContextWithSpanContext(t.Context(), sc)
	sh, err := New(WithEnv(env.FromSlice([]string{"PATH=" + os.Getenv("PATH"), "PWD=/old", "A=original"})))
	if err != nil {
		t.Fatal(err)
	}
	extra := env.FromSlice([]string{"TRACEPARENT=old", "A=new", "EMPTY="})
	out, err := sh.Command("env").RunAndCaptureStdout(ctx, AlwaysHidePrompt(), WithExtraEnv(extra))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PWD=" + sh.wd, "A=new", "EMPTY=", "TRACEPARENT=00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-00"} {
		if !slices.Contains(strings.Split(out, "\n"), want) {
			t.Errorf("child environment missing %q", want)
		}
	}
}

func BenchmarkCommandEnvironment(b *testing.B) {
	git, err := exec.LookPath("git")
	if err != nil {
		b.Skip(err)
	}
	dir := b.TempDir()
	if err := exec.Command(git, "init", "-q", dir).Run(); err != nil {
		b.Fatal(err)
	}
	extra := env.FromSlice([]string{"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"})
	for _, size := range []int{8, 128, 512} {
		base := env.FromSlice([]string{"PATH=" + os.Getenv("PATH"), "PWD=/old", "GIT_TERMINAL_PROMPT=1"})
		for i := 3; i < size; i++ {
			base.Set(fmt.Sprintf("BUILD_VAR_%03d", i), "a typical environment value")
		}
		for _, tc := range []struct {
			name  string
			dry   bool
			extra *env.Environment
		}{
			{"Setup", true, extra},
			{"Git", false, nil},
			{"GitExtra", false, extra},
		} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, size), func(b *testing.B) {
				sh, err := New(WithEnv(base), WithWD(dir), WithDryRun(tc.dry))
				if err != nil {
					b.Fatal(err)
				}
				cmd := sh.Command(git, "rev-parse", "--is-inside-work-tree")
				b.ReportAllocs()
				for b.Loop() {
					out, err := cmd.RunAndCaptureStdout(b.Context(), AlwaysHidePrompt(), WithExtraEnv(tc.extra))
					if err != nil || (!tc.dry && out != "true") {
						b.Fatalf("git rev-parse: %q, %v", out, err)
					}
				}
			})
		}
	}
}
