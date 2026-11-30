package nativeruntime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func TestAfterToolInlineTrim2PrunesLargeOutputWithCCRRecovery(t *testing.T) {
	store, err := ccr.Open(":memory:")
	if err != nil {
		t.Fatalf("open ccr: %v", err)
	}
	defer store.Close()

	rt := New(store)
	rt.SetInlineTrimLevel("balanced")

	// Structured log output triggers maskWouldDiscardFacts=true, so default
	// opaque masking skips it; with inline trim-2 enabled, non-proxy hooks
	// still prune noisy log lines while preserving the error + CCR handle.
	var logs strings.Builder
	for i := 0; i < 140; i++ {
		fmt.Fprintf(&logs, "2026-04-01T10:00:%02dZ level=info worker=pool msg=\"heartbeat ok\" seq=%d\n", i%60, i)
	}
	logs.WriteString("2026-04-01T10:03:00Z level=error worker=pool msg=\"FATAL database timeout on replica-4\"\n")
	raw := []byte(logs.String())

	req := Request{
		Event:   Event{Type: "tool.after"},
		Session: Session{ID: "sess-trim2"},
		Agent:   Agent{ID: "cursor"},
		Tool: &Tool{
			Name:   "bash",
			Input:  []byte(`{"command":"cat replica.log"}`),
			Output: raw,
		},
	}
	resp, err := rt.afterTool(req, Response{}, true)
	if err != nil {
		t.Fatalf("afterTool: %v", err)
	}
	if resp.RecoveryRef == "" {
		t.Fatal("expected RecoveryRef to be set")
	}
	if resp.OutputReplacement == "" {
		t.Fatal("expected inline trim-2 OutputReplacement on large log output")
	}
	if len(resp.OutputReplacement) >= len(raw) {
		t.Fatalf("expected smaller output (< %d bytes), got %d bytes", len(raw), len(resp.OutputReplacement))
	}
	if !strings.Contains(resp.OutputReplacement, resp.RecoveryRef) {
		t.Fatalf("expected recovery handle %q in replacement", resp.RecoveryRef)
	}
	if !strings.Contains(resp.OutputReplacement, "replica-4") {
		t.Fatalf("expected critical error line preserved in replacement")
	}
}

func TestInlineTrimToolOutputSafetyGuards(t *testing.T) {
	// 1. Structured JSON must fail closed (never shredded into invalid JSON).
	var jb strings.Builder
	jb.WriteString("{\n  \"items\": [\n")
	for i := 0; i < 60; i++ {
		comma := ","
		if i == 59 {
			comma = ""
		}
		fmt.Fprintf(&jb, "    {\"id\": %d, \"status\": \"ok\", \"note\": \"record %d\"}%s\n", i, i, comma)
	}
	jb.WriteString("  ]\n}\n")
	if _, ok := InlineTrimToolOutput([]byte(jb.String()), "inspect items", "smart_max", "ccr://j1"); ok {
		t.Fatal("InlineTrimToolOutput must refuse structured JSON")
	}

	// 2. Binary / invalid UTF-8 must fail closed.
	bin := append([]byte(strings.Repeat("INFO ok line\n", 150)), 0xff, 0xfe, 0x00, 0x01)
	if _, ok := InlineTrimToolOutput(bin, "inspect output", "smart_max", "ccr://b1"); ok {
		t.Fatal("InlineTrimToolOutput must refuse invalid UTF-8")
	}

	// 3. Explicit vague/exhaustive queries must fail closed instead of being bypassed.
	logText := strings.Repeat("2026-10-11T03:00:00Z INFO heartbeat ok\n", 100) + "2026-10-11T03:02:00Z ERROR timeout\n"
	for _, q := range []string{"continue", "review the entire file line by line"} {
		if _, ok := InlineTrimToolOutput([]byte(logText), q, "balanced", "ccr://q1"); ok {
			t.Fatalf("InlineTrimToolOutput bypassed refusal for query %q", q)
		}
	}

	// 4. Trailing <system-reminder> must survive verbatim.
	rem := "\n<system-reminder>DO_NOT_DROP_HARNESS_RULE</system-reminder>"
	out, ok := InlineTrimToolOutput([]byte(logText+rem), "find timeout error", "smart_max", "ccr://r1")
	if !ok {
		t.Fatal("expected log + reminder to prune")
	}
	if !strings.Contains(out, "DO_NOT_DROP_HARNESS_RULE") {
		t.Fatalf("trailing <system-reminder> was dropped:\n%s", out)
	}
}
