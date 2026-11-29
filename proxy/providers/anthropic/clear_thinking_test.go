package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/providers"
)

func TestClearThinkingInjectsWhenThinkingEnabled(t *testing.T) {
	adapter := New("https://api.anthropic.com")
	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048},"messages":[{"role":"user","content":"debug auth"}]}`)
	meta := providers.RequestMetadata{Provider: "anthropic", Endpoint: "/v1/messages", Model: "claude-sonnet-4-6"}
	policy := providers.TransformPolicy{
		RuntimeMode: "compress",
		AuthMode:    "payg",
		Optimizers:  map[string]bool{ClearThinkingOptimizerID: true},
	}

	res, err := adapter.ApplyProviderNativeTransforms(context.Background(), bytes.NewReader(body), meta, policy)
	if err != nil {
		t.Fatalf("ApplyProviderNativeTransforms: %v", err)
	}
	if len(res.OptimizerIDs) != 1 || res.OptimizerIDs[0] != ClearThinkingOptimizerID {
		t.Fatalf("OptimizerIDs = %v, want [%s]", res.OptimizerIDs, ClearThinkingOptimizerID)
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	cm, ok := parsed["context_management"].(map[string]any)
	if !ok {
		t.Fatalf("missing context_management in %s", string(res.Body))
	}
	edits, _ := cm["edits"].([]any)
	if len(edits) != 1 {
		t.Fatalf("edits = %v, want 1", edits)
	}
	edit0, _ := edits[0].(map[string]any)
	if edit0["type"] != "clear_thinking_20251015" {
		t.Fatalf("edit type = %v, want clear_thinking_20251015", edit0["type"])
	}
}

func TestClearThinkingSkipsDisabledCallerManagedAndNonMessages(t *testing.T) {
	adapter := New("https://api.anthropic.com")
	policy := providers.TransformPolicy{
		RuntimeMode: "compress",
		AuthMode:    "payg",
		Optimizers:  map[string]bool{ClearThinkingOptimizerID: true},
	}
	meta := providers.RequestMetadata{Provider: "anthropic", Endpoint: "/v1/messages"}

	cases := map[string]struct {
		meta providers.RequestMetadata
		body string
	}{
		"no thinking":     {meta, `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`},
		"disabled":        {meta, `{"model":"claude-sonnet-4-6","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`},
		"caller managed":  {meta, `{"model":"claude-sonnet-4-6","thinking":{"type":"enabled","budget_tokens":1024},"context_management":{"edits":[]},"messages":[{"role":"user","content":"hi"}]}`},
		"count_tokens":    {providers.RequestMetadata{Provider: "anthropic", Endpoint: "/v1/messages/count_tokens"}, `{"model":"claude-sonnet-4-6","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`},
		"non-anthropic":   {providers.RequestMetadata{Provider: "vertex", Endpoint: "/v1/projects/p/locations/u/publishers/anthropic/models/claude:rawPredict"}, `{"model":"claude-sonnet-4-6","thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := adapter.ApplyProviderNativeTransforms(context.Background(), bytes.NewReader([]byte(tc.body)), tc.meta, policy)
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if !bytes.Equal(res.Body, []byte(tc.body)) || len(res.OptimizerIDs) != 0 {
				t.Fatalf("expected passthrough, got ids=%v body=%s", res.OptimizerIDs, string(res.Body))
			}
		})
	}
}
