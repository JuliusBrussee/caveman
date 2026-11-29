package providers_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
	"github.com/JuliusBrussee/caveman/proxy/providers/azureopenai"
	"github.com/JuliusBrussee/caveman/proxy/providers/bedrock"
	"github.com/JuliusBrussee/caveman/proxy/providers/gemini"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
	"github.com/JuliusBrussee/caveman/proxy/providers/openaicompat"
	"github.com/JuliusBrussee/caveman/proxy/providers/vertex"
)

type stabilizableAdapter interface {
	providers.Adapter
	ExtractStabilizable(body []byte, meta providers.RequestMetadata) ([]providers.RewritableBlock, func([][]byte) ([]byte, error), bool)
}

// TestProviderAdapterConformanceContract pins the shared invariants every
// stabilizing provider adapter must satisfy so new compression, cache, and
// catalog features work uniformly across every supported coding harness:
//  1. ExtractStabilizable distinguishes "tool_result" from "history" blocks.
//  2. Recovery tool outputs (caveman_retrieve) are never marked compressible.
//  3. ExtractToolCatalog + CanonicalizeToolCatalog is deterministic across
//     permutations and idempotent on repeated application.
func TestProviderAdapterConformanceContract(t *testing.T) {
	compat, err := openaicompat.NewNamed("groq", "https://api.groq.com/openai")
	if err != nil {
		t.Fatal(err)
	}
	bigTool := strings.Repeat("2026-11-28 INFO worker line with telemetry details\n", 25)
	bigUser := strings.Repeat("Please inspect the auth middleware and explain the error.\n", 20)

	cases := []struct {
		name           string
		adapter        providers.Adapter
		meta           providers.RequestMetadata
		body           []byte
		recoveryBody   []byte
		toolsPermA     []byte
		toolsPermB     []byte
		checkCanonical bool
	}{
		{
			name:    "anthropic",
			adapter: anthropic.New("https://api.anthropic.com"),
			meta:    providers.RequestMetadata{Provider: "anthropic", Endpoint: "/v1/messages", Model: "claude-sonnet-4-6"},
			body: mustMarshal(t, map[string]any{
				"model": "claude-sonnet-4-6",
				"messages": []map[string]any{
					{"role": "user", "content": []map[string]any{{"type": "text", "text": bigUser}}},
					{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_1", "name": "Bash", "input": map[string]any{"command": "ls"}}}},
					{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_1", "content": bigTool}}},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"model": "claude-sonnet-4-6",
				"messages": []map[string]any{
					{"role": "user", "content": "hi"},
					{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_r", "name": "mcp__plugin_caveman-wrap_caveman__caveman_retrieve", "input": map[string]any{"handle": "ccr_1"}}}},
					{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_r", "content": bigTool}}},
				},
			}),
			toolsPermA:     []byte(`{"model":"claude-sonnet-4-6","tools":[{"name":"Zed","input_schema":{"type":"object"}},{"name":"Alpha","input_schema":{"type":"object"}}],"messages":[]}`),
			toolsPermB:     []byte(`{"model":"claude-sonnet-4-6","tools":[{"name":"Alpha","input_schema":{"type":"object"}},{"name":"Zed","input_schema":{"type":"object"}}],"messages":[]}`),
			checkCanonical: true,
		},
		{
			name:    "openai_responses",
			adapter: openai.New("https://api.openai.com"),
			meta:    providers.RequestMetadata{Provider: "openai", Endpoint: "/v1/responses", Model: "gpt-5.4"},
			body: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"input": []map[string]any{
					{"role": "user", "content": bigUser},
					{"type": "function_call", "call_id": "c1", "name": "exec_command", "arguments": "{}"},
					{"type": "function_call_output", "call_id": "c1", "output": bigTool},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"input": []map[string]any{
					{"role": "user", "content": "hi"},
					{"type": "function_call", "call_id": "cr", "name": "caveman_retrieve", "arguments": "{}"},
					{"type": "function_call_output", "call_id": "cr", "output": bigTool},
				},
			}),
			toolsPermA:     []byte(`{"model":"gpt-5.4","tools":[{"type":"function","name":"Zed","parameters":{}},{"type":"function","name":"Alpha","parameters":{}}],"input":[]}`),
			toolsPermB:     []byte(`{"model":"gpt-5.4","tools":[{"type":"function","name":"Alpha","parameters":{}},{"type":"function","name":"Zed","parameters":{}}],"input":[]}`),
			checkCanonical: true,
		},
		{
			name:    "openai_chat",
			adapter: openai.New("https://api.openai.com"),
			meta:    providers.RequestMetadata{Provider: "openai", Endpoint: "/v1/chat/completions", Model: "gpt-5.4"},
			body: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"messages": []map[string]any{
					{"role": "user", "content": bigUser},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "bash", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "c1", "content": bigTool},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"messages": []map[string]any{
					{"role": "user", "content": "hi"},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "cr", "type": "function", "function": map[string]any{"name": "caveman_retrieve", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "cr", "content": bigTool},
				},
			}),
			toolsPermA:     []byte(`{"model":"gpt-5.4","tools":[{"type":"function","function":{"name":"Zed"}},{"type":"function","function":{"name":"Alpha"}}],"messages":[]}`),
			toolsPermB:     []byte(`{"model":"gpt-5.4","tools":[{"type":"function","function":{"name":"Alpha"}},{"type":"function","function":{"name":"Zed"}}],"messages":[]}`),
			checkCanonical: true,
		},
		{
			name:    "azure_openai",
			adapter: azureopenai.New("https://example.openai.azure.com"),
			meta:    providers.RequestMetadata{Provider: "azure_openai", Endpoint: "/azure/openai/deployments/prod/chat/completions", Model: "gpt-5.4"},
			body: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"messages": []map[string]any{
					{"role": "user", "content": bigUser},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "bash", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "c1", "content": bigTool},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"model": "gpt-5.4",
				"messages": []map[string]any{
					{"role": "user", "content": "hi"},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "cr", "type": "function", "function": map[string]any{"name": "caveman_retrieve", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "cr", "content": bigTool},
				},
			}),
		},
		{
			name:    "openai_compat",
			adapter: compat,
			meta:    providers.RequestMetadata{Provider: "openai_compatible", Endpoint: "/compat/groq/v1/chat/completions", Model: "llama-3"},
			body: mustMarshal(t, map[string]any{
				"model": "llama-3",
				"messages": []map[string]any{
					{"role": "user", "content": bigUser},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "c1", "type": "function", "function": map[string]any{"name": "bash", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "c1", "content": bigTool},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"model": "llama-3",
				"messages": []map[string]any{
					{"role": "user", "content": "hi"},
					{"role": "assistant", "tool_calls": []map[string]any{{"id": "cr", "type": "function", "function": map[string]any{"name": "caveman_retrieve", "arguments": "{}"}}}},
					{"role": "tool", "tool_call_id": "cr", "content": bigTool},
				},
			}),
		},
		{
			name:    "gemini",
			adapter: gemini.New("https://generativelanguage.googleapis.com"),
			meta:    providers.RequestMetadata{Provider: "gemini", Endpoint: "/v1beta/models/gemini-3.1-pro:generateContent", Model: "gemini-3.1-pro"},
			body: mustMarshal(t, map[string]any{
				"contents": []map[string]any{
					{"role": "user", "parts": []map[string]any{{"text": bigUser}}},
					{"role": "model", "parts": []map[string]any{{"functionCall": map[string]any{"name": "run_shell", "args": map[string]any{}}}}},
					{"role": "user", "parts": []map[string]any{{"functionResponse": map[string]any{"name": "run_shell", "response": map[string]any{"output": bigTool}}}}},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"contents": []map[string]any{
					{"role": "user", "parts": []map[string]any{{"text": "hi"}}},
					{"role": "model", "parts": []map[string]any{{"functionCall": map[string]any{"name": "caveman_retrieve", "args": map[string]any{}}}}},
					{"role": "user", "parts": []map[string]any{{"functionResponse": map[string]any{"name": "caveman_retrieve", "response": map[string]any{"output": bigTool}}}}},
				},
			}),
			toolsPermA:     []byte(`{"tools":[{"functionDeclarations":[{"name":"Zed"},{"name":"Alpha"}]}],"contents":[]}`),
			toolsPermB:     []byte(`{"tools":[{"functionDeclarations":[{"name":"Alpha"},{"name":"Zed"}]}],"contents":[]}`),
			checkCanonical: true,
		},
		{
			name:    "bedrock_converse",
			adapter: bedrock.New("https://bedrock-runtime.us-east-1.amazonaws.com"),
			meta:    providers.RequestMetadata{Provider: "bedrock", Endpoint: "/bedrock/model/anthropic.claude-sonnet-4-6-v1:0/converse", Model: "anthropic.claude-sonnet-4-6-v1:0"},
			body: mustMarshal(t, map[string]any{
				"messages": []map[string]any{
					{"role": "user", "content": []map[string]any{{"text": bigUser}}},
					{"role": "assistant", "content": []map[string]any{{"toolUse": map[string]any{"toolUseId": "tu_1", "name": "bash", "input": map[string]any{}}}}},
					{"role": "user", "content": []map[string]any{{"toolResult": map[string]any{"toolUseId": "tu_1", "content": []map[string]any{{"text": bigTool}}}}}},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"messages": []map[string]any{
					{"role": "user", "content": []map[string]any{{"text": "hi"}}},
					{"role": "assistant", "content": []map[string]any{{"toolUse": map[string]any{"toolUseId": "tu_r", "name": "caveman_retrieve", "input": map[string]any{}}}}},
					{"role": "user", "content": []map[string]any{{"toolResult": map[string]any{"toolUseId": "tu_r", "content": []map[string]any{{"text": bigTool}}}}}},
				},
			}),
			toolsPermA:     []byte(`{"toolConfig":{"tools":[{"toolSpec":{"name":"Zed"}},{"toolSpec":{"name":"Alpha"}}]},"messages":[]}`),
			toolsPermB:     []byte(`{"toolConfig":{"tools":[{"toolSpec":{"name":"Alpha"}},{"toolSpec":{"name":"Zed"}}]},"messages":[]}`),
			checkCanonical: true,
		},
		{
			name:    "vertex_gemini",
			adapter: vertex.New("https://us-central1-aiplatform.googleapis.com"),
			meta:    providers.RequestMetadata{Provider: "vertex", Endpoint: "/vertex/v1/projects/p/locations/us-central1/publishers/google/models/gemini-3.1-pro:generateContent", Model: "gemini-3.1-pro"},
			body: mustMarshal(t, map[string]any{
				"contents": []map[string]any{
					{"role": "user", "parts": []map[string]any{{"text": bigUser}}},
					{"role": "model", "parts": []map[string]any{{"functionCall": map[string]any{"name": "run_shell", "args": map[string]any{}}}}},
					{"role": "user", "parts": []map[string]any{{"functionResponse": map[string]any{"name": "run_shell", "response": map[string]any{"output": bigTool}}}}},
				},
			}),
			recoveryBody: mustMarshal(t, map[string]any{
				"contents": []map[string]any{
					{"role": "user", "parts": []map[string]any{{"text": "hi"}}},
					{"role": "model", "parts": []map[string]any{{"functionCall": map[string]any{"name": "caveman_retrieve", "args": map[string]any{}}}}},
					{"role": "user", "parts": []map[string]any{{"functionResponse": map[string]any{"name": "caveman_retrieve", "response": map[string]any{"output": bigTool}}}}},
				},
			}),
			toolsPermA:     []byte(`{"tools":[{"functionDeclarations":[{"name":"Zed"},{"name":"Alpha"}]}],"contents":[]}`),
			toolsPermB:     []byte(`{"tools":[{"functionDeclarations":[{"name":"Alpha"},{"name":"Zed"}]}],"contents":[]}`),
			checkCanonical: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stab, ok := tc.adapter.(stabilizableAdapter)
			if !ok {
				t.Fatalf("adapter %s must implement ExtractStabilizable", tc.name)
			}
			blocks, _, ok := stab.ExtractStabilizable(tc.body, tc.meta)
			if !ok || len(blocks) < 2 {
				t.Fatalf("ExtractStabilizable ok=%v blocks=%d, want >=2", ok, len(blocks))
			}
			sawHistory, sawTool := false, false
			for _, b := range blocks {
				switch b.Kind {
				case "history":
					sawHistory = true
				case "tool_result":
					sawTool = true
				}
			}
			if !sawHistory || !sawTool {
				t.Fatalf("want both history and tool_result kinds, got history=%v tool_result=%v", sawHistory, sawTool)
			}

			// Recovery tool output must never be returned as a live compressible tool_result.
			recBlocks, _, recOK := stab.ExtractStabilizable(tc.recoveryBody, tc.meta)
			if recOK {
				for _, b := range recBlocks {
					if b.Kind == "tool_result" && b.Live {
						t.Fatalf("recovery tool_result must never be marked live compressible")
					}
				}
			}

			if tc.checkCanonical {
				rawA, _, okA := providers.ExtractToolCatalog(tc.toolsPermA, tc.meta)
				rawB, _, okB := providers.ExtractToolCatalog(tc.toolsPermB, tc.meta)
				if !okA || !okB {
					t.Fatalf("ExtractToolCatalog failed: okA=%v okB=%v", okA, okB)
				}
				canA, _ := providers.CanonicalizeToolCatalog(rawA, tc.meta)
				if canA == nil {
					canA = rawA
				}
				canB, _ := providers.CanonicalizeToolCatalog(rawB, tc.meta)
				if canB == nil {
					canB = rawB
				}
				if !bytes.Equal(canA, canB) {
					t.Fatalf("CanonicalizeToolCatalog diverged across permutations:\nA: %s\nB: %s", canA, canB)
				}
				if _, changedAgain := providers.CanonicalizeToolCatalog(canA, tc.meta); changedAgain {
					t.Fatalf("CanonicalizeToolCatalog is not idempotent: %s", canA)
				}
			}
		})
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
