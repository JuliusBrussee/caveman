package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/JuliusBrussee/caveman/proxy/providers"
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

// isHarnessEnvelopeText reports whether a user-role text block is an injected
// coding-agent harness wrapper (such as Claude Code's <system-reminder> or IDE
// context tags) rather than the human's actual instruction. Skipping these stops
// harness boilerplate from hijacking trim-2 relevance scoring or bypassing
// exhaustive/vague query refusal.
func isHarnessEnvelopeText(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return false
	}
	for _, prefix := range []string{
		"<system-reminder>",
		"<ide_opened_file>",
		"<ide_selection>",
		"<local-command-caveat>",
		"<command-name>",
		"<command-message>",
	} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

func compressionText(raw any, allowedBlockTypes map[string]bool) string {
	if text, ok := raw.(string); ok {
		if isHarnessEnvelopeText(text) {
			return ""
		}
		return normalizeCompressionQuery(text)
	}
	blocks, _ := raw.([]any)
	var parts []string
	for _, rawBlock := range blocks {
		block, _ := rawBlock.(map[string]any)
		blockType, _ := block["type"].(string)
		if !allowedBlockTypes[blockType] {
			continue
		}
		text, _ := block["text"].(string)
		if strings.TrimSpace(text) == "" || isHarnessEnvelopeText(text) {
			continue
		}
		parts = append(parts, strings.TrimSpace(text))
	}
	if len(parts) == 0 {
		return ""
	}
	return normalizeCompressionQuery(strings.Join(parts, "\n"))
}

func latestGeminiQuery(raw any) string {
	contents, _ := raw.([]any)
	for i := len(contents) - 1; i >= 0; i-- {
		content, _ := contents[i].(map[string]any)
		if role, _ := content["role"].(string); role != "user" {
			continue
		}
		if query := geminiUserText(content["parts"]); query != "" {
			return query
		}
	}
	return ""
}

func geminiUserText(rawParts any) string {
	parts, _ := rawParts.([]any)
	var out []string
	for _, rawPart := range parts {
		part, _ := rawPart.(map[string]any)
		text, _ := part["text"].(string)
		if strings.TrimSpace(text) == "" || isHarnessEnvelopeText(text) {
			continue
		}
		out = append(out, strings.TrimSpace(text))
	}
	if len(out) == 0 {
		return ""
	}
	return normalizeCompressionQuery(strings.Join(out, "\n"))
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
	return combineRichQuery(userQuery, assistantCtx)
}

func combineRichQuery(userQuery, assistantCtx string) (string, string) {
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

// blockCompressionQuery holds the chronologically-scoped human query and
// per-tool-call rich query active at the exact point a tool_result block entered
// the conversation. Scoping strictly to preceding messages guarantees:
//  1. Zero prompt-cache busts (frozen blocks always see the same prefix queries).
//  2. Zero cross-session / cross-query PrefixCache poisoning.
//  3. Zero parallel tool-call query pollution across sibling tool_result blocks.
type blockCompressionQuery struct {
	userQuery string
	richQuery string
}

type chronologicalToolEntry struct {
	content   string
	userQuery string
	richQuery string
}

// queryScopeDigest returns a deterministic cache-scope qualifier for a block's
// effective query pair so query-dependent trim-2 cuts never replay under a
// different question or bypass an exhaustive review query.
func queryScopeDigest(userQuery, richQuery string) string {
	h := sha256.New()
	h.Write([]byte(userQuery))
	h.Write([]byte{0})
	h.Write([]byte(richQuery))
	return "|q:" + hex.EncodeToString(h.Sum(nil)[:8])
}

func formatToolCallSummary(name string, args map[string]any) string {
	var b strings.Builder
	b.WriteString(name)
	if args != nil {
		appendToolArgsSummary(&b, args)
	}
	return strings.TrimSpace(b.String())
}

func extractBlockCompressionQueries(
	provider, endpoint string,
	body []byte,
	blocks []rewritableBlock,
	fallbackUser, fallbackRich string,
) []blockCompressionQuery {
	out := make([]blockCompressionQuery, len(blocks))
	for i := range out {
		out[i] = blockCompressionQuery{userQuery: fallbackUser, richQuery: fallbackRich}
	}
	hasToolResult := false
	for _, blk := range blocks {
		if blk.kind == "tool_result" {
			hasToolResult = true
			break
		}
	}
	if !hasToolResult {
		return out
	}
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return out
	}
	var entries []chronologicalToolEntry
	switch provider {
	case "openai", "azure_openai", "openai_compatible":
		if strings.Contains(strings.ToLower(endpoint), "responses") {
			entries = collectOpenAIResponsesToolEntries(root["input"])
		} else {
			entries = collectMessagesToolEntries(root["messages"], map[string]bool{
				"text": true, "input_text": true,
			})
		}
	case "anthropic":
		entries = collectMessagesToolEntries(root["messages"], map[string]bool{"text": true})
	case "gemini":
		entries = collectGeminiToolEntries(root["contents"])
	default:
		return out
	}
	if len(entries) == 0 {
		return out
	}
	cursor := 0
	for i, blk := range blocks {
		if blk.kind != "tool_result" {
			continue
		}
		want := string(blk.content)
		for j := cursor; j < len(entries); j++ {
			if entries[j].content == want {
				out[i] = blockCompressionQuery{
					userQuery: entries[j].userQuery,
					richQuery: entries[j].richQuery,
				}
				cursor = j + 1
				break
			}
		}
	}
	return out
}

func collectMessagesToolEntries(raw any, allowedBlockTypes map[string]bool) []chronologicalToolEntry {
	messages, _ := raw.([]any)
	var entries []chronologicalToolEntry
	var curUser string
	var curAssistantText string
	toolByID := map[string]string{}
	recoveryIDs := map[string]bool{}

	for _, rawMsg := range messages {
		msg, _ := rawMsg.(map[string]any)
		role, _ := msg["role"].(string)
		switch role {
		case "user":
			if q := compressionText(msg["content"], allowedBlockTypes); q != "" {
				curUser = q
			}
			if blocks, ok := msg["content"].([]any); ok {
				for _, rawBlk := range blocks {
					blk, _ := rawBlk.(map[string]any)
					if blk["type"] != "tool_result" {
						continue
					}
					id, _ := blk["tool_use_id"].(string)
					if id != "" && recoveryIDs[id] {
						continue
					}
					intent := toolByID[id]
					if intent == "" {
						intent = curAssistantText
					} else if curAssistantText != "" {
						intent = curAssistantText + "\n" + intent
					}
					uQ, rQ := combineRichQuery(curUser, intent)
					if s, ok := blk["content"].(string); ok {
						entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
					} else if sub, ok := blk["content"].([]any); ok {
						for _, rawSub := range sub {
							sb, _ := rawSub.(map[string]any)
							if sb["type"] == "text" {
								if s, ok := sb["text"].(string); ok {
									entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
								}
							}
						}
					}
				}
			}
		case "assistant":
			var txtParts []string
			if txt, ok := msg["content"].(string); ok && strings.TrimSpace(txt) != "" {
				txtParts = append(txtParts, tailUTF8(strings.TrimSpace(txt), 300))
			} else if blocks, ok := msg["content"].([]any); ok {
				for _, rawBlk := range blocks {
					blk, _ := rawBlk.(map[string]any)
					switch blk["type"] {
					case "text":
						if t, _ := blk["text"].(string); strings.TrimSpace(t) != "" {
							txtParts = append(txtParts, tailUTF8(strings.TrimSpace(t), 300))
						}
					case "tool_use":
						id, _ := blk["id"].(string)
						name, _ := blk["name"].(string)
						if name != "" {
							if providers.IsRecoveryToolName(name) && id != "" {
								recoveryIDs[id] = true
							}
							args, _ := blk["input"].(map[string]any)
							if id != "" {
								toolByID[id] = formatToolCallSummary(name, args)
							}
						}
					}
				}
			}
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					tc, _ := rawTC.(map[string]any)
					id, _ := tc["id"].(string)
					fn, _ := tc["function"].(map[string]any)
					name, _ := fn["name"].(string)
					if name != "" {
						if providers.IsRecoveryToolName(name) && id != "" {
							recoveryIDs[id] = true
						}
						var parsed map[string]any
						if argStr, _ := fn["arguments"].(string); argStr != "" {
							_ = json.Unmarshal([]byte(argStr), &parsed)
						}
						if id != "" {
							toolByID[id] = formatToolCallSummary(name, parsed)
						}
					}
				}
			}
			curAssistantText = strings.Join(txtParts, "\n")
		case "tool":
			id, _ := msg["tool_call_id"].(string)
			if id != "" && recoveryIDs[id] {
				continue
			}
			intent := toolByID[id]
			if intent == "" {
				intent = curAssistantText
			} else if curAssistantText != "" {
				intent = curAssistantText + "\n" + intent
			}
			uQ, rQ := combineRichQuery(curUser, intent)
			if s, ok := msg["content"].(string); ok {
				entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
			} else if sub, ok := msg["content"].([]any); ok {
				for _, rawSub := range sub {
					sb, _ := rawSub.(map[string]any)
					if s, ok := sb["text"].(string); ok {
						entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
					}
				}
			}
		}
	}
	return entries
}

func collectOpenAIResponsesToolEntries(raw any) []chronologicalToolEntry {
	items, _ := raw.([]any)
	var entries []chronologicalToolEntry
	var curUser string
	toolByID := map[string]string{}
	recoveryIDs := map[string]bool{}
	allowed := map[string]bool{"text": true, "input_text": true}

	for _, rawItem := range items {
		item, _ := rawItem.(map[string]any)
		role, _ := item["role"].(string)
		typ, _ := item["type"].(string)
		if role == "user" {
			if q := compressionText(item["content"], allowed); q != "" {
				curUser = q
			}
			continue
		}
		switch typ {
		case "function_call":
			id, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			if name != "" {
				if providers.IsRecoveryToolName(name) && id != "" {
					recoveryIDs[id] = true
				}
				var parsed map[string]any
				if argStr, _ := item["arguments"].(string); argStr != "" {
					_ = json.Unmarshal([]byte(argStr), &parsed)
				}
				if id != "" {
					toolByID[id] = formatToolCallSummary(name, parsed)
				}
			}
		case "custom_tool_call":
			id, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			if name != "" {
				if providers.IsRecoveryToolName(name) && id != "" {
					recoveryIDs[id] = true
				}
				var b strings.Builder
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
				if id != "" {
					toolByID[id] = strings.TrimSpace(b.String())
				}
			}
		case "function_call_output", "custom_tool_call_output":
			id, _ := item["call_id"].(string)
			if id != "" && recoveryIDs[id] {
				continue
			}
			uQ, rQ := combineRichQuery(curUser, toolByID[id])
			if s, ok := item["output"].(string); ok {
				entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
			} else if arr, ok := item["output"].([]any); ok {
				for _, rawPart := range arr {
					part, _ := rawPart.(map[string]any)
					if s, ok := part["text"].(string); ok {
						entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
					}
				}
			}
		}
	}
	return entries
}

func collectGeminiToolEntries(raw any) []chronologicalToolEntry {
	contents, _ := raw.([]any)
	var entries []chronologicalToolEntry
	var curUser string
	lastCallByName := map[string]string{}

	for _, rawContent := range contents {
		content, _ := rawContent.(map[string]any)
		role, _ := content["role"].(string)
		parts, _ := content["parts"].([]any)
		switch role {
		case "user":
			if q := geminiUserText(parts); q != "" {
				curUser = q
			}
			for _, rawPart := range parts {
				part, _ := rawPart.(map[string]any)
				fr, ok := part["functionResponse"].(map[string]any)
				if !ok {
					continue
				}
				name, _ := fr["name"].(string)
				if providers.IsRecoveryToolName(name) {
					continue
				}
				resp, ok := fr["response"].(map[string]any)
				if !ok {
					continue
				}
				uQ, rQ := combineRichQuery(curUser, lastCallByName[name])
				for _, v := range resp {
					if s, ok := v.(string); ok {
						entries = append(entries, chronologicalToolEntry{content: s, userQuery: uQ, richQuery: rQ})
					}
				}
			}
		case "model":
			for _, rawPart := range parts {
				part, _ := rawPart.(map[string]any)
				if fc, ok := part["functionCall"].(map[string]any); ok {
					name, _ := fc["name"].(string)
					if name != "" {
						args, _ := fc["args"].(map[string]any)
						lastCallByName[name] = formatToolCallSummary(name, args)
					}
				}
			}
		}
	}
	return entries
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
