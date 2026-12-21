package gateway

import (
	"crypto/sha256"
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

func epochCondensedManager(t *testing.T) *epochManager {
	t.Helper()
	m := newEpochManager(epochModeTTLAware, func() time.Time { return time.Unix(1_700_000_000, 0) })
	if m == nil {
		t.Fatal("ttl_aware must build an epoch manager")
	}
	return m
}

func epochTestEntries(prefix string, n int, size int) map[[32]byte]compactedEpochEntry {
	replacement := make([]byte, size)
	added := make(map[[32]byte]compactedEpochEntry, n)
	for k := 0; k < n; k++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", prefix, k)))
		added[digest] = compactedEpochEntry{replacement: replacement, handle: "h"}
	}
	return added
}

// TestEpochCompactedIsBoundedPerConversation pins the entry ceiling added for
// #1724. Every compaction adds one frozen replacement to the conversation, and a
// long conversation compacts a new aged tool_result turn after turn; before the
// bound the map grew with conversation length.
func TestEpochCompactedIsBoundedPerConversation(t *testing.T) {
	m := epochCondensedManager(t)
	econ := providerEpochEconomics{ttl: time.Hour}
	replacement := make([]byte, 8<<10)

	const turns = 500
	for turn := 0; turn < turns; turn++ {
		m.beginTurn("conv", econ)
		added := map[[32]byte]compactedEpochEntry{}
		for k := 0; k < 3; k++ {
			digest := sha256.Sum256([]byte(fmt.Sprintf("block-%d-%d", turn, k)))
			added[digest] = compactedEpochEntry{replacement: replacement, handle: "h"}
		}
		m.commitEpoch("conv", turn, added)
	}

	st := m.entries["conv"].Value.(*epochConvState)
	if got := len(st.compacted); got != epochMaxCompactedPerConv {
		t.Fatalf("compacted entries = %d after %d turns, want the bound %d", got, turns, epochMaxCompactedPerConv)
	}
	// The newest turn's blocks are the ones still near the live zone, so the
	// oldest-first bound must keep them.
	for k := 0; k < 3; k++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("block-%d-%d", turns-1, k)))
		if _, ok := st.compacted[digest]; !ok {
			t.Fatalf("the newest turn's block %d was evicted; the bound must drop oldest first", k)
		}
	}
	if len(st.compactedOrder) > epochMaxCompactedPerConv*2 {
		t.Fatalf("compactedOrder grew to %d: the order slice must not grow past the map it orders", len(st.compactedOrder))
	}
}

// TestEpochCompactedByteBudgetBindsBeforeTheEntryCeiling is the half the entry
// count cannot do: a conversation holding tens-of-KB replacements must be held to
// the byte budget long before it reaches 256 entries, because 1024 conversations ×
// 256 entries × 8KB was the ≈2GB worst case in #1724.
func TestEpochCompactedByteBudgetBindsBeforeTheEntryCeiling(t *testing.T) {
	m := epochCondensedManager(t)
	econ := providerEpochEconomics{ttl: time.Hour}

	const entrySize = 64 << 10
	m.beginTurn("conv", econ)
	m.commitEpoch("conv", 1, epochTestEntries("big", 200, entrySize))

	st := m.entries["conv"].Value.(*epochConvState)
	if len(st.compacted) >= epochMaxCompactedPerConv {
		t.Fatalf("byte budget did not bind first: %d entries of %d bytes kept (ceiling %d)",
			len(st.compacted), entrySize, epochMaxCompactedPerConv)
	}
	if st.compactedBytes > epochMaxCompactedBytesPerConv {
		t.Fatalf("per-conversation bytes = %d, over the budget %d", st.compactedBytes, epochMaxCompactedBytesPerConv)
	}
	if m.compactedBytes != st.compactedBytes {
		t.Fatalf("global accounting = %d, want the only conversation's %d", m.compactedBytes, st.compactedBytes)
	}
	// It must still keep as much as the byte budget allows: the newest entries.
	want := epochMaxCompactedBytesPerConv / (entrySize + len("h") + epochCompactedEntryOverhead)
	if len(st.compacted) < want-1 {
		t.Fatalf("kept %d entries, want about %d to fill the byte budget", len(st.compacted), want)
	}
}

// TestEpochCompactedGlobalByteBudgetTrimsOtherConversations pins the second line
// of defence: 1024 live conversations must not each hold their own per-conversation
// budget, so the oldest conversations give entries up first.
func TestEpochCompactedGlobalByteBudgetTrimsOtherConversations(t *testing.T) {
	m := epochCondensedManager(t)
	econ := providerEpochEconomics{ttl: time.Hour}

	const convs = 40
	const entrySize = 256 << 10
	for c := 0; c < convs; c++ {
		conv := fmt.Sprintf("conv-%02d", c)
		m.beginTurn(conv, econ)
		m.commitEpoch(conv, 1, epochTestEntries(conv, 24, entrySize))
	}

	if m.compactedBytes > epochMaxCompactedBytesGlobal {
		t.Fatalf("global bytes = %d, over the budget %d", m.compactedBytes, epochMaxCompactedBytesGlobal)
	}
	for conv, elem := range m.entries {
		st := elem.Value.(*epochConvState)
		if st.compactedBytes > epochMaxCompactedBytesPerConv {
			t.Fatalf("%s holds %d bytes, over its per-conversation budget", conv, st.compactedBytes)
		}
	}
	newest := m.entries[fmt.Sprintf("conv-%02d", convs-1)].Value.(*epochConvState)
	if len(newest.compacted) == 0 {
		t.Fatal("the newest conversation lost every entry to the global budget")
	}
	oldest := m.entries["conv-00"].Value.(*epochConvState)
	if len(oldest.compacted) != 0 {
		t.Fatalf("the oldest conversation kept %d entries; the global trim must start there", len(oldest.compacted))
	}
}

// TestEpochCompactedConcurrentInsertsStayBounded drives the bound from many
// goroutines, because commitEpoch runs on every request goroutine and a bound that
// only holds single-threaded is no bound at all.
func TestEpochCompactedConcurrentInsertsStayBounded(t *testing.T) {
	m := epochCondensedManager(t)
	econ := providerEpochEconomics{ttl: time.Hour}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for c := 0; c < 12; c++ {
				conv := fmt.Sprintf("conv-%d-%d", g, c)
				m.beginTurn(conv, econ)
				m.commitEpoch(conv, 1, epochTestEntries(conv, 8, 128<<10))
			}
		}(g)
	}
	wg.Wait()

	if m.compactedBytes > epochMaxCompactedBytesGlobal {
		t.Fatalf("global bytes = %d after concurrent inserts, over the budget %d", m.compactedBytes, epochMaxCompactedBytesGlobal)
	}
	for conv, elem := range m.entries {
		st := elem.Value.(*epochConvState)
		if len(st.compacted) > epochMaxCompactedPerConv {
			t.Fatalf("%s kept %d entries, over the bound %d", conv, len(st.compacted), epochMaxCompactedPerConv)
		}
		if st.compactedBytes > epochMaxCompactedBytesPerConv {
			t.Fatalf("%s kept %d bytes, over the budget %d", conv, st.compactedBytes, epochMaxCompactedBytesPerConv)
		}
	}
}

// TestEpochCompactedEvictionKeepsReplayWorking pins that a bounded map still
// replays the entries it kept, so the frozen-prefix path is unchanged for them.
func TestEpochCompactedEvictionKeepsReplayWorking(t *testing.T) {
	m := epochCondensedManager(t)
	econ := providerEpochEconomics{ttl: time.Hour}

	added := map[[32]byte]compactedEpochEntry{}
	digest := sha256.Sum256([]byte("kept-block"))
	added[digest] = compactedEpochEntry{replacement: []byte("frozen bytes"), handle: "ccr_x"}
	m.beginTurn("conv", econ)
	m.commitEpoch("conv", 1, added)

	_, _, _, _, frozen := m.beginTurn("conv", econ)
	entry, ok := frozen[digest]
	if !ok {
		t.Fatal("the frozen replacement was not replayed on the next turn")
	}
	if string(entry.replacement) != "frozen bytes" || entry.handle != "ccr_x" {
		t.Fatalf("replayed entry = %q/%q, want the frozen bytes and handle", entry.replacement, entry.handle)
	}
}

// epochEvictionHarness drives a real conversation far enough to compact aged
// blocks, so eviction can be tested against the bytes that actually went upstream.
type epochEvictionHarness struct {
	t        *testing.T
	store    *ccr.Store
	rt       *dedupRoundTripper
	srv      *Server
	pc       *memPrefixCache
	msgs     []map[string]any
	original []string
	turns    int
	session  string
	clockMu  sync.Mutex
	now      time.Time
}

func (h *epochEvictionHarness) clock() time.Time {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	return h.now
}

func (h *epochEvictionHarness) advance(d time.Duration) {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	h.now = h.now.Add(d)
}

func newEpochEvictionHarness(t *testing.T, session string) *epochEvictionHarness {
	t.Helper()
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	pc := newMemPrefixCache()
	rt := &dedupRoundTripper{}
	h := &epochEvictionHarness{
		t:       t,
		store:   store,
		rt:      rt,
		pc:      pc,
		session: session,
		now:     time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
	}
	clock := h.clock
	h.srv = New(Config{
		Adapters:       []providers.Adapter{anthropic.New("https://upstream.test")},
		Auth:           dedupAuth{rc: RequestContext{RuntimeMode: "compress"}},
		Creds:          dedupCreds{cred: providers.Credential{Mode: "ephemeral_header", Key: "sk-ant-test"}},
		Sink:           &captureSink{},
		Compressor:     &passThroughStoreCompressor{store: store},
		PrefixCache:    pc,
		RecoveryViaMCP: true,
		EpochCompact:   "ttl_only",
		EpochClock:     clock,
		HTTPClient:     &http.Client{Transport: rt},
	})
	return h
}

func (h *epochEvictionHarness) largeLog(turn int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "$ run-check --batch=%d\n", turn)
	fmt.Fprintf(&b, "HEADER_BATCH_%d initialized worker queue\n", turn)
	for i := 0; i < 65; i++ {
		fmt.Fprintf(&b, "batch=%d step=%03d info: scanning artifact segment %04d checksum=0x%08x elapsed=14ms\n", turn, i, turn*100+i, turn*997+i*31)
	}
	fmt.Fprintf(&b, "ERROR: batch %d failed verification on KEY_SIGNAL_%d\n", turn, turn)
	return b.String()
}

func (h *epochEvictionHarness) sendTurn() []string {
	h.t.Helper()
	h.turns++
	turn := h.turns
	orig := h.largeLog(turn)
	if turn > 1 {
		if turn == 11 {
			h.advance(6 * time.Minute)
		} else {
			h.advance(10 * time.Second)
		}
	}
	h.original = append(h.original, orig)
	tuID := fmt.Sprintf("tu_%d", turn)
	if turn == 1 {
		h.msgs = append(h.msgs, map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "run verification batches"}}})
	}
	h.msgs = append(h.msgs,
		map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": tuID, "name": "Bash", "input": map[string]any{"command": fmt.Sprintf("run-check %d", turn)}}}},
		map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": tuID, "content": orig, "cache_control": map[string]any{"type": "ephemeral"}}}},
	)
	payload, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 128,
		"system":     "You are a coding assistant.",
		"messages":   h.msgs,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-ant-test")
	req.Header.Set("x-cave-session", h.session)
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		h.t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	return extractAnthropicToolTexts(h.t, h.rt.bodies[len(h.rt.bodies)-1])
}

// dropFrozenState empties every in-memory compacted map, which is what the byte
// and entry bounds do to a live conversation once it outgrows them.
func (h *epochEvictionHarness) dropFrozenState() {
	h.t.Helper()
	if h.srv.epoch == nil {
		h.t.Fatal("the server has no epoch manager")
	}
	h.srv.epoch.mu.Lock()
	defer h.srv.epoch.mu.Unlock()
	for elem := h.srv.epoch.lru.Front(); elem != nil; elem = elem.Next() {
		st := elem.Value.(*epochConvState)
		st.compacted = map[[32]byte]compactedEpochEntry{}
		st.compactedOrder = nil
		st.compactedBytes = 0
	}
	h.srv.epoch.compactedBytes = 0
}

// compactSeven turns a fresh harness into the state right after an epoch rollover:
// the first seven tool_result blocks are frozen compacted replacements.
func (h *epochEvictionHarness) compactSeven() []string {
	h.t.Helper()
	var last []string
	for turn := 1; turn <= 11; turn++ {
		last = h.sendTurn()
	}
	for i := 0; i < 7; i++ {
		if !strings.Contains(last[i], "aged tool output compacted") {
			h.t.Fatalf("block %d was not compacted by the epoch rollover:\n%s", i, last[i])
		}
	}
	return last
}

// TestEpochEvictedFrozenReplayUsesDurableRow covers the eviction path the first
// revision of this fix left open: the in-memory entry is gone, but the durable copy
// of exactly those replacement bytes was written before the entry was committed, so
// the next turn replays the frozen prefix byte-identically instead of recompacting.
func TestEpochEvictedFrozenReplayUsesDurableRow(t *testing.T) {
	h := newEpochEvictionHarness(t, "sess-epoch-evict-hit")
	compacted := h.compactSeven()

	h.dropFrozenState()
	for elem := h.srv.epoch.lru.Front(); elem != nil; elem = elem.Next() {
		if st := elem.Value.(*epochConvState); len(st.compacted) != 0 {
			t.Fatalf("forced eviction left %d entries behind", len(st.compacted))
		}
	}

	replayed := h.sendTurn()
	for i := 0; i < 7; i++ {
		if replayed[i] != compacted[i] {
			t.Fatalf("block %d drifted after eviction; the durable row must replay the same bytes\nafter:\n%s\nnow:\n%s",
				i, compacted[i], replayed[i])
		}
	}
}

// TestEpochEvictedFrozenReplayWithoutRowStaysStable covers the other path: both the
// in-memory entry and the durable row are gone. The block must not be recompacted
// into a different shape on a later turn — it goes out raw once, that raw decision
// is durable, and the following turns are byte-identical to it.
func TestEpochEvictedFrozenReplayWithoutRowStaysStable(t *testing.T) {
	h := newEpochEvictionHarness(t, "sess-epoch-evict-miss")
	h.compactSeven()

	h.dropFrozenState()
	h.pc.rows = map[string]struct {
		rep    []byte
		handle string
	}{}

	first := h.sendTurn()
	for i := 0; i < 7; i++ {
		if first[i] != h.original[i] {
			t.Fatalf("block %d was recompacted without a durable row; expected the original bytes\ngot:\n%s", i, first[i])
		}
		if strings.Contains(first[i], "aged tool output compacted") {
			t.Fatalf("block %d was recompacted into a new shape after the epoch state was lost", i)
		}
	}

	second := h.sendTurn()
	for i := range first {
		if second[i] != first[i] {
			t.Fatalf("block %d drifted on the turn after the fallback; the forward decision must be stable\nturn n:\n%s\nturn n+1:\n%s",
				i, first[i], second[i])
		}
	}
}

// TestEpochDurableWriteFailureRevertsBeforeSend pins the durable-first order the
// GH review rejected: a frozen replacement whose row cannot be written must not go
// out on the wire. The block keeps the bytes it carried before the epoch attempt
// (raw here), and the next turn sends exactly those same bytes instead of a
// different shape the durable store never recorded.
func TestEpochDurableWriteFailureRevertsBeforeSend(t *testing.T) {
	h := newEpochEvictionHarness(t, "sess-epoch-store-fail")

	var failed []string
	for turn := 1; turn <= 11; turn++ {
		if turn == 11 {
			h.pc.mu.Lock()
			h.pc.failWrites = true
			h.pc.mu.Unlock()
		}
		failed = h.sendTurn()
	}

	h.srv.epoch.mu.Lock()
	for elem := h.srv.epoch.lru.Front(); elem != nil; elem = elem.Next() {
		if st := elem.Value.(*epochConvState); len(st.compacted) != 0 {
			h.srv.epoch.mu.Unlock()
			t.Fatalf("an unpersisted epoch entry was committed: %d entries in the frozen map", len(st.compacted))
		}
	}
	h.srv.epoch.mu.Unlock()

	for i := 0; i < 7; i++ {
		if failed[i] != h.original[i] {
			t.Fatalf("block %d was sent with bytes the durable store never recorded\ngot:\n%s\nwant the pre-epoch bytes:\n%s",
				i, failed[i], h.original[i])
		}
		if strings.Contains(failed[i], "aged tool output compacted") {
			t.Fatalf("block %d carried an epoch compaction whose row write failed", i)
		}
	}

	h.pc.mu.Lock()
	h.pc.failWrites = false
	h.pc.mu.Unlock()

	next := h.sendTurn()
	for i := 0; i < 7; i++ {
		if next[i] != failed[i] {
			t.Fatalf("block %d drifted on the turn after the failed write; the wire must follow the durable decision\nturn n:\n%s\nturn n+1:\n%s",
				i, failed[i], next[i])
		}
	}
}

// TestEpochFirstWriteWinsConflictUsesStoredBytes covers the second rejection: when
// another request wins the first write for the same block, the stored bytes — not
// this request's own p.out — are what goes on the wire this turn and every turn
// after, so the frozen prefix stays byte-identical.
func TestEpochFirstWriteWinsConflictUsesStoredBytes(t *testing.T) {
	h := newEpochEvictionHarness(t, "sess-epoch-first-write")
	winner := []byte("[caveman: aged tool output compacted (winner) — use caveman_retrieve for verbatim bytes]\n<<ccr:ccr_winner>>")
	injected := false
	h.pc.mu.Lock()
	h.pc.beforeRemember = func(c *memPrefixCache, scope string, original []byte) {
		if injected || !strings.HasSuffix(scope, epochFrozenScopeSuffix) || string(original) != h.original[0] {
			return
		}
		injected = true
		c.rows[scope+"\x00"+string(original)] = struct {
			rep    []byte
			handle string
		}{rep: append([]byte(nil), winner...), handle: "ccr_winner"}
	}
	h.pc.mu.Unlock()

	var atRollover []string
	for turn := 1; turn <= 11; turn++ {
		atRollover = h.sendTurn()
	}
	if !injected {
		t.Fatal("the first-write conflict was never injected; the epoch never wrote a row")
	}
	if atRollover[0] != string(winner) {
		t.Fatalf("block 0 was sent as this request's own p.out instead of the stored bytes\ngot:\n%s\nwant:\n%s",
			atRollover[0], string(winner))
	}

	next := h.sendTurn()
	if next[0] != atRollover[0] {
		t.Fatalf("block 0 drifted on the next turn; the stored bytes must be replayed\nturn n:\n%s\nturn n+1:\n%s",
			atRollover[0], next[0])
	}

	digest := sha256.Sum256([]byte(h.original[0]))
	h.srv.epoch.mu.Lock()
	defer h.srv.epoch.mu.Unlock()
	recorded := false
	for elem := h.srv.epoch.lru.Front(); elem != nil; elem = elem.Next() {
		st := elem.Value.(*epochConvState)
		entry, ok := st.compacted[digest]
		if !ok {
			continue
		}
		recorded = true
		if string(entry.replacement) != string(winner) || entry.handle != "ccr_winner" {
			t.Fatalf("the frozen map kept this request's own bytes instead of the stored ones: %q/%q",
				entry.replacement, entry.handle)
		}
	}
	if !recorded {
		t.Fatal("the winning bytes were never frozen into the conversation map")
	}
}

// TestEpochFrozenScopeIsItsOwnNamespace pins that the durable frozen copy is
// written under epochFrozenScopeSuffix and cannot collide with the ordinary
// compression scopes: the same original block must not resolve to the frozen
// replacement from a non-frozen scope.
func TestEpochFrozenScopeIsItsOwnNamespace(t *testing.T) {
	h := newEpochEvictionHarness(t, "sess-epoch-scope")
	h.compactSeven()

	h.pc.mu.Lock()
	defer h.pc.mu.Unlock()
	frozenRows := 0
	for k, row := range h.pc.rows {
		scope, original, ok := strings.Cut(k, "\x00")
		if !ok || !strings.HasSuffix(scope, epochFrozenScopeSuffix) {
			continue
		}
		frozenRows++
		if row.handle == RawDecisionHandle {
			t.Fatalf("a frozen-scope row holds a raw decision for block bytes: %q", original)
		}
		base := strings.TrimSuffix(scope, epochFrozenScopeSuffix)
		if other, hit := h.pc.rows[base+"\x00"+original]; hit && string(other.rep) == string(row.rep) {
			t.Fatalf("the frozen namespace collides with the ordinary scope %q: the same replacement is reachable from both", base)
		}
	}
	if frozenRows < 7 {
		t.Fatalf("only %d durable rows carry the frozen namespace suffix; the frozen sub-namespace is not applied", frozenRows)
	}
}
