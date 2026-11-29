package gateway

import (
	"encoding/json"

	"github.com/JuliusBrussee/caveman/proxy/providers"
)

// ZoneHead, ZoneHistory, and ZoneLive formalize the three prompt-cache zones
// enforced across both generic provider routes (proxy.go) and subscription
// routes (chatgpt.go):
//
//   - ZoneHead (system + tools[]): pure deterministic functions of bytes only
//     (canonical-tool-order, toolschema_strip, defer_mcp_tools). Never reads
//     turn count, clock, or session state.
//   - ZoneHistory (frozen prior turns): immutable byte-identical replay from
//     PrefixCache, or an explicit EpochRollover gated by provider-specific
//     break-even economics (epoch.go) and classified as bustCauseEpochCompact.
//   - ZoneLive (new cache-cold turn): birth compression gated by
//     commitLiveMutation so CCR archival precedes any emitted replacement and
//     non-shrinking rewrites fail open to the original bytes.

// applyZoneHeadCanonicalTools runs deterministic tool-catalog sorting on
// ZoneHead when enabled and outside locked Cave Build routes. Shared by both
// proxy.go and chatgpt.go so neither route can diverge on catalog ordering.
func applyZoneHeadCanonicalTools(
	transform *providers.TransformResult,
	meta providers.RequestMetadata,
	enabled bool,
	lockedRoutes []compiledRoute,
) bool {
	if !enabled || len(lockedRoutes) > 0 || transform == nil || len(transform.Body) == 0 {
		return false
	}
	rawTools, reassembleTools, ok := providers.ExtractToolCatalog(transform.Body, meta)
	if !ok {
		return false
	}
	canonical, changed := providers.CanonicalizeToolCatalog(rawTools, meta)
	if !changed {
		return false
	}
	spliced, err := reassembleTools(canonical)
	if err != nil || len(spliced) == 0 || !json.Valid(spliced) {
		return false
	}
	transform.Body = spliced
	transform.OptimizerIDs = append(transform.OptimizerIDs, providers.CanonicalToolOrderOptimizerID)
	return true
}

// commitLiveMutation enforces the ZoneLive CCR-before-emission invariant:
// stores the exact original bytes in CCR first, appends the canonical
// <<ccr:handle>> suffix, and verifies strict token reduction before returning
// the replacement bytes. Returns ok=false (fail open to original) if CCR fails
// or the marked replacement does not shrink below origTok.
func commitLiveMutation(
	comp Compressor,
	original []byte,
	candidate []byte,
	origTok int,
	candTok int,
) (marked []byte, handle string, beforeTok, afterTok int, err error, ok bool) {
	if comp == nil || len(candidate) == 0 {
		return nil, "", 0, 0, nil, false
	}
	if origTok <= 0 {
		origTok = countBlockTokens(original)
	}
	handle, err = comp.StoreOriginal(original)
	if err != nil || handle == "" {
		return nil, "", 0, 0, err, false
	}
	marked = appendCCRMarker(candidate, handle)
	afterTok = candTok
	if afterTok <= 0 {
		afterTok = countBlockTokens(marked)
	}
	if origTok <= 0 || afterTok >= origTok {
		return nil, "", 0, 0, nil, false
	}
	return marked, handle, origTok, afterTok, nil, true
}

// buildAcceptance constructs a uniform prefix-monitor acceptance record across
// proxy.go and chatgpt.go so deliberate epoch rollovers, raw retries, stream
// switches, and lever freezes are always classified consistently.
func buildAcceptance(
	rawRetried bool,
	streamRaw bool,
	stripFrozen bool,
	comp *compressionOutcome,
	sentSeq uint64,
	sessionID string,
	requestID string,
) acceptance {
	return acceptance{
		rawRetry:       rawRetried,
		streamRaw:      streamRaw && !rawRetried,
		stripFrozen:    stripFrozen,
		epochCompacted: comp != nil && comp.epochCompacted && !rawRetried,
		sent:           sentSeq,
		session:        sessionID,
		requestID:      requestID,
	}
}
