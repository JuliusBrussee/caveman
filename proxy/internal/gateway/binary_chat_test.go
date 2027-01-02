package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/internal/binarychat"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

type stubCompressResult struct {
	out    []byte
	before int
	after  int
	handle string
}

type stubChatCompressor struct {
	res stubCompressResult
}

func (c stubChatCompressor) CompressSegment(segment []byte) ([]byte, int, int) {
	return c.res.out, c.res.before, c.res.after
}

func (c stubChatCompressor) StoreOriginal(body []byte) (string, error) {
	return c.res.handle, nil
}

func TestProxySavesBinaryChatWhenTokensSaved(t *testing.T) {
	t.Setenv("CAVEMAN_CHAT_BINARY", "1")
	chatDir := t.TempDir()
	chatStore := binarychat.NewStore(chatDir)
	repoDir := t.TempDir()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"Use sync.Mutex."}],"usage":{"input_tokens":50,"output_tokens":12,"cache_read_input_tokens":40}}`))
	}))
	defer upstream.Close()

	srv := New(Config{
		Adapters:   []providers.Adapter{anthropic.New(upstream.URL)},
		Auth:       stubAuth{rc: RequestContext{Label: "test", RuntimeMode: "compress"}},
		Creds:      stubCreds{key: "sk-ant"},
		Sink:       &captureSink{},
		Compressor: stubChatCompressor{res: stubCompressResult{out: []byte("short log"), before: 200, after: 20, handle: "h_abc"}},
		ChatStore:  chatStore,
		ChatCWDLookup: func(sessionID string) string {
			if sessionID == "sess-save-1" {
				return repoDir
			}
			return ""
		},
		HTTPClient: &http.Client{},
	})

	verboseLog := strings.Repeat("2026-12-30 INFO worker tick ok detail=none\n", 40)
	reqBody, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-5-5",
		"max_tokens": 128,
		"tools": []any{
			map[string]any{"name": "mcp__caveman__caveman_retrieve", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "how do I fix this race?"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "t1", "name": "read_log", "input": map[string]any{}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": verboseLog},
			}},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-cave-session", "sess-save-1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	srv.Flush()

	snap, ok := chatStore.LoadLatestForWorkspace(repoDir, "sess-new-2", "", binarychat.DefaultMaxAge)
	if !ok {
		t.Fatal("expected binary chat snapshot to be saved for workspace when tokens were saved")
	}
	if snap.SessionID != "sess-save-1" || snap.Mode != "compress" || snap.TokensSaved <= 0 {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}
	if len(snap.Messages) != 2 || snap.Messages[0].Text != "how do I fix this race?" || snap.Messages[1].Text != "Use sync.Mutex." {
		t.Fatalf("unexpected snapshot messages: %+v", snap.Messages)
	}
}

func TestRecordModeDoesNotSaveBinaryChat(t *testing.T) {
	chatDir := t.TempDir()
	chatStore := binarychat.NewStore(chatDir)
	repoDir := t.TempDir()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":20,"output_tokens":5}}`))
	}))
	defer upstream.Close()

	srv := New(Config{
		Adapters:      []providers.Adapter{anthropic.New(upstream.URL)},
		Auth:          stubAuth{rc: RequestContext{Label: "test", RuntimeMode: "record"}},
		Creds:         stubCreds{key: "sk-ant"},
		Sink:          &captureSink{},
		ChatStore:     chatStore,
		ChatCWDLookup: func(string) string { return repoDir },
		HTTPClient:    &http.Client{},
	})

	reqBody, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-5-5",
		"max_tokens": 64,
		"messages":   []map[string]any{{"role": "user", "content": "hello"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-cave-session", "sess-rec-1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	srv.Flush()

	if _, ok := chatStore.LoadLatestForWorkspace(repoDir, "sess-new", "", binarychat.DefaultMaxAge); ok {
		t.Fatal("record mode must not save binary chat snapshots")
	}
}
