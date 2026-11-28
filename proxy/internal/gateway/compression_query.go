package gateway

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// maxCompressionQueryBytes bounds relevance-scoring work. Query context never
// leaves the request path or enters telemetry; the cap only prevents one enormous
// user message from turning BM25 tokenization into unbounded hot-path work.
const maxCompressionQueryBytes = 16 << 10

// extractCompressionQuery returns the latest human text from a provider request.
// Tool results are deliberately skipped: they are the payload being compressed,
// not the question that decides which rows matter. Malformed or unknown shapes
// return empty, preserving the historical query-agnostic compressor behavior.
func extractCompressionQuery(provider, endpoint string, body []byte) string {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return ""
	}

	switch provider {
	case "openai", "azure_openai", "openai_compatible":
		if strings.Contains(strings.ToLower(endpoint), "responses") {
			return latestOpenAIResponsesQuery(root["input"])
		}
		return latestMessageQuery(root["messages"], map[string]bool{
			"text": true, "input_text": true,
		})
	case "anthropic":
		return latestMessageQuery(root["messages"], map[string]bool{"text": true})
	case "gemini":
		return latestGeminiQuery(root["contents"])
	default:
		return ""
	}
}

func latestOpenAIResponsesQuery(input any) string {
	if text, ok := input.(string); ok {
		return normalizeCompressionQuery(text)
	}
	return latestMessageQuery(input, map[string]bool{
		"text": true, "input_text": true,
	})
}

func latestMessageQuery(raw any, allowedBlockTypes map[string]bool) string {
	messages, _ := raw.([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		message, _ := messages[i].(map[string]any)
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		if query := compressionText(message["content"], allowedBlockTypes); query != "" {
			return query
		}
	}
	return ""
}

func compressionText(raw any, allowedBlockTypes map[string]bool) string {
	if text, ok := raw.(string); ok {
		return normalizeCompressionQuery(text)
	}
	blocks, _ := raw.([]any)
	for _, rawBlock := range blocks {
		block, _ := rawBlock.(map[string]any)
		blockType, _ := block["type"].(string)
		if !allowedBlockTypes[blockType] {
			continue
		}
		text, _ := block["text"].(string)
		if query := normalizeCompressionQuery(text); query != "" {
			return query
		}
	}
	return ""
}

func latestGeminiQuery(raw any) string {
	contents, _ := raw.([]any)
	for i := len(contents) - 1; i >= 0; i-- {
		content, _ := contents[i].(map[string]any)
		if role, _ := content["role"].(string); role != "user" {
			continue
		}
		parts, _ := content["parts"].([]any)
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			text, _ := part["text"].(string)
			if query := normalizeCompressionQuery(text); query != "" {
				return query
			}
		}
	}
	return ""
}

func normalizeCompressionQuery(query string) string {
	query = strings.TrimSpace(query)
	if len(query) <= maxCompressionQueryBytes {
		return query
	}
	end := maxCompressionQueryBytes
	for end > 0 && !utf8.ValidString(query[:end]) {
		end--
	}
	return query[:end]
}

// extractRichCompressionQuery returns both the latest human ask (userQuery)
// and an enriched query (richQuery) that prepends the latest assistant intent
// and tool-call metadata (tool names, file paths, search patterns, commands,
// queries — never tool results) before userQuery. Keeping userQuery at the tail
// ensures trailing-window and exhaustive-query checks still inspect the user's
// exact ask while multi-turn tool loops gain path/symbol focus.
func extractRichCompressionQuery(provider, endpoint string, body []byte) (userQuery, richQuery string) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return "", ""
	}
	var assistantCtx string
	switch provider {
	case "openai", "azure_openai", "openai_compatible":
		if strings.Contains(strings.ToLower(endpoint), "responses") {
			userQuery = latestOpenAIResponsesQuery(root["input"])
			assistantCtx = latestOpenAIResponsesToolIntent(root["input"])
		} else {
			userQuery = latestMessageQuery(root["messages"], map[string]bool{
				"text": true, "input_text": true,
			})
			assistantCtx = latestChatAssistantIntent(root["messages"])
		}
	case "anthropic":
		userQuery = latestMessageQuery(root["messages"], map[string]bool{"text": true})
		assistantCtx = latestAnthropicAssistantIntent(root["messages"])
	case "gemini":
		userQuery = latestGeminiQuery(root["contents"])
		assistantCtx = latestGeminiModelIntent(root["contents"])
	default:
		return "", ""
	}
	if assistantCtx == "" {
		return userQuery, userQuery
	}
	if userQuery == "" {
		return "", normalizeCompressionQuery(assistantCtx)
	}
	return userQuery, normalizeCompressionQuery(assistantCtx + "\n" + userQuery)
}

var richToolArgKeys = []string{"file_path", "path", "pattern", "command", "query", "glob", "symbol", "url", "target", "filename"}

func appendToolArgsSummary(b *strings.Builder, args map[string]any) {
	for _, k := range richToolArgKeys {
		v, ok := args[k].(string)
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if len(v) > 200 {
			v = v[:200]
		}
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
	}
}

func latestAnthropicAssistantIntent(raw any) string {
	messages, _ := raw.([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		msg, _ := messages[i].(map[string]any)
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		var b strings.Builder
		if txt, ok := msg["content"].(string); ok {
			if t := strings.TrimSpace(txt); t != "" {
				if len(t) > 400 {
					t = t[len(t)-400:]
				}
				b.WriteString(t)
			}
		} else if blocks, ok := msg["content"].([]any); ok {
			for _, rawBlock := range blocks {
				blk, _ := rawBlock.(map[string]any)
				switch blk["type"] {
				case "text":
					if t, _ := blk["text"].(string); strings.TrimSpace(t) != "" {
						t = strings.TrimSpace(t)
						if len(t) > 300 {
							t = t[len(t)-300:]
						}
						if b.Len() > 0 {
							b.WriteByte('\n')
						}
						b.WriteString(t)
					}
				case "tool_use":
					if name, _ := blk["name"].(string); name != "" {
						if b.Len() > 0 {
							b.WriteByte('\n')
						}
						b.WriteString(name)
						if input, ok := blk["input"].(map[string]any); ok {
							appendToolArgsSummary(&b, input)
						}
					}
				}
			}
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			return s
		}
	}
	return ""
}

func latestChatAssistantIntent(raw any) string {
	messages, _ := raw.([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		msg, _ := messages[i].(map[string]any)
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		var b strings.Builder
		if txt, _ := msg["content"].(string); strings.TrimSpace(txt) != "" {
			t := strings.TrimSpace(txt)
			if len(t) > 300 {
				t = t[len(t)-300:]
			}
			b.WriteString(t)
		}
		if tcs, ok := msg["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc, _ := rawTC.(map[string]any)
				fn, _ := tc["function"].(map[string]any)
				if name, _ := fn["name"].(string); name != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(name)
					if argStr, _ := fn["arguments"].(string); argStr != "" {
						var parsed map[string]any
						if json.Unmarshal([]byte(argStr), &parsed) == nil {
							appendToolArgsSummary(&b, parsed)
						}
					}
				}
			}
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			return s
		}
	}
	return ""
}

func latestOpenAIResponsesToolIntent(raw any) string {
	items, _ := raw.([]any)
	var b strings.Builder
	count := 0
	for i := len(items) - 1; i >= 0 && count < 3; i-- {
		item, _ := items[i].(map[string]any)
		if t, _ := item["type"].(string); t == "function_call" {
			if name, _ := item["name"].(string); name != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(name)
				if argStr, _ := item["arguments"].(string); argStr != "" {
					var parsed map[string]any
					if json.Unmarshal([]byte(argStr), &parsed) == nil {
						appendToolArgsSummary(&b, parsed)
					}
				}
				count++
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func latestGeminiModelIntent(raw any) string {
	contents, _ := raw.([]any)
	for i := len(contents) - 1; i >= 0; i-- {
		content, _ := contents[i].(map[string]any)
		if role, _ := content["role"].(string); role != "model" {
			continue
		}
		var b strings.Builder
		parts, _ := content["parts"].([]any)
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			if fc, ok := part["functionCall"].(map[string]any); ok {
				if name, _ := fc["name"].(string); name != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(name)
					if args, ok := fc["args"].(map[string]any); ok {
						appendToolArgsSummary(&b, args)
					}
				}
			}
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			return s
		}
	}
	return ""
}
