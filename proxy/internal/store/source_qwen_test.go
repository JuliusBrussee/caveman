package store

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQwenSessionSourceCountsTurnsUsageToolsAndRepaste(t *testing.T) {
	root := t.TempDir()
	block := strings.TrimSuffix("SHARED QWEN CONTEXT\n"+strings.Repeat("keep the transcript locator bytes exact across sessions\n", 20), "\n")
	for index := 0; index < 3; index++ {
		writeQwenJSONL(t, filepath.Join(root, "projects", "-work-repo-qwen", "chats", "session-"+itoa(index)+".jsonl"), qwenMainSessionRecords(index, block))
	}
	writeQwenJSONL(t, filepath.Join(root, "projects", "-work-repo-qwen", "subagents", "session-0", "agent-explore-1.jsonl"), []map[string]any{
		{
			"uuid": "sub-a1", "sessionId": "session-0", "timestamp": "2026-12-12T10:00:05Z", "type": "assistant",
			"cwd": "/work/repo-qwen", "isSidechain": true, "model": "qwen3-coder-plus",
			"message":       map[string]any{"role": "model", "parts": []any{map[string]any{"text": "subagent answer"}}},
			"usageMetadata": map[string]any{"promptTokenCount": 50_000, "candidatesTokenCount": 10, "cachedContentTokenCount": 0, "totalTokenCount": 50_010},
		},
	})
	// Not chat transcripts: a workflow journal and a live stream sidecar.
	noise := []map[string]any{{
		"uuid": "noise", "type": "assistant", "timestamp": "2026-12-12T10:00:00Z", "cwd": "/work/repo-qwen", "model": "qwen3-coder-plus",
		"usageMetadata": map[string]any{"promptTokenCount": 999_999, "candidatesTokenCount": 1},
	}}
	writeQwenJSONL(t, filepath.Join(root, "projects", "-work-repo-qwen", "workflows", "run.jsonl"), noise)
	writeQwenJSONL(t, filepath.Join(root, "projects", "-work-repo-qwen", "subagents", "session-0", "agent-explore-1.jsonl.stream"), noise)

	beh := behaviorScan{SkillUse: map[string]int{}, SessionsBySource: map[string]int{}}
	miner := newRecurringMiner()
	if timeBoxed := scanSessionSourceUntil(qwenSessionSource{root: root}, time.Time{}, nil, &beh, miner, nil); timeBoxed {
		t.Fatal("fixture scan unexpectedly time-boxed")
	}

	if beh.SessionsBySource["qwen"] != 4 || beh.TurnsBySource["qwen"] != 4 {
		t.Fatalf("sessions %+v turns %+v, want 4 qwen sessions (3 main + 1 subagent) and 4 usage turns", beh.SessionsBySource, beh.TurnsBySource)
	}
	contexts := map[int]int{}
	for _, ctx := range beh.Contexts {
		contexts[ctx]++
	}
	if contexts[300_000] != 3 || contexts[50_000] != 1 || len(beh.Contexts) != 4 {
		t.Fatalf("contexts = %v, want promptTokenCount only (cached share not added twice)", beh.Contexts)
	}

	spend := beh.Spend.byModel[spendModelKey{Provider: "qwen", Model: "qwen3-coder-plus"}]
	if spend == nil {
		t.Fatalf("spend = %+v, want a qwen/qwen3-coder-plus row", beh.Spend.byModel)
	}
	// Per main turn: prompt 300000 incl. 100000 cached; candidates 500 already
	// include the 50 thoughts tokens. Subagent: prompt 50000, output 10.
	if spend.Fresh != 3*200_000+50_000 || spend.CacheRead != 3*100_000 || spend.Output != 3*500+10 || spend.CacheWrite != 0 || spend.Turns != 4 {
		t.Fatalf("spend buckets = %+v", *spend)
	}

	if beh.SubagentSpend.SideTurns != 1 || beh.SubagentSpend.MainTurns != 3 {
		t.Fatalf("subagent spend = side %d main %d, want 1/3", beh.SubagentSpend.SideTurns, beh.SubagentSpend.MainTurns)
	}
	if beh.TaskSpawns != 3 || beh.SubagentSpend.Spawns != 3 {
		t.Fatalf("spawns = tasks %d tracker %d, want one agent call per main session", beh.TaskSpawns, beh.SubagentSpend.Spawns)
	}
	mainOutcomes := 0
	for _, outcome := range beh.SessionOutcomes {
		if outcome.Repo != "/work/repo-qwen" {
			t.Fatalf("outcome repo = %q, want transcript cwd", outcome.Repo)
		}
		if outcome.Compactions == 1 {
			mainOutcomes++
			if outcome.ErrorTurns != 1 {
				t.Fatalf("main outcome error turns = %d, want the one failed agent call", outcome.ErrorTurns)
			}
		}
	}
	if mainOutcomes != 3 {
		t.Fatalf("outcomes = %+v, want 3 main sessions with one chat_compression each", beh.SessionOutcomes)
	}

	result := miner.result()
	if len(result.Repaste) != 1 {
		t.Fatalf("repaste entries = %d, want 1: %+v", len(result.Repaste), result.Repaste)
	}
	for _, locator := range result.Repaste[0].Locators {
		// Only the user record (line 1) may be mined: the permission snapshot
		// and the agent_message carry the same block but are not user pastes.
		if locator.RootKind != "qwen" || locator.JSONLLine != 1 || locator.BlockIndex != 1 {
			t.Fatalf("locator = %+v, want qwen user record line 1, block 1", locator)
		}
		record := readQwenJSONLLine(t, filepath.Join(root, locator.RelPath), locator.JSONLLine)
		text := firstString(asMap(asMap(record["message"])["parts"].([]any)[0])["text"])
		located := segmentBlocks(text)[locator.BlockIndex]
		if located != block || contentSHA256(located) != locator.ContentSHA {
			t.Fatalf("locator round-trip mismatch: %+v", locator)
		}
	}
}

func TestQwenToolResultsMarkErrors(t *testing.T) {
	pending := map[string]turnToolCall{}
	assistant := map[string]any{"message": map[string]any{"parts": []any{
		map[string]any{"functionCall": map[string]any{"id": "ok", "name": "run_shell_command", "args": map[string]any{"command": "go test ./..."}}},
		map[string]any{"functionCall": map[string]any{"id": "bad", "name": "read_file", "args": map[string]any{"file_path": "/missing"}}},
		map[string]any{"functionCall": map[string]any{"id": "status", "name": "edit", "args": map[string]any{"file_path": "/a.go"}}},
	}}}
	if spawns := qwenRecordFunctionCalls(assistant, pending); spawns != 0 || len(pending) != 3 {
		t.Fatalf("spawns %d pending %d, want 0 and 3", spawns, len(pending))
	}
	calls := qwenToolResults(map[string]any{"message": map[string]any{"parts": []any{
		map[string]any{"functionResponse": map[string]any{"id": "ok", "name": "run_shell_command", "response": map[string]any{"output": "ok\tpkg"}}},
		map[string]any{"functionResponse": map[string]any{"id": "bad", "name": "read_file", "response": map[string]any{"error": "no such file"}}},
		map[string]any{"functionResponse": map[string]any{"id": "unknown", "name": "x", "response": map[string]any{"output": "ignored"}}},
	}}}, pending)
	if len(calls) != 2 || calls[0].IsError || calls[0].InputSummary != "go test ./..." || calls[0].OutputText != "ok\tpkg" ||
		!calls[1].IsError || calls[1].OutputText != "no such file" {
		t.Fatalf("calls = %+v", calls)
	}
	statusCalls := qwenToolResults(map[string]any{
		"toolCallResult": map[string]any{"status": "error"},
		"message": map[string]any{"parts": []any{
			map[string]any{"functionResponse": map[string]any{"id": "status", "name": "edit", "response": map[string]any{"output": "Error: old_string not found"}}},
		}},
	}, pending)
	if len(statusCalls) != 1 || !statusCalls[0].IsError || len(pending) != 0 {
		t.Fatalf("status error calls = %+v pending %v", statusCalls, pending)
	}
}

func TestQwenBillingUsageLeavesUnstatedBucketsAbsent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage map[string]any
	}{
		{"no usage", nil},
		{"prompt only", map[string]any{"promptTokenCount": 10, "totalTokenCount": 10}},
		{"output only", map[string]any{"candidatesTokenCount": 10}},
		{"cached above prompt", map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 1, "cachedContentTokenCount": 11}},
		{"negative", map[string]any{"promptTokenCount": -1, "candidatesTokenCount": 1}},
		{"malformed cached", map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 1, "cachedContentTokenCount": "many"}},
		{"fractional", map[string]any{"promptTokenCount": 10.5, "candidatesTokenCount": 1}},
	} {
		if _, _, _, present := qwenBillingUsage(tc.usage); present {
			t.Fatalf("%s: billing present, want absent", tc.name)
		}
	}
	fresh, cached, output, present := qwenBillingUsage(map[string]any{
		"promptTokenCount": json.Number("1200"), "candidatesTokenCount": 80, "cachedContentTokenCount": 1000, "thoughtsTokenCount": 30,
	})
	if !present || fresh != 200 || cached != 1000 || output != 80 {
		t.Fatalf("billing = fresh %d cached %d output %d present %v, want 200/1000/80", fresh, cached, output, present)
	}
	if fresh, cached, output, present = qwenBillingUsage(map[string]any{"promptTokenCount": 0.0, "candidatesTokenCount": 0.0}); !present || fresh != 0 || cached != 0 || output != 0 {
		t.Fatalf("stated zero usage = %d/%d/%d present %v, want a real zero", fresh, cached, output, present)
	}
}

func TestQwenRootFollowsQwenCodeRuntimeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CAVEMAN_QWEN_ROOT", "")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_HOME", "")
	if got := qwenRoot(); got != filepath.Join(home, ".qwen") {
		t.Fatalf("default root = %q", got)
	}
	t.Setenv("QWEN_HOME", "~/qwen-home")
	if got := qwenRoot(); got != filepath.Join(home, "qwen-home") {
		t.Fatalf("QWEN_HOME root = %q", got)
	}
	runtime := filepath.Join(home, "runtime")
	t.Setenv("QWEN_RUNTIME_DIR", runtime)
	if got := qwenRoot(); got != runtime {
		t.Fatalf("QWEN_RUNTIME_DIR root = %q, want it to win over QWEN_HOME", got)
	}
	t.Setenv("CAVEMAN_QWEN_ROOT", filepath.Join(home, "override"))
	if got := qwenRoot(); got != filepath.Join(home, "override") {
		t.Fatalf("CAVEMAN_QWEN_ROOT root = %q", got)
	}
}

func qwenMainSessionRecords(index int, block string) []map[string]any {
	id := "session-" + itoa(index)
	base := func(uuid, recordType, ts string) map[string]any {
		return map[string]any{"uuid": uuid, "sessionId": id, "timestamp": ts, "type": recordType, "cwd": "/work/repo-qwen", "version": "0.29.4"}
	}
	user := base("u-"+id, "user", "2026-12-12T10:00:00Z")
	user["message"] = map[string]any{"role": "user", "parts": []any{map[string]any{"text": "short request\n\n" + block}}}

	assistant := base("a-"+id, "assistant", "2026-12-12T10:00:01Z")
	assistant["model"] = "qwen3-coder-plus"
	assistant["message"] = map[string]any{"role": "model", "parts": []any{
		map[string]any{"text": "private reasoning " + block, "thought": true},
		map[string]any{"text": "unique answer " + itoa(index)},
		map[string]any{"functionCall": map[string]any{"id": "read-" + id, "name": "read_file", "args": map[string]any{"file_path": "/work/repo-qwen/main.go"}}},
		map[string]any{"functionCall": map[string]any{"id": "agent-" + id, "name": "agent", "args": map[string]any{"subagent_type": "Explore", "prompt": "map the repo"}}},
	}}
	assistant["usageMetadata"] = map[string]any{
		"promptTokenCount": 300_000, "candidatesTokenCount": 500, "cachedContentTokenCount": 100_000,
		"thoughtsTokenCount": 50, "totalTokenCount": 300_500,
	}

	readResult := base("r-"+id, "tool_result", "2026-12-12T10:00:02Z")
	readResult["message"] = map[string]any{"role": "user", "parts": []any{
		map[string]any{"functionResponse": map[string]any{"id": "read-" + id, "name": "read_file", "response": map[string]any{"output": "package main"}}},
	}}
	readResult["toolCallResult"] = map[string]any{"callId": "read-" + id, "status": "success"}

	agentResult := base("e-"+id, "tool_result", "2026-12-12T10:00:03Z")
	agentResult["message"] = map[string]any{"role": "user", "parts": []any{
		map[string]any{"functionResponse": map[string]any{"id": "agent-" + id, "name": "agent", "response": map[string]any{"error": "subagent was cancelled"}}},
	}}
	agentResult["toolCallResult"] = map[string]any{"callId": "agent-" + id, "status": "error"}

	compression := base("c-"+id, "system", "2026-12-12T10:00:04Z")
	compression["subtype"] = "chat_compression"

	snapshot := base("p-"+id, "system", "2026-12-12T10:00:05Z")
	snapshot["subtype"] = "permission_context_snapshot"
	snapshot["message"] = map[string]any{"role": "user", "parts": []any{map[string]any{"text": "snapshot\n\n" + block}}}

	agentMessage := base("m-"+id, "user", "2026-12-12T10:00:06Z")
	agentMessage["subtype"] = "agent_message"
	agentMessage["message"] = map[string]any{"role": "user", "parts": []any{map[string]any{"text": "from teammate\n\n" + block}}}

	return []map[string]any{user, assistant, readResult, agentResult, compression, snapshot, agentMessage}
}

func writeQwenJSONL(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	var b strings.Builder
	for _, record := range records {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readQwenJSONLLine(t *testing.T, path string, line int) map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for n := 1; scanner.Scan(); n++ {
		if n == line {
			var record map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			return record
		}
	}
	t.Fatalf("%s has no line %d", path, line)
	return nil
}
