package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
)

func TestExtractCompressionQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider string
		endpoint string
		body     string
		want     string
	}{
		{
			name:     "openai chat skips latest tool output",
			provider: "openai",
			endpoint: "/v1/chat/completions",
			body:     `{"messages":[{"role":"user","content":"find quarantined host omega"},{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"inventory","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"[{\"host\":\"alpha\"},{\"host\":\"quarantined-host-omega\"}]"}]}`,
			want:     "find quarantined host omega",
		},
		{
			name:     "openai responses skips function output",
			provider: "openai",
			endpoint: "/v1/responses",
			body:     `{"input":[{"role":"user","content":[{"type":"input_text","text":"which deployment failed"}]},{"type":"function_call_output","call_id":"c1","output":"[{\"deployment\":\"api\"},{\"deployment\":\"worker\"}]"}]}`,
			want:     "which deployment failed",
		},
		{
			name:     "anthropic skips tool result block",
			provider: "anthropic",
			endpoint: "/v1/messages",
			body:     `{"messages":[{"role":"user","content":[{"type":"text","text":"find fatal build step"}]},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"build","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"step 67 FATAL linker error"}]}]}`,
			want:     "find fatal build step",
		},
		{
			name:     "gemini skips function response",
			provider: "gemini",
			endpoint: "generateContent",
			body:     `{"contents":[{"role":"user","parts":[{"text":"which shard is unhealthy"}]},{"role":"model","parts":[{"functionCall":{"name":"status","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"status","response":{"output":"[{\"shard\":\"a\"},{\"shard\":\"b\"}]"}}}]}]}`,
			want:     "which shard is unhealthy",
		},
		{
			name:     "malformed request has no query",
			provider: "openai",
			endpoint: "/v1/chat/completions",
			body:     `{`,
			want:     "",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := extractCompressionQuery(tt.provider, tt.endpoint, []byte(tt.body)); got != tt.want {
				t.Fatalf("query = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractCompressionQueryBoundsWorkWithoutBreakingUTF8(t *testing.T) {
	t.Parallel()
	query := strings.Repeat("a", maxCompressionQueryBytes-1) + "€" + strings.Repeat("z", 32)
	body := `{"messages":[{"role":"user","content":` + quoteJSON(query) + `}]}`
	got := extractCompressionQuery("openai", "/v1/chat/completions", []byte(body))
	if len(got) > maxCompressionQueryBytes {
		t.Fatalf("query bytes = %d, want <= %d", len(got), maxCompressionQueryBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("query cap split a UTF-8 code point")
	}
}

func TestExtractRichCompressionQueryIncludesToolIntentAndKeepsUserTail(t *testing.T) {
	t.Parallel()
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"why did ledger charge fail"}]},{"role":"assistant","content":[{"type":"text","text":"Inspecting client"},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"ledger/client.go"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"huge file contents that must never enter query"}]}]}`
	userQ, richQ := extractRichCompressionQuery("anthropic", "/v1/messages", []byte(body))
	if userQ != "why did ledger charge fail" {
		t.Fatalf("userQuery = %q", userQ)
	}
	if !strings.Contains(richQ, "Read file_path=ledger/client.go") {
		t.Fatalf("richQuery missing tool_use intent: %q", richQ)
	}
	if !strings.HasSuffix(richQ, "why did ledger charge fail") {
		t.Fatalf("richQuery should keep latest user query at tail: %q", richQ)
	}
	if strings.Contains(richQ, "huge file contents") {
		t.Fatalf("richQuery leaked tool_result content: %q", richQ)
	}
}

func TestExtractRichCompressionQueryPreservesLongUserTailAndCompatAndCodex(t *testing.T) {
	t.Parallel()

	// 1. Long user message (>16 KiB) with assistant tool_use must preserve the final instruction.
	finalInstr := "Review the entire file line by line"
	longUser := strings.Repeat("context sentence. ", 1100) + finalInstr
	longBody := `{"messages":[{"role":"user","content":` + quoteJSON(longUser) + `},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"ledger/client.go"}}]}]}`
	uLong, rLong := extractRichCompressionQuery("anthropic", "/v1/messages", []byte(longBody))
	if !strings.HasSuffix(uLong, finalInstr) || !strings.HasSuffix(rLong, finalInstr) {
		t.Fatalf("final user instruction lost under cap: userTail=%q richTail=%q", uLong[max(0, len(uLong)-60):], rLong[max(0, len(rLong)-60):])
	}
	if len(rLong) > maxCompressionQueryBytes || !utf8.ValidString(rLong) {
		t.Fatalf("richQuery violated bounds or UTF-8: len=%d valid=%v", len(rLong), utf8.ValidString(rLong))
	}

	// 2. Codex Responses custom_tool_call is captured; custom_tool_call_output is excluded.
	codexBody := `{"input":[{"role":"user","content":[{"type":"input_text","text":"why does README mention port 8787"}]},{"type":"custom_tool_call","call_id":"c1","name":"shell_command","input":"sed -n 1,200p README.md"},{"type":"custom_tool_call_output","call_id":"c1","output":"secret tool stdout never in query"}]}`
	uCodex, rCodex := extractRichCompressionQuery("openai", "/v1/responses", []byte(codexBody))
	if uCodex != "why does README mention port 8787" {
		t.Fatalf("codex userQuery = %q", uCodex)
	}
	if !strings.Contains(rCodex, "shell_command") || !strings.Contains(rCodex, "README.md") {
		t.Fatalf("codex custom_tool_call missing from richQuery: %q", rCodex)
	}
	if strings.Contains(rCodex, "secret tool stdout") {
		t.Fatalf("codex custom_tool_call_output leaked into richQuery: %q", rCodex)
	}

	// 3. openai_compatible mount serving Anthropic Messages preserves tool_use metadata.
	compatAnthropic := `{"messages":[{"role":"user","content":[{"type":"text","text":"find ledger timeout"}]},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"ledger/client.go"}}]}]}`
	_, rCompat := extractRichCompressionQuery("openai_compatible", "/compat/custom/v1/messages", []byte(compatAnthropic))
	if !strings.Contains(rCompat, "Read file_path=ledger/client.go") {
		t.Fatalf("anthropic-dialect compat mount lost tool_use context: %q", rCompat)
	}
}

type queryCaptureCompressor struct {
	stubCompressor
	compressQueries []string
	estimateQueries []string
}

func (c *queryCaptureCompressor) CompressSegmentQuery(segment []byte, query string) ([]byte, int, int) {
	c.compressQueries = append(c.compressQueries, query)
	return c.stubCompressor.CompressSegment(segment)
}

func (c *queryCaptureCompressor) EstimateSegmentQuery(segment []byte, query string) (int, int) {
	c.estimateQueries = append(c.estimateQueries, query)
	return 100, 40
}

func (c *queryCaptureCompressor) EstimateSegment(segment []byte) (int, int) {
	return 100, 40
}

func TestCompressModePassesLatestUserQueryToEveryLiveSegment(t *testing.T) {
	t.Parallel()
	var gotUpstreamBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotUpstreamBody = string(body)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, chatRespBody)
	}))
	defer upstream.Close()

	query := "find quarantined host omega"
	toolOutput := strings.Repeat(`[{"host":"alpha","status":"ok"},{"host":"quarantined-host-omega","status":"blocked"}]`, 12)
	body := `{"model":"gpt-5.5","messages":[{"role":"user","content":"` + query + `"},{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"inventory","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":` + quoteJSON(toolOutput) + `}]}`
	comp := &queryCaptureCompressor{stubCompressor: stubCompressor{
		out:       []byte("X"),
		before:    100,
		after:     40,
		handle:    "ccr_query",
		recovered: []byte(toolOutput),
	}}
	sink := &captureSink{}
	srv := New(Config{
		Adapters:       []providers.Adapter{openai.New(upstream.URL)},
		Auth:           stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "compress"}},
		Creds:          stubCreds{key: "sk-byok"},
		Sink:           sink,
		Compressor:     comp,
		RecoveryViaMCP: true,
		HTTPClient:     &http.Client{},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if len(comp.compressQueries) == 0 {
		t.Fatal("query-aware compressor was not used")
	}
	for i, got := range comp.compressQueries {
		if got != query {
			t.Fatalf("compress query[%d] = %q, want %q", i, got, query)
		}
	}
	if strings.Contains(gotUpstreamBody, "quarantined-host-omega") {
		t.Fatalf("upstream still received uncompressed tool output: %s", gotUpstreamBody)
	}
}

func TestObserveEstimateUsesSameLatestUserQuery(t *testing.T) {
	t.Parallel()
	var gotUpstreamBody string
	upstream := echoUpstream(t, &gotUpstreamBody)
	defer upstream.Close()

	query := "find quarantined host omega"
	toolOutput := strings.Repeat(`[{"host":"alpha"},{"host":"quarantined-host-omega"}]`, 16)
	body := `{"model":"gpt-5.5","messages":[{"role":"user","content":"` + query + `"},{"role":"tool","tool_call_id":"c1","content":` + quoteJSON(toolOutput) + `}]}`
	comp := &queryCaptureCompressor{}
	sink := &captureSink{}
	srv := New(Config{
		Adapters:        []providers.Adapter{openai.New(upstream.URL)},
		Auth:            stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "record"}},
		Creds:           stubCreds{key: "sk-byok"},
		Sink:            sink,
		Compressor:      comp,
		ObserveEstimate: true,
		HTTPClient:      &http.Client{},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if gotUpstreamBody != body {
		t.Fatal("observe estimate changed forwarded request bytes")
	}
	if len(comp.estimateQueries) == 0 {
		t.Fatal("query-aware estimator was not used")
	}
	for i, got := range comp.estimateQueries {
		if got != query {
			t.Fatalf("estimate query[%d] = %q, want %q", i, got, query)
		}
	}
}

func quoteJSON(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + replacer.Replace(value) + `"`
}

func TestExtractCompressionQuerySkipsHarnessEnvelopesAndIsolatesParallelToolCalls(t *testing.T) {
	t.Parallel()

	// 1. Leading <system-reminder> in user message must not hide the human's actual ask.
	body1 := `{"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>User opened file.go in editor</system-reminder>"},{"type":"text","text":"Review the entire file line by line"}]},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"file.go"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"file body"},{"type":"text","text":"<system-reminder>Trailing workspace reminder</system-reminder>"}]}]}`
	uQ, rQ := extractRichCompressionQuery("anthropic", "/v1/messages", []byte(body1))
	if uQ != "Review the entire file line by line" {
		t.Fatalf("userQuery = %q, want actual human prompt (not <system-reminder>)", uQ)
	}
	if !strings.HasSuffix(rQ, "Review the entire file line by line") {
		t.Fatalf("richQuery = %q, missing trailing human prompt", rQ)
	}

	// 2. Parallel tool calls receive their own matched tool_use metadata rather than sibling metadata.
	body2 := `{"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Check auth and refund logic"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"pkg/auth/jwt.go"}},{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"pkg/billing/refund.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"JWT_BODY"},{"type":"tool_result","tool_use_id":"t2","content":"REFUND_BODY"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"Done checking"}]},` +
		`{"role":"user","content":[{"type":"text","text":"Now inspect metrics.go"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t3","name":"Read","input":{"file_path":"pkg/metrics.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t3","content":"METRICS_BODY"}]}` +
		`]}`
	blocks := []rewritableBlock{
		{kind: "tool_result", content: []byte("JWT_BODY")},
		{kind: "tool_result", content: []byte("REFUND_BODY")},
		{kind: "tool_result", content: []byte("METRICS_BODY")},
	}
	bqs := extractBlockCompressionQueries("anthropic", "/v1/messages", []byte(body2), blocks, "fallback", "fallback")
	if !strings.Contains(bqs[0].richQuery, "jwt.go") || strings.Contains(bqs[0].richQuery, "refund.go") {
		t.Fatalf("block 0 richQuery polluted by sibling tool call: %q", bqs[0].richQuery)
	}
	if !strings.Contains(bqs[1].richQuery, "refund.go") || strings.Contains(bqs[1].richQuery, "jwt.go") {
		t.Fatalf("block 1 richQuery polluted by sibling tool call: %q", bqs[1].richQuery)
	}
	// Frozen earlier blocks keep the earlier user turn's query (preserving 0 cache busts).
	if bqs[0].userQuery != "Check auth and refund logic" || bqs[2].userQuery != "Now inspect metrics.go" {
		t.Fatalf("chronological block user queries drifted: b0=%q b2=%q", bqs[0].userQuery, bqs[2].userQuery)
	}

	// 3. Follow-up user text in the SAME message after a tool_result must NOT
	// retroactively replace the originating query for that tool_result.
	body3 := `{"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"Review the entire file line by line"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"app.go"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"APP_BODY"},{"type":"text","text":"Actually only check Foo()"}]}` +
		`]}`
	bqs3 := extractBlockCompressionQueries("anthropic", "/v1/messages", []byte(body3), []rewritableBlock{{kind: "tool_result", content: []byte("APP_BODY")}}, "fallback", "fallback")
	if bqs3[0].userQuery != "Review the entire file line by line" {
		t.Fatalf("follow-up text overwrote tool_result originating query: got %q", bqs3[0].userQuery)
	}

	// 4. Gemini parallel calls + multi-field responses preserve wire order and per-call intent.
	gemBody := `{"contents":[` +
		`{"role":"user","parts":[{"text":"Check auth and billing"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"file_path":"auth.go"}}},{"functionCall":{"name":"read_file","args":{"file_path":"billing.go"}}}]},` +
		`{"role":"user","parts":[` +
		`{"functionResponse":{"name":"read_file","response":{"stdout":"AUTH_STDOUT","stderr":"AUTH_STDERR"}}},` +
		`{"functionResponse":{"name":"read_file","response":{"stdout":"BILL_STDOUT"}}},` +
		`{"text":"Now summarize"}` +
		`]}]}`
	gemBlocks := []rewritableBlock{
		{kind: "tool_result", content: []byte("AUTH_STDOUT")},
		{kind: "tool_result", content: []byte("AUTH_STDERR")},
		{kind: "tool_result", content: []byte("BILL_STDOUT")},
	}
	for iter := 0; iter < 15; iter++ {
		gb := extractBlockCompressionQueries("gemini", "/v1beta/models/gemini-2.5-flash:generateContent", []byte(gemBody), gemBlocks, "fallback", "fallback")
		if gb[0].userQuery != "Check auth and billing" || !strings.Contains(gb[0].richQuery, "auth.go") || strings.Contains(gb[0].richQuery, "billing.go") {
			t.Fatalf("iter %d: gemini block 0 mismatch: %+v", iter, gb[0])
		}
		if gb[1].userQuery != "Check auth and billing" || !strings.Contains(gb[1].richQuery, "auth.go") {
			t.Fatalf("iter %d: gemini block 1 mismatch (wire-order drift): %+v", iter, gb[1])
		}
		if gb[2].userQuery != "Check auth and billing" || !strings.Contains(gb[2].richQuery, "billing.go") || strings.Contains(gb[2].richQuery, "auth.go") {
			t.Fatalf("iter %d: gemini block 2 mismatch: %+v", iter, gb[2])
		}
	}
}
