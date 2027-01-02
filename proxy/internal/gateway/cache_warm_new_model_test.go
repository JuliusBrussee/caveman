package gateway

import (
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/proxy/providers"
)

// Any Claude model the catalog does not know must get a warm plan, like a known one.
func TestCacheWarmPlansUnknownClaudeModels(t *testing.T) {
	usage := providers.UsageObservation{InputTokens: 150_010, OutputTokens: 5, CachedInputTokens: 150_000,
		InputTokensReported: true, OutputTokensReported: true}
	table := newWarmTable("")
	for _, model := range []string{"claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-6", "claude-newname-7-1-20280101", "claude-opus-9[1m]"} {
		for _, ttl := range []time.Duration{5 * time.Minute, time.Hour} {
			for _, subagent := range []bool{true, false} {
				full, warm, ok := cacheWarmCosts(usage, providers.RequestMetadata{Provider: "anthropic", Model: model}, AuthModeSubscription, ttl)
				if !ok || warm <= 0 || full <= warm {
					t.Fatalf("%s %s: full=%v warm=%v ok=%v", model, ttl, full, warm, ok)
				}
				if ttl == 5*time.Minute && subagent && warmCount(table.plan(warmClassKey(subagent, true, ttl), ttl, cacheWarmHorizon, full, warm)) == 0 {
					t.Errorf("%s: a subagent waiting on a tool is not kept warm", model)
				}
			}
		}
	}
	if _, _, ok := cacheWarmCosts(usage, providers.RequestMetadata{Provider: "openai", Model: "claude-opus-9"}, AuthModeSubscription, time.Hour); ok {
		t.Error("a request that does not go to Anthropic was costed")
	}
}
