package anthropic

import (
	"encoding/json"
	"testing"
)

func TestApplySplitStatic1hTTL(t *testing.T) {
	body := []byte(`{
		"model": "claude-sonnet-4-6",
		"tools": [
			{"name": "Read", "input_schema": {"type": "object"}},
			{"name": "Bash", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral"}}
		],
		"system": [
			{"type": "text", "text": "You are a coding assistant.", "cache_control": {"type": "ephemeral"}}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "hello", "cache_control": {"type": "ephemeral"}}]}
		]
	}`)

	out, ok := ApplySplitStatic1hTTL(body)
	if !ok {
		t.Fatal("expected ApplySplitStatic1hTTL to upgrade static head markers")
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	tools := doc["tools"].([]any)
	toolCC := tools[1].(map[string]any)["cache_control"].(map[string]any)
	if toolCC["ttl"] != "1h" {
		t.Fatalf("tools cache_control ttl = %v, want 1h", toolCC["ttl"])
	}
	sys := doc["system"].([]any)
	sysCC := sys[0].(map[string]any)["cache_control"].(map[string]any)
	if sysCC["ttl"] != "1h" {
		t.Fatalf("system cache_control ttl = %v, want 1h", sysCC["ttl"])
	}
	msgs := doc["messages"].([]any)
	msgContent := msgs[0].(map[string]any)["content"].([]any)
	msgCC := msgContent[0].(map[string]any)["cache_control"].(map[string]any)
	if _, hasTTL := msgCC["ttl"]; hasTTL {
		t.Fatalf("messages cache_control must stay 5m (no ttl), got %v", msgCC)
	}

	// Idempotent: second call must return ok=false (already carries ttl: 1h).
	if _, ok := ApplySplitStatic1hTTL(out); ok {
		t.Fatal("expected second ApplySplitStatic1hTTL call to be a no-op")
	}
}
