package nativeruntime

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/trim2"
)

const minInlineTrimBytes = 1536

var inlineDetectEngine = engine.New(nil, nil)

// SetInlineTrimLevel enables pure-Go trim-2 birth pruning on PostToolUse
// outputs for non-proxy native hook surfaces (e.g. Cursor, Claude Code hooks,
// Codex hooks, OpenCode native, Pi). Valid levels: "conservative", "balanced",
// "smart_max", "aggressive", "max" ("" or "off" disables inline trim-2).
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
// Fails closed on binary/non-UTF-8 payloads, standalone <system-reminder>
// envelopes, exhaustive/vague explicit queries, and structured JSON/tabular/HTML
// payloads that line pruning would corrupt.
func InlineTrimToolOutput(output []byte, query, level, recoveryRef string) (string, bool) {
	if len(output) < minInlineTrimBytes || level == "" || recoveryRef == "" {
		return "", false
	}
	if !utf8.Valid(output) {
		return "", false
	}
	dc := engine.ExtractDedupComponents(output)
	if dc.SkipDedup {
		return "", false
	}
	body := output
	if len(dc.TrailingReminder) > 0 && bytes.HasSuffix(output, dc.TrailingReminder) {
		body = output[:len(output)-len(dc.TrailingReminder)]
	}
	if len(body) < minInlineTrimBytes {
		return "", false
	}
	// Never shred structured JSON, tabular CSV/TSV, or HTML payloads with line dropping.
	switch inlineDetectEngine.Detect(body) {
	case engine.TypeJSON, engine.TypeTabular, engine.TypeHTML:
		return "", false
	}
	q := strings.TrimSpace(query)
	var effectiveQuery string
	if q == "" {
		effectiveQuery = "error failure warning summary result"
	} else {
		// Honor exhaustive / vague refusal on explicit queries so callers cannot
		// bypass fail-closed guards with "continue" or "review entire file".
		if trim2.ShouldRefuseQuery(q, level) {
			return "", false
		}
		effectiveQuery = q + " error failure warning"
	}
	tr := trim2.Compress(string(body), effectiveQuery, trim2.Options{Point: level})
	if tr.Unchanged || len(tr.Output) == 0 {
		return "", false
	}
	footer := fmt.Sprintf(
		"\n[caveman: pruned via trim-2 (%d -> %d bytes) — call caveman_retrieve with recovery_handle=%q for full verbatim bytes]",
		len(output), len(tr.Output), recoveryRef,
	)
	candidate := slices.Concat([]byte(tr.Output), dc.TrailingReminder, []byte(footer))
	if len(candidate) >= len(output) {
		return "", false
	}
	return string(candidate), true
}
