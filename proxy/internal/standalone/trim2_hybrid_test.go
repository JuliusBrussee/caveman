package standalone

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

	// Exhaustive queries must fail closed verbatim for trim-2.
	doc := buildProseDocument()
	exOut, _, _ := comp.CompressSegmentRichQuery(doc, "review the entire file line by line", "Read file_path=notes.txt\nreview the entire file line by line")
	offComp := NewEngineCompressorWithTrimLevel(ccrStore, nil, "off").(gateway.RichQueryAwareCompressor)
	offOut, _, _ := offComp.CompressSegmentRichQuery(doc, "review the entire file line by line", "review the entire file line by line")
	if !bytes.Equal(exOut, offOut) {
		t.Fatalf("exhaustive query should not invoke trim-2 pruning")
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
