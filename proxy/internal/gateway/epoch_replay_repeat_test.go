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

// Epoch compaction rewrites an aged tool_result; a later tail block that
// repeats it (byte-for-byte, or as a re-run sharing most of its lines) was sent
// as a duplicate stub or a delta against it. The turn after the epoch must send
// every block exactly as the provider cached it.
func TestEpochFrozenReplayKeepsLaterRepeatsStable(t *testing.T) {
	t.Run("byte-identical re-read", func(t *testing.T) {
		testEpochFrozenReplayStable(t, "aged tool output superseded by later read", func(log func(int) string) string { return log(2) })
	})
	t.Run("re-run with a new last line", func(t *testing.T) {
		testEpochFrozenReplayStable(t, "aged tool output compacted", func(log func(int) string) string {
			return log(2) + "rerun: retried batch 2 once\n"
		})
	})
}

func testEpochFrozenReplayStable(t *testing.T, agedMarker string, repeat func(func(int) string) string) {
	t.Helper()
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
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
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           sink,
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    newMemPrefixCache(),
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_only",
		EpochClock:     clock,
		HTTPClient:     &http.Client{Transport: rt},
	})

	makeLargeLog := func(batch int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "$ run-check --batch=%d\n", batch)
		for i := 0; i < 65; i++ {
			fmt.Fprintf(&b, "batch=%d step=%03d info: scanning artifact segment %04d checksum=0x%08x elapsed=14ms\n", batch, i, batch*100+i, batch*997+i*31)
		}
		fmt.Fprintf(&b, "ERROR: batch %d failed verification on KEY_SIGNAL_%d\n", batch, batch)
		return b.String()
	}
	send := func(msgs []map[string]any) []string {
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
		req.Header.Set("x-cave-session", "sess-epoch-repeat-"+t.Name())
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		return extractAnthropicToolTexts(t, rt.bodies[len(rt.bodies)-1])
	}
	appendTool := func(msgs []map[string]any, turn int, content string) []map[string]any {
		id := fmt.Sprintf("tu_%d", turn)
		return append(msgs,
			map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("run-check %d", turn)}}}},
			map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": id, "content": content, "cache_control": map[string]any{"type": "ephemeral"}}}},
		)
	}

	msgs := []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "run verification batches"}}}}
	for turn := 1; turn <= 10; turn++ {
		advance(10 * time.Second)
		content := makeLargeLog(turn)
		if turn == 9 {
			content = repeat(makeLargeLog) // turn 9 repeats turn 2's output
		}
		msgs = appendTool(msgs, turn, content)
		send(msgs)
	}

	// Past the TTL: blocks 0..6 are aged and compacted, 7..10 are the tail.
	advance(6 * time.Minute)
	msgs = appendTool(msgs, 11, makeLargeLog(11))
	turn11 := send(msgs)
	if !strings.Contains(turn11[1], agedMarker) {
		t.Fatalf("aged block 1 was not compacted (want %q):\n%s", agedMarker, turn11[1])
	}
	if strings.Contains(turn11[8], "aged tool output") {
		t.Fatalf("tail block 8 must not be compacted on the epoch turn")
	}

	advance(10 * time.Second)
	msgs = append(msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "continuing analysis"}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "summarize root cause"}}},
	)
	turn12 := send(msgs)
	for i := range turn11 {
		if turn12[i] != turn11[i] {
			t.Fatalf("tool_result %d changed between turns 11 and 12:\nturn 11: %.120q\nturn 12: %.120q", i, turn11[i], turn12[i])
		}
	}
	if row := sink.last(t); row.CacheBust {
		t.Fatalf("turn 12 after the epoch froze reported a cache bust: cause=%q", row.CacheBustCause)
	}
}
