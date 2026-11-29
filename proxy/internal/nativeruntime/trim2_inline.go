package nativeruntime

import (
	"fmt"
	"os"
	"strings"

	"github.com/JuliusBrussee/caveman/engine/trim2"
)

const minInlineTrimBytes = 1536

// SetInlineTrimLevel enables pure-Go trim-2 birth pruning on PostToolUse
// outputs for non-proxy native hook surfaces (e.g. Cursor, Claude Code hooks,
// Codex hooks, OpenCode native, Pi). Valid levels: "conservative", "balanced",
// "aggressive", "max" ("" or "off" disables inline trim-2).
func (r *Runtime) SetInlineTrimLevel(level string) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "conservative", "balanced", "smart_max", "aggressive", "max":
		r.inlineTrimLevel = strings.ToLower(strings.TrimSpace(level))
	default:
		r.inlineTrimLevel = ""
	}
}

func (r *Runtime) effectiveInlineTrimLevel() string {
	if r != nil && r.inlineTrimLevel != "" {
		return r.inlineTrimLevel
	}
	envLevel := strings.ToLower(strings.TrimSpace(os.Getenv("CAVEMAN_NATIVE_TRIM_LEVEL")))
	switch envLevel {
	case "conservative", "balanced", "smart_max", "aggressive", "max":
		return envLevel
	default:
		return ""
	}
}

// InlineTrimToolOutput prunes a large PostToolUse payload with embedded pure-Go
// trim-2 after its full verbatim bytes have been archived in CCR, appending the
// exact recovery handle so the agent can fetch any elided lines in one call.
func InlineTrimToolOutput(output []byte, query, level, recoveryRef string) (string, bool) {
	if len(output) < minInlineTrimBytes || level == "" || recoveryRef == "" {
		return "", false
	}
	effectiveQuery := strings.TrimSpace(query)
	if effectiveQuery == "" {
		effectiveQuery = "error failure warning summary result"
	} else {
		effectiveQuery += " error failure warning"
	}
	tr := trim2.Compress(string(output), effectiveQuery, trim2.Options{Point: level})
	if tr.Unchanged || len(tr.Output) == 0 {
		return "", false
	}
	footer := fmt.Sprintf(
		"\n[caveman: pruned via trim-2 (%d -> %d bytes) — call caveman_retrieve with recovery_handle=%q for full verbatim bytes]",
		len(output), len(tr.Output), recoveryRef,
	)
	candidate := tr.Output + footer
	if len(candidate) >= len(output) {
		return "", false
	}
	return candidate, true
}
