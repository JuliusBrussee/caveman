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

	// Conservative production thresholds proven to avoid short-session negative
	// cache-bust regressions while capturing aged history savings on long runs.
	epochTailToolBlocks      = 6
	epochMinToolBlocksHot    = 12
	epochMinShortBlockTokens = 220
	epochStaleKeepFrac       = 0.14
	epochMinSaveTTLExpired   = 2500
	epochMinSaveHot          = 10000
	epochCooldownTurns       = 18
)

var (
	epochErrLineRe  = regexp.MustCompile(`(?i)(?:error:|exception:|traceback\b|failed\b|panic:|fatal:|assertionerror|typeerror|referenceerror|syntaxerror|keyerror|valueerror|errno\b)`)
	epochTestLineRe = regexp.MustCompile(`(?i)(?:\b\d+\s+(?:passed|failed|skipped|errors?)\b|^--- (?:PASS|FAIL):|^FAIL\s+\S+|^ok\s+\S+|test result:)`)
	epoch1hTTLRe    = regexp.MustCompile(`"ttl"\s*:\s*"1h"`)
)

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

type epochConvState struct {
	key               string
	lastSeenAt        time.Time
	turnCount         int
	lastCompactedTurn int
	epochNum          int
	compacted         map[[32]byte]compactedEpochEntry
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

func normalizeEpochCompactMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case epochModeTTLAware:
		return epochModeTTLAware
	case epochModeTTLOnly:
		return epochModeTTLOnly
	default:
		return epochModeOff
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

func requestCacheTTL(body []byte) time.Duration {
	if epoch1hTTLRe.Match(body) {
		return epochExtendedTTL
	}
	return epochDefaultTTL
}

// beginTurn loads (or creates) the conversation's epoch state, reports whether
// the upstream prompt-cache TTL has already elapsed since the previous turn,
// and snapshots already-frozen compacted replacements for byte-stable replay.
func (m *epochManager) beginTurn(convKey string, body []byte) (ttlExpired bool, turnCount, lastCompactedTurn, epochNum int, frozen map[[32]byte]compactedEpochEntry) {
	if m == nil {
		return false, 0, -999, 0, nil
	}
	now := m.now()
	ttl := requestCacheTTL(body)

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
		}
	}

	if !st.lastSeenAt.IsZero() && now.Sub(st.lastSeenAt) >= ttl {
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
// spliced request body is proven valid JSON.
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
		st.compacted[k] = compactedEpochEntry{
			replacement: slices.Clone(v.replacement),
			handle:      v.handle,
		}
	}
	return st.epochNum
}

type epochToolCandidate struct {
	blockIdx     int
	digest       [32]byte
	currentWire  []byte
	currentTok   int
	alreadyEpoch bool
}

// shouldTriggerEpoch evaluates the conservative TTL-aware / TTL-only gate.
// Returns (trigger, drainToolIdx, estSavings) where drainToolIdx is the
// exclusive end index in candidates to compact (protecting the active tail).
func (m *epochManager) shouldTriggerEpoch(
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
	staleCount := 0
	for i := 0; i < drainEnd; i++ {
		c := candidates[i]
		if c.alreadyEpoch || c.currentTok <= epochMinShortBlockTokens {
			continue
		}
		staleTok += c.currentTok
		staleCount++
	}
	if staleCount == 0 {
		return false, 0
	}
	tailTok := 0
	for i := drainEnd; i < len(candidates); i++ {
		tailTok += candidates[i].currentTok
	}

	estCompSpan := max(300, int(float64(staleTok)*epochStaleKeepFrac))
	estSavings := staleTok - estCompSpan
	if estSavings <= 0 {
		return false, 0
	}

	if m.mode == epochModeTTLOnly {
		return ttlExpired && estSavings >= epochMinSaveTTLExpired, drainEnd
	}

	// ttl_aware: free opportunistic compaction on TTL expiry, plus conservative
	// short-horizon break-even on long active sessions.
	if ttlExpired && estSavings >= epochMinSaveTTLExpired {
		return true, drainEnd
	}
	if len(candidates) < epochMinToolBlocksHot || estSavings < epochMinSaveHot {
		return false, 0
	}
	if turnCount-lastCompactedTurn < epochCooldownTurns {
		return false, 0
	}
	expRem := min(20.0, max(8.0, 0.35*float64(turnCount)))
	rewritePen := 1.15 * float64(estCompSpan+tailTok)
	if 0.10*float64(estSavings)*expRem > 1.6*rewritePen {
		return true, drainEnd
	}
	return false, 0
}

// compactAgedToolBlock compacts one aged tool_result block verbatim in order,
// preserving trailing <system-reminder>, error/test summaries, header lines,
// top scored lines (when scorer is available), and its exact CCR handle.
func compactAgedToolBlock(
	rawOriginal []byte,
	currentWire []byte,
	query string,
	superseded bool,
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

	// Strip trailing <system-reminder> and any previous CCR marker before scoring.
	body := currentWire
	if len(trailing) > 0 && bytes.HasSuffix(body, trailing) {
		body = body[:len(body)-len(trailing)]
	}
	if idx := bytes.Index(body, []byte("\n<<ccr:")); idx >= 0 {
		body = body[:idx]
	}

	lines := strings.Split(string(body), "\n")
	n := len(lines)
	if n <= 8 {
		return nil, 0, false
	}

	keepN := max(4, int(float64(n)*epochStaleKeepFrac))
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
