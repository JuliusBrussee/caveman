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
