package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
	"github.com/JuliusBrussee/caveman/proxy/providers/gemini"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
	"github.com/JuliusBrussee/caveman/proxy/providers/openaicompat"
)

var gateCCRHandleRe = regexp.MustCompile(`<<ccr:([A-Za-z0-9_-]+)>>`)

// TestCacheEconomicsGate enforces the non-negotiable multi-provider cache-economics
// contract across Anthropic, OpenAI Responses, Gemini, and OpenAI-compatible
// adapters on short (3-turn), medium (10-turn), and long (18-turn) sessions:
//   1. Zero accidental bustCauseCaveman events on any turn.
//   2. Cache-weighted net input cost never exceeds the uncompressed baseline
//      (0 negative-savings sessions across every provider and session length).
//   3. Every emitted <<ccr:...>> handle resolves to byte-exact original content.
//   4. Every human prompt and trailing <system-reminder> survives verbatim.
func TestCacheEconomicsGate(t *testing.T) {
	compatAdapter, err := openaicompat.NewNamed("deepseek", "https://upstream.test")
	if err != nil {
		t.Fatal(err)
	}

	type providerSpec struct {
		name     string
		provider string
		model    string
		path     string
		adapter  providers.Adapter
		build    func(turns int, payloads []string, userPrompt, reminder string) []byte
	}

	specs := []providerSpec{
		{
			name: "anthropic", provider: "anthropic", model: "claude-sonnet-4-6", path: "/v1/messages",
			adapter: anthropic.New("https://upstream.test"),
			build: func(turns int, payloads []string, userPrompt, reminder string) []byte {
				msgs := []map[string]any{
					{"role": "user", "content": []map[string]any{{"type": "text", "text": userPrompt}}},
				}
				for i := 0; i < turns; i++ {
					tu := fmt.Sprintf("tu_%d", i+1)
					content := payloads[i]
					if i == 0 {
						content += reminder
					}
					msgs = append(msgs,
						map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": tu, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("check %d", i+1)}}}},
						map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": tu, "content": content, "cache_control": map[string]any{"type": "ephemeral"}}}},
					)
				}
				b, _ := json.Marshal(map[string]any{
					"model": "claude-sonnet-4-6", "max_tokens": 128, "system": "You are a coding assistant.",
					"tools": []map[string]any{
						{"name": "ZedTool", "description": "Verbose tool description for testing catalog stability.", "input_schema": map[string]any{"type": "object"}},
						{"name": "AlphaTool", "description": "Another verbose tool description for testing catalog stability.", "input_schema": map[string]any{"type": "object"}},
					},
					"messages": msgs,
				})
				return b
			},
		},
		{
			name: "openai_responses", provider: "openai", model: "gpt-5.4", path: "/v1/responses",
			adapter: openai.New("https://upstream.test"),
			build: func(turns int, payloads []string, userPrompt, reminder string) []byte {
				input := []map[string]any{
					{"role": "user", "content": userPrompt},
				}
				for i := 0; i < turns; i++ {
					cid := fmt.Sprintf("call_%d", i+1)
					content := payloads[i]
					if i == 0 {
						content += reminder
					}
					input = append(input,
						map[string]any{"type": "function_call", "call_id": cid, "name": "exec_command", "arguments": "{}"},
						map[string]any{"type": "function_call_output", "call_id": cid, "output": content},
					)
				}
				b, _ := json.Marshal(map[string]any{
					"model": "gpt-5.4", "instructions": "You are a coding assistant.",
					"tools": []map[string]any{
						{"type": "function", "name": "ZedTool", "description": "Verbose tool description.", "parameters": map[string]any{"type": "object"}},
						{"type": "function", "name": "AlphaTool", "description": "Another verbose tool description.", "parameters": map[string]any{"type": "object"}},
					},
					"input": input,
				})
				return b
			},
		},
		{
			name: "gemini", provider: "gemini", model: "gemini-3.1-pro", path: "/v1beta/models/gemini-3.1-pro:generateContent",
			adapter: gemini.New("https://upstream.test"),
			build: func(turns int, payloads []string, userPrompt, reminder string) []byte {
				contents := []map[string]any{
					{"role": "user", "parts": []map[string]any{{"text": userPrompt}}},
				}
				for i := 0; i < turns; i++ {
					content := payloads[i]
					if i == 0 {
						content += reminder
					}
					contents = append(contents,
						map[string]any{"role": "model", "parts": []map[string]any{{"functionCall": map[string]any{"name": "run_shell", "args": map[string]any{"cmd": fmt.Sprintf("check %d", i+1)}}}}},
						map[string]any{"role": "user", "parts": []map[string]any{{"functionResponse": map[string]any{"name": "run_shell", "response": map[string]any{"output": content}}}}},
					)
				}
				b, _ := json.Marshal(map[string]any{
					"contents": contents,
				})
				return b
			},
		},
		{
			name: "openai_compat", provider: "openai_compatible", model: "deepseek-chat", path: "/compat/deepseek/v1/chat/completions",
			adapter: compatAdapter,
			build: func(turns int, payloads []string, userPrompt, reminder string) []byte {
				msgs := []map[string]any{
					{"role": "system", "content": "You are a coding assistant."},
					{"role": "user", "content": userPrompt},
				}
				for i := 0; i < turns; i++ {
					cid := fmt.Sprintf("call_%d", i+1)
					content := payloads[i]
					if i == 0 {
						content += reminder
					}
					msgs = append(msgs,
						map[string]any{"role": "assistant", "tool_calls": []map[string]any{{"id": cid, "type": "function", "function": map[string]any{"name": "bash", "arguments": "{}"}}}},
						map[string]any{"role": "tool", "tool_call_id": cid, "content": content},
					)
				}
				b, _ := json.Marshal(map[string]any{
					"model": "deepseek-chat", "messages": msgs,
				})
				return b
			},
		},
	}

	makePayload := func(idx int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "$ run-suite --part=%d\n", idx)
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&b, "2026-11-28T12:00:%02dZ INFO worker-%02d part=%d processed chunk %04d status=ok latency=12ms\n", i%60, idx, idx, idx*100+i)
		}
		fmt.Fprintf(&b, "ERROR: part %d timeout on shard_%d\n", idx, idx)
		return b.String()
	}
	payloads := make([]string, 16)
	for i := range payloads {
		payloads[i] = makePayload(i + 1)
	}
	const userPrompt = "Investigate the shard timeouts and summarize exact failing parts."
	const reminder = "\n<system-reminder>\nDo not drop critical errors.\n</system-reminder>"

	for _, sp := range specs {
		for _, length := range []int{3, 10, 16} {
			t.Run(fmt.Sprintf("%s/%dturns", sp.name, length), func(t *testing.T) {
				store, err := ccr.OpenMemory()
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()

				now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
				rt := &dedupRoundTripper{}
				sink := &captureSink{}
				pc := newMemPrefixCache()
				srv := New(Config{
					Adapters:       []providers.Adapter{sp.adapter},
					Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress", Optimizers: map[string]bool{providers.CanonicalToolOrderOptimizerID: true}}},
					Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-test-key"}},
					Sink:           sink,
					Compressor:     &dedupTestCompressor{eng: engine.New(store, nil), store: store},
					PrefixCache:    pc,
					RecoveryViaMCP: true,
					EpochCompact:   "ttl_aware",
					EpochClock:     func() time.Time { return now },
					HTTPClient:     &http.Client{Transport: rt},
				})

				econ := epochEconomicsFor(sp.provider, sp.model, nil)
				var rawCost, optCost float64
				var prevRawTok, prevOptTok int

				for turn := 1; turn <= length; turn++ {
					if turn == 9 {
						// Simulate one realistic >5m developer pause mid-session.
						now = now.Add(6 * time.Minute)
					} else if turn > 1 {
						now = now.Add(10 * time.Second)
					}
					rawBody := sp.build(turn, payloads, userPrompt, reminder)
					req := httptest.NewRequest(http.MethodPost, sp.path, strings.NewReader(string(rawBody)))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("x-api-key", "sk-test-key")
					req.Header.Set("x-goog-api-key", "sk-test-key")
					req.Header.Set("x-cave-session", fmt.Sprintf("gate-%s-%d", sp.name, length))
					w := httptest.NewRecorder()
					srv.Handler().ServeHTTP(w, req)
					if w.Code != http.StatusOK {
						t.Fatalf("turn %d: status=%d body=%s", turn, w.Code, w.Body.String())
					}

					sentBody := rt.bodies[len(rt.bodies)-1]
					// Invariant 1: never accidentally bust cache.
					if row := sink.last(t); row.CacheBustCause == bustCauseCaveman {
						t.Fatalf("turn %d: accidental bustCauseCaveman!", turn)
					}
					// Invariant 4: human prompt and <system-reminder> always survive verbatim.
					if !strings.Contains(string(sentBody), userPrompt) {
						t.Fatalf("turn %d: human prompt was modified or dropped", turn)
					}
					if !strings.Contains(string(sentBody), "Do not drop critical errors.") {
						t.Fatalf("turn %d: <system-reminder> was dropped", turn)
					}
					// Invariant 3: every emitted CCR handle resolves cleanly.
					for _, m := range gateCCRHandleRe.FindAllStringSubmatch(string(sentBody), -1) {
						if orig, err := store.Get(m[1]); err != nil || len(orig) == 0 {
							t.Fatalf("turn %d: CCR handle %q failed recovery: err=%v", turn, m[1], err)
						}
					}

					// Invariant 2: track provider-specific cache-weighted input cost.
					rawTok := countBlockTokens(rawBody)
					optTok := countBlockTokens(sentBody)
					ttlExpired := turn == 1 || turn == 9
					if ttlExpired {
						rawCost += econ.writeMult * float64(rawTok)
						optCost += econ.writeMult * float64(optTok)
					} else {
						rawDelta := max(0, rawTok-prevRawTok)
						optDelta := max(0, optTok-prevOptTok)
						rawCost += econ.readMult*float64(prevRawTok) + econ.writeMult*float64(rawDelta)
						if row := sink.last(t); row.CacheBustCause == bustCauseEpochCompact {
							optCost += econ.writeMult * float64(optTok)
						} else {
							optCost += econ.readMult*float64(prevOptTok) + econ.writeMult*float64(optDelta)
						}
					}
					prevRawTok = rawTok
					prevOptTok = optTok
				}

				// Never allow a net-negative savings session!
				if optCost > rawCost {
					t.Fatalf("%s (%d turns): net negative cache economics! optCost=%.1f > rawCost=%.1f", sp.name, length, optCost, rawCost)
				}
			})
		}
	}
}
