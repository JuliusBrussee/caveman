package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JuliusBrussee/caveman/proxy/internal/nativeruntime"
	"github.com/JuliusBrussee/caveman/proxy/internal/translate"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
	"github.com/JuliusBrussee/caveman/proxy/providers/bedrock"
	"github.com/JuliusBrussee/caveman/proxy/providers/gemini"
	"github.com/JuliusBrussee/caveman/proxy/providers/openaicompat"
	"github.com/JuliusBrussee/caveman/shared/platform/cacheguard"
	"github.com/JuliusBrussee/caveman/shared/platform/catalog"
	"github.com/JuliusBrussee/caveman/shared/platform/cost"
	"github.com/JuliusBrussee/caveman/shared/platform/env"
	"github.com/JuliusBrussee/caveman/shared/platform/httpx"
	"github.com/JuliusBrussee/caveman/shared/platform/id"
	"github.com/JuliusBrussee/caveman/shared/platform/redact"
	"github.com/JuliusBrussee/caveman/shared/platform/ssrf"
)

// doUpstream retries only connection-setup failures: the provider has not received a request.
// A missing response does NOT prove an inference POST was unprocessed. Upload,
// header-read and body-read failures must not silently duplicate a billable call.
// The Go transport separately handles safe retries on stale pooled connections.
func (s *Server) doUpstream(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := s.httpClient.Do(req)
		if err == nil {
			return resp, nil
		}
		if ssrf.IsBlocked(err) {
			// The dial guard refused the destination: nothing left the
			// machine, a retry would be refused the same way, and the caller
			// only sees a 502. Without this line a refused upstream (a compat
			// mount on a loopback relay, #1440) looked exactly like an outage.
			// The guard's message names the host and, where an allowlist can
			// help, the CAVE_SSRF_ALLOWLIST entry.
			if s.logger != nil {
				s.logger.Warn("upstream destination refused by the SSRF guard; this is policy, not an outage", "host", req.URL.Host, "error", redact.Error(err))
			}
			return nil, err
		}
		if attempt >= 2 || ctx.Err() != nil || !connectionSetupFailure(err) {
			if ctx.Err() == nil && isDeadUpstreamConnError(err) {
				s.httpClient.CloseIdleConnections()
			}
			return nil, err
		}
		if s.logger != nil {
			s.logger.Warn("upstream transport error; retrying", "attempt", attempt+1, "error", redact.Error(err))
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Duration(attempt+1) * 200 * time.Millisecond):
		}
	}
}

// upstreamFailureCode is the error code for an upstream attempt that returned
// no response: a guard refusal is named as one, so neither the client nor the
// spend row reads it as the provider being down (#1440).
func upstreamFailureCode(err error) string {
	if ssrf.IsBlocked(err) {
		return "cave_upstream_blocked"
	}
	return "cave_upstream_unavailable"
}

// connectionSetupFailure reports whether err ended the attempt while the
// connection was still being established — before a single request byte could
// reach the provider, so a replay cannot duplicate a billable inference.
//
// Op=="dial" alone misses the population #1001 is about: when the transport
// goes through an HTTP proxy, net/http wraps every failure of the connection to
// that proxy — the TCP dial and the TLS handshake to it — as
// *net.OpError{Op:"proxyconnect"} (transport.go wrapErr). A proxy that is down
// or refusing therefore never matched the dial-only test, and the documented
// retry did not fire for proxied users at all.
//
// Deliberately NOT covered: a failed CONNECT tunnel (net/http returns a bare
// errors.New with the proxy's status text) and a direct TLS handshake error
// (indistinguishable from a post-write read error). Both are pre-write and
// would be safe to replay, but neither is identifiable without guessing, and
// both are deterministic — a retry buys a slower failure, not a success.
func connectionSetupFailure(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	return opErr.Op == "dial" || opErr.Op == "proxyconnect"
}

// isDeadUpstreamConnError reports errors that indicate a pooled upstream
// connection died silently (network timeout or lost HTTP/2 ping), so sibling
// idle connections bound to the same dead network path can be dropped (#1543).
func isDeadUpstreamConnError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return strings.Contains(err.Error(), "http2: client connection lost")
}

func isResponsesWebSocketUpgrade(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		r.URL.RawPath == "" &&
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		hasUpgradeToken(r.Header)
}

func isOpenCodeChatGPTSubscription(r *http.Request) bool {
	return (r.Method == http.MethodPost || isResponsesWebSocketUpgrade(r)) &&
		(r.URL.Path == "/openai/v1/responses" || r.URL.Path == "/v1/responses") &&
		r.Header.Get("x-cave-agent") == "opencode" &&
		strings.TrimSpace(r.Header.Get("ChatGPT-Account-ID")) != ""
}

func isPiChatGPTSubscription(r *http.Request, verifiedAgentPath bool) bool {
	return verifiedAgentPath &&
		(r.Method == http.MethodPost || isResponsesWebSocketUpgrade(r)) &&
		r.URL.Path == "/codex/responses" &&
		r.URL.RawPath == "" &&
		r.URL.RawQuery == "" &&
		r.Header.Get("x-cave-agent") == "pi" &&
		strings.TrimSpace(r.Header.Get("ChatGPT-Account-ID")) != "" &&
		strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	piChatGPTPath := r.URL.Path == "/w/pi/codex/responses" && r.URL.RawPath == "" && r.URL.RawQuery == ""
	if !normalizeAgentPath(r) {
		httpx.Error(w, r, http.StatusNotFound, "cave_route_not_found", "Proxy path is not recognized.")
		return
	}
	if isOpenCodeChatGPTSubscription(r) || isPiChatGPTSubscription(r, piChatGPTPath) {
		r.URL.Path = "/chatgpt/responses"
		r.URL.RawPath = ""
		s.chatgpt(w, r)
		return
	}
	start := time.Now()
	requestID := id.NewUUIDv7()
	traceID := traceIDFrom(r)
	w.Header().Set("x-cave-request-id", requestID)
	w.Header().Set("x-cave-trace-id", traceID)

	// Authenticate FIRST. The two checks are independent, and matching the route
	// first turned the 401/404 split into a route oracle: an unauthenticated
	// caller could enumerate which providers and compat mounts this proxy serves
	// by watching which paths answered 404.
	rc, err := s.auth.Authenticate(r.Context(), r)
	if err != nil {
		s.rejectUnauthorized(w, r)
		return
	}
	// Read-only provider metadata (GET /v1/models) forwards unchanged on its own
	// path: the pipeline below is built around an inference body this request
	// does not have. Checked after Authenticate for the same route-oracle reason,
	// and before matchAdapter because that allowlist is POST-only (issue #1187).
	if adapter := s.matchMetadataAdapter(r); adapter != nil {
		s.metadataPassthrough(w, r, adapter, s.creds.Resolve(adapter.Name(), r), requestID)
		return
	}
	// The OAuth token refresh shares the agent's base URL but is no inference
	// either, so it gets the same treatment, without a provider credential.
	if adapter := s.matchOAuthTokenAdapter(r); adapter != nil {
		s.oauthTokenPassthrough(w, r, adapter, requestID)
		return
	}
	if adapter := s.matchResponsesWebSocket(r); adapter != nil {
		s.responsesWebSocket(w, r, adapter, requestID, rc)
		return
	}
	adapter := s.matchAdapter(r)
	if adapter == nil {
		// fail-closed routing: an unrecognized path is a 404, never a blind pass-through.
		httpx.Error(w, r, http.StatusNotFound, "cave_route_not_found", "Proxy path is not recognized.")
		return
	}
	credential := s.creds.Resolve(adapter.Name(), r)
	authMode := ClassifyResolvedAuthMode(r.Header, credential)
	// Attribute the row to the wrapped agent (e.g. `caveman wrap opencode` sets
	// x-cave-agent: opencode). Default to "unlabeled-agent" so the dimension is
	// always present. Telemetry-only: it never gates routing or transforms.
	rc.AgentSlug = labelOrDefault(r.Header.Get("x-cave-agent"), "unlabeled-agent")

	maxBytes := int64(env.Int("CAVE_MAX_REQUEST_BYTES", 33554432))
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	_ = r.Body.Close()
	if err != nil {
		httpx.Error(w, r, http.StatusBadRequest, "cave_request_read_failed", "Request body could not be read completely.")
		return
	}
	if int64(len(body)) > maxBytes {
		httpx.Error(w, r, http.StatusRequestEntityTooLarge, "cave_request_too_large", "Request body exceeds the proxy limit.")
		return
	}
	// Auto in an encoded body is decoded so it can run on a real model.
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		if decoded, ok := providers.DecodeBody(body, encoding, int(maxBytes)); ok && namesAuto(decoded) {
			body = decoded
			r.Header.Del("Content-Encoding")
		}
	}
	body, correlatedSessionID, _ := nativeruntime.StripSessionMarkers(body, s.sessionMarkerKey)
	if strings.HasPrefix(labelOrDefault(rc.Label, "local"), "trial:") {
		if payloads, ok := s.sink.(PayloadSink); ok {
			payloads.RecordPayload(rc.Label, requestID, traceID, body)
		}
	}
	rawHash := sha256.Sum256(body)
	// Decide after reading: standalone clients prove recovery with their request's
	// namespaced caveman retrieve tool; wrap may prove it out of band.
	nonPAYGLiveZone := (authMode == AuthModeSubscription || authMode == AuthModeOAuth) && s.liveZoneCompressionAllowed(adapter, body)
	subscriptionPassthrough := authMode == AuthModeSubscription && !nonPAYGLiveZone
	evidence := requestEvidenceFromHeaders(r.Header)
	evidence.originalBody = body
	if correlatedSessionID != "" {
		evidence.SessionID = correlatedSessionID
		evidence.SessionCorrelationBasis = "signed_marker"
	} else if evidence.SessionID != "" {
		evidence.SessionCorrelationBasis = "explicit_header"
	}

	headersForInspect := r.Header.Clone()
	headersForInspect.Set("x-cave-route-path", r.URL.Path)
	meta, err := adapter.InspectRequest(r.Context(), bytes.NewReader(body), headersForInspect)
	if err != nil {
		httpx.Error(w, r, http.StatusBadRequest, "cave_provider_request_invalid", "Provider request metadata could not be inspected.")
		return
	}
	meta.BillingTier = rc.ProviderBillingTiers[meta.Provider]
	if evidence.SessionID == "" && s.sessionFallback != nil {
		if sessionID, basis := s.sessionFallback(time.Now(), meta.Provider, meta.Model); sessionID != "" && (basis == "unique_recent_session" || basis == "unique_recent_time_model") {
			evidence.SessionID = sessionID
			evidence.SessionCorrelationBasis = basis
		}
	}
	// Record the real request path rather than the adapter's default provider tag.
	meta.Endpoint = r.URL.Path
	// The caller's session identity, already shape-bounded by requestEvidenceFromHeaders.
	// It reaches adapters as content-blind routing input only (see RequestMetadata).
	meta.SessionID = evidence.SessionID
	// Auto goes upstream as the provider's fallback model (the route stage may
	// still move it); agentModel is what the agent's copy of the answer names
	// (the Auto id as it sent it, [1m] or not).
	agentModel := meta.Model
	if fallback := autoFallback[meta.Provider]; isAuto(meta.Model) && fallback != "" {
		if out, ok := setModel(body, fallback); ok {
			body, meta.Model = out, fallback
			evidence.originalBody, rawHash = body, sha256.Sum256(body)
		}
	}
	if isAuto(meta.Model) {
		// No provider here serves Auto: the literal id never goes upstream.
		httpx.Error(w, r, http.StatusBadRequest, "cave_auto_unavailable", "Auto runs only on Claude and OpenAI models through Caveman, and this request goes to another provider (Bedrock, Vertex or a custom endpoint): pick another model with /model.")
		return
	}

	// Cache warming (cache_warm.go): a real request stops its stream's warming
	// before anything is sent. Only an
	// exact stream counts: the route stage's key (x-cave-session or the
	// agent's own session header; a Claude Code child its own, with its
	// parent). Side requests neither stop nor start one.
	warmKey, warmParent, warmArm, warmStart := "", "", false, time.Time{}
	if s.warmer != nil && meta.Provider == "anthropic" && strings.HasSuffix(meta.Endpoint, "/messages") {
		exact := ""
		if evidence.SessionCorrelationBasis == "explicit_header" || evidence.SessionCorrelationBasis == "signed_marker" {
			exact = evidence.SessionID
		}
		if wr := newRouteRun(r.Header, exact, meta.Endpoint, body); wr.key != "" && !wr.auxiliary {
			warmKey, warmParent, warmArm = wr.key, wr.parent, !wr.perRequest
			// Before the send, so the provider's lifetime starts later still.
			warmStart = s.warmer.clock.Now()
			defer s.warmer.begin(warmKey)()
		}
	}

	// byte-safe transform. record mode never transforms. On ANY transform error we
	// forward the ORIGINAL bytes unchanged (fail-open) rather than failing the
	// request — the operator's traffic must never break because an optimizer hint
	// could not be applied. compress mode (S4) is the one path that intentionally
	// reshapes model-visible bytes; it is opt-in, recoverable via CCR, and disclosed.
	transform := providers.TransformResult{Body: body, OptimizerIDs: []string{}}
	var comp *compressionOutcome
	var lockedRoutes []compiledRoute
	// toolSchemaHandle is the CCR handle of the original tool catalog, set only
	// when the tool-schema annotation strip actually rewrote it. stripFrozen
	// says the session's harm tripwire froze a strip that would have run.
	toolSchemaHandle := ""
	stripFrozen := false
	// streamRaw: a PAYG stream that the server-side retrieve path forwarded raw.
	streamRaw := false
	// breakpointPlanned records that the cache-breakpoint planner placed provider
	// cache metadata on this request. The session ledger needs it to know which
	// levers were active when it later evaluates the harm tripwire.
	breakpointPlanned := false
	var estimate *estimateOutcome
	var estimateWG sync.WaitGroup
	retrieveInjected := false
	compressionEligible := false
	effectiveRuntimeMode := rc.RuntimeMode
	reqContentEncoding := strings.TrimSpace(r.Header.Get("Content-Encoding"))
	if strings.TrimSpace(r.Header.Get("x-cave-transforms")) == "caveman.pass-through.v1" ||
		(reqContentEncoding != "" && !strings.EqualFold(reqContentEncoding, "identity")) {
		// Framework callers use this request-wide opt-out when their result contract
		// cannot observe or recover transformed bytes. It suppresses compression,
		// pixel, and provider-native transforms while preserving configured mode in
		// response/telemetry. Record behavior may still simulate an estimate on copies.
		effectiveRuntimeMode = "record"
	}
	// Ask (ADR 0083 §4): the Cloud round trip runs while compression does. The
	// request-wide opt-out and an encoded body keep the model untouched too.
	var awaitRoute func() RouteAnswer
	var run *routeRun
	var last *RouteLast // what the session's previous request ran, for the ask
	held := false       // the request runs the session's held model (heldModel)
	modelRequested := meta.Model
	evidence.modelRequested = agentModel
	if isAuto(agentModel) {
		evidence.modelRequested = AutoModel // an Auto row says caveman-auto, suffix or not
	}
	// count_tokens runs the same thinking-binding check as Messages
	// (preserved-thinking, read 2026-10-06): it gets the session's marks, strip
	// and drop_block, is never asked about and gets no heal retry.
	countTokens := meta.Provider == "anthropic" && strings.HasSuffix(meta.Endpoint, "/messages/count_tokens")
	bodyTransformable := strings.TrimSpace(r.Header.Get("x-cave-transforms")) != "caveman.pass-through.v1" &&
		(reqContentEncoding == "" || strings.EqualFold(reqContentEncoding, "identity"))
	if s.cloud != nil && bodyTransformable && (routable(meta.Provider, meta.Endpoint) || countTokens) {
		// Only the provider's own API: a proxy or a self-hosted origin (Azure,
		// OpenRouter, LiteLLM, a custom base URL) may not serve the pool.
		upstream, uerr := adapter.ResolveUpstreamURL(r.Context(), r, providers.RouteContext{})
		// Subscription and OAuth traffic routes too: a moved request stays on
		// the provider's own API and the agent's own credential, and a pool
		// entry goes out on its own login or the Cloud gateway key, never on it.
		switch {
		case uerr != nil || !statsPricingOriginKnown(meta.Provider, upstream):
			evidence.route = RouteAnswer{Outcome: "off", Reason: "custom_provider_origin"}
		default:
			// A session id guessed from timing (sessionFallback) is not exact
			// enough to carry another session's marks: the agent's own wins.
			exact := ""
			if evidence.SessionCorrelationBasis == "explicit_header" || evidence.SessionCorrelationBasis == "signed_marker" {
				exact = evidence.SessionID
			}
			run = newRouteRun(r.Header, exact, meta.Endpoint, body)
			run.asked, run.record = meta.Model, effectiveRuntimeMode == "record"
			if countTokens {
				run.perRequest, run.replay = true, true
				break
			}
			if !isAuto(agentModel) {
				// A model the agent named itself is never asked about; the
				// session's marks and heal still apply, as with routing off.
				evidence.route = RouteAnswer{Outcome: "off", Reason: "named_model"}
				break
			}
			var perMessageOff bool
			last, perMessageOff = s.routes.facts(run.key, time.Now())
			awaitRoute = s.cloud.Ask(r.Context(), RouteAsk{
				Provider: meta.Provider, Endpoint: meta.Endpoint, Model: meta.Model, Agent: rc.AgentSlug,
				SessionID: run.key, ParentSessionID: run.parent, ToolsCount: meta.ToolsCount, InputBytes: len(body), Body: body,
				Labels: run.labels, PerRequest: run.perRequest, Last: last, PerMessageOff: perMessageOff,
				ContextTokens: int(float64(len(body)) * s.routes.tokensPerByte(run.key, run.parent)),
				Models:        autoModelsFor(meta.Provider),
			})
		}
	} else if run == nil && bodyTransformable && rc.Optimizers[providers.TurnEffortOptimizerID] &&
		(routable(meta.Provider, meta.Endpoint) || countTokens) {
		// Opt-in local cache-safe turn-effort (`CAVEMAN_TURN_EFFORT=1`): uses
		// the exact same stateful per-message effort mark & replay engine so
		// top-level effort stays frozen and prompt caches stay warm.
		exact := ""
		if evidence.SessionCorrelationBasis == "explicit_header" || evidence.SessionCorrelationBasis == "signed_marker" {
			exact = evidence.SessionID
		}
		run = newRouteRun(r.Header, exact, meta.Endpoint, body)
		run.asked, run.record = meta.Model, effectiveRuntimeMode == "record"
		run.localTurnEffort = true
		if countTokens {
			run.perRequest, run.replay = true, true
		}
	}
	// The cache tripwire holds this request only to prefixes accepted before
	// its forwarding was decided: one still in flight then (a fork's raw retry,
	// say) may not have been cached, or pinned, yet.
	sentSeq := s.prefixSeq.Add(1)
	switch effectiveRuntimeMode {
	case "record":
		// always a pure pass-through. When observe-estimate is on, measure — on
		// COPIES, storing nothing — how many tokens compression WOULD have removed.
		// The forwarded body stays byte-identical; any estimate error is swallowed.
		//
		// Run the estimate CONCURRENTLY with the upstream round-trip so its
		// tokenizer+Simulate cost never lands on time-to-first-byte. This is race-free:
		// the goroutine only READS body (segments are copied before the engine touches
		// them) — the same body the upstream reader consumes read-only — and meta is
		// snapshotted by value here, before the main path reassigns it via
		// ApplyResolvedPricingRoute below. `estimate` is written by exactly one
		// goroutine and read only after estimateWG.Wait() (which establishes the
		// happens-before), so every record() consumer sees a fully-computed value.
		if s.observeEstimate {
			estimateWG.Add(1)
			go func(m providers.RequestMetadata) {
				defer estimateWG.Done()
				estimate = s.estimateRequest(adapter, body, m)
			}(meta)
		}
	case "compress":
		var compiledPlanAllowed bool
		lockedRoutes, compiledPlanAllowed = compiledPlanRoutes(r.Header)
		if !compiledPlanAllowed {
			break
		}
		// Subscription-classified traffic falls back to S0 passthrough whenever the
		// live-zone conditions do not hold (operator off-switch, no schema-aware
		// prefix stabilizer, no MCP recovery, no durable prefix cache) — the path
		// prior Claude Code sessions proved safe after byte-modified requests drew
		// opaque 429s. When they DO hold it takes the very same live-zone path PAYG
		// traffic uses — marker-only, cache-floor aware — and its row is recorded
		// tokens-only, never in dollars.
		if subscriptionPassthrough {
			break
		}
		allowNativeTransforms := true
		if s.compressor != nil {
			// Anthropic message-threads omits tools on thread:continue (so injecting
			// caveman_retrieve fails with 400) and binds server state per reply on
			// thread:create (so server-side retrieve turns break client continuation).
			// MCP recovery still compresses both create and continue via markers.
			anthropicThread, _ := anthropicThreadType(body)
			serverRetrieve := authMode == AuthModePAYG && !s.recoveryViaMCP && !hasRetrieveTool(body) && serverRetrieveSupported(meta.Provider, meta.Endpoint) && !(meta.Provider == "anthropic" && anthropicThread)
			if serverRetrieve {
				if _, canRetrieve := s.compressor.(Retriever); !canRetrieve {
					serverRetrieve = false
				}
			}
			// The server-side retrieve tool rides only a non-streaming request, and the
			// tools component heads the cached prefix. A stream on this path goes out
			// raw, and a conversation is held to the form its longest lineage was
			// cached in (raw_pin.go): once a turn of it streamed, it stays raw. A
			// stream after compressed turns is the one bust this path cannot avoid.
			serverRetrieveAllowed := serverRetrieve && !meta.Stream && !s.heldRawByStream(adapter, meta, body)
			// Marker-only compression needs a recovery path the caller can actually reach.
			// PAYG keeps its pre-existing MCP-recovery rule; subscription and OAuth go
			// exclusively through the live-zone predicate above (which itself requires MCP
			// recovery), so neither can ever compress with no way back to the elided bytes.
			markerOnlyAllowed := (s.mcpRecoveryAvailable(body) && authMode != AuthModeOAuth && authMode != AuthModeSubscription) || nonPAYGLiveZone
			// Plain streaming requests with MCP disabled (and any request where
			// neither MCP recovery nor server-side retrieve is permitted) stay
			// byte-identical pass-through — never inject prompt_cache_key or
			// cache breakpoints onto them.
			allowNativeTransforms = markerOnlyAllowed || serverRetrieveAllowed
			// A stream carrying the caveman MCP tool compresses on the marker path,
			// so it did not go out raw for being a stream.
			streamRaw = serverRetrieve && meta.Stream && s.prefixCache != nil && !markerOnlyAllowed
			if (markerOnlyAllowed || serverRetrieveAllowed) && s.rawPinned(adapter, meta, body) {
				// The provider accepted this conversation only raw once (see
				// raw_pin.go): what it cached is the original bytes, so everything
				// that extends it goes out exactly as the client sent it.
				break
			}
			if markerOnlyAllowed || serverRetrieveAllowed {
				// Substitution is never gated: a block the provider cached in replaced
				// form is re-sent replaced whatever this request's epoch says, because
				// forwarding the original there busts the prefix at that block. A
				// declared framework epoch may veto only NEW compression. An allowed
				// request is a compression candidate whether or not anything shrinks —
				// the eligibility denominator counts candidates, not wins.
				allowNew := s.cacheEpochAllows(r, adapter, meta, body, evidence.SessionID)
				compressionEligible = allowNew
				comp = s.rewriteRequest(adapter, body, meta, &transform, requestID, lockedRoutes, allowNew, evidence.SessionID)
			}
			if serverRetrieveAllowed {
				if injected, ok := injectRetrieveTool(meta.Provider, meta.Endpoint, transform.Body); ok {
					transform.Body = injected
					retrieveInjected = true
					if comp != nil {
						comp.bookSavings = true
					}
				} else {
					if comp != nil {
						comp = nil
						transform = providers.TransformResult{Body: body, OptimizerIDs: []string{}}
					}
				}
			}
			// A conversation that was raw-pinned must go out raw — never run tool
			// catalog rewrites, native transforms, or breakpoint plans over it.
			if s.rawPinned(adapter, meta, body) {
				break
			}
			// Opt-in deterministic tool-catalog sorting prevents MCP reconnect
			// order shuffles from busting byte 1 of the cached prefix. Runs before
			// tool-schema strip/shrink so both paths share one canonical catalog.
			if allowNativeTransforms {
				applyZoneHeadCanonicalTools(&transform, meta, rc.Optimizers[providers.CanonicalToolOrderOptimizerID], lockedRoutes)
			}
			// The tool-schema annotation strip is its own path, not a rewritable block:
			// the tool catalog is frozen prefix that extractRewritable deliberately
			// never yields, and compressRequest's `!block.live` guard must keep
			// protecting that prefix from the general rewrite loop. See
			// stripToolSchema for the determinism invariant that makes a frozen-prefix
			// rewrite admissible here. It runs last so its byte offsets are computed on
			// the bytes actually going upstream, and it is skipped under a compiled
			// Cave Build, whose transform set is locked to what evals approved. No
			// epoch gate: a pure function of the catalog must not flip per request.
			if len(lockedRoutes) == 0 && s.toolSchemaStripApplies(adapter, body) {
				if !s.ledger.LeverAllowed(evidence.SessionID, leverToolSchemaStrip) {
					stripFrozen = true // the harm tripwire's deliberate rollover (see stripToolSchema)
				} else if stripped, handle, ok := s.stripToolSchema(transform.Body, meta, requestID); ok {
					transform.Body = stripped
					transform.OptimizerIDs = append(transform.OptimizerIDs, s.toolSchemaOptimizerID())
					toolSchemaHandle = handle
				}
			}
		}
		// Compose provider-native cache metadata optimizers and the cache-breakpoint
		// planner after content compression so unmanaged PAYG callers (Anthropic,
		// Bedrock, Vertex Claude, OpenAI, Azure, OpenAI-compatible) get BOTH input
		// compression AND prompt-cache breakpoints/routing keys without breaking
		// prefix stability or compiled Cave Builds.
		if allowNativeTransforms && len(lockedRoutes) == 0 {
			if authMode != AuthModeSubscription {
				t, terr := adapter.ApplyProviderNativeTransforms(r.Context(), bytes.NewReader(transform.Body), meta, providers.TransformPolicy{
					RuntimeMode: rc.RuntimeMode,
					AuthMode:    string(authMode),
					Optimizers:  rc.Optimizers,
					EvalGates:   rc.EvalGates,
				})
				if terr != nil {
					if s.logger != nil {
						s.logger.Warn("transform failed; forwarding compressed bytes without provider-native metadata", "error", redact.Error(terr), "request_id", requestID)
					}
				} else if len(t.OptimizerIDs) > 0 {
					transform.Body = t.Body
					transform.OptimizerIDs = append(transform.OptimizerIDs, t.OptimizerIDs...)
				}
			}
			if s.breakpointPlanAllowed(evidence.SessionID) {
				if planned, ok := s.planBreakpoints(adapter, transform.Body, meta, authMode == AuthModePAYG); ok {
					transform.Body = planned
					transform.OptimizerIDs = append(transform.OptimizerIDs, breakpointPlanOptimizerID)
					breakpointPlanned = true
				}
			}
			if meta.Provider == "anthropic" && authMode == AuthModePAYG && rc.Optimizers[anthropic.SplitCacheTTLOptimizerID] {
				if splitBody, ok := anthropic.ApplySplitStatic1hTTL(transform.Body); ok {
					transform.Body = splitBody
					transform.OptimizerIDs = append(transform.OptimizerIDs, anthropic.SplitCacheTTLOptimizerID)
				}
			}
			if (meta.Provider == "gemini" || meta.Provider == "vertex") &&
				(rc.Optimizers[gemini.TurnThinkingOptimizerID] || rc.Optimizers[providers.TurnEffortOptimizerID]) {
				if stepped, ok := gemini.ApplyTurnThinkingLevel(transform.Body, meta.Model, meta.Endpoint); ok {
					transform.Body = stepped
					transform.OptimizerIDs = append(transform.OptimizerIDs, gemini.TurnThinkingOptimizerID)
				}
			}
		}
	case "pixel":
		if s.compressor == nil {
			break
		}
		if authMode == AuthModeSubscription {
			break
		}
		if s.rawPinned(adapter, meta, body) {
			break // the provider cached this conversation as text (raw_pin.go)
		}
		comp = s.pixelRequest(body, meta, &transform, requestID)
	default:
		if authMode != AuthModeSubscription {
			t, terr := adapter.ApplyProviderNativeTransforms(r.Context(), bytes.NewReader(body), meta, providers.TransformPolicy{
				RuntimeMode: rc.RuntimeMode,
				AuthMode:    string(authMode),
				Optimizers:  rc.Optimizers,
				EvalGates:   rc.EvalGates,
			})
			if terr != nil {
				if s.logger != nil {
					s.logger.Warn("transform failed; forwarding original bytes unchanged", "error", redact.Error(terr), "request_id", requestID)
				}
			} else {
				transform = t
			}
		}
		// The cache-breakpoint planner runs on the bytes actually going upstream, so
		// its placement is computed after any provider-native transform above.
		//
		// Unlike that transform it is NOT skipped for subscription traffic, because it
		// adds provider metadata rather than model-visible bytes. Both of its live
		// arms are payg-gated today, so subscription traffic gets nothing from it; the
		// reach is kept for the reworked lookback guard, whose entire purpose is
		// harnesses that already place cache_control. record mode never reaches this
		// branch at all, so a pass-through request is untouched by construction.
		if s.breakpointPlanAllowed(evidence.SessionID) {
			if planned, ok := s.planBreakpoints(adapter, transform.Body, meta, authMode == AuthModePAYG); ok {
				transform.Body = planned
				transform.OptimizerIDs = append(transform.OptimizerIDs, breakpointPlanOptimizerID)
				breakpointPlanned = true
			}
		}
	}
	// Route: the answer moves the compressed request to another model of the
	// same provider and sets its effort, or sends it to a pool entry on another
	// login or the Cloud gateway. Anything else keeps the asked model.
	if awaitRoute != nil {
		answer := awaitRoute()
		if meta.Provider == "openai" {
			answer = autoOpenAIAnswer(answer, meta.Endpoint, modelRequested, transform.Body, false)
		}
		if model := heldModel(answer, meta.Provider, last); model != "" && !run.auxiliary {
			// Cloud failed: the session's cache is on this model, not the
			// fallback. A side request has a prefix of its own.
			answer.Model, held = model, true
		}
		// An Anthropic message thread binds server-side message IDs to Anthropic's
		// own server (never route thread:create or thread:continue to a pool target)
		// and locks the thread fingerprint to Turn 1's model on continuation.
		if meta.Provider == "anthropic" {
			if hasThread, threadKind := anthropicThreadType(transform.Body); hasThread {
				answer.Target = nil
				if threadKind == "continue" {
					if last != nil && last.provider == "anthropic" && last.sent != "" {
						answer.Model = last.sent
					} else {
						answer.Model = ""
					}
				}
			}
		}
		if target := answer.Target; target != nil {
			// The bytes compression produced go, unless they lean on the
			// retrieve tool loop, which only runs on the harness's own path.
			// Unstripped: the translator hands each host its own reasoning.
			sent := transform.Body
			if retrieveInjected {
				sent = body
			}
			w.Header().Set("x-caveman-routed-from", agentModel)
			result := s.serveTarget(w, r, run, credential.Key, meta.Endpoint, sent, target, answer.Effort, agentModel)
			evidence.poolID, evidence.upstreamID = target.PoolID, result.upstreamID
			if result.errMsg != "" && s.logger != nil {
				s.logger.Warn("pool target failed", "pool_id", target.PoolID, "via", target.Via, "reason", result.errMsg, "served", result.served, "request_id", requestID)
			}
			if result.served {
				evidence.route = answer
				evidence.acceptedBody = sent
				routed := meta
				routed.Provider, routed.Model = target.Host, target.Model
				if target.Host != "anthropic" && target.Host != "openai" {
					// A plan, Caveman Cloud or a host without list prices here: honest zero dollars.
					evidence.statsPricingUnsupportedReason = "custom_provider_origin"
				}
				if run != nil && run.key != "" {
					// last stays the harness's own previous request (contracts: a
					// model outside models is skipped); Cloud's state carries the move.
					s.routes.markMoved(run.key)
				}
				estimateWG.Wait()
				s.record(start, time.Since(start).Milliseconds(), requestID, traceID, rc, routed, authMode, http.StatusOK, result.bytes, len(body), rawHash, sha256.Sum256(sent), result.errMsg, []string{}, result.usage, nil, "", false, estimate, evidence, "", "", false, "", compressionEligible)
				if result.errMsg != "" && result.errMsg != "pool_upstream_failed" && result.stream {
					panic(http.ErrAbortHandler) // a cut stream never ends as a clean EOF
				}
				return
			}
			w.Header().Del("x-caveman-routed-from")
			answer.reject(false) // the rest of this ask stays on the asked model
			// The asked model runs at the answered effort, as a non-pool answer
			// would, fitted to that model's levels (the word was chosen for the target).
			answer = RouteAnswer{Outcome: "degraded", Reason: result.errMsg, DecisionID: answer.DecisionID,
				Effort: translate.FitEffort(grammarOf(meta.Endpoint), meta.Model, answer.Effort, transform.Body), EffortMode: answer.EffortMode, DefaultEffort: answer.DefaultEffort}
		}
		// The harness's own path: reasoning another host wrote earlier in the
		// conversation goes no further than that host; a body without any goes
		// byte for byte.
		transform.Body = nativeHistory(meta.Provider, meta.Endpoint, transform.Body)
		if answer.Model != "" && answer.Model != meta.Model {
			if routed, ok := setModel(transform.Body, answer.Model); ok {
				transform.Body = routed
				meta.Model = answer.Model
				w.Header().Set("x-caveman-routed-from", agentModel)
			} else {
				answer = RouteAnswer{Outcome: "degraded", Reason: "model_field_unreadable"}
			}
		}
		// Routing off or signed out stays byte for byte, and so does a session
		// whose key a provider refused.
		if (answer.Outcome != "off" || answer.Reason != "") && !s.routes.keyRefused(run.key) {
			transform.Body = run.withCacheKey(meta.Provider, transform.Body)
		}
		transform.Body = s.applyEffort(run, meta.Provider, meta.Endpoint, meta.Model, transform.Body, answer)
		evidence.route = answer
	} else if run != nil {
		transform.Body = nativeHistory(meta.Provider, meta.Endpoint, transform.Body)
		if !countTokens && rc.Optimizers[providers.TurnEffortOptimizerID] &&
			effectiveRuntimeMode == "compress" && len(lockedRoutes) == 0 && !s.rawPinned(adapter, meta, body) {
			run.localTurnEffort = true
			run.key = localTurnEffortSessionKey(run, adapter, meta, transform.Body)
			answer, active := planLocalTurnEffort(meta.Provider, meta.Endpoint, meta.Model, transform.Body)
			out := s.applyEffort(run, meta.Provider, meta.Endpoint, meta.Model, transform.Body, answer)
			if !bytes.Equal(out, transform.Body) {
				transform.Body = out
				if active && run.marked {
					transform.OptimizerIDs = append(transform.OptimizerIDs, providers.TurnEffortOptimizerID)
				}
			}
		} else {
			if countTokens && run.localTurnEffort {
				run.key = localTurnEffortSessionKey(run, adapter, meta, transform.Body)
			}
			transform.Body = s.applyEffort(run, meta.Provider, meta.Endpoint, meta.Model, transform.Body, RouteAnswer{Outcome: "off"})
		}
	} else if strings.TrimSpace(r.Header.Get("x-cave-transforms")) != "caveman.pass-through.v1" {
		// Every other request to Anthropic's or OpenAI's own API too (encoded,
		// subscription, routing off), and every chat request whatever its
		// origin (the reasoning envelopes are this runtime's own: DeepSeek or
		// OpenRouter would get another host's reasoning): byte for byte when
		// it carries nothing another host wrote. Pass-through and other
		// origins are left alone: only the provider's own API refuses another
		// host's reasoning.
		chat := strings.HasSuffix(meta.Endpoint, "/chat/completions")
		if upstream, err := adapter.ResolveUpstreamURL(r.Context(), r, providers.RouteContext{}); chat || err == nil && statsPricingOriginKnown(meta.Provider, upstream) {
			transform.Body = nativeHistory(meta.Provider, meta.Endpoint, transform.Body)
		}
	}
	transformedHash := rawHash
	if !bytes.Equal(transform.Body, body) {
		transformedHash = sha256.Sum256(transform.Body)
	}
	evidence.acceptedBody = transform.Body
	providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown := providerPrefixEvidence(adapter, transform.Body, meta)
	cacheBustCause := ""
	rawRetried := false

	upstreamURL, err := adapter.ResolveUpstreamURL(r.Context(), r, providers.RouteContext{})
	if err != nil {
		if errors.Is(err, providers.ErrGoogleRequestCredentials) {
			httpx.Error(w, r, http.StatusBadRequest, "cave_provider_credentials_conflict", providers.ErrGoogleRequestCredentials.Error())
			return
		}
		httpx.Error(w, r, http.StatusBadGateway, "cave_upstream_unavailable", "Upstream route could not be resolved.")
		return
	}
	meta = providers.ApplyResolvedPricingRoute(meta, upstreamURL)
	if !statsPricingOriginKnown(meta.Provider, upstreamURL) {
		evidence.statsPricingUnsupportedReason = "custom_provider_origin"
	}
	authContext := providers.WithRequestPayloadSHA256(r.Context(), transformedHash)
	upstreamHeaders, err := adapter.SanitizeAndMapHeaders(authContext, r, credential, upstreamURL)
	if err != nil {
		providerHeaderError(w, r, err)
		return
	}
	if authMode != AuthModePAYG && r.UserAgent() != "" {
		upstreamHeaders.Set("user-agent", r.UserAgent())
	}
	s.applyUpstreamAuthFallback(adapter.Name(), credential, upstreamHeaders)
	switch {
	case meta.Model != agentModel:
		// An identity answer, so the agent's copy can name the model it asked for.
		upstreamHeaders.Del("accept-encoding")
	case run != nil && (!run.off || run.heal || run.keyed): // a refused key is read from the error too
		withoutBrotli(upstreamHeaders) // the heal and last read the answer decoded
	}
	if run != nil && run.dropBlocks {
		upstreamHeaders = withBeta(upstreamHeaders, bindingBeta)
	}
	if slices.Contains(transform.OptimizerIDs, "anthropic-clear-thinking") {
		upstreamHeaders = withBeta(upstreamHeaders, "context-management-2025-06-27")
	}
	healHeaders := upstreamHeaders // the marks heal carries no marks, so no per-message beta
	if run != nil && run.marked && !run.wire.responses {
		upstreamHeaders = withPerMessageBeta(upstreamHeaders)
	}
	// Each retry attempt needs a fresh body reader, so the request is built per
	// attempt from the buffered payload rather than once up front.
	buildUpstream := func(payload []byte, header http.Header) func() (*http.Request, error) {
		return func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL.String(), bytes.NewReader(payload))
			if err != nil {
				return nil, err
			}
			req.Header = header.Clone()
			return req, nil
		}
	}

	s.inflight.Add(1)
	// Capture both sides of the transform before the send (see capture.go). Off
	// unless CAVE_CAPTURE_DIR is set; nil-guarded inside record, and queued rather
	// than written here so the inflight window carries no disk write.
	s.capture.record(captureMeta{
		RequestID:   requestID,
		Provider:    meta.Provider,
		Endpoint:    meta.Endpoint,
		RuntimeMode: effectiveRuntimeMode,
		Optimizers:  strings.Join(transform.OptimizerIDs, ","),
	}, wholeBody(body), wholeBody(transform.Body))

	// A fresh child on its siblings' new prefix waits for the first of them
	// to have its first content (route_cache.go fanout).
	release := func(bool) {}
	if run != nil && !run.off && !run.record {
		if key, ok := fanoutKey(run.parent, meta.Provider, meta.Model, grammarOf(meta.Endpoint), transform.Body); ok {
			release = s.fanout.enter(r.Context(), key)
			defer release(false)
		}
	}
	resp, err := s.doUpstream(r.Context(), buildUpstream(transform.Body, upstreamHeaders))
	s.inflight.Add(-1)
	if err != nil {
		if meta.Model != modelRequested && r.Context().Err() == nil {
			evidence.route.reject(false) // the agent's own retry goes to the asked model
		}
		code := upstreamFailureCode(err)
		httpx.Error(w, r, http.StatusBadGateway, code, "Upstream provider unavailable.")
		estimateWG.Wait() // join the observe estimate before record() reads it
		s.record(start, 0, requestID, traceID, rc, meta, authMode, http.StatusBadGateway, 0, len(body), rawHash, transformedHash, code, transform.OptimizerIDs, providers.UsageObservation{CacheStatus: "unknown"}, comp, toolSchemaHandle, false, estimate, evidence, providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown, cacheBustCause, compressionEligible)
		return
	}
	// A 400 naming the thinking binding or the per-message marks earns one heal
	// retry (route.go routeHeal); if that is refused too, the original-bytes
	// retry below still runs. On Responses only marks (configuration_update) heal.
	if run != nil && resp.StatusCode == http.StatusBadRequest && (meta.Provider == "anthropic" && strings.HasSuffix(meta.Endpoint, "/messages") ||
		meta.Provider == "openai" && strings.HasSuffix(meta.Endpoint, "/responses") && run.marked) {
		if retry, kind, from := s.routeHeal(run, resp, transform.Body, meta.Model, meta.Model == modelRequested); retry != nil {
			headers := healHeaders
			switch kind {
			case healDropBlock:
				headers = withBeta(upstreamHeaders, bindingBeta)
			case healStrip:
				headers = upstreamHeaders
			}
			s.capture.record(captureMeta{
				RequestID:   requestID,
				Provider:    meta.Provider,
				Endpoint:    meta.Endpoint,
				RuntimeMode: effectiveRuntimeMode,
				Optimizers:  strings.Join(append(slices.Clone(transform.OptimizerIDs), "route-heal"), ","),
			}, wholeBody(body), wholeBody(retry))
			s.inflight.Add(1)
			healed, herr := s.doUpstream(r.Context(), buildUpstream(retry, headers))
			s.inflight.Add(-1)
			if herr == nil {
				run.dropBlocks = run.dropBlocks || kind == healDropBlock
				run.stripped = run.stripped || kind == healStrip
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				agent := transform.Body // the agent's own messages, for a remembered strip
				if run.marked {
					agent = run.unmarked
				}
				resp, upstreamHeaders = healed, headers
				transform.Body, transformedHash, evidence.acceptedBody = retry, sha256.Sum256(retry), retry
				transform.OptimizerIDs = append(slices.Clone(transform.OptimizerIDs), "route-heal")
				providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown = providerPrefixEvidence(adapter, retry, meta)
				// Later requests keep the history that was served; a compaction or
				// side request does not change the session.
				switch {
				case healed.StatusCode >= 300:
					if kind != healMarks && !run.perRequest && healRefused(healed) {
						s.routes.healFailed(run.key, kind == healDropBlock) // the next request tries the next path
					}
				case kind == healMarks:
					run.marked = false
					if run.localTurnEffort {
						transform.OptimizerIDs = removeOptimizerID(transform.OptimizerIDs, providers.TurnEffortOptimizerID)
					}
					s.routes.latch(run.key, meta.Model) // top-level effort (or unmarked original for local turn-effort) served where marks were not
				case run.perRequest:
				default:
					s.routes.healed(run.key, kind == healDropBlock, agent, from)
				}
			}
		}
	}
	// byte-safe fail-open: if the upstream rejects a request whose bytes we
	// modified, retry ONCE with the original bytes before surfacing the error —
	// a transform must never break traffic that would have succeeded untouched.
	// (Measured 2026-07-07: Anthropic answers subscription-OAuth requests whose
	// first system block changed with an opaque 429; any future fingerprint check
	// lands here too.) The retry claims no optimization and books no savings.
	// A 429 that says it is a rate limit is returned instead: raw bytes cannot
	// beat the limit, and the client's own retry reproduces this request. An
	// accepted retry pins the conversation raw (pinRaw), because the original
	// bytes are what the provider cached.
	// A 429 on the asked model of a request whose bytes the route stage changed
	// (effort, marks, strip, drop_block) is the provider's rate limit, not its
	// bytes: retrying the original (without the session's marks) cannot help.
	// On a moved model it falls back to the asked one as before. The original
	// keeps the session's prompt_cache_key (route_cache.go), so a request the
	// route stage only keyed is not sent again, unless the 4xx names the key:
	// then the agent's own bytes go.
	original, originalHash := body, rawHash
	if run != nil && run.keyed && resp.StatusCode >= 400 && resp.StatusCode < 500 {
		if head, _ := peekError(resp); !bytes.Contains(bytes.ToLower(head), []byte("prompt_cache_key")) {
			original = withCacheKey(body, run.key)
			originalHash = sha256.Sum256(original)
		} else {
			s.routes.refuseKey(run.key) // later requests of the session go without it
		}
	}
	// A moved model at its rate limit (a 429 with Retry-After) or overloaded
	// (529, any 5xx) is per model: the answer goes back as is, never replayed
	// (that would double a rate limit), and the rest of this ask runs the
	// asked model, so the agent's own retry reaches it.
	if meta.Model != modelRequested && (rateLimited(resp) || resp.StatusCode >= 500) {
		evidence.route.reject(false)
	}
	// A 401 on a moved model is about the login, never the model: returned,
	// not replayed. (On bytes only compression or effort changed it is
	// replayed: an OAuth backend answers a changed fingerprint with one.) A
	// 403 on a moved model replays: a plan refuses a model it does not carry
	// with a 403, and only the asked model's success proves that.
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && (resp.StatusCode != http.StatusUnauthorized || meta.Model == modelRequested) &&
		!bytes.Equal(transform.Body, original) && !rateLimited(resp) &&
		!(run != nil && (run.applied || run.dropBlocks || run.stripped) && meta.Model == modelRequested && resp.StatusCode == http.StatusTooManyRequests) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if s.logger != nil {
			s.logger.Warn("upstream rejected transformed request; retrying with original bytes", "status", resp.StatusCode, "request_id", requestID)
		}
		retryAuthContext := providers.WithRequestPayloadSHA256(r.Context(), originalHash)
		retryHeaders, rerr := adapter.SanitizeAndMapHeaders(retryAuthContext, r, credential, upstreamURL)
		if rerr != nil {
			providerHeaderError(w, r, rerr)
			return
		}
		if authMode != AuthModePAYG && r.UserAgent() != "" {
			retryHeaders.Set("user-agent", r.UserAgent())
		}
		s.applyUpstreamAuthFallback(adapter.Name(), credential, retryHeaders)
		if modelRequested != agentModel {
			// An identity answer, as above: the agent's copy names Auto.
			retryHeaders.Del("accept-encoding")
		}
		s.inflight.Add(1)
		retryResp, derr := s.doUpstream(r.Context(), buildUpstream(original, retryHeaders))
		s.inflight.Add(-1)
		if derr != nil {
			code := upstreamFailureCode(derr)
			httpx.Error(w, r, http.StatusBadGateway, code, "Upstream provider unavailable.")
			estimateWG.Wait() // join the observe estimate; passed uniformly (zeroed at Record on this failed status)
			evidence.acceptedBody = original
			s.record(start, 0, requestID, traceID, rc, meta, authMode, http.StatusBadGateway, 0, len(body), rawHash, originalHash, code, []string{}, providers.UsageObservation{CacheStatus: "unknown"}, nil, "", false, estimate, evidence, providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown, cacheBustCause, compressionEligible)
			return
		}
		retryServed := retryResp.StatusCode >= 200 && retryResp.StatusCode < 300
		if retryServed {
			s.pinRaw(adapter, meta, body, transform.Body)
		}
		// Only a served retry is evidence: when the refused bytes differed from
		// the original in the model alone, the provider refused that model
		// (Reject(true): it leaves the pool for this scope); with effort,
		// compression or anything else changed too it blames no model. An
		// error the original bytes get too (an expired login, a prompt too
		// long) blames nothing and leaves the ask its decision; a 429 there
		// moves the ask back all the same (Reject(false)): else each of the
		// agent's own retries would send both requests again.
		modelMoved := meta.Model != modelRequested
		refused := retryServed && modelMoved && evidence.route.Outcome == "routed" && onlyModelChanged(transform.Body, original, meta.Model)
		if (retryServed || retryResp.StatusCode == http.StatusTooManyRequests) && (modelMoved || run != nil && run.applied) {
			evidence.route.reject(refused) // the rest of this ask stays on the asked model and the request's own effort
		}
		rawRetried = true
		resp = retryResp
		upstreamHeaders = retryHeaders
		if run != nil {
			run.effort = "" // the original bytes: read back from them
		}
		if modelMoved {
			meta.Model = modelRequested
			w.Header().Del("x-caveman-routed-from")
			reason := "replay_failed"
			switch {
			case refused:
				reason = "provider_rejected_routed_model"
			case retryServed:
				reason = "replayed_original"
			}
			evidence.route = RouteAnswer{Outcome: "degraded", Reason: reason}
		}
		transform = providers.TransformResult{Body: original, OptimizerIDs: []string{}}
		evidence.acceptedBody = original
		transformedHash = originalHash
		providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown = providerPrefixEvidence(adapter, original, meta)
		comp = nil
		toolSchemaHandle = ""
		breakpointPlanned = false
		retrieveInjected = false
		// The ORIGINAL bytes served this request, so the capture written before the
		// first attempt describes bytes the upstream rejected. Write a second record
		// for the same request id rather than leaving the first one to be read as
		// what was answered — a capture that is confidently wrong is the exact
		// failure this instrument exists to remove.
		s.capture.record(captureMeta{
			RequestID:     requestID,
			Provider:      meta.Provider,
			Endpoint:      meta.Endpoint,
			RuntimeMode:   effectiveRuntimeMode,
			RetryOriginal: true,
		}, wholeBody(body), wholeBody(original))
	}
	// The cache tripwire (prefix_monitor.go) compares what this request repeats
	// of its session's cached prefixes, client bytes and forwarded bytes both.
	// It never blocks or modifies traffic. It runs once, on the bytes the
	// provider ACCEPTED: a rejected attempt cached nothing, and anchoring it made
	// the turn after a raw retry read as a bust. A request the caller opted out
	// of transforms is skipped: its raw bytes are the caller's choice, not ours.
	// Splitting two large bodies is not free, so it runs alongside the response
	// stream; estimateWG is joined before every record() that reads the cause.
	if resp.StatusCode < 400 && effectiveRuntimeMode == rc.RuntimeMode {
		estimateWG.Add(1)
		go func(meta providers.RequestMetadata, accepted []byte, rawRetried bool, comp *compressionOutcome, sessionID string) {
			defer estimateWG.Done()
			cacheBustCause = s.observeCachedPrefix(adapter, meta, body, accepted, buildAcceptance(
				rawRetried, streamRaw, stripFrozen, comp, sentSeq, sessionID, requestID,
			))
		}(meta, transform.Body, rawRetried, comp, evidence.SessionID)
	}
	var retrieveCalls []providers.UsageObservation
	var retrieved bool
	var replayedOriginal bool
	if retrieveInjected {
		resp, retrieveCalls, retrieved, replayedOriginal = s.runRetrieveLoop(r.Context(), s.httpClient, upstreamURL, upstreamHeaders, transform.Body, body, comp.recoveryHandles(), resp, adapter, meta.Provider, meta.Endpoint, requestID)
	}
	if replayedOriginal {
		if run != nil {
			run.effort = ""
		}
		if meta.Model != modelRequested {
			meta.Model = modelRequested
			w.Header().Del("x-caveman-routed-from")
			evidence.route = RouteAnswer{Outcome: "degraded", Reason: "replayed_original"}
		}
		transform = providers.TransformResult{Body: body, OptimizerIDs: []string{}}
		evidence.acceptedBody = body
		transformedHash = rawHash
		providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown = providerPrefixEvidence(adapter, body, meta)
		comp = nil
		toolSchemaHandle = ""
		breakpointPlanned = false
		retrieveInjected = false
		s.capture.record(captureMeta{
			RequestID:     requestID,
			Provider:      meta.Provider,
			Endpoint:      meta.Endpoint,
			RuntimeMode:   effectiveRuntimeMode,
			RetryOriginal: true,
		}, wholeBody(body), wholeBody(body))
	}
	// The response protocol is authoritative: Vertex and compressed requests may
	// stream without a readable JSON stream flag. Never buffer their SSE/events.
	resp.Body = &releaseOnRead{ReadCloser: resp.Body, release: release, ok: resp.StatusCode < 300, stream: sseEvents(resp.Header)}
	meta.Stream = meta.Stream || streamingResponse(resp.Header)
	// Buffer non-streaming JSON before committing headers so a broken body is a
	// clean 502. Do not replay: the provider may already have finished/billed it.
	// The agent reads the model it asked for when the request went to another
	// one (Auto, or the route stage moved it; route.go shownModel); a
	// compressed answer is left as it is.
	encoding := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	moved := meta.Model != agentModel && (encoding == "" || strings.EqualFold(encoding, "identity"))
	var shown []byte
	if !meta.Stream {
		data, rerr := readUpstreamBody(resp)
		if rerr != nil {
			if meta.Model != modelRequested && r.Context().Err() == nil {
				evidence.route.reject(false)
			}
			httpx.Error(w, r, http.StatusBadGateway, "cave_upstream_body_read_failed", "Upstream response could not be read completely.")
			estimateWG.Wait()
			s.record(start, 0, requestID, traceID, rc, meta, authMode, http.StatusBadGateway, 0, len(body), rawHash, transformedHash, "cave_upstream_body_read_failed", transform.OptimizerIDs, providers.UsageObservation{CacheStatus: "unknown"}, comp, toolSchemaHandle, false, estimate, evidence, providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown, cacheBustCause, compressionEligible)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
		resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
		if moved {
			if out, ok := setModel(data, agentModel); ok {
				shown = out
				resp.Header.Set("Content-Length", strconv.Itoa(len(shown)))
			}
		}
	}
	defer resp.Body.Close()

	if moved && meta.Stream {
		resp.Header.Del("Content-Length") // the agent's copy may be another length
	}
	copySafeResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("x-cave-project", rc.Label)
	w.Header().Set("x-cave-mode", rc.RuntimeMode)
	if len(transform.OptimizerIDs) == 0 {
		w.Header().Set("x-cave-optimization", "none")
	} else {
		w.Header().Set("x-cave-optimization", strings.Join(transform.OptimizerIDs, ","))
	}
	// per-request disclosure of S4 compression: ratio, the CCR recovery handle for
	// the original request, and the inferred token counts. Set only when compress
	// mode actually shrank the request.
	if comp != nil {
		w.Header().Set("x-caveman-compression-ratio", strconv.FormatFloat(comp.ratio, 'f', 4, 64))
		w.Header().Set("x-caveman-recovery-handle", comp.handle)
		w.Header().Set("x-caveman-tokens-before", strconv.Itoa(comp.before))
		w.Header().Set("x-caveman-tokens-after", strconv.Itoa(comp.after))
		w.Header().Set("x-caveman-token-count-basis", "estimated_engine_o200k")
	}
	// per-request disclosure of the tool-schema strip: which strip ran and the CCR
	// handle of the exact original catalog. It carries no token figure — the strip
	// claims no saving here; the replay grid prices it.
	if toolSchemaHandle != "" {
		w.Header().Set("x-caveman-toolschema-strip", s.toolSchemaStrip)
		w.Header().Set("x-caveman-toolschema-recovery-handle", toolSchemaHandle)
	}
	// per-request disclosure of the harm tripwire: which levers this session has
	// lost. It appears from the request AFTER the one that tripped, because the
	// usage that trips it is only known once the response is already streaming.
	if tripwire := s.tripwireDisclosure(evidence.SessionID); tripwire != "" {
		w.Header().Set("x-caveman-tripwire", tripwire)
	}
	w.WriteHeader(resp.StatusCode)

	usageScanner := adapter.NewUsageScanner(resp.Header)
	var served servedModel
	scanned := io.Writer(usageScanner)
	if run != nil && !run.off {
		scanned = io.MultiWriter(usageScanner, &served)
	}
	var toolStopped toolStop // the warm table's class: did the answer ask for a tool
	if warmArm {
		scanned = io.MultiWriter(scanned, &toolStopped)
	}
	src := io.Reader(io.TeeReader(resp.Body, scanned))
	switch {
	case shown != nil:
		_, _ = io.Copy(scanned, resp.Body) // the provider's bytes still feed usage and last
		src = bytes.NewReader(shown)
	case moved && meta.Stream:
		src = newShownModel(src, meta.Model, agentModel)
	}
	counter, copyErrCode := s.streamResponse(w, r, src, meta.Stream, requestID, nil)
	ttfb := time.Since(start).Milliseconds()
	if !counter.firstByteAt.IsZero() {
		ttfb = counter.firstByteAt.Sub(start).Milliseconds()
	}
	errCode := ""
	if resp.StatusCode >= 400 {
		errCode = fmt.Sprintf("provider_%d", resp.StatusCode)
	}
	if copyErrCode != "" {
		errCode = copyErrCode
	}
	finalUsage := usageScanner.Usage()
	if errCode == "" && finalUsage.ProviderError {
		// Provider SDKs raise on these events even though HTTP headers already
		// committed status 200. Keep the wire intact and record the failed call.
		// A non-streaming body carrying an error envelope is the same situation:
		// without this the row lands as status 200 with no error code and is
		// counted as a successful request while its measurement says failed.
		errCode = "provider_error"
		if meta.Stream {
			errCode = "provider_stream_error"
		}
	}
	if meta.Model != modelRequested && routedAttemptFailed(resp.StatusCode, finalUsage.ProviderError, copyErrCode == "cave_upstream_body_read_failed", finalUsage) {
		evidence.route.reject(false) // the agent's own retry goes to the asked model
	}
	// The session ledger sees the provider's own numbers for the upstream call the
	// levers actually shaped — not the retrieve-loop total below, whose extra calls
	// carry their own prefixes and would blur the cache-creation signal the harm
	// tripwire reads.
	var activeLevers []lever
	if toolSchemaHandle != "" {
		activeLevers = append(activeLevers, leverToolSchemaStrip)
	}
	if breakpointPlanned {
		activeLevers = append(activeLevers, leverBreakpointPlan)
	}
	s.observeSession(evidence.SessionID, activeLevers, finalUsage, requestID)
	if s.warmer != nil && resp.StatusCode == http.StatusTooManyRequests {
		// No warm on this credential while the provider is limiting it.
		s.warmer.backoff(credentialKey(upstreamHeaders), backoffUntil(s.warmer.clock.Now(), resp.Header, authMode))
	}
	if warmArm {
		toolStopSeen := toolStopped.seen || strings.EqualFold(finalUsage.StopReason, "tool_use")
		encodedUnclassified := encoding != "" && !strings.EqualFold(encoding, "identity") && finalUsage.StopReason == ""
		s.armCacheWarm(r, warmAnswer{
			key: warmKey, subagent: warmParent != "", start: warmStart,
			ok:      resp.StatusCode < 300 && errCode == "" && len(retrieveCalls) == 0,
			adapter: adapter, meta: meta, authMode: authMode, upstream: upstreamURL, header: upstreamHeaders, body: transform.Body,
			usage: finalUsage, tool: toolStopSeen, encoded: encodedUnclassified,
			mode: effectiveRuntimeMode, label: rc.Label, agent: rc.AgentSlug, session: evidence.SessionID, basis: evidence.SessionCorrelationBasis,
		})
	}
	if run != nil && !run.off && !run.auxiliary && run.key != "" && resp.StatusCode < 300 && errCode == "" {
		// What this session's next ask reports as its previous request (route-ask-v1
		// last). One the route stage was off for (another model, signed out) or a
		// side request with its own history is not it.
		if run.effort == "" {
			run.effort = effortInForce(meta.Endpoint, transform.Body)
		}
		s.routes.served(run.key, RouteLast{
			Model: labelOrDefault(served.name(resp.Header.Get("Content-Encoding")), meta.Model), Effort: run.effort,
			InputTokens: finalUsage.InputTokens, CacheReadTokens: finalUsage.CachedInputTokens,
			CacheWriteTokens: finalUsage.CacheCreationInputTokens, Compacted: run.compacted, sent: meta.Model, provider: meta.Provider,
		}, time.Now(), meta.Model != modelRequested && !run.perRequest, len(body))
	} else if held {
		s.routes.unhold(run.key) // the held model did not serve: the fallback next
	}
	combinedUsage := finalUsage
	if resp.Request != nil && !statsPricingOriginKnown(meta.Provider, resp.Request.URL) {
		evidence.statsPricingUnsupportedReason = "custom_provider_origin"
	}
	for _, callUsage := range retrieveCalls {
		combinedUsage = addUsage(combinedUsage, callUsage)
	}
	if len(retrieveCalls) > 0 {
		combinedUsage.CallObservations = append(append([]providers.UsageObservation{}, retrieveCalls...), finalUsage)
	}
	estimateWG.Wait() // join the observe estimate; overlapped the upstream round-trip + response stream
	s.record(start, ttfb, requestID, traceID, rc, meta, authMode, resp.StatusCode, counter.n, len(body), rawHash, transformedHash, errCode, transform.OptimizerIDs, combinedUsage, comp, toolSchemaHandle, retrieved, estimate, evidence, providerCachePrefixSHA256, providerCacheComponentSHA256, cacheBoundaryKnown, cacheBustCause, compressionEligible)
	if copyErrCode != "" {
		// Headers are committed. Abort HTTP framing instead of returning a clean
		// EOF for an incomplete SSE/gzip body; never replay a partial response.
		panic(http.ErrAbortHandler)
	}
}

// rateLimited reports a 429 that says it is a rate limit: it carries
// Retry-After, which Anthropic documents on every rate-limit 429. The
// anthropic-ratelimit-* headers prove nothing: Anthropic sends them on every
// response. A 429 without Retry-After (the opaque one, the spend cap) gets
// the raw retry; replaying the spend cap raw only fails again.
func rateLimited(resp *http.Response) bool {
	return resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Retry-After") != ""
}

func providerHeaderError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, providers.ErrGoogleRequestCredentials) {
		httpx.Error(w, r, http.StatusBadRequest, "cave_provider_credentials_conflict", providers.ErrGoogleRequestCredentials.Error())
		return
	}
	if errors.Is(err, bedrock.ErrSigV4Configuration) {
		httpx.Error(w, r, http.StatusBadRequest, "cave_bedrock_sigv4_configuration", bedrock.ErrSigV4Configuration.Error())
		return
	}
	httpx.Error(w, r, http.StatusBadRequest, "cave_header_mapping_failed", "Headers could not be mapped safely.")
}

func providerPrefixEvidence(adapter providers.Adapter, body []byte, meta providers.RequestMetadata) (string, string, bool) {
	inspector, ok := adapter.(PrefixEvidenceInspector)
	if !ok {
		return "", "", false
	}
	components, ok := inspector.FrozenPrefixComponents(body, meta)
	if !ok || len(components) == 0 || len(components) > 1_024 {
		return "", "", false
	}
	whole := sha256.New()
	hashes := make([]string, 0, len(components))
	for _, component := range components {
		if len(component) > 32<<20 {
			return "", "", false
		}
		digest := sha256.Sum256(component)
		hashes = append(hashes, hex.EncodeToString(digest[:]))
		_, _ = whole.Write(component)
	}
	return hex.EncodeToString(whole.Sum(nil)), strings.Join(hashes, ","), true
}

type requestEvidence struct {
	// Transient references only: counted after response delivery, never persisted.
	originalBody                  []byte
	acceptedBody                  []byte
	statsPricingUnsupportedReason string
	SessionID                     string
	SessionCorrelationBasis       string
	AgentBuildSHA256              string
	EfficiencyPlanSHA256          string
	ContextBill                   string
	TransformTrace                string
	TransformLocation             string
	CacheEpoch                    string
	CachePrefixSHA256             string
	// route is the route stage's answer; modelRequested what the agent asked for.
	route          RouteAnswer
	modelRequested string
	// poolID is the pool entry the request went to first; upstreamID the
	// host's own answer id (translate.Reply.UpstreamID).
	poolID, upstreamID string
}

func requestEvidenceFromHeaders(headers http.Header) requestEvidence {
	build := strings.TrimSpace(headers.Get("x-cave-agent-build"))
	plan := strings.TrimSpace(headers.Get("x-cave-efficiency-plan"))
	if !validGatewayDigest(build) || !validGatewayDigest(plan) {
		build, plan = "", ""
	}
	prefix := strings.TrimSpace(headers.Get("x-cave-cache-prefix-sha256"))
	if !validGatewayDigest(prefix) {
		prefix = ""
	}
	location := strings.TrimSpace(headers.Get("x-cave-transform-location"))
	if location != "local" && location != "gateway" {
		location = ""
	}
	return requestEvidence{
		SessionID:            boundedEvidenceToken(headers.Get("x-cave-session"), 256),
		AgentBuildSHA256:     build,
		EfficiencyPlanSHA256: plan,
		ContextBill:          boundedEvidenceValue(headers.Get("x-cave-context-bill"), 2_048),
		TransformTrace:       boundedEvidenceValue(headers.Get("x-cave-transform-trace"), 8_192),
		TransformLocation:    location,
		CacheEpoch:           boundedEvidenceToken(headers.Get("x-cave-cache-epoch"), 512),
		CachePrefixSHA256:    prefix,
	}
}

func boundedEvidenceToken(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit {
		return ""
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && !strings.ContainsRune("._:-", char) {
			return ""
		}
	}
	return value
}

func boundedEvidenceValue(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit {
		return ""
	}
	for _, char := range value {
		if char < 0x20 || char > 0x7e {
			return ""
		}
	}
	return value
}

// compiledPlanAllowsCompression keeps entitlement defaults from overriding an
// immutable Claude Cave Build. No build header means legacy/unlocked behavior.
// A locked baseline explicitly selects pass-through; unknown or partial lock
// identity also fails closed to original bytes.
func compiledPlanAllowsCompression(headers http.Header) bool {
	_, allowed := compiledPlanRoutes(headers)
	return allowed
}

func compiledPlanCompression(headers http.Header) (contentType, transformID string, allowed bool) {
	routes, allowed := compiledPlanRoutes(headers)
	if !allowed || len(routes) != 1 {
		return "", "", false
	}
	return routes[0].ContentType, routes[0].TransformID, true
}

type compiledRoute struct {
	SegmentID   string `json:"segment_id,omitempty"`
	SegmentKind string `json:"segment_kind"`
	TransformID string `json:"transform_id"`
	ContentType string `json:"-"`
}

func compiledPlanRoutes(headers http.Header) ([]compiledRoute, bool) {
	build := strings.TrimSpace(headers.Get("x-cave-agent-build"))
	plan := strings.TrimSpace(headers.Get("x-cave-efficiency-plan"))
	transforms := strings.TrimSpace(headers.Get("x-cave-transforms"))
	if strings.TrimSpace(headers.Get("x-cave-transform-location")) == "local" {
		// Pi runtime already applied plan bytes. Gateway is transport + metering;
		// a second entitlement-conditioned transform would invalidate baseline
		// and selected-plan evidence.
		return nil, false
	}
	// Unlocked framework callers may explicitly require byte-identical transport.
	// This opt-out carries no build claim and only removes capability from the
	// caller's own request, so it is safe without lock identity.
	if transforms == "caveman.pass-through.v1" {
		return nil, false
	}
	if build == "" && plan == "" {
		return nil, true
	}
	if !validGatewayDigest(build) || !validGatewayDigest(plan) || transforms == "" {
		return nil, false
	}
	parts := strings.Split(transforms, ",")
	var routes []compiledRoute
	encodedRoutes := strings.TrimSpace(headers.Get("x-cave-transform-routes"))
	if encodedRoutes == "" {
		if len(parts) != 1 {
			return nil, false
		}
		routes = []compiledRoute{{SegmentKind: "history", TransformID: strings.TrimSpace(parts[0])}}
	} else {
		raw, err := base64.RawURLEncoding.DecodeString(encodedRoutes)
		if err != nil || len(raw) > 16*1024 || json.Unmarshal(raw, &routes) != nil ||
			len(routes) == 0 || len(routes) > 32 || len(routes) != len(parts) {
			return nil, false
		}
	}
	for i := range routes {
		routes[i].TransformID = strings.TrimSpace(routes[i].TransformID)
		if routes[i].TransformID != strings.TrimSpace(parts[i]) ||
			!validCompiledSegmentKind(routes[i].SegmentKind) ||
			(routes[i].SegmentID != "" && len(routes[i].SegmentID) > 256) {
			return nil, false
		}
		contentType, ok := compiledContentType(routes[i].TransformID)
		if !ok {
			return nil, false
		}
		routes[i].ContentType = contentType
	}
	return routes, true
}

func compiledContentType(transformID string) (string, bool) {
	const prefix, suffix = "caveman.engine.", ".v1"
	if !strings.HasPrefix(transformID, prefix) || !strings.HasSuffix(transformID, suffix) {
		return "", false
	}
	contentType := strings.TrimSuffix(strings.TrimPrefix(transformID, prefix), suffix)
	switch contentType {
	case "a11y", "code", "config", "diff", "html", "json", "log", "repetition",
		"search-result", "tabular", "terminal", "text", "toolschema", "toon":
		return contentType, true
	default:
		return "", false
	}
}

func validCompiledSegmentKind(kind string) bool {
	switch kind {
	case "instruction", "user_intent", "tool_schema", "skill", "memory", "history",
		"tool_result", "artifact", "error", "output_contract":
		return true
	default:
		return false
	}
}

func validGatewayDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// cacheEpochAllows binds framework-frozen prefix identity to gateway transform
// authorization without putting prompt bytes in headers or telemetry. It decides
// only whether a request may compress NEW content; substituting an earlier
// replacement never asks it. Callers that send neither header are allowed: the
// derived gate that stood in for them compared the client's own bytes, so it
// only ever saw client-caused divergence, and its one action — forwarding the
// original bytes — moved that divergence earlier, to the first block it had
// compressed (#1105). A partial/invalid framework declaration fails closed.
func (s *Server) cacheEpochAllows(r *http.Request, adapter providers.Adapter, meta providers.RequestMetadata, body []byte, sessionID string) bool {
	epoch := strings.TrimSpace(r.Header.Get("x-cave-cache-epoch"))
	digest := strings.TrimSpace(r.Header.Get("x-cave-cache-prefix-sha256"))
	if epoch == "" && digest == "" {
		return true
	}
	if epoch == "" || digest == "" || s.cacheGuard == nil {
		return false
	}
	result, err := s.cacheGuard.Inspect(cacheguard.Input{
		EpochID:       epoch + ":" + meta.Provider + ":" + meta.Endpoint,
		PrefixSHA256:  digest,
		BoundaryKnown: true,
		AdapterKnown:  s.prefixStabilized(adapter),
	})
	if err != nil || result.Decision == cacheguard.DecisionPassThrough {
		if s.logger != nil {
			s.logger.Warn("cache epoch rejected transformed request; forwarding original bytes",
				"warnings", result.Warnings)
		}
		return false
	}
	return true
}

// estimateOutcome carries a record-mode observe-only measurement: the engine's
// o200k token counts before/after the compression that WOULD have run. It never
// mutates the request and is never booked as a saving — only surfaced as
// would_save_tokens (and, for list-price-eligible rows, a would_save_usd figure).
type estimateOutcome struct {
	before int
	after  int
}

// safeEngineCall runs one engine transform for one segment and converts a panic
// into a decline. The engine is a separate product reached through the
// Compressor seam, and a defect there is reachable by payload shape alone:
// #1508's whitespace-only listing body panicked inside unwrapFileWrapper, which
// unwound the whole handler. net/http recovered so the process survived, but the
// client connection closed with no response, nothing went upstream, and no row
// or log line was written — invisible under `caveman wrap`, where stderr goes to
// /dev/null. Every retry failed the same way because the block stayed in the
// live zone, so the conversation could not recover.
//
// A decline is already a first-class outcome on both loops (out == nil keeps the
// block raw, tb <= 0 skips the estimate), so recovering here lands the request on
// the documented byte-safe fail-open path instead of dropping it. It is a
// backstop for a defect, not an excuse for one: the panic is logged at error so
// it stays findable, and the guard is per segment, so one bad block never costs
// the rest of the request its compression.
func (s *Server) safeEngineCall(what, requestID string, run func() ([]byte, int, int)) (out []byte, before, after int) {
	defer func() {
		if v := recover(); v != nil {
			// http.ErrAbortHandler is deliberate control flow, not a defect:
			// net/http uses it to drop a connection without logging. Absorbing
			// it would turn an intended abort into a silent success, so it is
			// re-raised untouched. The engine seam has no business raising it;
			// this is here so a future caller on this path cannot be silenced.
			if v == http.ErrAbortHandler {
				panic(v)
			}
			out, before, after = nil, 0, 0
			if s.logger != nil {
				s.logger.Error("engine panic recovered; segment left unchanged",
					"call", what,
					"panic", fmt.Sprint(v),
					"request_id", requestID,
					"stack", string(debug.Stack()))
			}
		}
	}()
	return run()
}

// estimateRequest measures how many tokens compression would have removed from the
// live-zone segments of a request, WITHOUT altering the forwarded bytes and WITHOUT
// storing any CCR original. It runs only through the Estimator (engine Simulate)
// seam — a compressor that cannot estimate without storing yields no estimate, so
// the observe path can never write a recovery row. Each segment is copied before it
// reaches the engine so the original request bytes are provably untouched.
func (s *Server) estimateRequest(adapter providers.Adapter, body []byte, meta providers.RequestMetadata) *estimateOutcome {
	est, ok := s.compressor.(Estimator)
	if !ok {
		return nil
	}
	blocks, _, ok := s.extractRewritable(adapter, body, meta, true)
	if !ok || len(blocks) == 0 {
		return nil
	}
	query, richQuery := extractRichCompressionQuery(meta.Provider, meta.Endpoint, body)
	blockQueries := extractBlockCompressionQueries(meta.Provider, meta.Endpoint, body, blocks, query, richQuery)
	richEst, richAware := s.compressor.(RichQueryAwareEstimator)
	queryEst, queryAware := s.compressor.(QueryAwareEstimator)
	var before, after int
	for i, blk := range blocks {
		if !blk.live {
			continue
		}
		bQuery, bRich := blockQueries[i].userQuery, blockQueries[i].richQuery
		cp := append([]byte(nil), blk.content...) // never let the estimator alias forwarded bytes
		_, tb, ta := s.safeEngineCall("estimate", "", func() ([]byte, int, int) {
			if richAware && blk.kind == "tool_result" && (bQuery != "" || bRich != "") {
				b, a := richEst.EstimateSegmentRichQuery(cp, bQuery, bRich)
				return nil, b, a
			}
			if queryAware && bQuery != "" {
				b, a := queryEst.EstimateSegmentQuery(cp, bQuery)
				return nil, b, a
			}
			b, a := est.EstimateSegment(cp)
			return nil, b, a
		})
		if tb <= 0 || ta >= tb {
			continue
		}
		before += tb
		after += ta
	}
	if before <= 0 || after >= before {
		return nil
	}
	return &estimateOutcome{before: before, after: after}
}

func normalizeAgentPath(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/w/") {
		return true
	}
	slug, rest, ok := providers.SplitAgentPath(r.URL.Path)
	if !ok {
		return false
	}
	rawPath := r.URL.RawPath
	if rawPath != "" {
		rawPrefix := "/w/" + slug
		if !strings.HasPrefix(rawPath, rawPrefix) {
			return false
		}
		rawPath = strings.TrimPrefix(rawPath, rawPrefix)
		if rawPath == "" {
			return false
		}
	}
	r.URL.Path = rest
	// Preserve the encoded spelling of the stripped route. Compatibility mounts
	// reject encoded separators/dot segments before adapter selection; clearing
	// RawPath here would otherwise let a named route claim
	// `/w/slug/compat/name%2F…`.
	if rawPath != "" {
		r.URL.RawPath = rawPath
	}
	r.Header.Set("x-cave-agent", slug)
	return true
}

// compressionOutcome carries the result of an applied S4 compression from the
// compress branch through to record(): the CCR handle for the original request and
// the inferred token reduction. It is nil whenever compress mode did not run or
// did not shrink the request.
type compressionOutcome struct {
	handle  string
	handles []string
	before  int
	after   int
	ratio   float64
	// bookSavings authorizes the inferred compression saving to be claimed for this
	// request. It is true only on the server-side recovery path, where the proxy can
	// observe whether a retrieve continuation happened. Under MCP recovery the proxy
	// cannot see the agent's off-proxy retrieves, so it stays false (handle and ratio
	// are still disclosed as telemetry, but no dollar saving is claimed).
	bookSavings bool
	// epochCompacted is true on the single turn where aged tool_result epoch
	// compaction intentionally froze a new compacted prefix epoch.
	epochCompacted bool
}

// recoveryHandles returns the per-block CCR handles, nil-safe so a caller that
// merges in another path's handle does not have to branch on a strip-only request.
func (c *compressionOutcome) recoveryHandles() []string {
	if c == nil {
		return nil
	}
	return c.handles
}

// rewritableBlock is one content block the compress path may rewrite plus the
// provider-cache zone it sits in. Adapters with no cache-floor reasoning yield
// live-only blocks, which is exactly the pre-existing live-zone behavior.
type rewritableBlock struct {
	content []byte
	live    bool
	kind    string
	id      string
}

// extractRewritable asks the adapter for the blocks compress mode may rewrite.
// With a durable prefix cache AND an adapter that exposes its frozen zone, that is
// the live zone PLUS the already-cached blocks (so a replacement emitted on an
// earlier turn can be re-substituted byte-identically). Otherwise it degrades to
// the live-zone-only extraction.
func (s *Server) extractRewritable(
	adapter providers.Adapter,
	body []byte,
	meta providers.RequestMetadata,
	requireSemantics bool,
) ([]rewritableBlock, func([][]byte) ([]byte, error), bool) {
	// Always prefer PrefixStabilizer when the adapter implements it so block.kind
	// ("tool_result" vs "history") is populated even without a prefix cache; when
	// s.prefixCache is nil, rewriteRequest still leaves frozen blocks untouched.
	if stabilizer, ok := adapter.(PrefixStabilizer); ok {
		raw, reassemble, ok := stabilizer.ExtractStabilizable(body, meta)
		if !ok || len(raw) == 0 {
			return nil, nil, false
		}
		blocks := make([]rewritableBlock, len(raw))
		for i, b := range raw {
			blocks[i] = rewritableBlock{
				content: b.Content,
				live:    b.Live,
				kind:    b.Kind,
				id:      b.ID,
			}
		}
		return blocks, reassemble, true
	}
	if requireSemantics {
		return nil, nil, false
	}
	segments, reassemble, ok := adapter.ExtractCompressible(body, meta)
	if !ok || len(segments) == 0 {
		return nil, nil, false
	}
	blocks := make([]rewritableBlock, len(segments))
	for i, seg := range segments {
		blocks[i] = rewritableBlock{content: seg, live: true}
	}
	return blocks, reassemble, true
}

// compressRequest applies S4 compression to live-zone content and re-applies the
// replacements it already emitted to frozen content. Each live segment is
// independently token-gated, stored in CCR, marked inside the replacement with
// <<ccr:handle>>, and memoised in the prefix cache; each block the cache already
// knows — live or frozen — is substituted with those exact stored bytes so the
// upstream prefix is identical on every turn of the conversation. Unchanged/failed
// blocks are left byte-identical by the adapter's splice reassembler. If nothing is
// rewritten, the original body is forwarded exactly.
//
// Token accounting is once-per-message: only a block compressed for the FIRST time
// contributes to before/after. A substituted block re-books nothing — the caller
// receives its reduction on every later turn, but claiming it again would inflate
// one message's delta into a per-turn saving that was never separately earned.
func (s *Server) compressRequest(
	adapter providers.Adapter,
	body []byte,
	meta providers.RequestMetadata,
	transform *providers.TransformResult,
	requestID string,
	lockedRoutes []compiledRoute,
) *compressionOutcome {
	return s.rewriteRequest(adapter, body, meta, transform, requestID, lockedRoutes, true, "")
}

// rewriteRequest is compressRequest with the new-compression veto exposed:
// allowNew=false still substitutes every replacement already emitted, because
// those bytes are in the provider cache, and compresses nothing new.
func (s *Server) rewriteRequest(
	adapter providers.Adapter,
	body []byte,
	meta providers.RequestMetadata,
	transform *providers.TransformResult,
	requestID string,
	lockedRoutes []compiledRoute,
	allowNew bool,
	sessionID string,
) *compressionOutcome {
	if s.compressor == nil {
		return nil
	}
	richComp, richAware := s.compressor.(RichQueryAwareCompressor)
	blocks, reassemble, ok := s.extractRewritable(adapter, body, meta, len(lockedRoutes) > 0 || richAware)
	if !ok {
		return nil
	}
	routeByBlock := make([]int, len(blocks))
	for i := range routeByBlock {
		routeByBlock[i] = -1
	}
	if len(lockedRoutes) > 0 {
		if _, ok := s.compressor.(TypedCompressor); !ok {
			return nil
		}
		for blockIndex, block := range blocks {
			for routeIndex, route := range lockedRoutes {
				if route.SegmentKind != block.kind ||
					(route.SegmentID != "" && route.SegmentID != block.id) {
					continue
				}
				if routeByBlock[blockIndex] >= 0 {
					return nil // ambiguous semantic ownership: original bytes win.
				}
				routeByBlock[blockIndex] = routeIndex
			}
		}
	}
	replacements := make([][]byte, len(blocks))
	var before, after int
	var handles []string
	// fresh holds this request's new compressions until the splice proves them.
	type freshBlock struct {
		i             int
		scope, handle string
		before, after int
	}
	var fresh []freshBlock
	freshSet := make(map[int]bool)
	dedupApplied := false
	deltaApplied := false
	seenToolBlocks := make(map[[32]byte]int, len(blocks))
	seenToolQuery := make(map[[32]byte]string, len(blocks))
	seenToolReplaced := make(map[[32]byte]bool, len(blocks))
	deltaIdx := newCrossTurnDeltaIndex()
	blockDigests := make([][32]byte, len(blocks))
	blockEpochFrozen := make([]bool, len(blocks))

	var (
		epochConvKey     string
		epochScope       string
		epochEcon        providerEpochEconomics
		epochTTLExpired  bool
		epochTurnCount   int
		epochLastCompact int
		epochFrozen      map[[32]byte]compactedEpochEntry
		epochApplied     bool
		epochPlans       []epochPlan
	)
	if s.epoch != nil && len(lockedRoutes) == 0 && s.prefixCache != nil {
		epochConvKey = epochConversationKey(sessionID, meta.Provider, meta.Model, blocks)
		// The durable copy of a frozen replacement lives under this scope. It is
		// per conversation and query-independent, so an entry evicted from the
		// in-memory map is replayed from the row instead of being recompacted
		// into different bytes. epochFrozenScopeSuffix keeps that namespace
		// disjoint from every ordinary compression scope (`unlocked…`,
		// `locked:…`, `|dup`, `|delta:…`): the frozen bytes of one conversation
		// can never be replayed for a live block, and a live compression can
		// never overwrite a frozen decision.
		epochScope = "epoch:" + epochConvKey + s.toolSchemaCacheScope() + epochFrozenScopeSuffix
		epochEcon = epochEconomicsFor(meta.Provider, meta.Model, body)
		epochTTLExpired, epochTurnCount, epochLastCompact, _, epochFrozen = s.epoch.beginTurn(epochConvKey, epochEcon)
	}

	query, richQuery := extractRichCompressionQuery(meta.Provider, meta.Endpoint, body)
	blockQueries := extractBlockCompressionQueries(meta.Provider, meta.Endpoint, body, blocks, query, richQuery)
	queryComp, queryAware := s.compressor.(QueryAwareCompressor)
	var toolResultScopeSuffix string
	if scoped, ok := s.compressor.(CacheScopeQualifier); ok {
		toolResultScopeSuffix = scoped.ToolResultCacheScope()
	}
	activeRoutes := make([]bool, len(lockedRoutes))
	use := func(i int, replacement []byte, handle string) {
		replacements[i] = replacement
		handles = append(handles, handle)
		if len(lockedRoutes) > 0 {
			activeRoutes[routeByBlock[i]] = true
		}
	}
	// keepRaw records that block i goes out raw. If another request already
	// decided these bytes (a concurrent fork, a lookup that failed), the store
	// answers with that decision and it is followed instead.
	keepRaw := func(i int, scope string) {
		if s.prefixCache == nil {
			return
		}
		stored, err := s.prefixCache.RememberReplacement(scope, blocks[i].content, nil, RawDecisionHandle)
		if err != nil {
			s.unpersistedRaw.add(scope, blocks[i].content)
		} else if len(stored) > 0 {
			use(i, stored, ccrHandleOf(stored))
		}
	}
	for i, block := range blocks {
		if len(lockedRoutes) > 0 && routeByBlock[i] < 0 {
			continue // unmatched frozen history is never rewritten under this lock.
		}
		var origDigest [32]byte
		if len(lockedRoutes) == 0 && (block.kind == "tool_result" || block.kind == "tool_use_input") {
			origDigest = sha256.Sum256(block.content)
			blockDigests[i] = origDigest
			// Replay aged blocks already frozen into a prior compacted epoch
			// byte-identically so every turn extends the compacted prefix (0 bust).
			if entry, ok := epochFrozen[origDigest]; ok {
				use(i, entry.replacement, entry.handle)
				blockEpochFrozen[i] = true
				continue
			}
			// The in-memory entry can have been dropped by the byte/entry bounds
			// while the conversation is still live. The durable copy of exactly
			// those bytes was written before the entry was ever committed, so a
			// hit here replays the frozen prefix unchanged instead of recompacting
			// the same block into different bytes.
			if s.prefixCache != nil && epochScope != "" {
				if stored, handle, hit := s.prefixCache.LookupReplacement(epochScope, block.content); hit && handle != RawDecisionHandle && len(stored) > 0 {
					use(i, stored, handle)
					blockEpochFrozen[i] = true
					continue
				}
			}
			// Aged Write/Edit tool_use.input blocks are never birth-compressed.
			if block.kind == "tool_use_input" {
				continue
			}
		}
		bQuery, bRich := blockQueries[i].userQuery, blockQueries[i].richQuery
		// Scope tool_result replacement cache keys by active trim_level AND the
		// block's chronologically-local query digest so:
		//  1. Frozen blocks always resolve the exact same scope across turns (0 cache bust).
		//  2. Different sessions / questions never replay another query's trim-2 cut.
		//  3. Exhaustive review queries never hit a prior narrow-query cut.
		cacheScope := "unlocked" + s.toolSchemaCacheScope()
		if len(lockedRoutes) == 0 && block.kind == "tool_result" && toolResultScopeSuffix != "" {
			cacheScope += toolResultScopeSuffix + queryScopeDigest(bQuery, bRich)
		}
		if len(lockedRoutes) > 0 {
			route := lockedRoutes[routeByBlock[i]]
			cacheScope = "locked:" + route.SegmentKind + ":" + route.SegmentID + ":" + route.TransformID + s.toolSchemaCacheScope()
		}
		// Live-zone duplicate-read collapsing (dedup.go): when a large tool_result
		// repeats byte-for-byte in the SAME conversation, route its 2nd+ occurrence
		// through a separate deterministic scope (`|dup`) so:
		//   1. The 1st occurrence keeps its exact cached-prefix bytes (0 cache bust).
		//   2. The 2nd+ occurrence collapses to a tiny CCR-backed stub on its live
		//      turn AND re-substitutes that exact stub once frozen (0 cache bust).
		//   3. If compaction drops the 1st occurrence, the surviving copy becomes
		//      occurrence 0 and renders its real content (no dangling pointer).
		//   4. If the 1st occurrence was query-trimmed under a different question,
		//      do not collapse a re-read under a new question to a stub pointing
		//      at the earlier trimmed excerpt.
		isDupToolBlock := false
		var dupTrailingReminder []byte
		var dedupDigest [32]byte
		hasDedupDigest := false
		if len(lockedRoutes) == 0 {
			if digest, reminder, ok := dedupBlockInfo(block); ok {
				dedupDigest = digest
				hasDedupDigest = true
				if seenToolBlocks[digest] > 0 {
					sameQueryOrRaw := !seenToolReplaced[digest] || seenToolQuery[digest] == bQuery
					if sameQueryOrRaw {
						isDupToolBlock = true
						dupTrailingReminder = reminder
						cacheScope += "|dup"
					}
				} else {
					seenToolQuery[digest] = bQuery
				}
				seenToolBlocks[digest]++
			}
		}
		// Cross-turn verbatim shingle delta (delta.go): for non-duplicate, non-code
		// tool_result blocks, scope by active matched source block digests so repeated
		// runs elide cleanly in this conversation and never dangle elsewhere.
		var deltaCandidate []byte
		deltaOK := false
		if len(lockedRoutes) == 0 && block.kind == "tool_result" && !isDupToolBlock {
			if cand, sig, ok := deltaIdx.elideRepeatedRuns(block.content); ok {
				deltaCandidate = cand
				deltaOK = true
				cacheScope += "|delta:" + sig
			}
		}
		if s.prefixCache != nil {
			if stored, handle, hit := s.prefixCache.LookupReplacement(cacheScope, block.content); hit {
				// The first decision wins: replaced bytes are re-sent exactly, and a
				// block that went out raw stays raw in every conversation.
				wire := block.content
				if handle != RawDecisionHandle {
					use(i, stored, handle)
					wire = stored
					if hasDedupDigest && seenToolBlocks[dedupDigest] == 1 {
						seenToolReplaced[dedupDigest] = true
					}
				}
				if len(lockedRoutes) == 0 && block.kind == "tool_result" && !isDupToolBlock {
					deltaIdx.addBlock(wire, origDigest)
				}
				continue
			}
		}
		// Raw while the store could not record it. A stored row outranks this:
		// the raw send may have been this process's own fault (a failed lookup)
		// on bytes other conversations hold replaced. Record it now if we can.
		if s.unpersistedRaw.has(cacheScope, block.content) {
			keepRaw(i, cacheScope)
			if len(lockedRoutes) == 0 && block.kind == "tool_result" && !isDupToolBlock {
				wire := block.content
				if len(replacements[i]) > 0 {
					wire = replacements[i]
				}
				deltaIdx.addBlock(wire, origDigest)
			}
			continue
		}
		// Undecided. A frozen block nobody sent replaced (a --resume history built
		// without the proxy, an evicted entry) and a live block this request may not
		// compress both go out raw now, which makes raw their first decision.
		if !block.live || !allowNew {
			keepRaw(i, cacheScope)
			if len(lockedRoutes) == 0 && block.kind == "tool_result" && !isDupToolBlock {
				wire := block.content
				if len(replacements[i]) > 0 {
					wire = replacements[i]
				}
				deltaIdx.addBlock(wire, origDigest)
			}
			continue
		}
		if len(lockedRoutes) > 0 && routeByBlock[i] < 0 {
			continue
		}
		if isDupToolBlock {
			handle, err := s.compressor.StoreOriginal(block.content)
			if err != nil || handle == "" {
				keepRaw(i, cacheScope)
				continue
			}
			stub := buildDuplicateStub(len(block.content), handle, dupTrailingReminder)
			tb := countBlockTokens(block.content)
			ta := countBlockTokens(stub)
			if len(stub) >= len(block.content) || ta >= tb {
				keepRaw(i, cacheScope)
				continue
			}
			replacements[i] = stub
			fresh = append(fresh, freshBlock{i: i, scope: cacheScope, handle: handle, before: tb, after: ta})
			freshSet[i] = true
			dedupApplied = true
			continue
		}
		inputBytes := block.content
		if deltaOK {
			inputBytes = deltaCandidate
		}
		out, tb, ta := s.safeEngineCall("compress", requestID, func() ([]byte, int, int) {
			if len(lockedRoutes) > 0 {
				route := lockedRoutes[routeByBlock[i]]
				typed := s.compressor.(TypedCompressor)
				return typed.CompressSegmentType(block.content, route.ContentType)
			}
			// Only tool_result blocks are eligible for trim-2 contextual line pruning;
			// ordinary human text blocks (kind="history" / "") stay strictly on the
			// structural path so user prompts are never rewritten by trim-2. Skip
			// trim-2 when cross-turn delta already elided multi-line runs so delta
			// omission markers are never miscounted as 1 line inside trim-2 markers.
			if richAware && block.kind == "tool_result" && !deltaOK && (bQuery != "" || bRich != "") {
				return richComp.CompressSegmentRichQuery(inputBytes, bQuery, bRich)
			}
			if queryAware && bQuery != "" {
				return queryComp.CompressSegmentQuery(inputBytes, bQuery)
			}
			return s.compressor.CompressSegment(inputBytes)
		})
		chosen := out
		if chosen == nil || tb <= 0 || ta >= tb {
			if deltaOK {
				chosen = deltaCandidate
			} else {
				keepRaw(i, cacheScope)
				if len(lockedRoutes) == 0 && block.kind == "tool_result" {
					wire := block.content
					if len(replacements[i]) > 0 {
						wire = replacements[i]
					}
					deltaIdx.addBlock(wire, origDigest)
				}
				continue
			}
		}
		origTok := tb
		candTok := ta
		if deltaOK {
			origTok = 0
			candTok = 0
		}
		marked, handle, beforeTok, afterTok, err, committed := commitLiveMutation(s.compressor, block.content, chosen, origTok, candTok)
		if !committed {
			if err != nil && s.logger != nil {
				s.logger.Warn("compress recovery store failed for block; keeping block original", "error", redact.Error(err), "request_id", requestID)
			} else if err == nil && handle == "" && origTok > 0 && candTok < origTok && s.logger != nil {
				s.logger.Warn("compress recovery store returned empty handle; keeping block original", "request_id", requestID)
			}
			keepRaw(i, cacheScope)
			if len(lockedRoutes) == 0 && block.kind == "tool_result" {
				deltaIdx.addBlock(block.content, origDigest)
			}
			continue
		}
		replacements[i] = marked
		if hasDedupDigest && seenToolBlocks[dedupDigest] == 1 {
			seenToolReplaced[dedupDigest] = true
		}
		fresh = append(fresh, freshBlock{i: i, scope: cacheScope, handle: handle, before: beforeTok, after: afterTok})
		freshSet[i] = true
		if deltaOK {
			deltaApplied = true
		}
		if len(lockedRoutes) == 0 && block.kind == "tool_result" {
			deltaIdx.addBlock(marked, origDigest)
		}
	}

	// Pass 2: TTL-aware aged tool_result epoch compaction (epoch.go).
	// Runs strictly on frozen aged tool_result blocks (never active tail, never
	// human prompts, never blocks newly compressed in fresh) and commits the new
	// frozen epoch only after splice() proves valid JSON.
	if s.epoch != nil && allowNew && len(lockedRoutes) == 0 && s.prefixCache != nil {
		candidates := make([]epochToolCandidate, 0, len(blocks))
		for i, block := range blocks {
			if block.kind != "tool_result" && block.kind != "tool_use_input" {
				continue
			}
			wire := block.content
			if len(replacements[i]) > 0 {
				wire = replacements[i]
			}
			var cmdKey [32]byte
			var hasCmd bool
			if block.kind == "tool_result" {
				cmdKey, hasCmd = agedReadOnlyCommandKey(block.content)
			}
			candidates = append(candidates, epochToolCandidate{
				blockIdx:     i,
				kind:         block.kind,
				digest:       blockDigests[i],
				cmdKey:       cmdKey,
				hasCmdKey:    hasCmd,
				isCode:       block.kind == "tool_result" && isEditSensitiveToolBody(block.content),
				currentWire:  wire,
				currentTok:   countBlockTokens(wire),
				alreadyEpoch: blockEpochFrozen[i],
			})
		}
		if trigger, drainEnd := s.epoch.shouldTriggerEpoch(epochEcon, epochTTLExpired, epochTurnCount, epochLastCompact, candidates); trigger {
			latestDigestPos := make(map[[32]byte]int, len(candidates))
			latestCmdPos := make(map[[32]byte]int)
			for ci, c := range candidates {
				latestDigestPos[c.digest] = ci
				if c.hasCmdKey {
					latestCmdPos[c.cmdKey] = ci
				}
			}
			epochScorer, _ := s.compressor.(EpochLineScorer)
			epochQuery := richQuery
			if epochQuery == "" {
				epochQuery = query
			}
			type plannedEpoch = epochPlan
			var planned []epochPlan
			epochSavedTok := 0
			for ci := 0; ci < drainEnd; ci++ {
				c := candidates[ci]
				if c.alreadyEpoch || c.currentTok <= epochMinShortBlockTokens || freshSet[c.blockIdx] {
					continue
				}
				handle := ccrHandleOf(c.currentWire)
				if handle == "" {
					h, err := s.compressor.StoreOriginal(blocks[c.blockIdx].content)
					if err != nil || h == "" {
						continue
					}
					handle = h
				}
				var (
					out    []byte
					newTok int
					ok     bool
				)
				if c.kind == "tool_use_input" {
					out, newTok, ok = compactAgedToolUseInput(blocks[c.blockIdx].content, handle)
				} else {
					superseded := latestDigestPos[c.digest] > ci || (c.hasCmdKey && latestCmdPos[c.cmdKey] > ci)
					out, newTok, ok = compactAgedToolBlock(blocks[c.blockIdx].content, c.currentWire, epochQuery, superseded, c.isCode, handle, epochScorer)
				}
				if !ok || newTok >= c.currentTok {
					continue
				}
				planned = append(planned, plannedEpoch{
					blockIdx:  c.blockIdx,
					digest:    c.digest,
					out:       out,
					handle:    handle,
					beforeTok: c.currentTok,
					afterTok:  newTok,
				})
				epochSavedTok += c.currentTok - newTok
			}
			minSave := epochEcon.minSaveHot
			if epochTTLExpired {
				minSave = epochEcon.minSaveTTL
			}
			if epochSavedTok >= minSave && len(planned) > 0 {
				// The plan is recorded, not applied: the bytes this turn sends are
				// chosen below from the durable row, never from p.out directly.
				epochPlans = planned
				epochApplied = true
			}
		}
	}

	if len(handles) == 0 && len(fresh) == 0 && len(epochPlans) == 0 {
		return nil // nothing rewritten — pass through, claim nothing.
	}
	// Durable-first order for the epoch rewrite (do not move these steps):
	//   1. plan the frozen bytes (pass 2 above) without touching the wire,
	//   2. write/lookup the durable row and take its authoritative bytes,
	//   3. build newBody from those bytes,
	//   4. send.
	// The planned bytes are attached here only so splice() can prove the body is
	// valid JSON with them; the durable step below replaces any byte sequence
	// the store disagrees with, and reverts blocks whose row could not be
	// written. Nothing is sent from this attachment before that step runs.
	epochPrev := make(map[int][]byte, len(epochPlans))
	for _, p := range epochPlans {
		epochPrev[p.blockIdx] = replacements[p.blockIdx]
		replacements[p.blockIdx] = p.out
	}
	splice := func() ([]byte, bool) {
		out, err := reassemble(replacements)
		if err == nil && len(out) > 0 && json.Valid(out) {
			return out, true
		}
		if s.logger != nil {
			s.logger.Warn("compress splice failed", "error", redact.Error(err), "request_id", requestID)
		}
		return nil, false
	}
	// A new replacement is remembered only once the request carrying it is known
	// to assemble: a row recorded for a request that then went out raw would be
	// re-sent next turn in place of bytes the provider cached raw. If the new
	// compression cannot be spliced, those blocks go out raw and the replacements
	// earlier turns were cached with are still re-sent.
	newBody, ok := splice()
	if !ok && len(fresh) > 0 {
		for _, f := range fresh {
			replacements[f.i] = nil
			keepRaw(f.i, f.scope)
		}
		fresh = nil
		newBody, ok = splice()
	}
	if !ok {
		// ponytail: the memo rows assembled when first sent, so only a
		// non-deterministic splice gets here; that turn goes out raw.
		return nil
	}
	resplice := false
	for _, f := range fresh {
		candidate := replacements[f.i]
		if s.prefixCache != nil {
			stored, err := s.prefixCache.RememberReplacement(f.scope, blocks[f.i].content, candidate, f.handle)
			if err != nil {
				// A rewrite we cannot re-issue next turn must not go out at all: it
				// would diverge the prefix on the very next request.
				if s.logger != nil {
					s.logger.Warn("prefix replacement store failed for block; keeping block original", "error", redact.Error(err), "request_id", requestID)
				}
				s.unpersistedRaw.add(f.scope, blocks[f.i].content)
				replacements[f.i], resplice = nil, true
				continue
			}
			if !bytes.Equal(stored, candidate) {
				// Another request decided these bytes first; its decision is re-sent.
				replacements[f.i], resplice = nil, true
				if len(stored) > 0 {
					use(f.i, stored, ccrHandleOf(stored))
				}
				continue
			}
		}
		use(f.i, candidate, f.handle)
		before += f.before
		after += f.after
	}
	if resplice {
		if newBody, ok = splice(); !ok {
			return nil // ponytail: same ceiling, with this turn's rows already recorded
		}
	}
	if epochApplied && len(epochPlans) > 0 {
		// Durable write first, in-memory entry second, and the wire follows the
		// durable row. A frozen replacement that is not in the row cannot be
		// replayed by the next turn, so this turn must not send it either: a
		// failed write reverts the block to the bytes it carried before this
		// epoch (raw when it had none), and a first-write-wins disagreement
		// sends exactly the stored bytes. Only then is the body re-spliced and
		// sent, so this turn and every later turn are byte-identical. Do not
		// send p.out without consulting the row.
		type epochCommitted struct {
			blockIdx  int
			entry     compactedEpochEntry
			beforeTok int
			afterTok  int
		}
		epochPending := make(map[[32]byte]compactedEpochEntry, len(epochPlans))
		committed := make([]epochCommitted, 0, len(epochPlans))
		epochResplice := false
		for _, p := range epochPlans {
			stored, err := s.prefixCache.RememberReplacement(epochScope, blocks[p.blockIdx].content, p.out, p.handle)
			if err != nil {
				// Not durable: sending the new shape now would be re-issued as
				// different bytes next turn. Keep the pre-epoch bytes instead.
				if s.logger != nil {
					s.logger.Warn("epoch replacement store failed; keeping the aged block at its prior bytes", "error", redact.Error(err), "request_id", requestID)
				}
				replacements[p.blockIdx] = epochPrev[p.blockIdx]
				epochResplice = true
				continue
			}
			entry := compactedEpochEntry{replacement: p.out, handle: p.handle}
			switch {
			case len(stored) == 0:
				// The row records a raw decision for these bytes: raw is what
				// every later turn will send, so send raw now and freeze nothing.
				replacements[p.blockIdx] = nil
				epochResplice = true
				continue
			case !bytes.Equal(stored, p.out):
				// First write wins across turns and restarts; follow the stored bytes.
				entry.replacement = stored
				entry.handle = ccrHandleOf(stored)
				replacements[p.blockIdx] = stored
				epochResplice = true
			}
			epochPending[p.digest] = entry
			committed = append(committed, epochCommitted{
				blockIdx:  p.blockIdx,
				entry:     entry,
				beforeTok: p.beforeTok,
				afterTok:  p.afterTok,
			})
		}
		if epochResplice {
			if newBody, ok = splice(); !ok {
				return nil // ponytail: same ceiling, with this turn's rows already recorded
			}
		}
		for _, c := range committed {
			use(c.blockIdx, c.entry.replacement, c.entry.handle)
			before += c.beforeTok
			after += c.afterTok
		}
		if len(epochPending) > 0 {
			s.epoch.commitEpoch(epochConvKey, epochTurnCount, epochPending)
		} else {
			epochApplied = false
		}
	}
	if len(handles) == 0 || bytes.Equal(newBody, body) {
		return nil
	}
	transform.Body = newBody
	if len(lockedRoutes) > 0 {
		appliedTransformIDs := make([]string, 0, len(lockedRoutes))
		for routeIndex, route := range lockedRoutes {
			if activeRoutes[routeIndex] {
				appliedTransformIDs = append(appliedTransformIDs, route.TransformID)
			}
		}
		transform.OptimizerIDs = append(transform.OptimizerIDs, appliedTransformIDs...)
	} else {
		transform.OptimizerIDs = append(transform.OptimizerIDs, compressionOptimizerID)
		if dedupApplied {
			transform.OptimizerIDs = append(transform.OptimizerIDs, dedupOptimizerID)
		}
		if deltaApplied {
			transform.OptimizerIDs = append(transform.OptimizerIDs, crossTurnDeltaOptimizerID)
		}
		if epochApplied {
			transform.OptimizerIDs = append(transform.OptimizerIDs, epochCompactOptimizerID)
		}
	}
	handleList := joinRecoveryHandles(handles)
	// A substitution-only turn rewrote bytes but earned no NEW reduction, so its
	// token fields stay at the honest zero rather than re-claiming an earlier turn's
	// delta. The handles are still disclosed — recovery must work on every turn.
	ratio := 0.0
	if before > after {
		ratio = float64(before-after) / float64(before)
	}
	return &compressionOutcome{
		handle:         handleList,
		handles:        handles,
		before:         before,
		after:          after,
		ratio:          ratio,
		epochCompacted: epochApplied,
	}
}

// recoveryHandleListMax bounds the comma-joined handle list one telemetry row
// carries. The column is a debug/audit breadcrumb only — recovery itself runs off
// the `<<ccr:…>>` markers in the request body and the CCR store, never off this
// row — but every turn re-substitutes every earlier block, so an unbounded join
// puts one handle per conversation turn into EVERY row (a 40-turn session = 40
// handles a row). Duplicates collapse and the NEWEST handles are kept, because the
// block this turn actually compressed is the last one; a leading `+N` names how
// many older handles were elided, so the row is never a silent truncation.
const recoveryHandleListMax = 8

func joinRecoveryHandles(handles []string) string {
	seen := make(map[string]struct{}, len(handles))
	uniq := make([]string, 0, len(handles))
	for _, h := range handles {
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		uniq = append(uniq, h)
	}
	if len(uniq) <= recoveryHandleListMax {
		return strings.Join(uniq, ",")
	}
	elided := len(uniq) - recoveryHandleListMax
	return "+" + strconv.Itoa(elided) + "," + strings.Join(uniq[len(uniq)-recoveryHandleListMax:], ",")
}

// rawMemory holds raw decisions the PrefixCache failed to write, so this
// process keeps sending those blocks raw even if they come back live (a client
// re-sending an accepted turn) after the store recovers. It is consulted only
// on a store miss, and the decision is written through once the store takes it.
// ponytail: in-process only; a restart before that write forgets them.
type rawMemory struct {
	mu    sync.Mutex
	keys  map[[32]byte]struct{}
	order [][32]byte
}

const rawMemoryCap = 4096

func rawMemoryKey(scope string, content []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(content)
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func (m *rawMemory) add(scope string, content []byte) {
	key := rawMemoryKey(scope, content)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keys == nil {
		m.keys = map[[32]byte]struct{}{}
	}
	if _, ok := m.keys[key]; ok {
		return
	}
	m.keys[key] = struct{}{}
	if m.order = append(m.order, key); len(m.order) > rawMemoryCap {
		delete(m.keys, m.order[0])
		m.order = m.order[1:]
	}
}

func (m *rawMemory) has(scope string, content []byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.keys) == 0 {
		return false
	}
	_, ok := m.keys[rawMemoryKey(scope, content)]
	return ok
}

// ccrHandleOf reads the handle back out of a replacement's trailing marker.
func ccrHandleOf(replacement []byte) string {
	rest, ok := bytes.CutSuffix(replacement, []byte(">>"))
	if i := bytes.LastIndex(rest, []byte("<<ccr:")); ok && i >= 0 {
		return string(rest[i+len("<<ccr:"):])
	}
	return ""
}

func appendCCRMarker(out []byte, handle string) []byte {
	marker := []byte("<<ccr:" + handle + ">>")
	withMarker := slices.Grow(slices.Clone(out), 1+len(marker))
	if len(out) == 0 || out[len(out)-1] != '\n' {
		withMarker = append(withMarker, '\n')
	}
	withMarker = append(withMarker, marker...)
	return withMarker
}

func (s *Server) matchAdapter(r *http.Request) providers.Adapter {
	if r == nil || r.URL == nil || openaicompat.ValidateRequestPath(r.URL) != nil {
		return nil
	}
	for _, adapter := range s.adapters {
		if adapter.MatchRoute(r.Method, r.URL.Path) {
			return adapter
		}
	}
	return nil
}

// record prices the request from the catalog and writes one truthful row to the
// sink. Standalone savings are always labeled "inferred".
func (s *Server) record(start time.Time, ttfb int64, requestID, traceID string, rc RequestContext, meta providers.RequestMetadata, authMode AuthMode, status int, responseBytes int64, requestBytes int, rawHash, transformedHash [32]byte, errorCode string, optimizers []string, usage providers.UsageObservation, comp *compressionOutcome, toolSchemaHandle string, retrieved bool, estimate *estimateOutcome, evidence requestEvidence, providerCachePrefixSHA256, providerCacheComponentSHA256 string, cacheBoundaryKnown bool, cacheBustCause string, compressionEligible bool) {
	if s.sink == nil {
		return
	}
	price := standalonePriceForUsage(meta, usage)
	if !providers.ListPriceEligible(meta.Provider, string(authMode)) || !usage.Complete() {
		price = cost.Price{}
	}
	inputCost, outputCost, cachedCost := costBreakdown(meta.Provider, price, usage)
	total := cost.RoundUSD(inputCost + outputCost + cachedCost)
	savings := 0.0
	if authMode == AuthModePAYG && status < 400 && errorCode == "" && usage.Complete() && !usage.ProviderError {
		savings = cacheSavingsUSD(price, usage, optimizers)
	}
	if len(usage.CallObservations) > 0 {
		var multiInput, multiOutput, multiCached, multiSavings float64
		complete := providers.ListPriceEligible(meta.Provider, string(authMode))
		for _, callUsage := range usage.CallObservations {
			callPrice := standalonePriceForUsage(meta, callUsage)
			if !callUsage.Complete() || callPrice == (cost.Price{}) {
				complete = false
				continue
			}
			oneInput, oneOutput, oneCached := costBreakdown(meta.Provider, callPrice, callUsage)
			multiInput += oneInput
			multiOutput += oneOutput
			multiCached += oneCached
			if authMode == AuthModePAYG && status < 400 && errorCode == "" && !usage.ProviderError && !callUsage.ProviderError {
				multiSavings += cacheSavingsUSD(callPrice, callUsage, optimizers)
			}
		}
		if complete {
			inputCost = cost.RoundUSD(multiInput)
			outputCost = cost.RoundUSD(multiOutput)
			cachedCost = cost.RoundUSD(multiCached)
			total = cost.RoundUSD(inputCost + outputCost + cachedCost)
			savings = cost.RoundUSD(multiSavings)
		} else {
			inputCost, outputCost, cachedCost, total, savings = 0, 0, 0, 0, 0
		}
		// No single request tier describes all calls. Keep local compression's
		// dollar counterfactual at honest zero rather than misapply a tier.
		price = cost.Price{}
	}
	// Compression savings are attributed only on a successful upstream response —
	// the compressed bytes must have actually been processed for the saving to be real.
	var compRatio, compHandle = 0.0, ""
	var compBefore, compAfter int
	if comp != nil && status >= 200 && status < 300 && errorCode == "" && !usage.ProviderError && !retrieved {
		compRatio, compBefore, compAfter, compHandle = comp.ratio, comp.before, comp.after, comp.handle
	}
	// The tool-schema strip has its own CCR original. A strip-only request has no
	// compressionOutcome at all, so without this the row would name an optimizer
	// whose rewritten bytes it could not point anyone back from. It contributes a
	// handle and nothing else: the strip books no tokens and no dollars.
	if toolSchemaHandle != "" {
		handles := append([]string{}, comp.recoveryHandles()...)
		compHandle = joinRecoveryHandles(append(handles, toolSchemaHandle))
	}
	// Observe-only would-have-saved: the estimate is a pure measurement, never a
	// booked saving. would_save_tokens is the engine-counted reduction; would_save_usd
	// values it at the model's input rate ONLY when the row is list-price eligible
	// (price is empty otherwise), so an unpriced tier never fabricates a dollar figure.
	var wouldSaveTokens int
	var wouldSaveUSD *float64
	if estimate != nil && estimate.before > estimate.after {
		wouldSaveTokens = estimate.before - estimate.after
		if price != (cost.Price{}) {
			v := cost.RoundUSD(cost.EstimateUSD(
				cost.Price{InputPerMillion: price.InputPerMillion},
				cost.Usage{InputTokens: wouldSaveTokens},
			))
			wouldSaveUSD = &v
		}
	}
	cacheStatus := usage.CacheStatus
	if cacheStatus == "" {
		cacheStatus = "unknown"
	}
	row := RequestRecord{
		Timestamp:                    time.Now().UTC().Format("2006-01-02 15:04:05.000"),
		RequestID:                    requestID,
		TraceID:                      traceID,
		Label:                        labelOrDefault(rc.Label, "local"),
		SessionID:                    evidence.SessionID,
		SessionCorrelationBasis:      evidence.SessionCorrelationBasis,
		AgentBuildSHA256:             evidence.AgentBuildSHA256,
		EfficiencyPlanSHA256:         evidence.EfficiencyPlanSHA256,
		ContextBill:                  evidence.ContextBill,
		TransformTrace:               evidence.TransformTrace,
		TransformLocation:            evidence.TransformLocation,
		CacheEpoch:                   evidence.CacheEpoch,
		CachePrefixSHA256:            evidence.CachePrefixSHA256,
		ProviderCachePrefixSHA256:    providerCachePrefixSHA256,
		ProviderCacheComponentSHA256: providerCacheComponentSHA256,
		CacheBoundaryKnown:           cacheBoundaryKnown,
		CacheBust:                    cacheBustCause != "",
		CacheBustCause:               cacheBustCause,
		CompressionEligible:          compressionEligible,
		AgentSlug:                    labelOrDefault(rc.AgentSlug, "unlabeled-agent"),
		Provider:                     meta.Provider,
		Model:                        meta.Model,
		RouteFrom:                    labelOrDefault(evidence.modelRequested, meta.Model),
		RouteTo:                      meta.Model,
		RouteOutcome:                 evidence.route.Outcome,
		RouteReason:                  evidence.route.Reason,
		RouteDecisionID:              evidence.route.DecisionID,
		RoutePoolID:                  evidence.poolID,
		UpstreamResponseID:           evidence.upstreamID,
		ProviderOriginKnown:          evidence.statsPricingUnsupportedReason != "custom_provider_origin",
		Endpoint:                     meta.Endpoint,
		Stream:                       meta.Stream,
		StatusCode:                   status,
		ErrorCode:                    errorCode,
		LatencyMS:                    time.Since(start).Milliseconds(),
		TTFBMS:                       ttfb,
		RequestBytes:                 requestBytes,
		ResponseBytes:                responseBytes,
		InputTokens:                  usage.InputTokens,
		OutputTokens:                 usage.OutputTokens,
		CachedInputTokens:            usage.CachedInputTokens,
		CacheCreationInputTokens:     usage.CacheCreationInputTokens,
		CacheCreation1hTokens:        usage.CacheCreation1hTokens,
		ReasoningTokens:              usage.ReasoningTokens,
		TotalCostUSD:                 total,
		SavingsUSD:                   savings,
		Basis:                        "inferred",
		TokenUsageBasis:              standaloneUsageBasis(usage),
		AuthMode:                     string(authMode),
		RuntimeMode:                  rc.RuntimeMode,
		OptimizationIDs:              optimizers,
		CacheStatus:                  cacheStatus,
		RawRequestSHA256:             hex.EncodeToString(rawHash[:]),
		TransformedRequestSHA256:     hex.EncodeToString(transformedHash[:]),
		RequestHashComplete:          true,
		CompressionRatio:             compRatio,
		CompressionTokensBefore:      compBefore,
		CompressionTokensAfter:       compAfter,
		CompressionTokenCountBasis:   "",
		RecoveryHandle:               compHandle,
		WouldSaveTokens:              wouldSaveTokens,
		WouldSaveUSD:                 wouldSaveUSD,
	}
	if compBefore > 0 {
		row.CompressionTokenCountBasis = standaloneCompressionBasis(comp)
	}
	statsMeta := meta
	if evidence.statsPricingUnsupportedReason != "" {
		statsMeta.PricingUnsupportedReason = evidence.statsPricingUnsupportedReason
	}
	// The legacy inferred-dollar field now uses the whole-request net delta too.
	// Marker/tool overhead and regressions must not disappear behind segment wins.
	// Not when the tool-schema strip also ran: that delta spans both transforms,
	// and the strip books a handle and nothing else — no tokens, no dollars.
	bookDelta := authMode == AuthModePAYG && comp != nil && comp.bookSavings && toolSchemaHandle == "" && hasCompressionOptimizer(optimizers)
	original, accepted := evidence.originalBody, evidence.acceptedBody
	s.finishRecord(row, true, func(row *RequestRecord) {
		requestAccounting(row, statsMeta, usage, original, accepted, retrieved)
		if bookDelta && row.RequestEstimatedInputDeltaUSD != nil {
			row.SavingsUSD = cost.RoundUSD(row.SavingsUSD + *row.RequestEstimatedInputDeltaUSD)
		}
	})
}

// costBreakdown prices normalized provider usage. Cache and reasoning fields are
// subsets of the inclusive input/output totals and are never added twice.
func costBreakdown(provider string, price cost.Price, usage providers.UsageObservation) (inputCost, outputCost, cachedCost float64) {
	if usage.Malformed || usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.CachedInputTokens < 0 || usage.CacheCreationInputTokens < 0 || usage.CacheCreation1hTokens < 0 || usage.ReasoningTokens < 0 {
		return 0, 0, 0
	}
	price = cost.ForInputTokens(price, usage.InputTokens)
	billableInput := usage.InputTokens - usage.CachedInputTokens - usage.CacheCreationInputTokens
	if billableInput < 0 || usage.ReasoningTokens > usage.OutputTokens || usage.CacheCreation1hTokens > usage.CacheCreationInputTokens {
		return 0, 0, 0
	}
	cacheWrite5m := usage.CacheCreationInputTokens - usage.CacheCreation1hTokens
	inputCost = cost.EstimateUSD(cost.Price{InputPerMillion: price.InputPerMillion}, cost.Usage{InputTokens: billableInput})
	visibleOutput := usage.OutputTokens - usage.ReasoningTokens
	reasoningRate := price.ReasoningPerMillion
	if reasoningRate == 0 {
		reasoningRate = price.OutputPerMillion
	}
	outputCost = cost.EstimateUSD(
		cost.Price{OutputPerMillion: price.OutputPerMillion, ReasoningPerMillion: reasoningRate},
		cost.Usage{OutputTokens: visibleOutput, ReasoningTokens: usage.ReasoningTokens},
	)
	cachedCost = cost.EstimateUSD(
		cost.Price{CacheReadPerMillion: price.CacheReadPerMillion, CacheWritePerMillion: price.CacheWritePerMillion, CacheWrite1hPerMillion: price.CacheWrite1hPerMillion},
		cost.Usage{CachedInputTokens: usage.CachedInputTokens, CacheCreationTokens: cacheWrite5m, CacheCreation1hTokens: usage.CacheCreation1hTokens},
	)
	return inputCost, outputCost, cachedCost
}

func standalonePriceForUsage(meta providers.RequestMetadata, usage providers.UsageObservation) cost.Price {
	if meta.PricingUnsupportedReason != "" || usage.PricingUnsupportedReason != "" {
		return cost.Price{}
	}
	if meta.Provider == "gemini" && strings.ToLower(strings.TrimSpace(meta.BillingTier)) != "paid" {
		return cost.Price{}
	}
	tier := strings.ToLower(strings.TrimSpace(usage.ServiceTier))
	if tier == "" {
		tier = strings.ToLower(strings.TrimSpace(meta.ServiceTier))
	}
	switch tier {
	case "", "default", "standard", "standard_only", "unspecified":
	default:
		return cost.Price{}
	}
	var price cost.Price
	switch meta.Provider {
	case "bedrock":
		price, _ = catalog.PriceForRegion(meta.Provider, meta.Model, meta.Region)
	case "vertex":
		price, _ = catalog.PriceForRegionOrAgnostic(meta.Provider, meta.Model, meta.Region)
	default:
		price, _ = catalog.Price(meta.Provider, meta.Model)
	}
	if meta.Provider == "openai" && (meta.Region == "us" || meta.Region == "eu") {
		multiplier, ok := catalog.PricingMultiplier("openai", meta.Model, "global", "regional_processing_multiplier")
		if !ok {
			return cost.Price{}
		}
		price = scaleStandaloneTokenRates(price, multiplier)
	}
	geo := strings.ToLower(strings.TrimSpace(usage.InferenceGeo))
	if geo == "" {
		geo = strings.ToLower(strings.TrimSpace(meta.InferenceGeo))
	}
	if geo != "" && geo != "global" {
		if meta.Provider != "anthropic" || geo != "us" {
			return cost.Price{}
		}
		multiplier, ok := catalog.PricingMultiplier("anthropic", meta.Model, "global", "inference_geo_us_multiplier")
		if !ok {
			return cost.Price{}
		}
		price = scaleStandaloneTokenRates(price, multiplier)
	}
	return price
}

func scaleStandaloneTokenRates(price cost.Price, multiplier float64) cost.Price {
	price.InputPerMillion *= multiplier
	price.OutputPerMillion *= multiplier
	price.CacheReadPerMillion *= multiplier
	price.CacheWritePerMillion *= multiplier
	price.CacheWrite1hPerMillion *= multiplier
	price.ReasoningPerMillion *= multiplier
	return price
}

func standaloneUsageBasis(usage providers.UsageObservation) string {
	if usage.Malformed {
		return "provider_malformed"
	}
	if usage.InputTokensReported && usage.OutputTokensReported {
		return "provider_complete"
	}
	if usage.InputTokensReported || usage.OutputTokensReported {
		return "provider_partial"
	}
	return "unavailable"
}

func standaloneCompressionBasis(comp *compressionOutcome) string {
	if comp == nil {
		return ""
	}
	return "estimated_engine_o200k"
}

// cacheSavingsUSD is the baseline-vs-optimized delta for a request whose caching
// was caused by a Caveman cache optimizer. It is gated on a CACHE optimizer
// having been applied so cache hits the caller produced themselves are not
// attributed to us. In standalone the result is recorded as `inferred` — never
// `verified` — because there is no cloud eval gate behind it.
func cacheSavingsUSD(price cost.Price, usage providers.UsageObservation, optimizers []string) float64 {
	if !hasCacheOptimizer(optimizers) {
		return 0
	}
	if usage.CachedInputTokens == 0 && usage.CacheCreationInputTokens == 0 {
		return 0
	}
	price = cost.ForInputTokens(price, usage.InputTokens)
	if usage.CachedInputTokens < 0 || usage.CacheCreationInputTokens < 0 || usage.CacheCreation1hTokens < 0 || usage.CacheCreation1hTokens > usage.CacheCreationInputTokens || usage.CachedInputTokens+usage.CacheCreationInputTokens > usage.InputTokens {
		return 0
	}
	baselineCached := cost.EstimateUSD(
		cost.Price{InputPerMillion: price.InputPerMillion},
		cost.Usage{InputTokens: usage.CachedInputTokens + usage.CacheCreationInputTokens},
	)
	actualCached := cost.EstimateUSD(
		cost.Price{CacheReadPerMillion: price.CacheReadPerMillion, CacheWritePerMillion: price.CacheWritePerMillion, CacheWrite1hPerMillion: price.CacheWrite1hPerMillion},
		cost.Usage{CachedInputTokens: usage.CachedInputTokens, CacheCreationTokens: usage.CacheCreationInputTokens - usage.CacheCreation1hTokens, CacheCreation1hTokens: usage.CacheCreation1hTokens},
	)
	return cost.RoundUSD(baselineCached - actualCached)
}

// cacheOptimizerIDs is the set of optimizers that actually cause provider-native
// caching. Only these may attribute cache savings; behavioral/affinity hints must
// not. OpenAI prompt_cache_key is deliberately absent: OpenAI caching is already
// automatic and the affinity hint alone cannot prove an incremental cache hit.
// The historical gemini-explicit-cache scaffold is permanently absent: it never
// created a provider cache and is retired from policy and practice surfaces.
var cacheOptimizerIDs = map[string]bool{
	"anthropic-cache-breakpoints": true,
}

func hasCacheOptimizer(optimizers []string) bool {
	for _, oid := range optimizers {
		if cacheOptimizerIDs[oid] {
			return true
		}
	}
	return false
}

// compressionOptimizerID is the policy/telemetry id attributed when S4 content
// compression shrank a request. It is the gate for compression savings — a request
// the proxy did not compress can never carry it.
const compressionOptimizerID = "caveman-compression"

// compressionOptimizerIDs is the set of optimizer ids that may attribute
// compression savings. Mirrors cacheOptimizerIDs so the two savings paths share one
// discipline: a saving is only ever attributed to an optimizer we actually ran.
var compressionOptimizerIDs = map[string]bool{compressionOptimizerID: true}

func hasCompressionOptimizer(optimizers []string) bool {
	for _, oid := range optimizers {
		if compressionOptimizerIDs[oid] ||
			(strings.HasPrefix(oid, "caveman.engine.") && strings.HasSuffix(oid, ".v1")) {
			return true
		}
	}
	return false
}

// compressionSavingsUSD retains the legacy helper contract while pricing signed
// deltas with observed cache proportions. New records use whole-request counts.
func compressionSavingsUSD(price cost.Price, before, after int, optimizers []string, usage providers.UsageObservation) float64 {
	if !hasCompressionOptimizer(optimizers) {
		return 0
	}
	value, _ := weightedInputDeltaUSD(price, before-after, usage)
	return value
}

func labelOrDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// readUpstreamBody drains a non-streaming upstream body in full. The cap only
// bounds memory; a provider JSON document never approaches it.
func readUpstreamBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	limit := int64(env.Int("CAVE_MAX_RESPONSE_BUFFER_BYTES", 64<<20))
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("upstream body exceeds %d bytes", limit)
	}
	return data, nil
}

type countingWriter struct {
	w           http.ResponseWriter
	n           int64
	firstByteAt time.Time
}

// write is deliberately not io.Writer's Write: copyFlush and countedResponse
// (route_pool.go) are its only callers, and satisfying io.Writer let static
// analysis treat any io.Writer.Write in the module (e.g. the engine CLI's
// stdout) as a write into this HTTP response.
func (c *countingWriter) write(p []byte) (int, error) {
	if c.firstByteAt.IsZero() && len(p) > 0 {
		c.firstByteAt = time.Now()
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// streamResponse copies an upstream body to a client whose response headers are
// already committed. It is the single home for that epilogue: the provider proxy
// and the ChatGPT route must classify an interrupted copy identically, and this
// classification is what keeps a truncated stream out of the ledger as a success.
//
// It flushes before the first read when the response protocol streams, so the
// client sees the head of an SSE stream without waiting for a full buffer. The
// returned code is "" for a clean copy; anything else means the client holds a
// partial body and the caller must panic(http.ErrAbortHandler) AFTER recording
// the row, so HTTP framing breaks instead of looking like a clean EOF.
type streamCompletionTracker interface {
	markClientWrite()
	terminalDelivered() bool
}

func (s *Server) streamResponse(w http.ResponseWriter, r *http.Request, src io.Reader, stream bool, requestID string, completion streamCompletionTracker) (*countingWriter, string) {
	if stream {
		_ = http.NewResponseController(w).Flush()
	}
	counter := &countingWriter{w: w}
	if _, err := copyFlush(counter, src, completion); err != nil {
		if r.Context().Err() != nil && completion != nil && completion.terminalDelivered() {
			// Pi or Codex closes the stream as soon as it has consumed response.completed.
			// That cancellation is safe to accept only after the terminal frame
			// was fully written to the client; every earlier interruption fails closed.
			return counter, ""
		}
		if s.logger != nil {
			s.logger.Warn("client stream copy failed", "error", redact.Error(err), "request_id", requestID)
		}
		if r.Context().Err() != nil {
			return counter, "cave_client_canceled"
		}
		if s.httpClient != nil && isDeadUpstreamConnError(err) {
			s.httpClient.CloseIdleConnections()
		}
		return counter, "cave_upstream_body_read_failed"
	}
	return counter, ""
}

func copyFlush(dst *countingWriter, src io.Reader, completion streamCompletionTracker) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.write(buf[:nr])
			if f, ok := dst.w.(http.Flusher); ok {
				f.Flush()
			}
			written += int64(nw)
			if ew != nil {
				return written, ew
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
			if completion != nil {
				completion.markClientWrite()
			}
		}
		if er != nil {
			if er != io.EOF {
				return written, er
			}
			break
		}
	}
	return written, nil
}

func traceIDFrom(r *http.Request) string {
	if v := r.Header.Get("x-cave-trace-id"); len(v) == 32 {
		return v
	}
	if tp := r.Header.Get("traceparent"); len(tp) >= 55 {
		return tp[3:35]
	}
	return id.NewTraceID()
}
