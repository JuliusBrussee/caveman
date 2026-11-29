package bedrock

import (
	"sort"
	"strings"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
	"github.com/JuliusBrussee/caveman/proxy/providers/jsonsplice"
)

const minConverseCompressBytes = 512

var anthropicWire = anthropic.Adapter{}

// bedrockContentGrammar classifies a Bedrock request into its wire grammar
// ("converse" or "anthropic"), failing closed ("") for count-tokens and
// unsupported endpoints/models.
func bedrockContentGrammar(meta providers.RequestMetadata) string {
	ep := strings.ToLower(strings.TrimSpace(meta.Endpoint))
	if strings.Contains(ep, "count-tokens") || strings.Contains(ep, "count_tokens") {
		return ""
	}
	if strings.HasPrefix(ep, "/bedrock/anthropic/") && strings.HasSuffix(ep, "/messages") {
		return "anthropic"
	}
	action := cachePointEndpoint(meta.Endpoint)
	switch action {
	case "converse", "converse-stream":
		return "converse"
	case "invoke", "invoke-with-response-stream":
		model := strings.ToLower(StripInferenceProfileScope(meta.Model))
		if strings.HasPrefix(model, "anthropic.claude-") || strings.HasPrefix(model, "claude-") {
			return "anthropic"
		}
	}
	return ""
}

// ExtractCompressible returns live-zone compressible blocks for Bedrock
// Converse and Anthropic-wire Invoke/Mantle requests.
func (a Adapter) ExtractCompressible(body []byte, meta providers.RequestMetadata) ([][]byte, func([][]byte) ([]byte, error), bool) {
	switch bedrockContentGrammar(meta) {
	case "anthropic":
		return anthropicWire.ExtractCompressible(body, meta)
	case "converse":
		zones, ok := converseRewritableZones(body, true)
		if !ok || len(zones) == 0 {
			return nil, nil, false
		}
		candidates := make([]jsonsplice.Candidate, 0, len(zones))
		segments := make([][]byte, 0, len(zones))
		for _, z := range zones {
			if !z.live {
				continue
			}
			candidates = append(candidates, z.Candidate)
			segments = append(segments, append([]byte(nil), z.Original...))
		}
		if len(candidates) == 0 {
			return nil, nil, false
		}
		return segments, func(reps [][]byte) ([]byte, error) {
			return jsonsplice.Replace(body, candidates, reps)
		}, true
	default:
		return nil, nil, false
	}
}

// ExtractStabilizable returns live + frozen rewritable blocks for Bedrock
// Converse and Anthropic-wire Invoke/Mantle requests, preserving prefix
// stability across turns and exempting caveman_retrieve tool results.
func (a Adapter) ExtractStabilizable(body []byte, meta providers.RequestMetadata) ([]providers.RewritableBlock, func([][]byte) ([]byte, error), bool) {
	switch bedrockContentGrammar(meta) {
	case "anthropic":
		return anthropicWire.ExtractStabilizable(body, meta)
	case "converse":
		zones, ok := converseRewritableZones(body, false)
		if !ok || len(zones) == 0 {
			return nil, nil, false
		}
		candidates := make([]jsonsplice.Candidate, len(zones))
		blocks := make([]providers.RewritableBlock, len(zones))
		for i, z := range zones {
			candidates[i] = z.Candidate
			blocks[i] = providers.RewritableBlock{
				Content: append([]byte(nil), z.Original...),
				Live:    z.live,
				Kind:    z.kind,
			}
		}
		return blocks, func(reps [][]byte) ([]byte, error) {
			return jsonsplice.Replace(body, candidates, reps)
		}, true
	default:
		return nil, nil, false
	}
}

type converseZoneCandidate struct {
	jsonsplice.Candidate
	live bool
	kind string
}

func converseRewritableZones(body []byte, liveOnly bool) ([]converseZoneCandidate, bool) {
	root, ok := jsonsplice.Root(body)
	if !ok {
		return nil, false
	}
	messagesSpan, ok := jsonsplice.Field(body, root, "messages")
	if !ok {
		return nil, false
	}
	msgs, ok := jsonsplice.Elements(body, messagesSpan)
	if !ok || len(msgs) == 0 {
		return nil, false
	}

	recoveryIDs := converseRecoveryToolUseIDs(body, msgs)
	latestUser := -1
	isUser := make([]bool, len(msgs))
	for i, msg := range msgs {
		role, _ := jsonsplice.StringField(body, msg, "role")
		if role == "user" {
			latestUser = i
			isUser[i] = true
		}
	}
	if latestUser < 0 {
		return nil, false
	}
	live := make(map[int]bool)
	for i := latestUser; i >= 0 && isUser[i]; i-- {
		live[i] = true
	}

	var out []converseZoneCandidate
	for i, msg := range msgs {
		if !isUser[i] || (liveOnly && !live[i]) {
			continue
		}
		for _, c := range collectConverseUserCandidates(body, msg, recoveryIDs) {
			out = append(out, converseZoneCandidate{
				Candidate: c.Candidate,
				live:      live[i],
				kind:      c.kind,
			})
		}
	}
	return out, true
}

func converseRecoveryToolUseIDs(body []byte, msgs []jsonsplice.Span) map[string]bool {
	ids := make(map[string]bool)
	for _, msg := range msgs {
		role, _ := jsonsplice.StringField(body, msg, "role")
		if role != "assistant" {
			continue
		}
		contentSpan, ok := jsonsplice.Field(body, msg, "content")
		if !ok {
			continue
		}
		blocks, ok := jsonsplice.Elements(body, contentSpan)
		if !ok {
			continue
		}
		for _, blk := range blocks {
			toolUse, ok := jsonsplice.Field(body, blk, "toolUse")
			if !ok {
				continue
			}
			name, _ := jsonsplice.StringField(body, toolUse, "name")
			if !providers.IsRecoveryToolName(name) {
				continue
			}
			if id, ok := jsonsplice.StringField(body, toolUse, "toolUseId"); ok && id != "" {
				ids[id] = true
			}
		}
	}
	return ids
}

type converseTypedCandidate struct {
	jsonsplice.Candidate
	kind string
}

func collectConverseUserCandidates(body []byte, msg jsonsplice.Span, recoveryIDs map[string]bool) []converseTypedCandidate {
	contentSpan, ok := jsonsplice.Field(body, msg, "content")
	if !ok {
		return nil
	}
	blocks, ok := jsonsplice.Elements(body, contentSpan)
	if !ok {
		return nil
	}
	var out []converseTypedCandidate
	for _, blk := range blocks {
		// Never touch reasoningContent or guardContent blocks.
		if _, hasReasoning := jsonsplice.Field(body, blk, "reasoningContent"); hasReasoning {
			continue
		}
		if textSpan, ok := jsonsplice.Field(body, blk, "text"); ok {
			appendConverseCandidate(body, textSpan, "history", &out)
		}
		toolResult, ok := jsonsplice.Field(body, blk, "toolResult")
		if !ok {
			continue
		}
		if id, ok := jsonsplice.StringField(body, toolResult, "toolUseId"); ok && recoveryIDs[id] {
			continue
		}
		trContent, ok := jsonsplice.Field(body, toolResult, "content")
		if !ok {
			continue
		}
		trItems, ok := jsonsplice.Elements(body, trContent)
		if !ok {
			continue
		}
		for _, item := range trItems {
			if textSpan, ok := jsonsplice.Field(body, item, "text"); ok {
				appendConverseCandidate(body, textSpan, "tool_result", &out)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Candidate.Start < out[j].Candidate.Start
	})
	return out
}

func appendConverseCandidate(body []byte, span jsonsplice.Span, kind string, out *[]converseTypedCandidate) {
	val, ok := jsonsplice.String(body, span)
	if !ok || len(val) < minConverseCompressBytes {
		return
	}
	*out = append(*out, converseTypedCandidate{
		Candidate: jsonsplice.Candidate{Span: span, Original: []byte(val)},
		kind:      kind,
	})
}
