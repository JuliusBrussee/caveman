package bedrock

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/providers"
)

func TestBedrockConverseExtractStabilizableAndRecoveryExemption(t *testing.T) {
	adapter := Adapter{}
	meta := providers.RequestMetadata{
		Provider: "bedrock",
		Endpoint: "/bedrock/model/anthropic.claude-sonnet-4-6-v1:0/converse",
		Model:    "anthropic.claude-sonnet-4-6-v1:0",
	}
	bigTool := strings.Repeat("2026-04-01 INFO worker tick status=ok\n", 30)
	bigUser := strings.Repeat("Inspect the failing handler and summarize.\n", 20)

	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "user", "content": []map[string]any{{"text": bigUser}}},
			{"role": "assistant", "content": []map[string]any{
				{"toolUse": map[string]any{"toolUseId": "tu_1", "name": "bash", "input": map[string]any{"cmd": "ls"}}},
				{"toolUse": map[string]any{"toolUseId": "tu_rec", "name": "caveman_retrieve", "input": map[string]any{"handle": "ccr_1"}}},
			}},
			{"role": "user", "content": []map[string]any{
				{"toolResult": map[string]any{"toolUseId": "tu_1", "content": []map[string]any{{"text": bigTool}}}},
				{"toolResult": map[string]any{"toolUseId": "tu_rec", "content": []map[string]any{{"text": bigTool}}}},
			}},
		},
	})

	blocks, reassemble, ok := adapter.ExtractStabilizable(body, meta)
	if !ok {
		t.Fatal("expected ExtractStabilizable ok=true for Bedrock Converse")
	}
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks (want 2: frozen history + live non-recovery tool_result; recovery toolResult must be exempt)", len(blocks))
	}
	if blocks[0].Kind != "history" || blocks[0].Live {
		t.Fatalf("block 0 = {kind:%s live:%v}, want history/frozen", blocks[0].Kind, blocks[0].Live)
	}
	if blocks[1].Kind != "tool_result" || !blocks[1].Live {
		t.Fatalf("block 1 = {kind:%s live:%v}, want tool_result/live", blocks[1].Kind, blocks[1].Live)
	}

	spliced, err := reassemble([][]byte{nil, []byte("compressed-output")})
	if err != nil || !json.Valid(spliced) {
		t.Fatalf("reassemble failed: err=%v valid=%v", err, json.Valid(spliced))
	}
	if !strings.Contains(string(spliced), "compressed-output") {
		t.Fatalf("reassembled body missing replacement")
	}
}
