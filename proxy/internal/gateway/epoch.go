package gateway

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/JuliusBrussee/caveman/engine"
)

const (
	// epochCompactOptimizerID labels TTL-aware aged tool_result epoch compaction.
	epochCompactOptimizerID = "epoch-aged-compaction"

	epochModeOff      = "off"
	epochModeTTLOnly  = "ttl_only"
	epochModeTTLAware = "ttl_aware"

	epochMaxConversations = 1024
	epochDefaultTTL       = 5 * time.Minute
	epochExtendedTTL      = time.Hour
	epochOpenAI24hTTL     = 24 * time.Hour
	// The frozen compacted replacements one conversation keeps are bounded three
	// ways, and bytes — not entries — are the primary bound. Every compaction
	// adds one entry holding its replacement bytes, and a long conversation
	// compacts a new aged tool_result turn after turn, so without a bound the map
	// grew with conversation length (#1724). An entry-count bound alone does not
	// close it: real compacted replacements run from a few hundred bytes to tens
	// of KB, so 1024 conversations × 256 entries × 8KB was still ≈2GB.
	//
	// epochMaxCompactedBytesPerConv is the primary per-conversation bound. A
	// single 200KB log dump compacts to roughly 12-20KB, so 4MiB holds ~200 of
	// those — more than the 256-entry ceiling allows at that size — while a
	// conversation of ordinary tool output keeps far more entries under the same
	// budget. That makes the per-conversation worst case 4MiB, not "hundreds of
	// turns × whatever they weighed".
	epochMaxCompactedBytesPerConv = 4 << 20
	// epochMaxCompactedBytesGlobal is the process-wide budget across all
	// conversations, so 1024 live conversations cannot each hold their own
	// 4MiB (4GiB). It is a second line of defence: the oldest conversations in
	// the LRU give their entries up before a newer conversation is refused.
	epochMaxCompactedBytesGlobal = 64 << 20
	// epochMaxCompactedPerConv stays as the secondary ceiling: it catches a
	// conversation that holds very many tiny replacements, where the byte
	// budget alone would allow a very long map of short entries.
	epochMaxCompactedPerConv = 256
	// epochCompactedEntryOverhead estimates what one map entry costs beyond the
	// replacement bytes themselves (map slot, digest key, handle string, slice
	// headers), so the byte budgets describe the real heap rather than only the
	// payload.
	epochCompactedEntryOverhead = 96
	// epochFrozenScopeSuffix scopes the durable copy of a frozen replacement to
	// one conversation: a row written here can only be replayed by the
	// conversation that emitted it, so two conversations that happen to share a
	// block never flip each other's prefix.
	epochFrozenScopeSuffix = "|epoch-frozen"

	// Active working-set protection: keep the 4 most recent tool_result blocks
	// and all compact blocks (<=220 tokens) verbatim untouched.
	epochTailToolBlocks      = 4
	epochMinShortBlockTokens = 220

	// Shape-aware aged retention ratios: code/diff blocks retain higher line
	// density (12%) while high-volume search/log/bash dumps compact to 6%.
	epochCodeKeepFrac    = 0.12
	epochDefaultKeepFrac = 0.06
)

var (
	epochErrLineRe      = regexp.MustCompile(`(?i)(?:error:|exception:|traceback\b|failed\b|panic:|fatal:|assertionerror|typeerror|referenceerror|syntaxerror|keyerror|valueerror|errno\b)`)
	epochTestLineRe     = regexp.MustCompile(`(?i)(?:\b\d+\s+(?:passed|failed|skipped|errors?)\b|^--- (?:PASS|FAIL):|^FAIL\s+\S+|^ok\s+\S+|test result:)`)
	epoch1hTTLRe        = regexp.MustCompile(`"ttl"\s*:\s*"1h"`)
	epoch24hRetainRe    = regexp.MustCompile(`"prompt_cache_retention"\s*:\s*"24h"`)
	epochSafeReadCmdRe  = regexp.MustCompile(`^\$\s*(?:cd\s+\S+\s*&&\s*)?(?:git\s+(?:status|diff|log|branch|show)\b|ls\b|find\b|rg\b|grep\b|cat\b|head\b|tail\b|wc\b|pytest\b|go\s+test\b|npm\s+test\b|pnpm\s+test\b|cargo\s+test\b)`)
	epochMutatingCmdTok = []string{">", ">>", "tee ", "rm ", "mv ", "cp ", "sed -i", "git commit", "git push", "git checkout", "git reset"}
)

// providerEpochEconomics captures provider-specific prompt-cache pricing and TTL
// parameters so epoch compaction breaks even accurately across Anthropic,
// OpenAI/Azure, Gemini, and uncached OpenAI-compatible upstreams.
type providerEpochEconomics struct {
	ttl              time.Duration
	writeMult        float64
	readMult         float64
	minToolBlocksHot int
	minSaveTTL       int
	minSaveHot       int
	cooldownTurns    int
}

func epochEconomicsFor(provider, model string, body []byte) providerEpochEconomics {
	m := strings.ToLower(strings.TrimSpace(model))
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "azure_openai":
		ttl := epochDefaultTTL
		if epoch24hRetainRe.Match(body) {
			ttl = epochOpenAI24hTTL
		}
		// OpenAI prompt caching carries 0% write surcharge (1.0x write).
		// GPT-5+/6+ cached reads are ~0.10x; GPT-4/o-series cached reads are 0.50x.
		readMult := 0.50
		if strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-6") || strings.Contains(m, "gpt-7") {
			readMult = 0.10
		}
		return providerEpochEconomics{
			ttl:              ttl,
			writeMult:        1.00,
			readMult:         readMult,
			minToolBlocksHot: 10,
			minSaveTTL:       2000,
			minSaveHot:       6000,
			cooldownTurns:    12,
		}
	case "gemini", "vertex":
		return providerEpochEconomics{
			ttl:              epochDefaultTTL,
			writeMult:        1.00,
			readMult:         0.25,
			minToolBlocksHot: 10,
			minSaveTTL:       2000,
			minSaveHot:       5000,
			cooldownTurns:    12,
		}
	case "openai_compatible":
		// Compat/self-hosted endpoints without guaranteed prefix caching pay ~1.0x
		// on every turn (zero rewrite surcharge), so aged compaction wins immediately.
		return providerEpochEconomics{
			ttl:              epochDefaultTTL,
			writeMult:        1.00,
			readMult:         1.00,
			minToolBlocksHot: 8,
			minSaveTTL:       1500,
			minSaveHot:       3000,
			cooldownTurns:    8,
		}
	default:
		// Anthropic (and Bedrock Claude): 1.25x 5m cache write, 0.10x cache read.
		// Detect 1h TTL only inside "messages" (not static system/tools split-1h TTL)
		// so split-zone static 1h headers keep normal 5m message epoch economics.
		ttl := epochDefaultTTL
		if msgIdx := bytes.Index(body, []byte(`"messages"`)); msgIdx >= 0 && epoch1hTTLRe.Match(body[msgIdx:]) {
			ttl = epochExtendedTTL
		} else if msgIdx < 0 && epoch1hTTLRe.Match(body) {
			ttl = epochExtendedTTL
		}
		return providerEpochEconomics{
			ttl:              ttl,
			writeMult:        1.25,
			readMult:         0.10,
			minToolBlocksHot: 12,
			minSaveTTL:       2500,
			minSaveHot:       10000,
			cooldownTurns:    18,
		}
	}
}

// EpochLineScorer is an optional Compressor seam used during aged epoch
// compaction to rank lines of stale tool_result blocks so the highest-signal
// lines stay verbatim alongside error/test summaries and CCR handles.
type EpochLineScorer interface {
	ScoreLinesForEpoch(segment []byte, query string) (lines []string, scores []float64, ok bool)
}

type compactedEpochEntry struct {
	replacement []byte
	handle      string
}

// compactedEntryCost is the heap cost this entry is charged against the byte
// budgets: the replacement payload plus the handle and the map slot overhead.
func compactedEntryCost(e compactedEpochEntry) int {
	return len(e.replacement) + len(e.handle) + epochCompactedEntryOverhead
}

type epochConvState struct {
	key               string
	lastSeenAt        time.Time
	turnCount         int
	lastCompactedTurn int
	epochNum          int
	compacted         map[[32]byte]compactedEpochEntry
	// compactedOrder is the insertion order of compacted's keys, so the bound
	// below evicts the oldest replacement rather than an arbitrary one.
	compactedOrder [][32]byte
	// compactedBytes is what this conversation's compacted map costs, the value
	// the byte bound is enforced on.
	compactedBytes int
}

// epochManager tracks per-conversation prompt-cache TTL and frozen aged-epoch
// replacements in a bounded LRU so compacted prefixes stay byte-identical on
// every subsequent turn of a conversation.
type epochManager struct {
	mu      sync.Mutex
	mode    string
	now     func() time.Time
	lru     *list.List
	entries map[string]*list.Element
	// compactedBytes is the process-wide cost of every conversation's compacted
	// map, the value epochMaxCompactedBytesGlobal is enforced on.
	compactedBytes int
}

func newEpochManager(mode string, now func() time.Time) *epochManager {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case epochModeTTLAware, epochModeTTLOnly:
		mode = strings.ToLower(strings.TrimSpace(mode))
	default:
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &epochManager{
		mode:    mode,
		now:     now,
		lru:     list.New(),
		entries: make(map[string]*list.Element),
	}
}

func epochConversationKey(sessionID, provider, model string, blocks []rewritableBlock) string {
	h := sha256.New()
	h.Write([]byte(provider))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	if sessionID != "" {
		h.Write([]byte("sid:"))
		h.Write([]byte(sessionID))
	} else {
		h.Write([]byte("root:"))
		limit := min(2, len(blocks))
		for i := 0; i < limit; i++ {
			sum := sha256.Sum256(blocks[i].content)
			h.Write(sum[:])
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// agedReadOnlyCommandKey returns a canonical SHA-256 key when a tool_result
// opens with an explicit verified read-only shell command header (e.g. "$ git status"),
// enabling safe supersession of older snapshots of the exact same command.
func agedReadOnlyCommandKey(raw []byte) ([32]byte, bool) {
	first := raw
	if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
		first = raw[:nl]
	}
	line := strings.Join(strings.Fields(strings.TrimSpace(string(first))), " ")
	if len(line) < 4 || !epochSafeReadCmdRe.MatchString(line) {
		return [32]byte{}, false
	}
	lower := strings.ToLower(line)
	for _, tok := range epochMutatingCmdTok {
		if strings.Contains(lower, tok) {
			return [32]byte{}, false
		}
	}
	return sha256.Sum256([]byte("cmd:" + line)), true
}

// beginTurn loads (or creates) the conversation's epoch state, reports whether
// the upstream prompt-cache TTL has already elapsed since the previous turn,
// and snapshots already-frozen compacted replacements for byte-stable replay.
func (m *epochManager) beginTurn(convKey string, econ providerEpochEconomics) (ttlExpired bool, turnCount, lastCompactedTurn, epochNum int, frozen map[[32]byte]compactedEpochEntry) {
	if m == nil {
		return false, 0, -999, 0, nil
	}
	now := m.now()

	m.mu.Lock()
	defer m.mu.Unlock()

	var st *epochConvState
	if elem, ok := m.entries[convKey]; ok {
		m.lru.MoveToFront(elem)
		st = elem.Value.(*epochConvState)
	} else {
		st = &epochConvState{
			key:               convKey,
			lastCompactedTurn: -999,
			compacted:         make(map[[32]byte]compactedEpochEntry),
		}
		elem := m.lru.PushFront(st)
		m.entries[convKey] = elem
		for m.lru.Len() > epochMaxConversations {
			back := m.lru.Back()
			if back == nil {
				break
			}
			old := m.lru.Remove(back).(*epochConvState)
			delete(m.entries, old.key)
			m.compactedBytes -= old.compactedBytes
			if m.compactedBytes < 0 {
				m.compactedBytes = 0
			}
		}
	}

	if !st.lastSeenAt.IsZero() && now.Sub(st.lastSeenAt) >= econ.ttl {
		ttlExpired = true
	}
	st.lastSeenAt = now
	st.turnCount++

	if len(st.compacted) > 0 {
		frozen = make(map[[32]byte]compactedEpochEntry, len(st.compacted))
		for k, v := range st.compacted {
			frozen[k] = v
		}
	}
	return ttlExpired, st.turnCount, st.lastCompactedTurn, st.epochNum, frozen
}

// commitEpoch records newly compacted aged tool_result replacements once the
// spliced request body is proven valid JSON, then enforces the frozen-state
// bounds. Every entry passed here has already had its durable prefix-cache row
// written, so evicting it cannot change the bytes a later turn sends: the next
// turn replays the same replacement from that row.
func (m *epochManager) commitEpoch(convKey string, turnCount int, added map[[32]byte]compactedEpochEntry) int {
	if m == nil || len(added) == 0 {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	elem, ok := m.entries[convKey]
	if !ok {
		return 0
	}
	m.lru.MoveToFront(elem)
	st := elem.Value.(*epochConvState)
	st.epochNum++
	st.lastCompactedTurn = turnCount
	for k, v := range added {
		entry := compactedEpochEntry{
			replacement: slices.Clone(v.replacement),
			handle:      v.handle,
		}
		if old, exists := st.compacted[k]; exists {
			m.dropCompacted(st, k, old)
		} else {
			st.compactedOrder = append(st.compactedOrder, k)
		}
		st.compacted[k] = entry
		st.compactedBytes += compactedEntryCost(entry)
		m.compactedBytes += compactedEntryCost(entry)
	}
	m.trimCompacted(st)
	m.trimGlobalCompacted(st)
	return st.epochNum
}

// dropCompacted removes one entry and keeps both byte counters honest.
func (m *epochManager) dropCompacted(st *epochConvState, key [32]byte, entry compactedEpochEntry) {
	cost := compactedEntryCost(entry)
	delete(st.compacted, key)
	st.compactedBytes -= cost
	m.compactedBytes -= cost
	if st.compactedBytes < 0 {
		st.compactedBytes = 0
	}
	if m.compactedBytes < 0 {
		m.compactedBytes = 0
	}
}

// trimCompacted drops this conversation's oldest entries until it is inside the
// entry ceiling and the byte budget. The newest entries are kept because those
// are the blocks still near the live zone.
func (m *epochManager) trimCompacted(st *epochConvState) {
	for len(st.compactedOrder) > 0 {
		if len(st.compacted) <= epochMaxCompactedPerConv && st.compactedBytes <= epochMaxCompactedBytesPerConv {
			return
		}
		oldest := st.compactedOrder[0]
		st.compactedOrder = st.compactedOrder[1:]
		if entry, ok := st.compacted[oldest]; ok {
			m.dropCompacted(st, oldest, entry)
		}
	}
}

// trimGlobalCompacted holds the process-wide budget: while it is exceeded, the
// least-recently-used conversations give up their oldest frozen replacements.
// This drops entries below a conversation's own per-conversation budget too;
// st (just trimmed, at the LRU front) is the last to give anything up.
func (m *epochManager) trimGlobalCompacted(st *epochConvState) {
	if m.compactedBytes <= epochMaxCompactedBytesGlobal {
		return
	}
	for elem := m.lru.Back(); elem != nil && m.compactedBytes > epochMaxCompactedBytesGlobal; elem = elem.Prev() {
		other := elem.Value.(*epochConvState)
		if other == st {
			continue
		}
		for len(other.compactedOrder) > 0 && m.compactedBytes > epochMaxCompactedBytesGlobal {
			oldest := other.compactedOrder[0]
			other.compactedOrder = other.compactedOrder[1:]
			if entry, ok := other.compacted[oldest]; ok {
				m.dropCompacted(other, oldest, entry)
			}
		}
	}
}

type epochToolCandidate struct {
	blockIdx     int
	kind         string
	digest       [32]byte
	cmdKey       [32]byte
	hasCmdKey    bool
	isCode       bool
	currentWire  []byte
	currentTok   int
	alreadyEpoch bool
}

// epochPlan is one aged tool_result block this turn replaces: the digest of the
// original, the replacement that goes on the wire, and the tokens it moves.
type epochPlan struct {
	blockIdx  int
	digest    [32]byte
	out       []byte
	handle    string
	beforeTok int
	afterTok  int
}

// shouldTriggerEpoch evaluates the provider-aware TTL-aware / TTL-only gate.
// Returns (trigger, drainToolIdx) where drainToolIdx is the exclusive end index
// in candidates to compact (protecting the active working-set tail).
func (m *epochManager) shouldTriggerEpoch(
	econ providerEpochEconomics,
	ttlExpired bool,
	turnCount, lastCompactedTurn int,
	candidates []epochToolCandidate,
) (bool, int) {
	if m == nil || len(candidates) <= epochTailToolBlocks {
		return false, 0
	}
	drainEnd := len(candidates) - epochTailToolBlocks
	if drainEnd <= 0 {
		return false, 0
	}

	staleTok := 0
	estCompSpan := 0
	staleCount := 0
	for i := 0; i < drainEnd; i++ {
		c := candidates[i]
		if c.alreadyEpoch || c.currentTok <= epochMinShortBlockTokens {
			continue
		}
		staleTok += c.currentTok
		keepFrac := epochDefaultKeepFrac
		if c.isCode {
			keepFrac = epochCodeKeepFrac
		}
		estCompSpan += max(40, int(float64(c.currentTok)*keepFrac))
		staleCount++
	}
	if staleCount == 0 {
		return false, 0
	}
	estCompSpan = max(300, estCompSpan)
	tailTok := 0
	for i := drainEnd; i < len(candidates); i++ {
		tailTok += candidates[i].currentTok
	}

	estSavings := staleTok - estCompSpan
	if estSavings <= 0 {
		return false, 0
	}

	if m.mode == epochModeTTLOnly {
		return ttlExpired && estSavings >= econ.minSaveTTL, drainEnd
	}

	// ttl_aware: free opportunistic compaction on TTL expiry, plus provider-aware
	// short-horizon break-even on long active sessions.
	if ttlExpired && estSavings >= econ.minSaveTTL {
		return true, drainEnd
	}
	if len(candidates) < econ.minToolBlocksHot || estSavings < econ.minSaveHot {
		return false, 0
	}
	if turnCount-lastCompactedTurn < econ.cooldownTurns {
		return false, 0
	}
	expRem := min(20.0, max(8.0, 0.35*float64(turnCount)))
	rewriteDelta := max(0.0, econ.writeMult-econ.readMult)
	rewritePen := rewriteDelta * float64(estCompSpan+tailTok)
	perTurnBenefit := econ.readMult * float64(estSavings) * expRem
	if perTurnBenefit > 1.6*rewritePen {
		return true, drainEnd
	}
	return false, 0
}

// compactAgedToolBlock compacts one aged tool_result block verbatim in order,
// using shape-aware keep density (12% for code vs 6% for high-volume logs/search)
// while preserving trailing <system-reminder>, error/test summaries, opening
// header lines, top scored lines, and its exact CCR handle.
func compactAgedToolBlock(
	rawOriginal []byte,
	currentWire []byte,
	query string,
	superseded bool,
	isCode bool,
	handle string,
	scorer EpochLineScorer,
) ([]byte, int, bool) {
	dc := engine.ExtractDedupComponents(rawOriginal)
	if dc.SkipDedup {
		return nil, 0, false
	}
	trailing := dc.TrailingReminder

	if superseded {
		body := fmt.Sprintf(
			"[caveman: aged tool output superseded by later read (%d bytes) — use caveman_retrieve if verbatim bytes are needed]",
			len(rawOriginal),
		)
		base := []byte(body)
		if len(trailing) > 0 {
			base = slices.Concat(base, trailing)
		}
		out := appendCCRMarker(base, handle)
		tok := countBlockTokens(out)
		if tok < countBlockTokens(currentWire) {
			return out, tok, true
		}
		return nil, 0, false
	}

	// Strip trailing <system-reminder> and any previous trailing CCR marker before scoring.
	// Use LastIndex (and verify it sits at the end of body) so document text mentioning
	// "\n<<ccr:" is never truncated mid-payload.
	body := currentWire
	if idx := bytes.LastIndex(body, []byte("\n<<ccr:")); idx >= 0 {
		tail := body[idx:]
		if bytes.HasSuffix(tail, []byte(">>")) && !bytes.ContainsRune(tail[1:], '\n') {
			body = body[:idx]
		}
	}
	if len(trailing) > 0 && bytes.HasSuffix(body, trailing) {
		body = body[:len(body)-len(trailing)]
	}

	lines := strings.Split(string(body), "\n")
	n := len(lines)
	if n <= 8 {
		return nil, 0, false
	}

	keepFrac := epochDefaultKeepFrac
	if isCode {
		keepFrac = epochCodeKeepFrac
	}
	keepN := max(4, int(float64(n)*keepFrac))
	keep := make([]bool, n)

	// Always protect opening header lines (first 2 non-blank lines) and error/test lines.
	keptHead := 0
	for i := 0; i < n && keptHead < 2; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			keep[i] = true
			keptHead++
		}
	}
	pinnedErr := 0
	for i, ln := range lines {
		st := strings.TrimSpace(ln)
		if st == "" || len(st) > 260 {
			continue
		}
		if epochErrLineRe.MatchString(st) || epochTestLineRe.MatchString(st) {
			keep[i] = true
			pinnedErr++
			if pinnedErr >= 16 {
				break
			}
		}
	}

	if scorer != nil {
		if sLines, scores, ok := scorer.ScoreLinesForEpoch(body, query); ok && len(sLines) == n && len(scores) == n {
			order := make([]int, 0, n)
			for i := 0; i < n; i++ {
				if strings.TrimSpace(lines[i]) != "" {
					order = append(order, i)
				}
			}
			slices.SortStableFunc(order, func(a, b int) int {
				switch {
				case scores[a] > scores[b]:
					return -1
				case scores[a] < scores[b]:
					return 1
				default:
					return 0
				}
			})
			added := 0
			for _, idx := range order {
				if added >= keepN {
					break
				}
				if !keep[idx] {
					keep[idx] = true
					added++
				}
			}
		} else {
			keepFallbackTail(lines, keep)
		}
	} else {
		keepFallbackTail(lines, keep)
	}

	var b strings.Builder
	origTok := countBlockTokens(rawOriginal)
	fmt.Fprintf(&b, "[caveman: aged tool output compacted (%d orig tok) — use caveman_retrieve for verbatim bytes]\n", origTok)
	for i := 0; i < n; {
		if i > 0 {
			b.WriteByte('\n')
		}
		if keep[i] {
			b.WriteString(lines[i])
			i++
			continue
		}
		j := i
		for j < n && !keep[j] {
			j++
		}
		if j-i == 1 {
			b.WriteString("… 1 line …")
		} else {
			fmt.Fprintf(&b, "… %d lines …", j-i)
		}
		i = j
	}
	base := []byte(b.String())
	if len(trailing) > 0 {
		base = slices.Concat(base, trailing)
	}
	out := appendCCRMarker(base, handle)
	outTok := countBlockTokens(out)
	curTok := countBlockTokens(currentWire)
	if outTok <= 0 || outTok >= curTok {
		return nil, 0, false
	}
	return out, outTok, true
}

func keepFallbackTail(lines []string, keep []bool) {
	keptTail := 0
	for i := len(lines) - 1; i >= 0 && keptTail < 3; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			keep[i] = true
			keptTail++
		}
	}
}

// compactAgedToolUseInput compacts an aged frozen Write/Edit tool_use.input
// payload after its exact verbatim bytes have been archived in CCR.
func compactAgedToolUseInput(rawOriginal []byte, handle string) ([]byte, int, bool) {
	if len(rawOriginal) < 1024 || handle == "" {
		return nil, 0, false
	}
	summary := fmt.Sprintf(
		"[caveman: aged Write/Edit input archived (%d bytes) — use caveman_retrieve for verbatim bytes]",
		len(rawOriginal),
	)
	out := appendCCRMarker([]byte(summary), handle)
	outTok := countBlockTokens(out)
	origTok := countBlockTokens(rawOriginal)
	if outTok <= 0 || outTok >= origTok {
		return nil, 0, false
	}
	return out, outTok, true
}
