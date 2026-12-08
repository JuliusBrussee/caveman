package gateway

import (
	"encoding/json"
	"strings"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/proxy/providers"
)

// Skip reasons recorded when a request is compression-eligible but
// compression_tokens_before stays 0 (issue #1626). These distinguish "nothing
// to trim" from a deliberate gate.
const (
	SkipRecoveryToolAbsent = "recovery_tool_absent"
	SkipPagedView          = "paged_view"
	SkipDuplicateResult    = "duplicate_result"
	SkipBelowFloor         = "below_floor"
)

// defaultCompressionFloorBytes matches providers/*/content_compress.go
// minCompressBlockBytes and trim-2 MinChars: smaller tool results are not
// compression candidates.
const defaultCompressionFloorBytes = 512

// requestDeclaresRecoveryTool reports that this request's tools[] (or Codex
// additional_tools) names a caveman retrieve tool the agent can actually call,
// including bare caveman_retrieve (OMP essential custom tool) and the OMP MCP
// spelling mcp__caveman_retrieve.
func requestDeclaresRecoveryTool(body []byte) bool {
	return requestToolMatches(body, providers.IsRecoveryToolName)
}

type compressionSkipAcc struct {
	recoveryAbsent bool
	paged          bool
	duplicate      bool
	belowFloor     bool
}

func (s compressionSkipAcc) String() string {
	var reasons []string
	if s.recoveryAbsent {
		reasons = append(reasons, SkipRecoveryToolAbsent)
	}
	if s.paged {
		reasons = append(reasons, SkipPagedView)
	}
	if s.duplicate {
		reasons = append(reasons, SkipDuplicateResult)
	}
	if s.belowFloor {
		reasons = append(reasons, SkipBelowFloor)
	}
	return strings.Join(reasons, ",")
}

// toolResultsBelowFloor reports whether the request carries tool-result
// payloads and whether every one of them is under the compression floor.
// Used when extractRewritable yielded no candidates because they were all
// too small — otherwise b=0 looks like "nothing to trim".
func toolResultsBelowFloor(body []byte) (hasToolResult, allBelow bool) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return false, false
	}
	var sizes []int
	if messages, ok := root["messages"].([]any); ok {
		for _, item := range messages {
			msg, _ := item.(map[string]any)
			if msg == nil {
				continue
			}
			role, _ := msg["role"].(string)
			if role != "tool" {
				continue
			}
			if n, ok := payloadSize(msg["content"]); ok {
				sizes = append(sizes, n)
			}
		}
	}
	if input, ok := root["input"].([]any); ok {
		for _, item := range input {
			obj, _ := item.(map[string]any)
			if obj == nil {
				continue
			}
			typ, _ := obj["type"].(string)
			if typ != "function_call_output" && typ != "custom_tool_call_output" {
				continue
			}
			if n, ok := payloadSize(obj["output"]); ok {
				sizes = append(sizes, n)
			}
		}
	}
	if len(sizes) == 0 {
		return false, false
	}
	for _, n := range sizes {
		if n >= defaultCompressionFloorBytes {
			return true, false
		}
	}
	return true, true
}

func payloadSize(v any) (int, bool) {
	switch t := v.(type) {
	case string:
		return len(t), true
	case []any:
		n := 0
		found := false
		for _, part := range t {
			obj, _ := part.(map[string]any)
			if obj == nil {
				continue
			}
			if s, ok := obj["text"].(string); ok {
				n += len(s)
				found = true
			}
		}
		return n, found
	default:
		return 0, false
	}
}

// isPagedToolResult is the gateway wrapper around engine.IsPagedToolView.
func isPagedToolResult(content []byte) bool {
	return engine.IsPagedToolView(content)
}
