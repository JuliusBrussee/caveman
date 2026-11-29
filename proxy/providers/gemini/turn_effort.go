package gemini

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/JuliusBrussee/caveman/proxy/providers/jsonsplice"
)

// TurnThinkingOptimizerID labels Gemini turn-aware thinkingConfig.thinkingLevel
// stepping on clean mechanical tool-loop turns.
const TurnThinkingOptimizerID = "gemini-turn-thinking"

var geminiErrSignalRe = regexp.MustCompile(`(?i)(?:error:|exception:|traceback\b|panic:|fatal:|exit code [1-9]|non-zero|failed\b|syntaxerror|typeerror|assertionerror)`)

// SupportsTurnThinkingLevel reports whether a Gemini model and endpoint accept
// `generationConfig.thinkingConfig.thinkingLevel` (Gemini 3.x / 4.x models on
// generateContent / streamGenerateContent; never countTokens, never legacy
// Gemini 1.x/2.x models).
func SupportsTurnThinkingLevel(model, endpoint string) bool {
	ep := strings.ToLower(strings.TrimSpace(endpoint))
	if strings.Contains(ep, "counttokens") {
		return false
	}
	if ep != "" && !strings.Contains(ep, "generatecontent") {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(m, '/'); slash >= 0 {
		m = m[slash+1:]
	}
	return strings.HasPrefix(m, "gemini-3") || strings.HasPrefix(m, "gemini-4")
}

// ApplyTurnThinkingLevel splices `thinkingConfig.thinkingLevel = "LOW"` onto
// Gemini 3/4 requests whose latest user turn is a clean mechanical tool
// continuation (functionResponse only, no human prompt, no error/failure output).
// Never writes `thinkingBudget` (which returns HTTP 400 on Gemini 4+) and never
// overrides a caller-supplied thinkingLevel or thinkingBudget.
func ApplyTurnThinkingLevel(body []byte, model, endpoint string) ([]byte, bool) {
	if !SupportsTurnThinkingLevel(model, endpoint) {
		return nil, false
	}
	if !isMechanicalGeminiToolTurn(body) {
		return nil, false
	}
	root, ok := jsonsplice.Root(body)
	if !ok {
		return nil, false
	}
	var out []byte
	if gcSpan, hasGC := jsonsplice.Field(body, root, "generationConfig"); hasGC {
		if gcSpan.Start >= gcSpan.End || body[gcSpan.Start] != '{' {
			return nil, false
		}
		if tcSpan, hasTC := jsonsplice.Field(body, gcSpan, "thinkingConfig"); hasTC {
			if tcSpan.Start >= tcSpan.End || body[tcSpan.Start] != '{' {
				return nil, false
			}
			// Never override an explicit caller thinkingLevel or thinkingBudget.
			if _, hasLevel := jsonsplice.Field(body, tcSpan, "thinkingLevel"); hasLevel {
				return nil, false
			}
			if _, hasBudget := jsonsplice.Field(body, tcSpan, "thinkingBudget"); hasBudget {
				return nil, false
			}
			out = insertObjectField(body, tcSpan, `"thinkingLevel":"LOW"`)
		} else {
			out = insertObjectField(body, gcSpan, `"thinkingConfig":{"thinkingLevel":"LOW"}`)
		}
	} else {
		out = insertObjectField(body, root, `"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}`)
	}
	if len(out) == 0 || !json.Valid(out) {
		return nil, false
	}
	return out, true
}

func isMechanicalGeminiToolTurn(body []byte) bool {
	root, ok := jsonsplice.Root(body)
	if !ok {
		return false
	}
	contentsSpan, ok := jsonsplice.Field(body, root, "contents")
	if !ok {
		return false
	}
	items, ok := jsonsplice.Elements(body, contentsSpan)
	if !ok || len(items) < 2 {
		return false
	}
	last := items[len(items)-1]
	role, _ := jsonsplice.StringField(body, last, "role")
	if role != "user" {
		return false
	}
	partsSpan, ok := jsonsplice.Field(body, last, "parts")
	if !ok {
		return false
	}
	parts, ok := jsonsplice.Elements(body, partsSpan)
	if !ok || len(parts) == 0 {
		return false
	}
	hasFuncResp := false
	for _, part := range parts {
		if text, ok := jsonsplice.StringField(body, part, "text"); ok && strings.TrimSpace(text) != "" {
			return false // human prompt present — keep full thinking
		}
		fr, ok := jsonsplice.Field(body, part, "functionResponse")
		if !ok {
			continue
		}
		hasFuncResp = true
		raw := string(body[fr.Start:fr.End])
		if geminiErrSignalRe.MatchString(raw) {
			return false // error/failure output — keep full thinking
		}
	}
	return hasFuncResp
}

func insertObjectField(body []byte, obj jsonsplice.Span, field string) []byte {
	if obj.Start < 0 || obj.End > len(body) || obj.End-obj.Start < 2 || body[obj.Start] != '{' || body[obj.End-1] != '}' {
		return nil
	}
	insertAt := obj.End - 1
	for insertAt > obj.Start+1 && (body[insertAt-1] == ' ' || body[insertAt-1] == '\n' || body[insertAt-1] == '\r' || body[insertAt-1] == '\t') {
		insertAt--
	}
	out := make([]byte, 0, len(body)+len(field)+2)
	out = append(out, body[:insertAt]...)
	if insertAt > obj.Start+1 {
		out = append(out, ',')
	}
	out = append(out, field...)
	out = append(out, body[insertAt:]...)
	return out
}
