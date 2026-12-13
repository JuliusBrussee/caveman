package store

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// qwenSessionSource reads Qwen Code transcripts. Qwen Code writes one
// ChatRecord per JSONL line (packages/core/src/services/chatRecordingService.ts
// upstream) under <root>/projects/<sanitized-cwd>/:
//
//	chats/<sessionId>.jsonl                  main session
//	subagents/<sessionId>/agent-<id>.jsonl   background subagent transcript
//
// A record carries uuid, sessionId, timestamp, cwd and a type of user,
// assistant, tool_result or system. message is a Gemini-API Content object
// ({role, parts}); tool calls are functionCall parts and tool output is
// functionResponse.response.output (or .error) on tool_result records.
type qwenSessionSource struct {
	root string
}

func (s qwenSessionSource) id() string { return "qwen" }

func (s qwenSessionSource) discover(deadline *behaviorDeadline) ([]sessionRef, bool) {
	if s.root == "" {
		return nil, false
	}
	var refs []sessionRef
	timeBoxed := false
	_ = filepath.WalkDir(filepath.Join(s.root, "projects"), func(path string, d os.DirEntry, err error) error {
		if deadline != nil && deadline.expired() {
			timeBoxed = true
			return fs.SkipAll
		}
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		sidechain, ok := qwenTranscriptKind(path)
		if !ok {
			return nil
		}
		relPath, relErr := filepath.Rel(s.root, path)
		if relErr != nil {
			relPath = filepath.Base(path)
		}
		// The project directory name is a lossy sanitization of the cwd, so the
		// repository comes from each record's cwd instead.
		refs = append(refs, sessionRef{path: path, relPath: relPath, data: sidechain})
		return nil
	})
	return refs, timeBoxed
}

// qwenTranscriptKind accepts chats/<id>.jsonl (main) and
// subagents/<id>/agent-<id>.jsonl (sidechain). Other JSONL under projects/
// (workflow journals, sidecars) is not a chat transcript.
func qwenTranscriptKind(path string) (sidechain, ok bool) {
	dir := filepath.Base(filepath.Dir(path))
	if dir == "chats" {
		return false, true
	}
	if strings.HasPrefix(filepath.Base(path), "agent-") && filepath.Base(filepath.Dir(filepath.Dir(path))) == "subagents" {
		return true, true
	}
	return false, false
}

func (s qwenSessionSource) scanSession(ref sessionRef, since time.Time, emit func(turnEvent), deadline *behaviorDeadline) bool {
	if deadline != nil && deadline.expired() {
		return true
	}
	f, err := os.Open(ref.path)
	if err != nil {
		return false
	}
	defer f.Close()
	sidechainFile, _ := ref.data.(bool)
	emit(turnEvent{sessionStart: true, RelPath: ref.relPath})

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16<<20)
	pendingTools := map[string]turnToolCall{}
	repo := ""
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		if deadline != nil && deadline.expired() {
			return true
		}
		var obj map[string]any
		if json.Unmarshal(scanner.Bytes(), &obj) != nil {
			continue
		}
		repo = firstString(obj["cwd"], repo)
		ts := timestampFromObject(obj)
		if !since.IsZero() && !ts.IsZero() && ts.Before(since) {
			continue
		}
		recordType := firstString(obj["type"])
		event := turnEvent{
			Timestamp: ts, JSONLLine: lineNo, RelPath: ref.relPath, Repo: repo,
			Side: sidechainFile || obj["isSidechain"] == true,
		}
		switch recordType {
		case "user":
			event.TextPayloads = qwenUserTextPayloads(obj)
		case "assistant":
			event.TextPayloads = qwenPartTexts(asMap(obj["message"]))
			event.TaskSpawns = qwenRecordFunctionCalls(obj, pendingTools)
			usage := asMap(obj["usageMetadata"])
			event.ContextTotal, event.ContextUsagePresent = qwenContextTotal(usage)
			// Qwen reports cache reads but not cache writes on every backend, so
			// CacheUsagePresent stays false, as in the Gemini source: claiming
			// "zero writes" would be a fabricated observation.
			event.InputFreshTokens, event.CacheReadInputTokens, event.OutputTokens, event.BillingUsagePresent = qwenBillingUsage(usage)
			event.UsageMessageID = firstString(obj["uuid"])
			event.Model = firstString(obj["model"])
			// Qwen Code can front several backends; no catalog row is keyed
			// "qwen", so these turns are listed as unpriced rather than priced
			// at another provider's rate.
			event.ProviderKey = "qwen"
		case "tool_result":
			event.ToolCalls = qwenToolResults(obj, pendingTools)
		case "system":
			event.Compaction = firstString(obj["subtype"]) == "chat_compression"
		default:
			continue
		}
		emit(event)
	}
	return false
}

// qwenUserTextPayloads returns the text a user record put in front of the
// model. agent_mention and agent_message records are typed "user" but are
// messages between agents, never something the user typed or pasted.
func qwenUserTextPayloads(obj map[string]any) []string {
	switch firstString(obj["subtype"]) {
	case "agent_mention", "agent_message":
		return nil
	}
	return qwenPartTexts(asMap(obj["message"]))
}

// qwenPartTexts collects text parts, skipping thought parts (model reasoning,
// not context).
func qwenPartTexts(message map[string]any) []string {
	parts, _ := message["parts"].([]any)
	var payloads []string
	for _, raw := range parts {
		part := asMap(raw)
		if part["thought"] == true {
			continue
		}
		if text := firstString(part["text"]); text != "" {
			payloads = append(payloads, text)
		}
	}
	return payloads
}

// qwenRecordFunctionCalls queues each functionCall part until its
// tool_result arrives and returns how many of them spawn a subagent.
func qwenRecordFunctionCalls(obj map[string]any, pending map[string]turnToolCall) int {
	parts, _ := asMap(obj["message"])["parts"].([]any)
	spawns := 0
	for _, raw := range parts {
		call := asMap(asMap(raw)["functionCall"])
		name := firstString(call["name"])
		if name == "" {
			continue
		}
		if isSubagentSpawnTool(name) {
			spawns++
		}
		if id := firstString(call["id"]); id != "" {
			pending[id] = turnToolCall{Name: name, InputSummary: toolInputSummary(call["args"])}
		}
	}
	return spawns
}

// qwenToolResults completes the queued calls a tool_result record answers.
// A call failed when the record's toolCallResult.status is "error" or its
// functionResponse carries an error instead of output.
func qwenToolResults(obj map[string]any, pending map[string]turnToolCall) []turnToolCall {
	parts, _ := asMap(obj["message"])["parts"].([]any)
	statusError := firstString(asMap(obj["toolCallResult"])["status"]) == "error"
	var completed []turnToolCall
	for _, raw := range parts {
		resp := asMap(asMap(raw)["functionResponse"])
		id := firstString(resp["id"])
		call, ok := pending[id]
		if !ok {
			continue
		}
		delete(pending, id)
		body := asMap(resp["response"])
		output, hasOutput := body["output"]
		errValue, hasError := body["error"]
		call.IsError = statusError || (hasError && !hasOutput)
		if hasOutput {
			call.OutputText = toolResultText(output)
		} else if hasError {
			call.OutputText = toolResultText(errValue)
		}
		completed = append(completed, call)
	}
	return completed
}

// qwenBillingUsage normalizes Qwen Code's usageMetadata. On every backend
// Qwen Code converts (OpenAI chat and Responses, Anthropic), promptTokenCount
// INCLUDES cachedContentTokenCount, so fresh input is the difference, as in
// codexBillingUsage and geminiBillingUsage. candidatesTokenCount already
// includes reasoning (OpenAI completion_tokens and output_tokens, Anthropic
// output_tokens); thoughtsTokenCount is a subset of it, and sometimes only an
// estimate, so it is not added.
func qwenBillingUsage(usage map[string]any) (fresh, cached, output int, present bool) {
	prompt64, okPrompt := qwenTokenCount(usage["promptTokenCount"])
	out64, okOutput := qwenTokenCount(usage["candidatesTokenCount"])
	if !okPrompt || !okOutput {
		return 0, 0, 0, false
	}
	cached64 := int64(0)
	if raw, ok := usage["cachedContentTokenCount"]; ok {
		if cached64, ok = qwenTokenCount(raw); !ok {
			return 0, 0, 0, false
		}
	}
	if cached64 > prompt64 {
		return 0, 0, 0, false
	}
	fresh64 := prompt64 - cached64
	if fresh64 > math.MaxInt || cached64 > math.MaxInt || out64 > math.MaxInt {
		return 0, 0, 0, false
	}
	return int(fresh64), int(cached64), int(out64), true
}

// qwenTokenCount reads one token count. int64FromAny maps a negative or
// malformed value to 0; here such a value means the count is not stated, so a
// broken record never prices as a real zero.
func qwenTokenCount(v any) (int64, bool) {
	if n := int64FromAny(v); n > 0 {
		return n, true
	}
	switch x := v.(type) {
	case float64:
		return 0, x == 0
	case int:
		return 0, x == 0
	case int64:
		return 0, x == 0
	case json.Number:
		n, err := x.Int64()
		return 0, err == nil && n == 0
	}
	return 0, false
}

// qwenContextTotal is the prompt the model saw. promptTokenCount already
// includes the cached share, so adding cachedContentTokenCount would count
// it twice.
func qwenContextTotal(usage map[string]any) (int, bool) {
	prompt := int64FromAny(usage["promptTokenCount"])
	if prompt <= 0 || prompt > math.MaxInt {
		return 0, false
	}
	return int(prompt), true
}
