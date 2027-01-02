package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

// Claude Code names its session on every request, while the proxy's own guess
// can name another chat each time. A warmed cache must count as fresh anyway.
func TestWarmedAgentIsNotCompactedWhateverTheSessionGuess(t *testing.T) {
	t.Run("steady guess", func(t *testing.T) { testWarmedAgent(t, func(int) string { return "claude:sess-1" }) })
	t.Run("changing guess", func(t *testing.T) {
		testWarmedAgent(t, func(n int) string { return fmt.Sprintf("claude:guess-%d", n) })
	})
}

func testWarmedAgent(t *testing.T, guess func(int) string) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	clock := &fakeClock{now: time.Now().Round(0)}
	guesses := 0
	rt := &warmTransport{
		realResp: messageResp("claude-sonnet-5", usageJSON(0, 200_000, "5m")),
		warmResp: messageResp("claude-sonnet-5", usageJSON(200_000, 0, "5m")),
	}
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New(anthropicAPI)},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           &captureSink{},
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    newMemPrefixCache(),
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_only",
		EpochClock:     clock.Now,
		CacheWarm:      func() bool { return true },
		SessionFallback: func(time.Time, string, string) (string, string) {
			guesses++
			return guess(guesses), "unique_recent_session"
		},
		HTTPClient: &http.Client{Transport: rt},
	})
	srv.warmer.clock = clock
	srv.warmer.jitter = func() time.Duration { return 0 }
	srv.warmer.table = returnsAt(30 * time.Minute)

	send := func(files int) []string {
		t.Helper()
		msgs := []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "review"}}}}
		for f := 1; f <= files; f++ {
			var b strings.Builder
			for i := range 65 {
				fmt.Fprintf(&b, "file=%d line=%03d scanning artifact segment %04d checksum=0x%08x\n", f, i, f*100+i, f*997+i*31)
			}
			id := fmt.Sprintf("tu_%d", f)
			msgs = append(msgs,
				map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": id, "name": "Read", "input": map[string]any{"file_path": fmt.Sprintf("/f%d", f)}}}},
				map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": id, "content": b.String(), "cache_control": map[string]any{"type": "ephemeral"}}}},
			)
		}
		payload, _ := json.Marshal(map[string]any{"model": "claude-sonnet-5", "max_tokens": 128, "messages": msgs})
		serveBody(t, srv, "/v1/messages", string(payload), map[string]string{
			"x-api-key": "sk-ant-test", "x-claude-code-session-id": "sess-1", "x-claude-code-agent-id": "a1",
		})
		return extractAnthropicToolTexts(t, rt.bodies[rt.count()-1])
	}

	send(10)
	clock.advance(7 * time.Minute)
	if rt.count() != 2 {
		t.Fatalf("the paused agent was not warmed: %d requests", rt.count())
	}
	if got := send(11); strings.Contains(got[0], "aged tool output") {
		t.Fatal("a warmed chat was compacted as if its cache had expired")
	}
	clock.advance(3 * time.Hour)
	if got := send(12); !strings.Contains(got[0], "aged tool output") {
		t.Fatal("a chat whose cache did expire was not compacted")
	}
}
