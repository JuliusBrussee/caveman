package nativeruntime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/proxy/internal/binarychat"
)

func TestSessionStartRetakesWorkspaceBinaryChat(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	chatStore := binarychat.NewStore(t.TempDir())
	rt := New(store)
	rt.SetChatStore(chatStore)

	repoA := t.TempDir()
	repoB := t.TempDir()

	// Session 1 saves a chat without CWD initially, then session.end binds CWD.
	if _, err := rt.Handle(context.Background(), Request{
		ProtocolVersion: 1,
		PolicyMode:      "safe",
		Agent:           Agent{ID: "claude"},
		Session:         Session{ID: "claude:s1", HostSessionID: "s1", CWD: repoA},
		Event:           Event{Type: "session.start"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := rt.SessionCWD("s1"); got != repoA {
		t.Fatalf("SessionCWD(s1) = %q, want %q", got, repoA)
	}
	if err := chatStore.Save(binarychat.ChatSnapshot{
		SessionID:   "s1",
		Mode:        "compress",
		TokensSaved: 150,
		SavedAt:     time.Now().UTC().UnixMilli(),
		Messages: []binarychat.Message{
			{Role: "user", Text: "refactor retry loop"},
			{Role: "assistant", Text: "Extracted backoff helper."},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Handle(context.Background(), Request{
		ProtocolVersion: 1,
		PolicyMode:      "safe",
		Agent:           Agent{ID: "claude"},
		Session:         Session{ID: "claude:s1", HostSessionID: "s1", CWD: repoA},
		Event:           Event{Type: "session.end"},
	}); err != nil {
		t.Fatal(err)
	}

	// New session in repoA retakes the saved binary chat on session.start.
	res, err := rt.Handle(context.Background(), Request{
		ProtocolVersion: 1,
		PolicyMode:      "safe",
		Agent:           Agent{ID: "claude"},
		Session:         Session{ID: "claude:s2", HostSessionID: "s2", CWD: repoA},
		Event:           Event{Type: "session.start"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Context, "PREVIOUS CAVEMAN CHAT RESTORED") || !strings.Contains(res.Context, "Extracted backoff helper.") {
		t.Fatalf("expected session.start to retake workspace chat, got %q", res.Context)
	}

	// Different workspace does not retake repoA's chat.
	resB, err := rt.Handle(context.Background(), Request{
		ProtocolVersion: 1,
		PolicyMode:      "safe",
		Agent:           Agent{ID: "claude"},
		Session:         Session{ID: "claude:s3", HostSessionID: "s3", CWD: repoB},
		Event:           Event{Type: "session.start"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resB.Context, "PREVIOUS CAVEMAN CHAT RESTORED") {
		t.Fatalf("unexpected retake in different workspace: %q", resB.Context)
	}

	// Opt-out via CAVEMAN_CHAT_RETAKE=0 suppresses retake.
	t.Setenv("CAVEMAN_CHAT_RETAKE", "0")
	resOptOut, err := rt.Handle(context.Background(), Request{
		ProtocolVersion: 1,
		PolicyMode:      "safe",
		Agent:           Agent{ID: "claude"},
		Session:         Session{ID: "claude:s4", HostSessionID: "s4", CWD: repoA},
		Event:           Event{Type: "session.start"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resOptOut.Context, "PREVIOUS CAVEMAN CHAT RESTORED") {
		t.Fatalf("expected opt-out to suppress retake, got %q", resOptOut.Context)
	}
}
