package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

// Subagents share their parent's session id. One agent's epoch must not rewrite
// the same file in another agent's conversation, which the provider cached raw.
func TestEpochStaysInsideOneAgent(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	rt := &dedupRoundTripper{}
	srv := New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           &captureSink{},
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    newMemPrefixCache(),
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_only",
		EpochClock:     func() time.Time { return now },
		HTTPClient:     &http.Client{Transport: rt},
	})

	// send posts a conversation that read files 1..files, as the named agent.
	send := func(agent string, files int) []string {
		t.Helper()
		msgs := []map[string]any{{"role": "user", "content": []map[string]any{{"type": "text", "text": "review as " + agent}}}}
		for f := 1; f <= files; f++ {
			var b strings.Builder
			for i := range 65 {
				fmt.Fprintf(&b, "file=%d line=%03d scanning artifact segment %04d checksum=0x%08x\n", f, i, f*100+i, f*997+i*31)
			}
			id := fmt.Sprintf("tu_%s_%d", agent, f)
			msgs = append(msgs,
				map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": id, "name": "Read", "input": map[string]any{"file_path": fmt.Sprintf("/f%d", f)}}}},
				map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": id, "content": b.String()}}},
			)
		}
		payload, _ := json.Marshal(map[string]any{"model": "claude-sonnet-4-6", "max_tokens": 128, "messages": msgs})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-ant-test")
		req.Header.Set("x-claude-code-session-id", "sess-shared")
		req.Header.Set("x-claude-code-agent-id", agent)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		return extractAnthropicToolTexts(t, rt.bodies[len(rt.bodies)-1])
	}

	send("a", 10)
	cached := send("b", 3) // too few results for an epoch of its own
	now = now.Add(6 * time.Minute)
	if got := send("a", 11); !strings.Contains(got[0], "aged tool output") {
		t.Fatalf("agent a was not compacted after its cache expired:\n%s", got[0])
	}
	now = now.Add(10 * time.Second)
	if got := send("b", 3); !slices.Equal(got, cached) {
		t.Fatalf("agent a's epoch rewrote agent b's history:\n%s", got[0])
	}
}
