package binarychat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEncodeDecodeRoundTripAndIntegrity(t *testing.T) {
	snap := ChatSnapshot{
		SessionID:       "sess-1",
		CWD:             "/tmp/project-a",
		Provider:        "anthropic",
		Model:           "claude-sonnet-5-5",
		Mode:            "compress",
		SavedAt:         1735600000000,
		TokensSaved:     420,
		OutputTokens:    120,
		CacheReadTokens: 900,
		Turns:           2,
		Messages: []Message{
			{Role: "user", Text: "fix bug in auth.go"},
			{Role: "assistant", Text: "Fixed nil check in auth.go line 42."},
		},
	}
	bin, err := Encode(snap)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if string(bin[:6]) != "CVCHAT" || bin[6] != 0x01 || bin[7] != 0x01 {
		t.Fatalf("unexpected header: %x", bin[:8])
	}
	got, err := Decode(bin)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if got.SessionID != snap.SessionID || got.TokensSaved != 420 || len(got.Messages) != 2 {
		t.Fatalf("decoded mismatch: %+v", got)
	}

	corrupt := append([]byte(nil), bin...)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := Decode(corrupt); err == nil {
		t.Fatal("expected corrupted payload to fail Decode")
	}

	badMagic := append([]byte(nil), bin...)
	badMagic[0] = 'X'
	if _, err := Decode(badMagic); err != ErrInvalidFormat {
		t.Fatalf("bad magic err = %v, want %v", err, ErrInvalidFormat)
	}
}

func TestStoreSaveBindAndWorkspaceIsolation(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	repoA := filepath.Join(dir, "repo-a")
	repoB := filepath.Join(dir, "repo-b")

	err := store.Save(ChatSnapshot{
		SessionID:   "claude:s1",
		CWD:         repoA,
		Mode:        "compress",
		TokensSaved: 250,
		SavedAt:     time.Now().UTC().UnixMilli(),
		Messages: []Message{
			{Role: "user", Text: "check database pool"},
			{Role: "assistant", Text: "MaxOpenConns set to 16."},
		},
	})
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// Same session should not retake its own snapshot.
	if _, ok := store.LoadLatestForWorkspace(repoA, "claude:s1", "s1", DefaultMaxAge); ok {
		t.Fatal("expected same session to skip retake")
	}
	// Different workspace should not receive repoA's chat.
	if _, ok := store.LoadLatestForWorkspace(repoB, "claude:s2", "s2", DefaultMaxAge); ok {
		t.Fatal("expected workspace isolation between repoA and repoB")
	}
	// New session in repoA retakes the saved binary chat.
	restored, ok := store.LoadLatestForWorkspace(repoA, "claude:s2", "s2", DefaultMaxAge)
	if !ok {
		t.Fatal("expected new session in repoA to load binary chat")
	}
	ctx := FormatRetakeContext(restored, 6000)
	if !strings.Contains(ctx, "PREVIOUS CAVEMAN CHAT RESTORED") || !strings.Contains(ctx, "MaxOpenConns set to 16.") {
		t.Fatalf("unexpected retake context: %q", ctx)
	}

	// Session saved before CWD binding is promoted when BindSessionCWD runs.
	if err := store.Save(ChatSnapshot{
		SessionID: "claude:s3",
		Mode:      "compress",
		SavedAt:   time.Now().UTC().UnixMilli(),
		Messages:  []Message{{Role: "user", Text: "repoB task"}},
	}); err != nil {
		t.Fatalf("Save without CWD failed: %v", err)
	}
	if err := store.BindSessionCWD("claude:s3", repoB); err != nil {
		t.Fatalf("BindSessionCWD failed: %v", err)
	}
	restoredB, ok := store.LoadLatestForWorkspace(repoB, "claude:s4", "s4", DefaultMaxAge)
	if !ok || len(restoredB.Messages) != 1 || restoredB.Messages[0].Text != "repoB task" {
		t.Fatalf("expected bound chat for repoB, got ok=%v snap=%+v", ok, restoredB)
	}
}

func TestExtractMessagesProviders(t *testing.T) {
	anthropicReq := []byte(`{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>skip</system-reminder>"},{"type":"text","text":"explain foo"}]}]}`)
	anthropicResp := []byte(`{"content":[{"type":"text","text":"foo returns 1."}]}`)
	msgs := ExtractMessages("anthropic", "/v1/messages", anthropicReq, anthropicResp)
	if len(msgs) != 2 || msgs[0].Text != "explain foo" || msgs[1].Text != "foo returns 1." {
		t.Fatalf("anthropic extract = %+v", msgs)
	}

	responsesReq := []byte(`{"model":"gpt-5.5","input":[{"role":"user","content":[{"type":"input_text","text":"summarize diff"}]}]}`)
	responsesResp := []byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"Added null guard."}]}]}`)
	rMsgs := ExtractMessages("openai", "/v1/responses", responsesReq, responsesResp)
	if len(rMsgs) != 2 || rMsgs[0].Text != "summarize diff" || rMsgs[1].Text != "Added null guard." {
		t.Fatalf("responses extract = %+v", rMsgs)
	}
}

func TestWorkspacePathRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	target := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dir, "workspaces")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ws, "latest-"+workspaceHash(dir)+".chat.bin")
	if err := os.Symlink(target, link); err == nil {
		if _, ok := store.LoadLatestForWorkspace(dir, "other", "", DefaultMaxAge); ok {
			t.Fatal("expected symlinked chat.bin to be refused")
		}
	}
}
