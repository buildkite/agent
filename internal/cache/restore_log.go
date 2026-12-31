package cache

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dustin/go-humanize"
)

// Emit this report in one logger call so concurrent restores cannot interleave rows.
func restoreReport(cacheID string, result RestoreResult, err error) string {
	var report strings.Builder
	fmt.Fprintf(&report, "Restoring cache: %s\n", logValue(cacheID))
	denied, incomplete := false, false
	if diagnostics := result.Diagnostics; diagnostics != nil {
		incomplete = diagnostics.SearchIncomplete
		if len(diagnostics.Attempts) == 0 {
			fmt.Fprintf(&report, "  Key: %s\n", logValue(strings.Join(diagnostics.CacheKey, "-")))
			for _, scopes := range diagnostics.ScopeCandidates {
				fmt.Fprintf(&report, "  %s → not searched\n", displayScopes(scopes, "any scope"))
			}
		}
		width := 0
		for _, attempt := range diagnostics.Attempts {
			width = max(width, utf8.RuneCountInString(logValue(strings.Join(attempt.CacheKey, "-"))))
		}
		for _, attempt := range diagnostics.Attempts {
			fmt.Fprintf(&report, "  %-*s · %s → %s", width,
				logValue(strings.Join(attempt.CacheKey, "-")), displayScopes(attempt.Scopes, "any scope"), logValue(attempt.Outcome))
			switch attempt.Outcome {
			case "denied":
				denied = true
				if attempt.Rule == "" {
					report.WriteString(" (no matching allow rule)")
				} else {
					fmt.Fprintf(&report, " (rule: %s)", logValue(attempt.Rule))
				}
			case "incomplete":
				incomplete = true
			}
			report.WriteByte('\n')
		}
		if diagnostics.BudgetExhausted {
			report.WriteString("  Registry search budget exhausted\n")
		}
	} else if result.Key != "" {
		fmt.Fprintf(&report, "  Key: %s (search diagnostics unavailable)\n", logValue(result.Key))
	}

	switch {
	case err != nil:
		if result.TotalDuration > 0 {
			fmt.Fprintf(&report, "Failed to restore cache (%s): %s", formatCacheDuration(result.TotalDuration), logValue(err.Error()))
		} else {
			fmt.Fprintf(&report, "Failed to restore cache: %s", logValue(err.Error()))
		}
	case result.CacheRestored:
		match := "exact"
		if result.FallbackUsed {
			match = "fallback"
		}
		fmt.Fprintf(&report, "Cache restored using %s key %s from %s", match, logValue(result.Key), displayScopes(result.Scopes, "unscoped"))
		if result.TotalDuration > 0 {
			fmt.Fprintf(&report, " in %s", formatCacheDuration(result.TotalDuration))
		}
		if metrics := formatRestoreMetrics(result); metrics != "" {
			fmt.Fprintf(&report, "\n  %s", metrics)
		}
	case result.NotRestoredReason != "":
		report.WriteString(logValue(result.NotRestoredReason))
		appendDurationSuffix(&report, result.TotalDuration)
	case incomplete:
		report.WriteString("Cache not restored: search incomplete")
		appendDurationSuffix(&report, result.TotalDuration)
	case denied:
		report.WriteString("Cache not restored: no allowed entry found (registry policy denied matching entries)")
		appendDurationSuffix(&report, result.TotalDuration)
	case result.Diagnostics == nil:
		report.WriteString("Cache not restored (search diagnostics unavailable)")
		appendDurationSuffix(&report, result.TotalDuration)
	default:
		report.WriteString("Cache miss")
		appendDurationSuffix(&report, result.TotalDuration)
	}
	return report.String()
}

func appendDurationSuffix(b *strings.Builder, d time.Duration) {
	if d > 0 {
		fmt.Fprintf(b, " (%s)", formatCacheDuration(d))
	}
}

func formatRestoreMetrics(result RestoreResult) string {
	if result.TotalDuration == 0 &&
		result.Transfer.Duration == 0 &&
		result.CleanupDuration == 0 &&
		result.Archive.Duration == 0 &&
		result.Archive.Size == 0 &&
		result.Archive.WrittenBytes == 0 &&
		result.Archive.WrittenEntries == 0 &&
		result.Transfer.TransferSpeed == 0 &&
		result.Transfer.Backend == "" {
		return ""
	}

	parts := []string{
		"download=" + formatCacheDuration(result.Transfer.Duration),
		"cleanup=" + formatCacheDuration(result.CleanupDuration),
		"extract=" + formatCacheDuration(result.Archive.Duration),
	}
	if result.Archive.Size > 0 {
		parts = append(parts, "archive="+formatCacheBytes(result.Archive.Size))
	}
	if result.Archive.WrittenBytes > 0 {
		parts = append(parts, "unpacked="+formatCacheBytes(result.Archive.WrittenBytes))
	}
	if result.Archive.WrittenEntries > 0 {
		parts = append(parts, fmt.Sprintf("entries=%d", result.Archive.WrittenEntries))
	}
	if result.Transfer.TransferSpeed > 0 {
		parts = append(parts, fmt.Sprintf("speed=%.2fMB/s", result.Transfer.TransferSpeed))
	}
	if result.Transfer.Backend != "" {
		parts = append(parts, "backend="+logValue(result.Transfer.Backend))
	}
	return strings.Join(parts, " ")
}

func formatCacheDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Round(time.Millisecond)
	if ms < time.Second {
		return fmt.Sprintf("%dms", ms.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}

func formatCacheBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	return strings.ReplaceAll(humanize.Bytes(uint64(n)), " ", "")
}

func displayScopes(scopes map[string]string, emptyLabel string) string {
	var parts []string
	for _, name := range []string{"pipeline", "branch", "build"} {
		if value, ok := scopes[name]; ok {
			parts = append(parts, name+"="+logValue(value))
		}
	}
	if len(parts) == 0 {
		return emptyLabel
	}
	return strings.Join(parts, ", ")
}

func logValue(value string) string {
	quoted := strconv.QuoteToGraphic(value)
	return quoted[1 : len(quoted)-1]
}
