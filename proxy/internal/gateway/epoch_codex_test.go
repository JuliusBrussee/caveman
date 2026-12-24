package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func agedCodexOutputs(t *testing.T, wire []byte) []string {
	t.Helper()
	var value any
	if err := json.Unmarshal(wire, &value); err != nil {
		t.Fatalf("invalid Codex JSON: %v\n%s", err, wire)
	}
	var outputs []string
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if output, ok := value["output"].(string); ok {
				if _, ok := value["exit_code"]; ok {
					outputs = append(outputs, output)
				}
			}
			if value["status"] == "fulfilled" {
				walk(value["value"])
			}
		case []any:
			for _, entry := range value {
				walk(entry)
			}
		}
	}
	walk(value)
	return outputs
}

func TestAgedCompactionCodexJSONResults(t *testing.T) {
	codexLog := func(worker int) string {
		var b strings.Builder
		for i := 1; i <= 400; i++ {
			fmt.Fprintf(&b, "INFO worker %d ok line %d\n", worker, i)
		}
		fmt.Fprintf(&b, "ERROR worker %d failed: connection refused\n", worker)
		return b.String()
	}
	bare := func(worker int) map[string]any {
		return map[string]any{
			"chunk_id":   fmt.Sprintf("%06x", worker+1),
			"exit_code":  0,
			"output":     codexLog(worker),
			"session_id": "session-7",
		}
	}
	settled := func(worker int) map[string]any {
		return map[string]any{"status": "fulfilled", "value": bare(worker)}
	}

	shapes := map[string]any{
		"bare result":   bare(1),
		"settled entry": settled(1),
		"settled array": []any{
			settled(1),
			map[string]any{"status": "rejected", "reason": "keep this metadata"},
			settled(2),
		},
	}
	for name, shape := range shapes {
		t.Run(name, func(t *testing.T) {
			wire, err := json.Marshal(shape)
			if err != nil {
				t.Fatal(err)
			}
			before := agedCodexOutputs(t, wire)
			out, _, ok := compactAgedToolBlock(wire, wire, "", false, false, "ccr_aged_json", nil)
			if !ok {
				t.Fatal("aged Codex JSON result was not compacted")
			}
			if !json.Valid(out) {
				t.Fatalf("compaction invalidated the Codex envelope: %s", out)
			}
			after := agedCodexOutputs(t, out)
			if len(after) != len(before) {
				t.Fatalf("output count changed: before=%d after=%d", len(before), len(after))
			}
			for i := range after {
				if after[i] == before[i] {
					t.Errorf("output %d was not compacted", i)
				}
				for _, want := range []string{"aged tool output compacted", "ERROR worker", "<<ccr:ccr_aged_json>>"} {
					if !strings.Contains(after[i], want) {
						t.Errorf("output %d lost %q", i, want)
					}
				}
			}
			for _, metadata := range []string{`"exit_code":0`, `"session_id":"session-7"`, `"status":"rejected"`, `"reason":"keep this metadata"`} {
				if name == "settled array" || !strings.Contains(metadata, "rejected") && !strings.Contains(metadata, "reason") {
					if !strings.Contains(string(out), metadata) {
						t.Errorf("envelope lost metadata %s", metadata)
					}
				}
			}
		})
	}

	short, _ := json.Marshal(map[string]any{"exit_code": 0, "output": "short"})
	if out, _, ok := compactAgedToolBlock(short, short, "", false, false, "ccr_aged_json", nil); ok {
		t.Fatalf("short output must stay unchanged, got %s", out)
	}
	malformed := []byte(`{"exit_code":0,"output":"unterminated`)
	if out, _, ok := compactAgedToolBlock(malformed, malformed, "", false, false, "ccr_aged_json", nil); ok {
		t.Fatalf("malformed JSON must stay unchanged, got %s", out)
	}
}
