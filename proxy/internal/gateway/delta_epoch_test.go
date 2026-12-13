package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

// passThroughStoreCompressor leaves live blocks uncompressed (so tests can isolate
// cross-turn delta and aged epoch compaction without Engine shrinking them first).
type passThroughStoreCompressor struct {
	store *ccr.Store
}

func (c *passThroughStoreCompressor) CompressSegment(seg []byte) ([]byte, int, int) {
	return seg, 0, 0
}

func (c *passThroughStoreCompressor) StoreOriginal(body []byte) (string, error) {
	return c.store.Put(ccr.Recovery{ContentType: "text", Compressor: "gateway", Original: body})
}

func (c *passThroughStoreCompressor) ScoreLinesForEpoch(seg []byte, _ string) ([]string, []float64, bool) {
	lines := strings.Split(string(seg), "\n")
	scores := make([]float64, len(lines))
	for i, ln := range lines {
		if strings.Contains(ln, "KEY_SIGNAL") || strings.Contains(ln, "ERROR:") {
			scores[i] = 0.99
		} else {
			scores[i] = 0.05
		}
	}
	return lines, scores, true
}

func extractAnthropicToolTexts(t *testing.T, rawBody []byte) []string {
	t.Helper()
	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		t.Fatalf("unmarshal upstream body: %v", err)
	}
	var out []string
	for _, m := range parsed.Messages {
		for _, c := range m.Content {
			if c.Type == "tool_result" {
				out = append(out, c.Content)
			}
		}
	}
	return out
}

func TestCrossTurnDeltaElidesRepeatedRunsAndPreservesPrefix(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	rt := &dedupRoundTripper{}
	sink := &captureSink{}
	pc := newMemPrefixCache()
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           sink,
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    pc,
		RecoveryViaMCP: true,
		HTTPClient:     &http.Client{Transport: rt},
	})

	var shared strings.Builder
	for i := 0; i < 24; i++ {
		fmt.Fprintf(&shared, "worker-pool-alpha shard=%02d health=ok queue_depth=0 latency_p50=11ms latency_p99=24ms\n", i)
	}
	reminder := "\n<system-reminder>\nKeep tool output grounded.\n</system-reminder>"
	blockA := "run_id=1001\n" + shared.String() + "summary: all 24 shards healthy\n"
	blockB := "run_id=1002\n" + shared.String() + "ERROR: shard 07 connection refused on port 5432\n" + reminder

	send := func(session string, msgs []map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 128,
			"system":     "You are a coding assistant.",
			"messages":   msgs,
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-ant-test")
		req.Header.Set("x-cave-session", session)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
	}

	// Turn 1: sends blockA
	msgs := []map[string]any{
		{"role": "user", "content": []map[string]any{{"type": "text", "text": "check cluster status"}}},
		{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_1", "name": "Bash", "input": map[string]any{"command": "status"}}}},
		{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_1", "content": blockA}}},
	}
	send("sess-delta-1", msgs)

	// Turn 2: appends blockB (not byte-identical to blockA, shares 24 verbatim lines)
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_2", "name": "Bash", "input": map[string]any{"command": "status"}}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_2", "content": blockB}}},
	)
	send("sess-delta-1", msgs)

	turn2Tools := extractAnthropicToolTexts(t, rt.bodies[1])
	if len(turn2Tools) != 2 {
		t.Fatalf("turn2 tool count = %d, want 2", len(turn2Tools))
	}
	if !strings.Contains(turn2Tools[1], "lines identical to earlier tool output") {
		t.Fatalf("expected cross-turn delta marker in turn 2 blockB, got:\n%s", turn2Tools[1])
	}
	if !strings.Contains(turn2Tools[1], "ERROR: shard 07 connection refused") {
		t.Fatalf("new error line was dropped from blockB:\n%s", turn2Tools[1])
	}
	if !strings.Contains(turn2Tools[1], "<system-reminder>\nKeep tool output grounded.\n</system-reminder>") {
		t.Fatalf("trailing <system-reminder> was dropped:\n%s", turn2Tools[1])
	}
	handle := ccrHandleOf([]byte(turn2Tools[1]))
	if handle == "" {
		t.Fatalf("missing CCR handle on delta-elided blockB:\n%s", turn2Tools[1])
	}
	rec, err := store.Get(handle)
	if err != nil || string(rec) != blockB {
		t.Fatalf("CCR recovery mismatch: err=%v len=%d want=%d", err, len(rec), len(blockB))
	}

	// Turn 3: follow-up turn must replay turn 2's blockB byte-identically (0 cache bust)
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "investigating shard 07"}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "restart shard 07"}}},
	)
	send("sess-delta-1", msgs)
	turn3Tools := extractAnthropicToolTexts(t, rt.bodies[2])
	if turn3Tools[1] != turn2Tools[1] {
		t.Fatalf("frozen delta block drifted between turn 2 and turn 3!\nturn2:\n%s\nturn3:\n%s", turn2Tools[1], turn3Tools[1])
	}
	if sink.last(t).CacheBustCause == bustCauseCaveman {
		t.Fatalf("unexpected caveman cache bust on turn 3")
	}

	// Separate conversation that NEVER saw blockA must NOT receive a dangling delta marker for blockB!
	otherMsgs := []map[string]any{
		{"role": "user", "content": []map[string]any{{"type": "text", "text": "check status fresh"}}},
		{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_9", "name": "Bash", "input": map[string]any{"command": "status"}}}},
		{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_9", "content": blockB}}},
	}
	send("sess-delta-2", otherMsgs)
	otherTools := extractAnthropicToolTexts(t, rt.bodies[3])
	if strings.Contains(otherTools[0], "lines identical to earlier tool output") {
		t.Fatalf("dangling delta marker leaked into unrelated conversation:\n%s", otherTools[0])
	}
}

func TestCrossTurnDeltaSkipsEditSensitiveCodeReads(t *testing.T) {
	idx := newCrossTurnDeltaIndex()
	var codeRead strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&codeRead, "    %2d→func handler%02d(ctx context.Context) error { return processLedgerItem(ctx, %d) }\n", i, i, i)
	}
	raw := []byte(codeRead.String())
	idx.addBlock(raw, [32]byte{1})
	if _, _, ok := idx.elideRepeatedRuns(raw); ok {
		t.Fatal("cross-turn delta must skip edit-sensitive arrow-gutter Read files")
	}
}

func TestEpochCompactionTTLOnlyAndByteStableReplay(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rt := &dedupRoundTripper{}
	sink := &captureSink{}
	pc := newMemPrefixCache()
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           sink,
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    pc,
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_only",
		EpochClock:     clock,
		HTTPClient:     &http.Client{Transport: rt},
	})

	makeLargeLog := func(turn int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "$ run-check --batch=%d\n", turn)
		fmt.Fprintf(&b, "HEADER_BATCH_%d initialized worker queue\n", turn)
		for i := 0; i < 65; i++ {
			fmt.Fprintf(&b, "batch=%d step=%03d info: scanning artifact segment %04d checksum=0x%08x elapsed=14ms\n", turn, i, turn*100+i, turn*997+i*31)
		}
		fmt.Fprintf(&b, "ERROR: batch %d failed verification on KEY_SIGNAL_%d\n", turn, turn)
		fmt.Fprintf(&b, "summary: 1 failed, 64 passed in batch %d\n", turn)
		if turn == 1 {
			b.WriteString("\n<system-reminder>\nPreserve this reminder.\n</system-reminder>")
		}
		return b.String()
	}

	send := func(msgs []map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 128,
			"system":     "You are a coding assistant.",
			"messages":   msgs,
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-ant-test")
		req.Header.Set("x-cave-session", "sess-epoch-ttl")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
	}

	var msgs []map[string]any
	var originals []string
	// Build 10 turns while hot (10s apart < 5m TTL): ttl_only must NEVER compact!
	for turn := 1; turn <= 10; turn++ {
		if turn > 1 {
			advance(10 * time.Second)
		}
		orig := makeLargeLog(turn)
		originals = append(originals, orig)
		tuID := fmt.Sprintf("tu_%d", turn)
		if turn == 1 {
			msgs = append(msgs, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "run verification batches"}}})
		}
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": tuID, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("run-check %d", turn)}}}},
			map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": tuID, "content": orig, "cache_control": map[string]any{"type": "ephemeral"}}}},
		)
		send(msgs)
		if strings.Contains(string(rt.bodies[len(rt.bodies)-1]), "aged tool output compacted") {
			t.Fatalf("turn %d: ttl_only must not compact before TTL expiry", turn)
		}
	}

	// Now advance clock past 5-minute prompt-cache TTL and send turn 11!
	advance(6 * time.Minute)
	orig11 := makeLargeLog(11)
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "tu_11", "name": "Bash", "input": map[string]any{"command": "run-check 11"}}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "tu_11", "content": orig11, "cache_control": map[string]any{"type": "ephemeral"}}}},
	)
	send(msgs)

	turn11Tools := extractAnthropicToolTexts(t, rt.bodies[len(rt.bodies)-1])
	if len(turn11Tools) != 11 {
		t.Fatalf("turn 11 tool count = %d, want 11", len(turn11Tools))
	}
	// Aged blocks [0..6] (11 - 4 = 7 aged blocks) should be compacted!
	for i := 0; i < 7; i++ {
		if !strings.Contains(turn11Tools[i], "aged tool output compacted") {
			t.Fatalf("aged block %d was not compacted after TTL expiry:\n%s", i, turn11Tools[i])
		}
		if !strings.Contains(turn11Tools[i], fmt.Sprintf("ERROR: batch %d failed verification on KEY_SIGNAL_%d", i+1, i+1)) {
			t.Fatalf("aged block %d dropped critical error/signal line:\n%s", i, turn11Tools[i])
		}
		h := ccrHandleOf([]byte(turn11Tools[i]))
		if h == "" {
			t.Fatalf("aged block %d missing CCR handle", i)
		}
		rec, err := store.Get(h)
		if err != nil || string(rec) != originals[i] {
			t.Fatalf("aged block %d CCR recovery failed: err=%v", i, err)
		}
	}
	// Block 0 must preserve its trailing <system-reminder> verbatim!
	if !strings.Contains(turn11Tools[0], "<system-reminder>\nPreserve this reminder.\n</system-reminder>") {
		t.Fatalf("aged block 0 dropped trailing <system-reminder>:\n%s", turn11Tools[0])
	}
	// Active tail blocks [7..10] (last 4 tool_result blocks) must stay untouched!
	for i := 7; i < 11; i++ {
		if strings.Contains(turn11Tools[i], "aged tool output compacted") {
			t.Fatalf("active tail block %d should not be compacted", i)
		}
	}
	if cause := sink.last(t).CacheBustCause; cause == bustCauseCaveman {
		t.Fatalf("epoch rollover was misclassified as caveman bust; got %q", cause)
	}

	// Turn 12 (10s later, hot): compacted aged blocks [0..6] must replay BYTE-IDENTICALLY (0 bust!)
	advance(10 * time.Second)
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "continuing analysis"}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "summarize root cause"}}},
	)
	send(msgs)
	turn12Tools := extractAnthropicToolTexts(t, rt.bodies[len(rt.bodies)-1])
	for i := 0; i < 7; i++ {
		if turn12Tools[i] != turn11Tools[i] {
			t.Fatalf("aged block %d drifted on turn 12 after epoch freeze!", i)
		}
	}
	if row := sink.last(t); row.CacheBust {
		t.Fatalf("turn 12 after epoch freeze triggered unexpected cache bust: cause=%q", row.CacheBustCause)
	}
}

func TestEpochCompactionTTLAwareLongHotSession(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Verify ttl_aware never compacts short hot sessions and triggers once on a
	// sufficiently large long hot session while keeping all subsequent turns stable.
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	rt := &dedupRoundTripper{}
	sink := &captureSink{}
	pc := newMemPrefixCache()
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           sink,
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    pc,
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_aware",
		EpochClock:     func() time.Time { return now },
		HTTPClient:     &http.Client{Transport: rt},
	})

	makePayload := func(turn int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "Report section %d: unique diagnostic telemetry dump\n", turn)
		// Early turns read large diagnostic dumps; recent tail turns perform
		// compact follow-up checks (realistic long-session workload where aged
		// history outweighs the active tail and passes hot cache break-even).
		rows := 120
		if turn > 14 {
			rows = 12
		}
		for i := 0; i < rows; i++ {
			fmt.Fprintf(&b, "unique-turn-%02d-row-%03d metric_alpha=%d metric_beta=%d node=srv-%d-%d note=distinct_payload_value_%d\n",
				turn, i, turn*1000+i, i*37+turn, turn, i%9, turn*131+i*17)
		}
		fmt.Fprintf(&b, "ERROR: turn %d critical KEY_SIGNAL_%d\n", turn, turn)
		return b.String()
	}

	var msgs []map[string]any
	compactedAtTurn := 0
	for turn := 1; turn <= 22; turn++ {
		now = now.Add(5 * time.Second) // continuously hot cache
		tuID := fmt.Sprintf("tu_h_%d", turn)
		if turn == 1 {
			msgs = append(msgs, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "analyze telemetry"}}})
		}
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": tuID, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("dump %d", turn)}}}},
			map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": tuID, "content": makePayload(turn), "cache_control": map[string]any{"type": "ephemeral"}}}},
		)
		payload, _ := json.Marshal(map[string]any{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 128,
			"system":     "You are a coding assistant.",
			"messages":   msgs,
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-ant-test")
		req.Header.Set("x-cave-session", "sess-epoch-hot")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("turn %d: status=%d body=%s", turn, w.Code, w.Body.String())
		}
		if turn < 12 && strings.Contains(string(rt.bodies[len(rt.bodies)-1]), "aged tool output compacted") {
			t.Fatalf("turn %d: short session must not trigger hot epoch compaction", turn)
		}
		if compactedAtTurn == 0 && strings.Contains(string(rt.bodies[len(rt.bodies)-1]), "aged tool output compacted") {
			compactedAtTurn = turn
		}
		if row := sink.last(t); row.CacheBustCause == bustCauseCaveman {
			t.Fatalf("turn %d: unexpected caveman bust", turn)
		}
	}
	if compactedAtTurn == 0 {
		t.Fatal("expected ttl_aware to trigger epoch compaction on large 20-turn hot session")
	}
}

func TestEpochCompactionProviderEconomicsAndCommandSupersession(t *testing.T) {
	anth := epochEconomicsFor("anthropic", "claude-sonnet-4-6", []byte(`{}`))
	if anth.writeMult != 1.25 || anth.readMult != 0.10 || anth.ttl != 5*time.Minute {
		t.Fatalf("unexpected anthropic economics: %+v", anth)
	}
	anth1h := epochEconomicsFor("anthropic", "claude-sonnet-4-6", []byte(`{"cache_control":{"type":"ephemeral","ttl":"1h"}}`))
	if anth1h.ttl != time.Hour {
		t.Fatalf("anthropic 1h ttl = %v, want 1h", anth1h.ttl)
	}
	oa5 := epochEconomicsFor("openai", "gpt-5.4", []byte(`{"prompt_cache_retention":"24h"}`))
	if oa5.writeMult != 1.00 || oa5.readMult != 0.10 || oa5.ttl != 24*time.Hour {
		t.Fatalf("unexpected openai gpt-5 economics: %+v", oa5)
	}
	gem := epochEconomicsFor("gemini", "gemini-3.1-pro", []byte(`{}`))
	if gem.writeMult != 1.00 || gem.readMult != 0.25 {
		t.Fatalf("unexpected gemini economics: %+v", gem)
	}
	compat := epochEconomicsFor("openai_compatible", "deepseek-chat", []byte(`{}`))
	if compat.writeMult != 1.00 || compat.readMult != 1.00 || compat.minSaveHot >= anth.minSaveHot {
		t.Fatalf("unexpected compat economics: %+v", compat)
	}

	// Read-only command supersession key accepts safe inspection commands and rejects mutating ones.
	k1, ok1 := agedReadOnlyCommandKey([]byte("$ git status\nOn branch main\n"))
	k2, ok2 := agedReadOnlyCommandKey([]byte("$   git   status \nOn branch feat\n"))
	if !ok1 || !ok2 || k1 != k2 {
		t.Fatalf("expected identical read-only command key for git status, ok=%v/%v", ok1, ok2)
	}
	if _, ok := agedReadOnlyCommandKey([]byte("$ git status > out.txt\n")); ok {
		t.Fatal("mutating redirect command must not be eligible for supersession")
	}
	if _, ok := agedReadOnlyCommandKey([]byte("$ git commit -m fix\n")); ok {
		t.Fatal("git commit must not be eligible for supersession")
	}

	// Shape-aware compaction retains higher line count for code than logs.
	var payload strings.Builder
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&payload, "line %03d: worker processed item %d with latency 12ms\n", i, i)
	}
	raw := []byte(payload.String())
	outLog, _, okL := compactAgedToolBlock(raw, raw, "check latency", false, false, "ccr_1", nil)
	outCode, _, okC := compactAgedToolBlock(raw, raw, "check latency", false, true, "ccr_1", nil)
	if !okL || !okC {
		t.Fatalf("expected both code and log aged compactions to succeed: okL=%v okC=%v", okL, okC)
	}
	if len(outLog) >= len(raw) || len(outCode) >= len(raw) {
		t.Fatalf("compacted output did not shrink: raw=%d log=%d code=%d", len(raw), len(outLog), len(outCode))
	}
}

func TestEpochCompactionPreservesBodyAfterEmbeddedCCRMarkerExample(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Recovery Protocol Docs\n")
	for i := 0; i < 15; i++ {
		b.WriteString("Line describing recovery handle formatting in markdown.\n")
	}
	b.WriteString("\nExample wire marker:\n<<ccr:example_handle_in_docs>>\n\n")
	for i := 0; i < 30; i++ {
		b.WriteString("Important post-example specification detail line.\n")
	}
	b.WriteString("ERROR: critical invariant documented at the end of the file!\n")
	raw := []byte(b.String())
	wire := appendCCRMarker(raw, "ccr_real_handle_999")

	out, _, ok := compactAgedToolBlock(raw, wire, "What is the critical invariant at the end?", false, false, "ccr_real_handle_999", nil)
	if !ok {
		t.Fatal("expected aged compaction to succeed")
	}
	if !strings.Contains(string(out), "critical invariant documented at the end") {
		t.Fatalf("embedded \\n<<ccr: truncated post-example content:\n%s", string(out))
	}
}

func TestCompatEpochDiscountAndIsolation(t *testing.T) {
	s := New(Config{
		EpochCompact: epochModeTTLAware,
		CompatCacheReadMultiplier: func(path, model string) (float64, bool) {
			return 0.2, path == "/compat/discount/v1/chat/completions" && model == "fast"
		},
	})
	meta := providers.RequestMetadata{Provider: "openai_compatible", Model: "fast", Endpoint: "/compat/discount/v1/chat/completions"}
	key, discounted := s.epochPolicy("same-session", meta, nil, nil)
	meta.Endpoint = "/compat/regular/v1/chat/completions"
	other, regular := s.epochPolicy("same-session", meta, nil, nil)
	if key == other || discounted.readMult != 0.2 || regular.readMult != 1 {
		t.Fatalf("mount isolation failed: %s (%g), %s (%g)", key, discounted.readMult, other, regular.readMult)
	}
	// Four older results can save 3,760 tokens. The four active results
	// initially cost more to rewrite than those savings justify.
	blocks := make([]epochToolCandidate, 8)
	for i := range blocks {
		blocks[i].currentTok = 1000
		if i >= 4 {
			blocks[i].currentTok = 3000
		}
	}
	check := func(econ providerEpochEconomics, expired, want bool) {
		t.Helper()
		got, _ := s.epoch.shouldTriggerEpoch(econ, expired, 10, 0, blocks)
		if got != want {
			t.Errorf("read %g expired %t: got %t, want %t", econ.readMult, expired, got, want)
		}
	}
	check(regular, false, true)
	check(discounted, false, false)
	check(discounted, true, true)
	for i := 4; i < len(blocks); i++ {
		blocks[i].currentTok = 300
	}
	check(discounted, false, true)
	discounted.readMult = 0
	check(discounted, false, false)
}
