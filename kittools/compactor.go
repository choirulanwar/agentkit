// Package kittools holds agentkit's built-in tools and the
// tool-output compactor every tool result passes through before it
// enters the model's context (Bab 6.5).
package kittools

import (
	"fmt"
	"regexp"
	"strings"
)

// Documented size constants for the compactor (Bab 6.5). Outputs
// larger than the per-type cap are truncated in the middle with an
// explicit marker — never silently.
const (
	// MaxToolOutputBytes caps any single string field of a tool result.
	MaxToolOutputBytes = 16384
	// MaxBashOutputBytes caps bash stdout/stderr fields (noisier).
	MaxBashOutputBytes = 8192
	// TruncationMarker is embedded where content was omitted.
	TruncationMarker = "\n... [agentkit compactor: %d bytes omitted] ...\n"
)

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?token|auth[_-]?token|password|passwd|secret)\s*[:=]\s*[^\s"']+`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-+/=]+`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
}

// RedactSecrets replaces known secret shapes with a marker.
func RedactSecrets(s string) string {
	for _, re := range secretPatterns {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			if i := strings.IndexAny(m, ":="); i >= 0 && !strings.Contains(strings.ToLower(m), "bearer") {
				return m[:i+1] + " ***REDACTED***"
			}
			return "***REDACTED***"
		})
	}
	return s
}

// Compact applies the compactor pipeline to one tool result:
// secret redaction, consecutive-duplicate line collapsing, and
// per-type size caps with explicit truncation markers.
func Compact(toolName string, result map[string]any) map[string]any {
	if result == nil {
		return nil
	}
	cap := MaxToolOutputBytes
	if toolName == "bash" {
		cap = MaxBashOutputBytes
	}
	out := make(map[string]any, len(result))
	for k, v := range result {
		out[k] = compactValue(v, cap)
	}
	return out
}

func compactValue(v any, cap int) any {
	switch t := v.(type) {
	case string:
		return compactString(t, cap)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			out[k] = compactValue(vv, cap)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			out[i] = compactValue(vv, cap)
		}
		return out
	default:
		return v
	}
}

func compactString(s string, cap int) string {
	s = RedactSecrets(s)
	s = dedupeLines(s)
	if len(s) <= cap {
		return s
	}
	omit := len(s) - cap
	head := cap / 2
	tail := cap - head
	return s[:head] + fmt.Sprintf(TruncationMarker, omit) + s[len(s)-tail:]
}

// dedupeLines collapses runs of identical consecutive lines into
// one line with a repeat count suffix.
func dedupeLines(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	var prev string
	count := 0
	flush := func() {
		if count == 0 {
			return
		}
		if count > 1 {
			out = append(out, fmt.Sprintf("%s (×%d)", prev, count))
		} else {
			out = append(out, prev)
		}
	}
	for _, ln := range lines {
		if count > 0 && ln == prev {
			count++
			continue
		}
		flush()
		prev, count = ln, 1
	}
	flush()
	return strings.Join(out, "\n")
}
