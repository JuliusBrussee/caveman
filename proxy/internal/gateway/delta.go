package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/JuliusBrussee/caveman/engine"
)

const (
	// crossTurnDeltaOptimizerID labels cache-safe cross-turn verbatim shingle
	// elision on live tool_result blocks.
	crossTurnDeltaOptimizerID = "cross-turn-shingle-delta"

	deltaMinRunLines = 4
	deltaMinRunChars = 80
	deltaMinSaveByte = 45
	deltaMinBytes    = 512
)

var (
	deltaArrowGutterRe = regexp.MustCompile(`(?m)^\s*\d+[ \t|→] ?`)
	deltaCodeLineRe    = regexp.MustCompile(`(?i)^\s*(?:func\b|function\b|export\s+(?:default\s+)?(?:async\s+)?function\b|class\b|def\b|async\s+def\b|interface\b|type\s+\S+\s+(?:struct|interface|=)|package\s+\w+|import\s+|from\s+\S+\s+import\b|pub\s+fn\b|fn\s+\w+\(|#include\b|return\b)`)
)

// isEditSensitiveToolBody reports whether a tool_result looks like a source-code
// file read (line-number gutters or dense code declarations). Cross-turn delta
// skips edit-sensitive code reads so contiguous Edit / apply_patch anchors stay
// 100% verbatim.
func isEditSensitiveToolBody(body []byte) bool {
	sample := body
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	if len(deltaArrowGutterRe.FindAllIndex(sample, 4)) >= 4 {
		return true
	}
	lines := strings.Split(string(sample), "\n")
	nonBlank, codeHits := 0, 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		nonBlank++
		if deltaCodeLineRe.MatchString(t) || strings.ContainsAny(t, "{};") {
			codeHits++
		}
		if nonBlank >= 60 {
			break
		}
	}
	return nonBlank >= 6 && float64(codeHits)/float64(nonBlank) >= 0.35
}

// crossTurnDeltaIndex indexes 4-line verbatim shingles from active earlier
// tool_result blocks within the SAME conversation. Because it only indexes
// blocks currently present on the wire (post-substitution, excluding any block
// compacted into a prior epoch), back-references can never dangle across
// conversations or across epoch compactions.
type crossTurnDeltaIndex struct {
	shingles map[string][32]byte // 4-line shingle key -> digest of source block
}

func newCrossTurnDeltaIndex() *crossTurnDeltaIndex {
	return &crossTurnDeltaIndex{
		shingles: make(map[string][32]byte),
	}
}

func shingleKey(lines []string) (string, int) {
	var b strings.Builder
	nonSpace := 0
	for i, ln := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(ln)
		nonSpace += len(strings.TrimSpace(ln))
	}
	return b.String(), nonSpace
}

// addBlock indexes verbatim 4-line runs from an active earlier tool_result's
// effective wire content (excluding trailing <system-reminder> envelopes).
func (idx *crossTurnDeltaIndex) addBlock(wireContent []byte, sourceDigest [32]byte) {
	if idx == nil || len(wireContent) < deltaMinBytes {
		return
	}
	dc := engine.ExtractDedupComponents(wireContent)
	if dc.SkipDedup {
		return
	}
	body := wireContent
	if len(dc.TrailingReminder) > 0 && bytes.HasSuffix(wireContent, dc.TrailingReminder) {
		body = wireContent[:len(wireContent)-len(dc.TrailingReminder)]
	}
	lines := strings.Split(string(body), "\n")
	if len(lines) < deltaMinRunLines {
		return
	}
	for i := 0; i <= len(lines)-deltaMinRunLines; i++ {
		key, nonSpace := shingleKey(lines[i : i+deltaMinRunLines])
		if nonSpace < deltaMinRunChars {
			continue
		}
		if _, exists := idx.shingles[key]; !exists {
			idx.shingles[key] = sourceDigest
		}
	}
}

// elideRepeatedRuns replaces verbatim runs (>=4 lines, >=80 non-space bytes)
// that already appear in an active earlier tool_result of this conversation.
// Returns (rewritten, matchSig, true) when net bytes strictly shrink; matchSig
// is a deterministic 8-hex-char fingerprint of the matched source block digests
// used to scope PrefixCache entries so elided markers never replay in another
// conversation that lacks those earlier blocks.
func (idx *crossTurnDeltaIndex) elideRepeatedRuns(raw []byte) ([]byte, string, bool) {
	if idx == nil || len(idx.shingles) == 0 || len(raw) < deltaMinBytes {
		return nil, "", false
	}
	dc := engine.ExtractDedupComponents(raw)
	if dc.SkipDedup {
		return nil, "", false
	}
	body := raw
	if len(dc.TrailingReminder) > 0 && bytes.HasSuffix(raw, dc.TrailingReminder) {
		body = raw[:len(raw)-len(dc.TrailingReminder)]
	}
	if len(body) < deltaMinBytes || isEditSensitiveToolBody(body) {
		return nil, "", false
	}
	lines := strings.Split(string(body), "\n")
	n := len(lines)
	if n < deltaMinRunLines {
		return nil, "", false
	}

	covered := make([]bool, n)
	matchedSources := make(map[[32]byte]struct{})
	for i := 0; i <= n-deltaMinRunLines; {
		key, nonSpace := shingleKey(lines[i : i+deltaMinRunLines])
		srcDigest, ok := idx.shingles[key]
		if ok && nonSpace >= deltaMinRunChars {
			j := i + deltaMinRunLines
			for j <= n-deltaMinRunLines {
				k2, _ := shingleKey(lines[j-deltaMinRunLines+1 : j+1])
				if sd2, ok2 := idx.shingles[k2]; ok2 {
					matchedSources[sd2] = struct{}{}
					j++
				} else {
					break
				}
			}
			matchedSources[srcDigest] = struct{}{}
			for k := i; k < j; k++ {
				covered[k] = true
			}
			i = j
		} else {
			i++
		}
	}

	var out []string
	changed := false
	for i := 0; i < n; {
		if !covered[i] {
			out = append(out, lines[i])
			i++
			continue
		}
		j := i
		for j < n && covered[j] {
			j++
		}
		runBytes := 0
		for k := i; k < j; k++ {
			runBytes += len(lines[k]) + 1
		}
		marker := fmt.Sprintf("[… %d lines identical to earlier tool output …]", j-i)
		if runBytes > len(marker)+deltaMinSaveByte {
			out = append(out, marker)
			changed = true
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	if !changed {
		return nil, "", false
	}

	// Deterministic fingerprint of the matched source block digests.
	digests := make([][32]byte, 0, len(matchedSources))
	for d := range matchedSources {
		digests = append(digests, d)
	}
	slices.SortFunc(digests, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	h := sha256.New()
	for _, d := range digests {
		h.Write(d[:])
	}
	sig := hex.EncodeToString(h.Sum(nil)[:4])

	rewritten := []byte(strings.Join(out, "\n"))
	if len(dc.TrailingReminder) > 0 {
		rewritten = slices.Concat(rewritten, dc.TrailingReminder)
	}
	if len(rewritten) >= len(raw) {
		return nil, "", false
	}
	return rewritten, sig, true
}
