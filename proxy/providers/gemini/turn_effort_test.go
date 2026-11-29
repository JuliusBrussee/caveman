package gemini

import (
	"encoding/json"
	"testing"
)

func TestApplyTurnThinkingLevel(t *testing.T) {
	mechanical := []byte(`{
		"contents": [
			{"role":"user","parts":[{"text":"list files"}]},
			{"role":"model","parts":[{"functionCall":{"name":"list_dir","args":{"path":"."}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"output":"main.go\ngo.mod\n"}}}]}
		]
	}`)

	t.Run("steps down mechanical tool turn on Gemini 3 and 4", func(t *testing.T) {
		for _, model := range []string{"gemini-3.1-pro-preview", "gemini-4.0-flash"} {
			out, ok := ApplyTurnThinkingLevel(mechanical, model, "generateContent")
			if !ok {
				t.Fatalf("%s: expected thinkingLevel=LOW injection", model)
			}
			var doc map[string]any
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatalf("%s: invalid json: %v", model, err)
			}
			gc := doc["generationConfig"].(map[string]any)
			tc := gc["thinkingConfig"].(map[string]any)
			if tc["thinkingLevel"] != "LOW" {
				t.Fatalf("%s: thinkingLevel = %v, want LOW", model, tc["thinkingLevel"])
			}
			if _, hasBudget := tc["thinkingBudget"]; hasBudget {
				t.Fatalf("%s: must never inject thinkingBudget", model)
			}
		}
	})

	t.Run("preserves existing generationConfig fields without overriding caller thinkingConfig", func(t *testing.T) {
		withGC := []byte(`{"generationConfig":{"temperature":0.2},"contents":[{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"ok"}}}]}]}`)
		out, ok := ApplyTurnThinkingLevel(withGC, "gemini-3.5-pro", "streamGenerateContent")
		if !ok {
			t.Fatal("expected thinkingConfig injection into existing generationConfig")
		}
		var doc map[string]any
		_ = json.Unmarshal(out, &doc)
		gc := doc["generationConfig"].(map[string]any)
		if gc["temperature"].(float64) != 0.2 {
			t.Fatalf("temperature lost: %v", gc)
		}

		explicit := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"contents":[{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"ok"}}}]}]}`)
		if _, ok := ApplyTurnThinkingLevel(explicit, "gemini-3.5-pro", "generateContent"); ok {
			t.Fatal("must not override explicit caller thinkingLevel")
		}
	})

	t.Run("fails closed on human prompts, error outputs, countTokens, and Gemini 2", func(t *testing.T) {
		withError := []byte(`{"contents":[{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"functionResponse":{"name":"bash","response":{"output":"FAIL: panic: nil pointer"}}}]}]}`)
		if _, ok := ApplyTurnThinkingLevel(withError, "gemini-3.5-pro", "generateContent"); ok {
			t.Fatal("must not step down on error output")
		}
		humanTurn := []byte(`{"contents":[{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"text":"now refactor auth"}]}]}`)
		if _, ok := ApplyTurnThinkingLevel(humanTurn, "gemini-3.5-pro", "generateContent"); ok {
			t.Fatal("must not step down on human prompt")
		}
		if _, ok := ApplyTurnThinkingLevel(mechanical, "gemini-3.5-pro", "countTokens"); ok {
			t.Fatal("must not mutate countTokens")
		}
		if _, ok := ApplyTurnThinkingLevel(mechanical, "gemini-2.5-pro", "generateContent"); ok {
			t.Fatal("must not apply thinkingLevel on Gemini 2.x")
		}
	})
}
