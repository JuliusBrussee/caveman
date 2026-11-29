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

// maxAssistantIntentBytes bounds assistant tool-call metadata prepended before
// the user's ask in extractRichCompressionQuery so tool hints never crowd out
// the trailing human instruction.
const maxAssistantIntentBytes = 2048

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

// normalizeCompressionQuery bounds a user query to maxCompressionQueryBytes by
// retaining its TRAILING suffix on a valid UTF-8 boundary, so long user prompts
// never lose their final instruction ("review the entire file line by line").
func normalizeCompressionQuery(query string) string {
	query = strings.TrimSpace(query)
	if len(query) <= maxCompressionQueryBytes {
		return query
	}
	return tailUTF8(query, maxCompressionQueryBytes)
}

func headUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end]
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// extractRichCompressionQuery returns both the latest human ask (userQuery)
// and an enriched query (richQuery) that prepends the latest assistant intent
// and tool-call metadata (tool names, file paths, search patterns, commands,
// queries — never tool results) before userQuery. The budget reserves space for
// userQuery's trailing suffix first so assistant metadata never truncates the
// user's final instruction.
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
			// Support both OpenAI Chat (`tool_calls`) and Anthropic-dialect
			// compat mounts (`content[].tool_use`) seamlessly.
			assistantCtx = latestChatOrAnthropicAssistantIntent(root["messages"])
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
		// Never synthesize a rich query when there is no human ask.
		return "", ""
	}
	// Reserve the full userQuery suffix first, then fit assistantCtx into the
	// remaining budget (up to maxAssistantIntentBytes) on a UTF-8 boundary.
	rem := maxCompressionQueryBytes - len(userQuery) - 1
	if rem <= 0 {
		return userQuery, userQuery
	}
	if rem > maxAssistantIntentBytes {
		rem = maxAssistantIntentBytes
	}
	assistantCtx = headUTF8(strings.TrimSpace(assistantCtx), rem)
	if assistantCtx == "" {
		return userQuery, userQuery
	}
	return userQuery, assistantCtx + "\n" + userQuery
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
		v = headUTF8(v, 200)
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
		if s := extractAssistantBlockIntent(msg); s != "" {
			return s
		}
	}
	return ""
}

func latestChatOrAnthropicAssistantIntent(raw any) string {
	messages, _ := raw.([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		msg, _ := messages[i].(map[string]any)
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		if s := extractAssistantBlockIntent(msg); s != "" {
			return s
		}
	}
	return ""
}

func extractAssistantBlockIntent(msg map[string]any) string {
	var b strings.Builder
	if txt, ok := msg["content"].(string); ok {
		if t := strings.TrimSpace(txt); t != "" {
			b.WriteString(tailUTF8(t, 300))
		}
	} else if blocks, ok := msg["content"].([]any); ok {
		for _, rawBlock := range blocks {
			blk, _ := rawBlock.(map[string]any)
			switch blk["type"] {
			case "text":
				if t, _ := blk["text"].(string); strings.TrimSpace(t) != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(tailUTF8(strings.TrimSpace(t), 300))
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
	return strings.TrimSpace(b.String())
}

func latestOpenAIResponsesToolIntent(raw any) string {
	items, _ := raw.([]any)
	var b strings.Builder
	count := 0
	for i := len(items) - 1; i >= 0 && count < 3; i-- {
		item, _ := items[i].(map[string]any)
		t, _ := item["type"].(string)
		switch t {
		case "function_call":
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
		case "custom_tool_call":
			// Codex Responses requests emit shell/patch calls as custom_tool_call
			// with a string or JSON input field; tool outputs use separate item types.
			if name, _ := item["name"].(string); name != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(name)
				if rawIn, ok := item["input"].(string); ok {
					trimmed := strings.TrimSpace(rawIn)
					if trimmed != "" {
						var parsed map[string]any
						if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &parsed) == nil {
							appendToolArgsSummary(&b, parsed)
						} else {
							b.WriteString(" input=")
							b.WriteString(headUTF8(trimmed, 200))
						}
					}
				} else if parsed, ok := item["input"].(map[string]any); ok {
					appendToolArgsSummary(&b, parsed)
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
