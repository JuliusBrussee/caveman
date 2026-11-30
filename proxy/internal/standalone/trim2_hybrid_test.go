package standalone

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/internal/config"
	"github.com/JuliusBrussee/caveman/proxy/internal/gateway"
	"github.com/JuliusBrussee/caveman/proxy/internal/store"
)

func buildProseDocument() []byte {
	topics := []string{
		"Quarterly regional distribution centers rotate pallets across cold-chain bays before morning dispatch.",
		"Packaging suppliers switched corrugated flute grades for fragile glassware shipments heading north.",
		"Fleet telematics reported improved tire pressure compliance across interstate freight corridors.",
		"Customs brokers updated tariff classification tables for seasonal textile imports arriving via rail.",
		"Warehouse lighting retrofits reduced overnight kilowatt draw throughout the secondary staging annex.",
		"Forklift battery charging racks now stagger peak amperage during midday shift transitions.",
		"Dock scheduling teams coordinated carrier arrival windows to minimize yard congestion on Fridays.",
		"Barcode scanner firmware updates streamlined handheld picking workflows in the mezzanine aisles.",
		"Return-merchandise triage desks categorized refurbished electronics separately from unopened stock.",
		"Safety auditors verified emergency exit signage and sprinkler manifold pressure across loading zones.",
		"Regional dispatchers balanced parcel cube utilization across partner parcel hubs in the Midwest.",
		"Cold-storage humidity sensors calibrated cleanly after routine quarterly HVAC filter replacements.",
	}
	var b strings.Builder
	for i := range 72 {
		if i == 43 {
			b.WriteString("Checkout payments failed because ledger-db timed out after 30s in LedgerClient.charge (ledger/client.go:88).\n")
		} else {
			fmt.Fprintf(&b, "Note %02d (depot %c-%d): %s Reference code ref-%04x.\n", i, 'A'+rune(i%26), 200+i*7, topics[i%len(topics)], 0x1000+i*37)
		}
	}
	return []byte(b.String())
}

func TestHybridTrim2FallbackAndLevels(t *testing.T) {
	ccrStore, err := ccr.Open(filepath.Join(t.TempDir(), "ccr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ccrStore.Close()

	doc := buildProseDocument()
	query := "Why did checkout payment fail in LedgerClient.charge?"

	offComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "off").(gateway.RichQueryAwareCompressor)
	consComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "conservative").(gateway.RichQueryAwareCompressor)
	balComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "balanced").(gateway.RichQueryAwareCompressor)
	aggComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "aggressive").(gateway.RichQueryAwareCompressor)
	maxComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "max").(gateway.RichQueryAwareCompressor)

	offOut, _, offAfter := offComp.CompressSegmentRichQuery(doc, query, query)
	consOut, consBefore, consAfter := consComp.CompressSegmentRichQuery(doc, query, query)
	balOut, balBefore, balAfter := balComp.CompressSegmentRichQuery(doc, query, query)
	aggOut, _, aggAfter := aggComp.CompressSegmentRichQuery(doc, query, query)
	maxOut, _, maxAfter := maxComp.CompressSegmentRichQuery(doc, query, query)

	if balAfter >= balBefore {
		t.Fatalf("balanced hybrid did not compress long prose: before=%d after=%d", balBefore, balAfter)
	}
	if balAfter >= offAfter && offAfter > 0 {
		t.Fatalf("balanced hybrid (%d tok) should improve on trim_level=off (%d tok)", balAfter, offAfter)
	}
	if consBefore != balBefore || consAfter >= consBefore {
		t.Fatalf("conservative hybrid failed to compress long prose: before=%d after=%d", consBefore, consAfter)
	}
	if maxAfter > aggAfter || aggAfter > consAfter {
		t.Fatalf("expected non-increasing token count across levels: cons=%d bal=%d agg=%d max=%d", consAfter, balAfter, aggAfter, maxAfter)
	}
	for name, out := range map[string][]byte{"off": offOut, "conservative": consOut, "balanced": balOut, "aggressive": aggOut, "max": maxOut} {
		if !bytes.Contains(out, []byte("ledger-db timed out")) {
			t.Errorf("level %q dropped the answer line:\n%s", name, string(out))
		}
	}
}

func TestHybridTrim2PreservesSystemReminderAndExhaustiveQueries(t *testing.T) {
	ccrStore, err := ccr.Open(filepath.Join(t.TempDir(), "ccr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ccrStore.Close()

	comp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "balanced").(gateway.RichQueryAwareCompressor)
	query := "Why did checkout payment fail in LedgerClient.charge?"

	// Trailing <system-reminder> must survive verbatim even when body is trimmed.
	reminder := "\n<system-reminder>Always run go test before committing.</system-reminder>"
	withReminder := append(buildProseDocument(), []byte(reminder)...)
	out, before, after := comp.CompressSegmentRichQuery(withReminder, query, query)
	if after >= before {
		t.Fatalf("expected compression on prose + trailing reminder: before=%d after=%d", before, after)
	}
	if !bytes.HasSuffix(out, []byte(reminder)) {
		t.Fatalf("trailing <system-reminder> was modified or dropped:\n%s", string(out))
	}

	// Standalone <system-reminder> must pass through untouched.
	standaloneReminder := []byte("<system-reminder>" + strings.Repeat("Important harness rule. ", 60) + "</system-reminder>")
	remOut, _, _ := comp.CompressSegmentRichQuery(standaloneReminder, query, query)
	if !bytes.Equal(remOut, standaloneReminder) {
		t.Fatalf("standalone <system-reminder> was altered")
	}

	// Exhaustive queries and bare vague continuations ("continue") must fail
	// closed even when assistant tool metadata (paths/commands) is prepended.
	doc := buildProseDocument()
	offComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "off").(gateway.RichQueryAwareCompressor)
	estComp := NewEstimateCompressorWithTrimLevel("balanced").(gateway.RichQueryAwareEstimator)
	estOff := NewEstimateCompressorWithTrimLevel("off").(gateway.RichQueryAwareEstimator)
	for _, tc := range []struct {
		userQ string
		richQ string
	}{
		{"review the entire file line by line", "Read file_path=notes.txt\nreview the entire file line by line"},
		{"continue", "Read file_path=ledger/client.go\ncontinue"},
		{"fix it", "Bash command=go test ./ledger/...\nfix it"},
	} {
		exOut, _, _ := comp.CompressSegmentRichQuery(doc, tc.userQ, tc.richQ)
		offOut, _, _ := offComp.CompressSegmentRichQuery(doc, tc.userQ, tc.richQ)
		if !bytes.Equal(exOut, offOut) {
			t.Fatalf("query %q (rich=%q): tool metadata bypassed fail-closed refusal", tc.userQ, tc.richQ)
		}
		_, estA := estComp.EstimateSegmentRichQuery(doc, tc.userQ, tc.richQ)
		_, estOffA := estOff.EstimateSegmentRichQuery(doc, tc.userQ, tc.richQ)
		if estA != estOffA {
			t.Fatalf("query %q: observe-estimate bypassed fail-closed refusal: got %d want %d", tc.userQ, estA, estOffA)
		}
	}
}

func TestAnthropicUserPromptNeverRewrittenByTrim2AndTrimOffDoesNotReplay(t *testing.T) {
	var upstreamBodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		upstreamBodies = append(upstreamBodies, raw)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":120,"output_tokens":10}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	spend, err := store.Open(filepath.Join(dir, "caveman.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer spend.Close()
	recovery, err := ccr.Open(filepath.Join(dir, "ccr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()

	newSrv := func(level string) *gateway.Server {
		cfg := config.Config{
			Mode:      "compress",
			TrimLevel: level,
			Providers: map[string]config.ProviderConfig{
				"anthropic": {BaseURL: upstream.URL},
			},
		}
		return New(cfg, spend, Options{
			HTTPClient:     &http.Client{},
			Compressor:     NewEngineCompressorWithTrimLevel(recovery, nil, level),
			PrefixCache:    spend,
			RecoveryViaMCP: true,
		})
	}

	doc := string(buildProseDocument())
	send := func(srv *gateway.Server, payload []byte) {
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(payload))
		req.Header.Set("x-api-key", "test-api-key")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("content-type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
	}

	// 1. Send the exact same prose document as ordinary human prompt text in a user message.
	userPromptPayload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 256,
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Why did checkout payment fail in LedgerClient.charge?"},
				map[string]any{"type": "text", "text": doc},
			}},
		},
	})
	balSrv := newSrv("balanced")
	send(balSrv, userPromptPayload)

	var gotUserReq map[string]any
	if err := json.Unmarshal(upstreamBodies[0], &gotUserReq); err != nil {
		t.Fatal(err)
	}
	userBlocks := gotUserReq["messages"].([]any)[0].(map[string]any)["content"].([]any)
	gotUserDoc := userBlocks[1].(map[string]any)["text"].(string)
	if gotUserDoc != doc {
		t.Fatalf("ordinary human user prompt text was rewritten by trim-2: orig=%d got=%d", len(doc), len(gotUserDoc))
	}

	// 2. Send the same document as a tool_result under balanced -> MUST compress.
	toolPayload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 256,
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Why did checkout payment fail in LedgerClient.charge?"}}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "ledger/client.go"}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": doc}}},
		},
	})
	send(balSrv, toolPayload)
	var gotBalToolReq map[string]any
	if err := json.Unmarshal(upstreamBodies[1], &gotBalToolReq); err != nil {
		t.Fatal(err)
	}
	gotBalTool := gotBalToolReq["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	if len(gotBalTool) >= len(doc) {
		t.Fatalf("tool_result was not compressed under trim_level=balanced: orig=%d got=%d", len(doc), len(gotBalTool))
	}

	// 3. Send the exact same tool_result under trim_level=off sharing the same PrefixCache -> must NOT replay the balanced trim-2 cut!
	offSrv := newSrv("off")
	send(offSrv, toolPayload)
	var gotOffToolReq map[string]any
	if err := json.Unmarshal(upstreamBodies[2], &gotOffToolReq); err != nil {
		t.Fatal(err)
	}
	gotOffTool := gotOffToolReq["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	if gotOffTool != doc {
		t.Fatalf("trim_level=off replayed an earlier trim-2 replacement: orig=%d got=%d", len(doc), len(gotOffTool))
	}
}

func TestHybridTrim2ObserveEstimateWritesZeroCCRRows(t *testing.T) {
	est := NewEstimateCompressorWithTrimLevel("balanced").(gateway.RichQueryAwareEstimator)
	doc := buildProseDocument()
	before, after := est.EstimateSegmentRichQuery(doc, "Why did checkout payment fail in LedgerClient.charge?", "Why did checkout payment fail in LedgerClient.charge?")
	if before <= 0 || after >= before {
		t.Fatalf("expected observe-estimate reduction from hybrid trim-2: before=%d after=%d", before, after)
	}
}

func TestAnthropicMultiTurnHybridPrefixStabilityAndCCRRecovery(t *testing.T) {
	var upstreamBodies [][]byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		upstreamBodies = append(upstreamBodies, raw)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":120,"output_tokens":10}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	spend, err := store.Open(filepath.Join(dir, "caveman.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer spend.Close()
	recovery, err := ccr.Open(filepath.Join(dir, "ccr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()

	cfg := config.Config{
		Mode:      "compress",
		TrimLevel: "balanced",
		Providers: map[string]config.ProviderConfig{
			"anthropic": {BaseURL: upstream.URL},
		},
	}
	comp := NewEngineCompressorWithTrimLevel(recovery, nil, cfg.TrimLevel)
	srv := New(cfg, spend, Options{
		HTTPClient:     &http.Client{},
		Compressor:     comp,
		PrefixCache:    spend,
		RecoveryViaMCP: true,
	})

	toolBody := string(buildProseDocument())
	turn1Payload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 256,
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Why did checkout payment fail?"}}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "ledger/client.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": toolBody},
			}},
		},
	})

	send := func(payload []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(payload))
		req.Header.Set("x-api-key", "test-api-key")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("content-type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		return rec
	}

	send(turn1Payload)

	// Turn 2 repeats Turn 1's exact original tool_result as frozen history and adds a follow-up user turn.
	turn2Payload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 256,
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Why did checkout payment fail?"}}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "ledger/client.go"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": toolBody},
			}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "LedgerClient.charge timed out."}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Propose a fix."}}},
		},
	})
	send(turn2Payload)

	if len(upstreamBodies) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(upstreamBodies))
	}
	extractToolResult := func(body []byte) string {
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		msgs := m["messages"].([]any)
		msg2 := msgs[2].(map[string]any)
		blk := msg2["content"].([]any)[0].(map[string]any)
		return blk["content"].(string)
	}
	tr1 := extractToolResult(upstreamBodies[0])
	tr2 := extractToolResult(upstreamBodies[1])
	if len(tr1) >= len(toolBody) {
		t.Fatalf("turn 1 tool_result was not compressed: orig=%d got=%d", len(toolBody), len(tr1))
	}
	if !strings.Contains(tr1, "ledger-db timed out") {
		t.Fatalf("turn 1 dropped answer evidence:\n%s", tr1)
	}
	if tr1 != tr2 {
		t.Fatalf("cache-prefix instability: turn 2 frozen tool_result diverged from turn 1!\nturn1:\n%s\nturn2:\n%s", tr1, tr2)
	}
	// Verify byte-exact CCR recovery from the embedded <<ccr:...>> handle.
	idx := strings.Index(tr1, "<<ccr:")
	if idx < 0 {
		t.Fatalf("missing <<ccr:...>> handle in compressed tool_result:\n%s", tr1)
	}
	rest := tr1[idx+len("<<ccr:"):]
	end := strings.Index(rest, ">>")
	handle := rest[:end]
	recovered, err := comp.(gateway.Retriever).RetrieveOriginal(handle, "")
	if err != nil {
		t.Fatalf("RetrieveOriginal(%q) failed: %v", handle, err)
	}
	if string(recovered) != toolBody {
		t.Fatalf("CCR recovery mismatch: got %d bytes, want %d bytes", len(recovered), len(toolBody))
	}
}

func TestEngineCompressorEpochLineScorer(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	comp := NewEngineCompressorWithTrimLevel(store, nil, "balanced")
	scorer, ok := comp.(gateway.EpochLineScorer)
	if !ok {
		t.Fatal("engineCompressor must implement gateway.EpochLineScorer")
	}
	payload := []byte("2026-10-11T03:00:00Z INFO heartbeat ok\n2026-10-11T03:00:01Z ERROR ledger-db connection timeout\n2026-10-11T03:00:02Z INFO heartbeat ok\n")
	lines, scores, ok := scorer.ScoreLinesForEpoch(payload, "Why did ledger-db time out?")
	if !ok || len(lines) != len(scores) || len(lines) < 3 {
		t.Fatalf("ScoreLinesForEpoch failed: ok=%v lines=%d scores=%d", ok, len(lines), len(scores))
	}
	if scores[1] <= scores[0] || scores[1] <= scores[2] {
		t.Fatalf("expected error line to outscore heartbeats, got scores=%v", scores)
	}

	offComp := NewEngineCompressorWithTrimLevel(store, nil, "off")
	if _, _, ok := offComp.(gateway.EpochLineScorer).ScoreLinesForEpoch(payload, "Why did ledger-db time out?"); ok {
		t.Fatal("ScoreLinesForEpoch must fail closed when trim_level is off")
	}
}

type stubRT func(*http.Request) (*http.Response, error)

func (f stubRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newInMemoryAnthropicClient(bodies *[][]byte) *http.Client {
	return &http.Client{
		Transport: stubRT(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			*bodies = append(*bodies, raw)
			resp := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":100,"output_tokens":10}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(resp)),
			}, nil
		}),
	}
}

func TestHybridTrim2QueryScopedPrefixCacheNoCrossSessionPoisoningAndZeroCacheBusts(t *testing.T) {
	var upstreamBodies [][]byte
	dir := t.TempDir()
	spend, err := store.Open(filepath.Join(dir, "caveman.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer spend.Close()
	recovery, err := ccr.Open(filepath.Join(dir, "ccr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()

	cfg := config.Config{
		Mode:      "compress",
		TrimLevel: "smart_max",
		Providers: map[string]config.ProviderConfig{"anthropic": {BaseURL: "https://api.anthropic.com"}},
	}
	srv := New(cfg, spend, Options{
		HTTPClient:     newInMemoryAnthropicClient(&upstreamBodies),
		Compressor:     NewEngineCompressorWithTrimLevel(recovery, nil, "smart_max"),
		PrefixCache:    spend,
		RecoveryViaMCP: true,
	})

	var srcB strings.Builder
	srcB.WriteString("package platform\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"time\"\n)\n\n")
	srcB.WriteString("func VerifyJWTToken(tok string, now time.Time) (string, error) {\n\tif tok == \"\" {\n\t\treturn \"\", errors.New(\"empty jwt token\")\n\t}\n\tif len(tok) < 32 {\n\t\treturn \"\", errors.New(\"malformed jwt signature\")\n\t}\n\treturn \"ok\", nil\n}\n\n")
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&srcB, "func internalMetricHelper%02d(ctx context.Context, metric int) int {\n\tif metric < 0 {\n\t\treturn 0\n\t}\n\treturn metric + %d\n}\n\n", i, i+1)
	}
	srcB.WriteString("func CalculatePartialRefund(invoiceCents, daysUsed, totalDays int) (int, error) {\n\tif totalDays <= 0 {\n\t\treturn 0, errors.New(\"invalid billing period\")\n\t}\n\tremaining := totalDays - daysUsed\n\trefund := (invoiceCents*remaining)/totalDays - 500\n\tif refund < 0 {\n\t\treturn 0, nil\n\t}\n\treturn refund, nil\n}\n")
	fileBody := srcB.String()

	send := func(sessionID string, msgs []any) []byte {
		payload, _ := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 256,
			"messages":   msgs,
		})
		req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewReader(payload))
		req.Header.Set("x-api-key", "test-key")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-cave-session", sessionID)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		return upstreamBodies[len(upstreamBodies)-1]
	}
	extractTR := func(body []byte, msgIdx int) string {
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return m["messages"].([]any)[msgIdx].(map[string]any)["content"].([]any)[0].(map[string]any)["content"].(string)
	}

	// Session 1 Turn 1: asks about VerifyJWTToken
	s1Msgs := []any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "How does VerifyJWTToken validate malformed jwt signatures?"}}},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "platform.go"}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": fileBody}}},
	}
	tr1 := extractTR(send("sess-1", s1Msgs), 2)
	if len(tr1) >= len(fileBody) {
		t.Fatalf("expected session 1 read to compress: %d >= %d", len(tr1), len(fileBody))
	}
	if !strings.Contains(tr1, "malformed jwt signature") {
		t.Fatalf("Session 1 dropped target VerifyJWTToken body:\n%s", tr1)
	}

	// Session 1 Turn 2: follow-up turn with DIFFERENT user prompt must still replay frozen Turn 1 byte-identically (0 cache bust!).
	s1Turn2 := append(append([]any(nil), s1Msgs...),
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Checked JWT validation."}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Now explain CalculatePartialRefund instead."}}},
	)
	tr1Frozen := extractTR(send("sess-1", s1Turn2), 2)
	if tr1Frozen != tr1 {
		t.Fatalf("frozen Turn 1 tool_result drifted on Turn 2 follow-up (cache bust!)")
	}

	// Session 2 (new session): asks about CalculatePartialRefund -> MUST NOT replay Session 1's JWT-pruned cut!
	s2Msgs := []any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "How does CalculatePartialRefund subtract the admin fee?"}}},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "platform.go"}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": fileBody}}},
	}
	tr2 := extractTR(send("sess-2", s2Msgs), 2)
	if tr2 == tr1 {
		t.Fatalf("Session 2 replayed Session 1's query-trimmed cache entry")
	}
	if !strings.Contains(tr2, "- 500") {
		t.Fatalf("Session 2 poisoned or body-elided: missing refund fee '- 500':\n%s", tr2)
	}

	// Session 3 (exhaustive review query with leading <system-reminder>): MUST fail closed verbatim!
	s3Msgs := []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "<system-reminder>User opened platform.go in editor.</system-reminder>"},
			map[string]any{"type": "text", "text": "Review this entire file line by line and audit every function."},
		}},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "platform.go"}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": fileBody}}},
	}
	tr3 := extractTR(send("sess-3", s3Msgs), 2)
	if tr3 != fileBody {
		t.Fatalf("Session 3 exhaustive review did not receive verbatim file (got %d vs %d bytes)", len(tr3), len(fileBody))
	}
}

func TestHybridTrim2ProtectsStructuredJSONAndHTML(t *testing.T) {
	ccrStore, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer ccrStore.Close()

	// 1. Structural JSON pass-through must never fall back to broken line-trimmed JSON.
	rawJSON, err := os.ReadFile("../../../engine/evals/fixtures/tool_output.json")
	if err != nil {
		t.Fatal(err)
	}
	smartComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "smart_max").(gateway.RichQueryAwareCompressor)
	outJSON, _, _ := smartComp.CompressSegmentRichQuery(rawJSON, "What JSON field name carries warning messages?", "What JSON field name carries warning messages?")
	if !json.Valid(outJSON) {
		t.Fatalf("hybridTrim2 produced invalid JSON:\n%s", string(outJSON))
	}

	// 2. HTML dashboard under aggressive/max must keep structural Engine result (preserving svc-27 & CRITICAL).
	rawHTML, err := os.ReadFile("../../../engine/evals/fixtures/dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	qHTML := "Answer exactly with the name of the service that is breaching its SLO."
	aggComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "aggressive").(gateway.RichQueryAwareCompressor)
	outHTML, _, _ := aggComp.CompressSegmentRichQuery(rawHTML, qHTML, qHTML)
	if !bytes.Contains(outHTML, []byte("svc-27")) || !bytes.Contains(outHTML, []byte("CRITICAL")) {
		t.Fatalf("aggressive hybrid dropped HTML dashboard SLO breach rows:\n%s", string(outHTML))
	}

	// 3. Exhaustive whole-file review of a Go file containing diff header literals
	// must fail closed verbatim even though trim-2's shape classifier sees diff headers.
	goWithDiffLit := []byte("package sample\n\nconst fixture = \"diff --git a/x.go b/x.go\\n@@ -1,2 +1,2 @@\\n-old\\n+new\\n\"\n\n" +
		strings.Repeat("func helperFunc(v int) int {\n\tif v < 0 {\n\t\treturn 0\n\t}\n\treturn v + 1\n}\n\n", 18))
	exQ := "Review this entire file line by line"
	outGo, _, _ := smartComp.CompressSegmentRichQuery(goWithDiffLit, exQ, exQ)
	if !bytes.Equal(outGo, goWithDiffLit) {
		t.Fatalf("exhaustive review elided Go file containing diff literal: orig=%d got=%d", len(goWithDiffLit), len(outGo))
	}

	// 4. Small active code file declined by trim-2 must fail toward verbatim original,
	// never falling back to blind query-agnostic `{ /* caveman: body elided */ }`.
	smallGo := []byte("package tiny\n\nimport \"errors\"\n\nfunc CheckToken(tok string) error {\n\tif tok == \"\" {\n\t\treturn errors.New(\"empty\")\n\t}\n\tif len(tok) < 12 {\n\t\treturn errors.New(\"short\")\n\t}\n\treturn nil\n}\n\nfunc Helper(v int) int {\n\tif v < 0 {\n\t\treturn 0\n\t}\n\treturn v * 2\n}\n")
	outSmall, _, _ := smartComp.CompressSegmentRichQuery(smallGo, "Why does CheckToken reject short tokens?", "Read file_path=tiny.go\nWhy does CheckToken reject short tokens?")
	if bytes.Contains(outSmall, []byte("body elided")) {
		t.Fatalf("smart_max fell back to blind codeCompressor body elision on small active code file:\n%s", string(outSmall))
	}
	if !bytes.Equal(outSmall, smallGo) {
		t.Fatalf("expected verbatim fail-open on small active code file, got:\n%s", string(outSmall))
	}
}
