package anthropic

import (
	"encoding/json"
	"strings"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/jsonsplice"
)

// ClearThinkingOptimizerID enables opt-in Anthropic server-side thinking-block
// clearing (`clear_thinking_20251015`) on direct PAYG `/v1/messages` requests
// carrying extended thinking. Default OFF; enable via
// `optimizers.anthropic-clear-thinking: true`, `CAVEMAN_CLEAR_THINKING=1`, or
// `savings_profile: max`.
const ClearThinkingOptimizerID = "anthropic-clear-thinking"

// ContextManagementBeta is the Anthropic beta header required when
// `context_management` edits are injected on `/v1/messages`.
const ContextManagementBeta = "context-management-2025-06-27"

const clearThinkingValueJSON = `{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":2}}]}`

func clearThinkingEligibleEndpoint(meta providers.RequestMetadata) bool {
	if meta.Provider != "anthropic" {
		return false
	}
	ep := strings.ToLower(strings.TrimSpace(meta.Endpoint))
	if ep == "" || strings.Contains(ep, "count_tokens") || strings.Contains(ep, "counttokens") || strings.Contains(ep, "count-tokens") {
		return false
	}
	return ep == "/v1/messages" || ep == "/anthropic/v1/messages"
}

// applyClearThinking injects `context_management` with `clear_thinking_20251015`
// (retaining the 2 most recent thinking turns) using byte-preserving JSON splice.
// Fails closed if the caller already supplies `context_management`, if `thinking`
// is absent or explicitly disabled, or if the splice produces invalid JSON.
func applyClearThinking(raw []byte, decoded map[string]any) ([]byte, bool) {
	if decoded == nil {
		return nil, false
	}
	if _, already := decoded["context_management"]; already {
		return nil, false
	}
	th, ok := decoded["thinking"].(map[string]any)
	if !ok {
		return nil, false
	}
	kind, _ := th["type"].(string)
	if kind == "" || strings.EqualFold(strings.TrimSpace(kind), "disabled") {
		return nil, false
	}
	root, ok := jsonsplice.Root(raw)
	if !ok {
		return nil, false
	}
	out, err := jsonsplice.AppendObjectFields(raw, root,
		jsonsplice.FieldInsertion{Name: "context_management", Value: []byte(clearThinkingValueJSON)},
	)
	if err != nil || len(out) == 0 || !json.Valid(out) {
		return nil, false
	}
	return out, true
}
