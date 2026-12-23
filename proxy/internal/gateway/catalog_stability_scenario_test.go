package gateway

import (
	"bytes"
	"testing"
)

// catalogScenarioRequests and catalogScenarioSpikes describe one long agent
// session: identical client requests, a quiet cache-creation baseline, and three
// large cache writes the proxy did not cause (a client-side history rewrite, a
// TTL expiry, a compaction), spaced across quiet turns. Spikes are 1-indexed
// request numbers.
const catalogScenarioRequests = 64

var catalogScenarioSpikes = map[int]bool{16: true, 30: true, 44: true}

// upstreamByteChanges runs the scenario and returns the 1-indexed requests whose
// upstream bytes differ from the request before them.
func upstreamByteChanges(t *testing.T, mode string, comp Compressor) (changes []int, last string) {
	t.Helper()
	responses := make([]string, catalogScenarioRequests)
	for i := range responses {
		responses[i] = planRespBody(1_000)
		if catalogScenarioSpikes[i+1] {
			responses[i] = planRespBody(10 * tripwireCacheCreationFloorTokens)
		}
	}
	rt := &captureTransport{responses: responses}
	srv, _ := newToolSchemaStripServer(t, comp, rt, Config{
		RecoveryViaMCP:  true,
		ToolSchemaStrip: mode,
		BreakpointPlan:  breakpointPlanModeFrontier,
	})
	headers := withHeaders(subscriptionAgentHeaders, "x-cave-session", "sess-catalog-scenario")
	body := toolCatalogRequest("same turn")
	for range responses {
		if got := serveBody(t, srv, "/v1/messages", body, headers).Header().Get("x-caveman-tripwire"); got != "" {
			last = got
		}
	}
	for i := 1; i < len(rt.bodies); i++ {
		if !bytes.Equal(rt.bodies[i], rt.bodies[i-1]) {
			changes = append(changes, i+1)
		}
	}
	return changes, last
}

// TestToolCatalogStaysByteStableAcrossUnrelatedCacheWrites: identical client
// requests keep identical upstream bytes for the whole session, however many
// large cache writes the session pays for reasons the catalog rewrite did not
// cause. The rewrite is memoised per catalog, so it cannot be what moved the
// prefix, and the harm tripwire never takes it away.
func TestToolCatalogStaysByteStableAcrossUnrelatedCacheWrites(t *testing.T) {
	for _, tc := range []struct {
		mode string
		comp Compressor
	}{
		{toolSchemaStripMode, &toolSchemaStripCompressor{}},
		{toolSchemaShrinkMode, &toolSchemaShrinkCompressor{}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			changes, tripwire := upstreamByteChanges(t, tc.mode, tc.comp)
			t.Logf("mode=%s requests=%d spikes=[16 30 44] upstream_byte_changes=%d at requests %v tripwire=%q",
				tc.mode, catalogScenarioRequests, len(changes), changes, tripwire)
			if len(changes) != 0 {
				t.Fatalf("upstream bytes changed on requests %v for identical client requests", changes)
			}
			if tripwire != "" {
				t.Fatalf("x-caveman-tripwire = %q, want no frozen lever", tripwire)
			}
		})
	}
}
