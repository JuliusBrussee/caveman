// Package standalone wires the byte-safe gateway lifecycle into single-operator,
// BYOK, zero-cloud-dependency mode. It supplies the three injected seams the
// lifecycle needs — a static Authenticator, a BYOK CredentialResolver, and the
// caller's TelemetrySink — plus the SSRF-guarded upstream HTTP client that is
// always on in standalone (not gated on CAVE_ENV=prod).
package standalone

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/engine/compressors"
	"github.com/JuliusBrussee/caveman/engine/tokens"
	"github.com/JuliusBrussee/caveman/engine/trim2"
	"github.com/JuliusBrussee/caveman/proxy/internal/config"
	"github.com/JuliusBrussee/caveman/proxy/internal/gateway"
	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
	"github.com/JuliusBrussee/caveman/proxy/providers/azureopenai"
	"github.com/JuliusBrussee/caveman/proxy/providers/bedrock"
	"github.com/JuliusBrussee/caveman/proxy/providers/gemini"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
	"github.com/JuliusBrussee/caveman/proxy/providers/openaicompat"
	"github.com/JuliusBrussee/caveman/proxy/providers/vertex"
	"github.com/JuliusBrussee/caveman/shared/platform/awscreds"
	"github.com/JuliusBrussee/caveman/shared/platform/env"
	"github.com/JuliusBrussee/caveman/shared/platform/redact"
	"github.com/JuliusBrussee/caveman/shared/platform/ssrf"
)

// Auth is the single-operator authenticator for the provider routes: it
// returns a static context built from caveman.yaml. There is still no
// multi-tenant key to validate — token is one shared secret
// (CAVEMAN_AUTH_TOKEN). The middleware's token map, OIDC and mTLS identities
// are not accepted here: a provider-route caller spends the server's provider
// keys, which is exactly the operator's shared authority.
//
// closed covers a non-loopback listener that is legal only because a
// middleware identity source is configured: with no token, the provider routes
// then refuse every request instead of accepting every one.
type Auth struct {
	rc     gateway.RequestContext
	token  string
	closed bool
}

// errInboundTokenRejected is deliberately uniform: the gateway maps any non-nil
// error to 401 cave_unauthorized, and an error that told a missing token apart
// from a wrong one would be an oracle for the caller probing the port. The
// operator still sees that the gate fired — gateway.Server.rejectUnauthorized
// logs the path and remote host and counts cave_proxy_unauthorized_total — so
// the silence here costs no observability.
var errInboundTokenRejected = errors.New("inbound token rejected")

// RefusesAll reports that the provider routes refuse every request, so the
// listener serves the middleware only (see gateway /health/ready).
func (a Auth) RefusesAll() bool { return a.closed }

// The gateway finds RefusesAll by an anonymous interface assertion, so a
// renamed or re-signed method would silently stop matching: fail the build.
var _ interface{ RefusesAll() bool } = Auth{}

func (a Auth) Authenticate(ctx context.Context, r *http.Request) (gateway.RequestContext, error) {
	if a.closed {
		return gateway.RequestContext{}, errInboundTokenRejected
	}
	if a.token == "" {
		// Loopback single-operator mode, unchanged: accept everything.
		return a.rc, nil
	}
	// The token is OURS, not the provider's, so it must not leave this hop — and
	// it must not still be in the header set when Creds.Resolve and
	// ClassifyResolvedAuthMode read the request, or the operator's shared secret
	// gets classified (and forwarded) as a provider credential. x-cave-api-key is
	// a caveman header, so it always goes. Authorization goes ONLY when it
	// carried the token: a real provider bearer (Claude Pro/Max OAuth, the
	// /chatgpt/ ChatGPT login) arrives in that same header and the request dies
	// without it.
	accepted := false
	if presented := strings.TrimSpace(r.Header.Get("x-cave-api-key")); presented != "" {
		r.Header.Del("x-cave-api-key")
		accepted = tokenEqual(presented, a.token)
	}
	// Checked even when x-cave-api-key already matched: a client that hedges and
	// sends the token in both headers would otherwise leave it in Authorization,
	// which every adapter forwards.
	if scheme, value, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok &&
		strings.EqualFold(scheme, "Bearer") && tokenEqual(strings.TrimSpace(value), a.token) {
		r.Header.Del("Authorization")
		accepted = true
	}
	if accepted {
		return a.rc, nil
	}
	return gateway.RequestContext{}, errInboundTokenRejected
}

// tokenEqual compares a presented secret in constant time so the port cannot be
// used to recover the token one byte at a time.
func tokenEqual(presented, token string) bool {
	return subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}

// inboundBearerEquals reports whether the request's Authorization header is a
// Bearer carrying exactly this key. The comparison is constant-time: the value
// is a secret and the outcome is observable in the forwarded headers.
func inboundBearerEquals(r *http.Request, key string) bool {
	if r == nil || key == "" {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(r.Header.Get("authorization")))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return false
	}
	return tokenEqual(fields[1], key)
}

// Creds preserves a real inbound provider credential first; otherwise it falls
// back to the operator's BYOK env key. A key taken from an inbound
// `Authorization: Bearer` keeps that scheme (Claude Pro/Max OAuth tokens only
// work as a Bearer, never as x-api-key). Placeholder bearer tokens are preserved
// here so the gateway's upstream-header fallback can replace only that narrow
// case and log it.
type Creds struct {
	cfg config.Config
	// bedrock is the AWS default credential chain (task role, pod identity,
	// IRSA, instance profile) consulted only after the env pair says nothing.
	// Nil (hand-built Creds in tests) means env-only, exactly as before.
	bedrock *awscreds.Provider
	// logger and sourceLogged disclose, once, which chain entry the proxy signs
	// as: "which AWS identity am I billed as" must be observable.
	logger       *slog.Logger
	sourceLogged *sync.Once
}

func (c Creds) Resolve(provider string, r *http.Request) providers.Credential {
	fallbackEnv := c.authFallbackEnv(provider, r)
	// SDKs use provider-specific API-key headers. Resolve the selected provider's
	// native header before the legacy x-api-key alias or any configured fallback,
	// otherwise a shared listener can replace the caller's principal with its own.
	// Never consult another provider's native header on this route.
	key := ""
	switch provider {
	case "gemini":
		var err error
		key, err = gemini.RequestAPIKey(r)
		if err != nil {
			return providers.Credential{Mode: "ephemeral_header"}
		}
		if key == "" {
			// x-api-key is not a Google header. It stays supported as the alias
			// this proxy has always accepted, but only where Google's own
			// spellings said nothing — never as a competing account.
			key = strings.TrimSpace(r.Header.Get("x-api-key"))
		}
		// Keep an explicit OAuth credential unless the caller also sent Google's
		// native key header. A key that arrived only in the URL (or through the
		// alias) does not displace the principal the caller named in Authorization;
		// the adapter retains the caller-supplied URL key in its native header.
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" &&
			!strings.EqualFold(auth, "Bearer no-key-required") &&
			strings.TrimSpace(r.Header.Get("x-goog-api-key")) == "" {
			key = ""
		}
	case "azure_openai":
		key = strings.TrimSpace(r.Header.Get("api-key"))
	case "vertex":
		var err error
		key, err = providers.GoogleRequestAPIKey(r)
		if err != nil {
			return providers.Credential{Mode: "ephemeral_header"}
		}
		if key != "" {
			// Vertex's default credential is OAuth. Mark an explicitly selected
			// Express API key so it keeps Google's native header instead.
			return providers.Credential{Mode: "ephemeral_header", Key: key, Scheme: "api_key"}
		}
	}
	if key == "" && provider != "gemini" {
		key = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if key == "" && (provider == "gemini" || provider == "vertex") && providers.GoogleRequestCarriesQueryCredential(r) {
		// The caller authenticated in the URL with a token this proxy does not
		// resolve. Forward it as sent; adding the operator's key beside it would
		// bill this request to a principal the caller never chose.
		return providers.Credential{Mode: "ephemeral_header"}
	}
	if k := key; k != "" {
		credential := providers.Credential{Mode: "ephemeral_header", Key: k, AuthFallbackEnv: fallbackEnv}
		if provider == "bedrock" {
			credential.AuthKind = "bedrock_api_key"
		}
		// One credential can arrive twice. A pi provider with `authHeader: true`
		// sends its key as `Authorization: Bearer <key>` AND as `x-api-key:
		// <key>`. x-api-key is resolved first so a shared listener cannot
		// replace the caller's principal with its own, but an IDENTICAL bearer
		// is that same principal, not a competing account. Dropping it left a
		// bearer-only compat upstream with no credential it accepts: the named
		// mount deletes authorization on an Anthropic-protocol path unless the
		// credential declares the scheme, so such a gateway answered 401 and no
		// configuration both routed and authenticated (#1215).
		//
		// Scoped to openai_compatible and custom (non-first-party) anthropic
		// upstreams (#1215, #1286). First-party api.anthropic.com and gemini
		// read a bearer as OAuth pass-through, which a duplicated API key must
		// not opt into. On a custom Anthropic gateway (providers.anthropic.base_url),
		// preserving both headers lets bearer-only and x-api-key gateways both
		// authenticate the caller's single principal.
		if provider == "openai_compatible" && inboundBearerEquals(r, k) {
			credential.Scheme = "bearer"
		} else if provider == "anthropic" && inboundBearerEquals(r, k) && !anthropicUpstreamIsFirstParty(c.cfg) {
			credential.Scheme = "bearer_and_api_key"
		}
		return credential
	}
	if a := strings.TrimSpace(r.Header.Get("authorization")); a != "" {
		if provider == "bedrock" && !strings.EqualFold(strings.Fields(a)[0], "Bearer") {
			// SDK SigV4 signatures cover the original authority/path/body and
			// cannot survive a base-URL swap. Resolve IAM separately from bearer
			// fallback; the Bedrock adapter checks the caller's requested principal
			// and signs the actual upstream bytes, or rejects the request.
			credential := c.bedrockSigningCredential(r.Context())
			credential.Scheme = "sigv4"
			credential.AuthKind = "aws_access_keys"
			return credential
		}
		credential := providers.Credential{Mode: "ephemeral_header", Key: bearerKey(a), Scheme: "bearer", AuthFallbackEnv: fallbackEnv}
		if provider == "bedrock" {
			credential.AuthKind = "bedrock_api_key"
		}
		return credential
	}
	if provider == "openai_compatible" {
		if name := compatNameFromPath(r.URL.Path); name != "" {
			if key, ok := c.cfg.CompatCredential(name); ok {
				return providers.Credential{Mode: "ephemeral_header", Key: key, AuthFallbackEnv: fallbackEnv}
			}
		}
	}
	if credential := c.cfg.Credential(provider); credential.Key != "" || credential.AuthFallbackEnv != "" {
		return credential
	}
	if provider == "bedrock" {
		// No bearer key and no env pair: a proxy running inside AWS still has a
		// role. Config.Credential cannot ask for it (it is a pure env read), so
		// the chain lives here, after every explicit source has declined.
		return c.bedrockSigningCredential(r.Context())
	}
	return providers.Credential{Mode: "ephemeral_header"}
}

// authFallbackEnv resolves the credential policy for this exact route. Named
// compat upstreams carry their own configured env name (or an empty name for
// explicitly unauthenticated routes); all other providers use the fixed BYOK
// mapping from Config.Credential. It is intentionally separate from the key
// value so placeholder inbound auth can be replaced without falling back to an
// unrelated process-wide provider secret.
func (c Creds) authFallbackEnv(provider string, r *http.Request) string {
	if provider == "openai_compatible" {
		if name := compatNameFromPath(r.URL.Path); name != "" {
			if upstream, ok := c.cfg.CompatUpstreams()[name]; ok {
				return strings.TrimSpace(upstream.APIKeyEnv)
			}
		}
	}
	return c.cfg.Credential(provider).AuthFallbackEnv
}

func compatNameFromPath(path string) string {
	const prefix = "/compat/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	name, _, ok := strings.Cut(rest, "/")
	if !ok || name == "" {
		return ""
	}
	return name
}

func bearerKey(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) > len("Bearer ") && strings.EqualFold(value[:len("Bearer")], "Bearer") && value[len("Bearer")] == ' ' {
		return strings.TrimSpace(value[len("Bearer "):])
	}
	return strings.TrimSpace(strings.TrimPrefix(value, "Bearer "))
}

// anthropicUpstreamIsFirstParty reports whether providers.anthropic.base_url
// resolves to Anthropic's own API (the default when unset).
func anthropicUpstreamIsFirstParty(cfg config.Config) bool {
	raw := strings.TrimSpace(cfg.BaseURL("anthropic", "https://api.anthropic.com"))
	parsed, err := url.Parse(raw)
	if err != nil {
		return true
	}
	return strings.EqualFold(parsed.Hostname(), "api.anthropic.com")
}

// Options tunes the assembled server. A nil HTTPClient yields the SSRF-guarded
// standalone client; tests inject a plain client to reach a loopback stub. A nil
// Compressor disables S4 modes (they fall back to a record-mode pass-through);
// the binary wires the engine-backed one when mode is compress or pixel.
type Options struct {
	HTTPClient *http.Client
	Middleware http.Handler
	// Logger receives gateway warnings (upstream failures, copy errors). Nil
	// silences them, which is how the serve path ran until #897.
	Logger     *slog.Logger
	Compressor gateway.Compressor
	// PrefixCache is the durable original→replacement map that keeps a compressed
	// message byte-stable on every later turn (see gateway.PrefixCache). The binary
	// passes the same local SQLite store it uses for spend; without one the
	// non-PAYG live-zone paths stay closed.
	PrefixCache gateway.PrefixCache
	// RecoveryViaMCP makes compress mode rely on the agent's own caveman_retrieve
	// MCP tool (over the shared CCR store) instead of the proxy's server-side loop,
	// which lets streaming requests be compressed. `caveman wrap` sets it (via the
	// CAVEMAN_RECOVERY=mcp env) once it has installed that tool for the agent.
	RecoveryViaMCP bool
	// ObserveEstimate runs record mode as an observe-only would-have-saved
	// measurement (byte-safe pass-through + no CCR writes). Pair it with the
	// estimate-only compressor from NewEstimateCompressor.
	ObserveEstimate bool
	// SessionMarkerKey validates and strips native session correlation before the
	// request reaches provider adapters.
	SessionMarkerKey []byte
	// SessionFallback is conservative removed-marker correlation. It must return
	// empty when more than one recent native session could own request.
	SessionFallback func(time.Time, string, string) (string, string)
	// Cloud is the signed-in Cloud link (route stage + runtime/v1 sender); it
	// gates itself on the CLI's login and routing module. Nil: local only.
	Cloud gateway.CloudLink
	// AsyncRecord finishes telemetry rows off the request path (see
	// gateway.Config.AsyncRecord); the caller closes the server before the sink.
	AsyncRecord bool
	// CacheWarm switches prompt-cache warming (the waste-fixes module plus the
	// CAVEMAN_CACHE_WARM kill switch). Nil: warming off.
	CacheWarm func() bool
	// CacheWarmState is the warm table's learned-gap file. Empty: memory only.
	CacheWarmState string
}

// New assembles a standalone gateway server from a config and a telemetry sink.
func New(cfg config.Config, sink gateway.TelemetrySink, opts Options) *gateway.Server {
	client := opts.HTTPClient
	if client == nil {
		client = StandaloneHTTPClient(cfg, time.Duration(env.Int("CAVE_GATEWAY_UPSTREAM_TIMEOUT_MS", 0))*time.Millisecond)
	}
	auth := Auth{rc: gateway.RequestContext{Label: cfg.Label, RuntimeMode: cfg.Mode, Optimizers: cfg.Optimizers, ProviderBillingTiers: cfg.BillingTiers()}, token: cfg.AuthToken,
		closed: cfg.AuthToken == "" && !config.LoopbackListen(cmp.Or(cfg.Listen, config.DefaultListen))}
	return gateway.New(gateway.Config{
		Middleware:           opts.Middleware,
		Adapters:             buildAdapters(cfg),
		Auth:                 auth,
		Creds:                Creds{cfg: cfg, bedrock: awscreds.New(awscreds.Options{Region: cfg.BedrockRegion()}), logger: opts.Logger, sourceLogged: new(sync.Once)},
		Sink:                 sink,
		Compressor:           opts.Compressor,
		PrefixCache:          opts.PrefixCache,
		RecoveryViaMCP:       opts.RecoveryViaMCP || env.String("CAVEMAN_RECOVERY", "") == "mcp",
		ObserveEstimate:      opts.ObserveEstimate || cfg.ObserveEstimate,
		SubscriptionCompress: cfg.SubscriptionCompress,
		SessionMarkerKey:     opts.SessionMarkerKey,
		SessionFallback:      opts.SessionFallback,
		ToolSchemaStrip:      cfg.ToolSchemaStrip,
		BreakpointPlan:       cfg.BreakpointPlan,
		EpochCompact:         cfg.EpochCompact,
		HTTPClient:           client,
		Logger:               opts.Logger,
		MetricsToken:         cfg.MetricsToken,
		Cloud:                opts.Cloud,
		AsyncRecord:          opts.AsyncRecord,
		CacheWarm:            opts.CacheWarm,
		CacheWarmState:       opts.CacheWarmState,
	})
}

// engineCompressor is the engine-backed gateway.Compressor: it compresses each
// extracted content segment through the Caveman engine and stores each original
// live-zone block in the same CCR store so the disclosed in-block handle is
// retrievable via engine.Retrieve. Pixel mode uses only the storage half for its
// full-request recovery record. Everything it produces is `inferred`.
type engineCompressor struct {
	eng       *engine.Engine
	store     *ccr.Store
	trimLevel string

	// A failed compression is byte-safe but invisible: the gateway reads the
	// (segment, 0, 0) below as "nothing to compress", so a recovery store that
	// cannot be written stops compression with nothing in proxy.log and no
	// off-state in `caveman status` (#1149). Report it instead of dropping it,
	// throttled because a broken store fails on every block of every request.
	logger   *slog.Logger
	warnMu   sync.Mutex
	warnedAt time.Time
}

func normalizeTrimLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return trim2.DefaultPoint
	case "off", "conservative", "balanced", "smart_max", "aggressive", "max":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "off"
	}
}

// warnDropped reports an engine error the byte-safe pass-through would otherwise
// hide. At most one warning per warnInterval, so a persistently broken store
// leaves a trail without burying the rest of the log.
const warnInterval = time.Minute

func (c *engineCompressor) warnDropped(err error, mode string) {
	if c.logger == nil || err == nil {
		return
	}
	c.warnMu.Lock()
	now := time.Now()
	if !c.warnedAt.IsZero() && now.Sub(c.warnedAt) < warnInterval {
		c.warnMu.Unlock()
		return
	}
	c.warnedAt = now
	c.warnMu.Unlock()
	c.logger.Warn("compress failed; forwarding the block uncompressed",
		"error", redact.Error(err), "path", mode)
}

// NewEngineCompressor builds the engine-backed compressor over a CCR store. The
// engine shares that store, so a handle returned by StoreOriginal resolves through
// engine.Retrieve to the exact original bytes supplied by the gateway.
func NewEngineCompressor(store *ccr.Store) gateway.Compressor {
	return NewEngineCompressorWithLogger(store, nil)
}

// NewEngineCompressorWithLogger is NewEngineCompressor with somewhere to report
// a failed compression. A nil logger is legal and silences the reporting.
func NewEngineCompressorWithLogger(store *ccr.Store, logger *slog.Logger) gateway.Compressor {
	return NewEngineCompressorWithTrimLevel(store, logger, trim2.DefaultPoint)
}

// NewEngineCompressorWithTrimLevel builds the hybrid structural-Engine +
// embedded pure-Go trim-2 compressor at the requested trim level ("off",
// "conservative", "balanced", "aggressive", or "max"). Empty defaults to
// "balanced"; unknown values fail closed to "off".
func NewEngineCompressorWithTrimLevel(store *ccr.Store, logger *slog.Logger, trimLevel string) gateway.Compressor {
	return &engineCompressor{
		eng:       engine.New(store, nil),
		store:     store,
		trimLevel: normalizeTrimLevel(trimLevel),
		logger:    logger,
	}
}

// NewEstimateCompressor builds the observe-only compressor for record-mode
// estimation. It has NO CCR store: it only ever runs the engine's network-free
// Simulate path (via EstimateSegment) to measure the token reduction compression
// would achieve, and it never stores a recovery original. StoreOriginal fails
// closed with no store, and CompressSegment falls back to pass-through — but the
// observe path calls neither; it uses EstimateSegment alone.
func NewEstimateCompressor() gateway.Compressor {
	return NewEstimateCompressorWithTrimLevel(trim2.DefaultPoint)
}

// NewEstimateCompressorWithTrimLevel mirrors NewEngineCompressorWithTrimLevel
// for non-mutating observe-only estimation.
func NewEstimateCompressorWithTrimLevel(trimLevel string) gateway.Compressor {
	return &engineCompressor{
		eng:       engine.New(nil, nil),
		store:     nil,
		trimLevel: normalizeTrimLevel(trimLevel),
	}
}

func (c *engineCompressor) CompressSegment(segment []byte) ([]byte, int, int) {
	res, err := c.eng.Compress(segment, engine.Options{Mode: engine.ModeCompress})
	if err != nil {
		c.warnDropped(err, "segment")
		return segment, 0, 0 // byte-safe: keep the original segment, claim no delta.
	}
	return res.Output, res.TokensBefore, res.TokensAfter
}

func (c *engineCompressor) CompressSegmentType(segment []byte, contentType string) ([]byte, int, int) {
	res, err := c.eng.Compress(segment, engine.Options{Mode: engine.ModeCompress, Type: contentType})
	if err != nil {
		c.warnDropped(err, "segment-type")
		return segment, 0, 0
	}
	return res.Output, res.TokensBefore, res.TokensAfter
}

// CompressSegmentQuery runs the structural Engine path with latest-user
// relevance context (used for non-tool blocks so ordinary human prompts are
// never rewritten by trim-2).
func (c *engineCompressor) CompressSegmentQuery(segment []byte, query string) ([]byte, int, int) {
	res, err := c.eng.Compress(segment, engine.Options{Mode: engine.ModeCompress, Query: query})
	if err != nil {
		c.warnDropped(err, "segment-query")
		return segment, 0, 0
	}
	return res.Output, res.TokensBefore, res.TokensAfter
}

// ScoreLinesForEpoch scores lines of an aged tool_result block using the
// embedded pure-Go trim-2 model so aged epoch compaction retains the highest-
// signal lines alongside headers, errors, and CCR handles.
func (c *engineCompressor) ScoreLinesForEpoch(segment []byte, query string) ([]string, []float64, bool) {
	if c.trimLevel == "off" || len(segment) == 0 || !utf8.Valid(segment) {
		return nil, nil, false
	}
	lines, scores, err := trim2.Score(string(segment), query)
	if err != nil || len(lines) == 0 || len(lines) != len(scores) {
		return nil, nil, false
	}
	return lines, scores, true
}

// ToolResultCacheScope scopes PrefixCache entries for tool_result blocks by
// active trimLevel so disabling trim_level or changing levels never replays
// another level's replacements. Returns empty when trim_level is "off".
func (c *engineCompressor) ToolResultCacheScope() string {
	if c.trimLevel == "" || c.trimLevel == "off" {
		return ""
	}
	return "|trim2:" + c.trimLevel
}

// CompressSegmentRichQuery runs the structural Engine first and pairs it with
// the embedded pure-Go trim-2 contextual model on tool_result blocks according
// to trimLevel:
//   - off: structural Engine only
//   - conservative: trim-2 fallback only when structural Engine passes through
//   - balanced: fallback on structured types (json/tabular/html/config/test-report),
//     best-of on line-oriented text/log/code/diff/terminal/search payloads
//   - aggressive / max: best-of on everything except json and tabular
func (c *engineCompressor) isExhaustiveCodeRead(segment []byte, userQuery string) bool {
	if c.trimLevel == "" || c.trimLevel == "off" || len(segment) == 0 || !utf8.Valid(segment) {
		return false
	}
	if !trim2.IsWholeContentQuery(userQuery) {
		return false
	}
	dc := engine.ExtractDedupComponents(segment)
	body := segment
	if len(dc.TrailingReminder) > 0 && bytes.HasSuffix(segment, dc.TrailingReminder) {
		body = segment[:len(segment)-len(dc.TrailingReminder)]
	}
	if c.eng.Detect(body) == "code" {
		return true
	}
	return trim2.ClassifyShape(strings.Split(string(body), "\n")) == trim2.ShapeCode
}

func (c *engineCompressor) CompressSegmentRichQuery(segment []byte, userQuery, richQuery string) ([]byte, int, int) {
	if c.isExhaustiveCodeRead(segment, userQuery) {
		before := tokens.Default().Count(segment)
		return segment, before, before
	}
	res, err := c.eng.Compress(segment, engine.Options{Mode: engine.ModeCompress, Query: userQuery})
	if err != nil {
		c.warnDropped(err, "segment-query")
		return segment, 0, 0
	}
	if out, after, ok := c.hybridTrim2(segment, res.ContentType, res.PassedThrough(), res.TokensBefore, res.TokensAfter, userQuery, richQuery, false); ok {
		return out, res.TokensBefore, after
	}
	// When query-aware trim-2 is active and declines on source code (small active
	// file, vague/exhaustive query, or cut below minimum), fail toward the
	// verbatim original instead of falling back to query-agnostic body elision
	// (`{ /* caveman: body elided */ }`), which hides target functions and forces
	// expensive CCR recovery round-trips.
	if c.trimLevel != "" && c.trimLevel != "off" && res.ContentType == "code" {
		return segment, res.TokensBefore, res.TokensBefore
	}
	return res.Output, res.TokensBefore, res.TokensAfter
}

// EstimateSegment measures the token reduction a real CompressSegment would achieve
// through the engine's Simulate path, which stores NOTHING (no CCR Put) — so the
// observe-estimate record path is provably non-mutating and writes no recovery row.
func (c *engineCompressor) EstimateSegment(segment []byte) (int, int) {
	sim := c.eng.Simulate(segment, engine.Options{Mode: engine.ModeCompress})
	return sim.TokensBefore, sim.TokensAfter
}

// EstimateSegmentQuery mirrors CompressSegmentQuery without storing recovery data.
func (c *engineCompressor) EstimateSegmentQuery(segment []byte, query string) (int, int) {
	sim := c.eng.Simulate(segment, engine.Options{Mode: engine.ModeCompress, Query: query})
	return sim.TokensBefore, sim.TokensAfter
}

// EstimateSegmentRichQuery mirrors CompressSegmentRichQuery without storing recovery data.
func (c *engineCompressor) EstimateSegmentRichQuery(segment []byte, userQuery, richQuery string) (int, int) {
	if c.isExhaustiveCodeRead(segment, userQuery) {
		before := tokens.Default().Count(segment)
		return before, before
	}
	sim := c.eng.Simulate(segment, engine.Options{Mode: engine.ModeCompress, Query: userQuery})
	passedThrough := sim.TokensAfter >= sim.TokensBefore || sim.Ratio == 0
	if _, after, ok := c.hybridTrim2(segment, sim.ContentType, passedThrough, sim.TokensBefore, sim.TokensAfter, userQuery, richQuery, true); ok {
		return sim.TokensBefore, after
	}
	if c.trimLevel != "" && c.trimLevel != "off" && sim.ContentType == "code" {
		return sim.TokensBefore, sim.TokensBefore
	}
	return sim.TokensBefore, sim.TokensAfter
}

// trim2FallbackAllowed reports whether line-level trim-2 is permitted on a
// payload type even when the structural Engine passed it through. Structured
// formats (json, tabular, html) stay strictly on the structural Engine so
// trim-2 never emits broken JSON, strips CSV headers, or drops HTML table rows.
func (c *engineCompressor) trim2FallbackAllowed(contentType string) bool {
	switch contentType {
	case "json", "tabular", "html":
		return false
	default:
		return true
	}
}

func (c *engineCompressor) trim2BestOfAllowed(contentType string) bool {
	if !c.trim2FallbackAllowed(contentType) {
		return false
	}
	switch c.trimLevel {
	case "balanced", "smart_max":
		switch contentType {
		case "config", "test-report":
			return false
		default:
			return true
		}
	case "aggressive", "max":
		return true
	default:
		return false
	}
}

func (c *engineCompressor) hybridTrim2(segment []byte, engContentType string, engPassedThrough bool, engBefore, engAfter int, userQuery, richQuery string, dryRun bool) ([]byte, int, bool) {
	if c.trimLevel == "" || c.trimLevel == "off" || engBefore <= 0 {
		return nil, 0, false
	}
	if !c.trim2FallbackAllowed(engContentType) {
		return nil, 0, false
	}
	// Run fail-closed vague/exhaustive checks against the bare human ask first so
	// prepended assistant tool metadata (paths, commands) can never bypass refusal
	// on "continue" or exhaustive whole-file turns.
	if trim2.ShouldRefuseQuery(userQuery, c.trimLevel) {
		return nil, 0, false
	}
	trimQuery := richQuery
	if trimQuery == "" {
		trimQuery = userQuery
	}
	if !dryRun && c.store == nil {
		return nil, 0, false
	}
	if !utf8.Valid(segment) {
		return nil, 0, false
	}
	if !engPassedThrough && !c.trim2BestOfAllowed(engContentType) {
		return nil, 0, false
	}
	// Preserve standalone and trailing <system-reminder> harness envelopes verbatim.
	dc := engine.ExtractDedupComponents(segment)
	if dc.SkipDedup {
		return nil, 0, false
	}
	body := segment
	if len(dc.TrailingReminder) > 0 && bytes.HasSuffix(segment, dc.TrailingReminder) {
		body = segment[:len(segment)-len(dc.TrailingReminder)]
	}
	tr := trim2.Compress(string(body), trimQuery, trim2.Options{Point: c.trimLevel, AnnotateOmitted: true})
	if tr.Unchanged || tr.Output == "" {
		return nil, 0, false
	}
	candidate := []byte(tr.Output)
	// When trim-2 elides a substantial block with verified summaries, append the
	// same 1-line contract note used by structural compressors so agents answer
	// directly from the kept view instead of making speculative CCR recoveries.
	if tr.RemovedLines >= 8 && len(body)-len(candidate) >= 512 && !bytes.Contains(candidate, []byte("… caveman: ")) {
		note := "… caveman: elided lines match the stated summaries — answer directly from this view; call caveman_retrieve only if required details are actually missing …"
		if len(candidate) > 0 && candidate[len(candidate)-1] == '\n' {
			candidate = append(candidate, []byte(note+"\n")...)
		} else {
			candidate = append(candidate, []byte("\n"+note)...)
		}
	}
	if len(dc.TrailingReminder) > 0 {
		candidate = slices.Concat(candidate, dc.TrailingReminder)
	}
	if bytes.Equal(candidate, segment) {
		return nil, 0, false
	}
	candAfter := tokens.Default().Count(candidate)
	if candAfter <= 0 || candAfter >= engBefore {
		return nil, 0, false
	}
	if !engPassedThrough && engContentType != "code" {
		// Require a meaningful >=5% (and >=16 token) improvement over the structural
		// Engine before preferring trim-2 on an already-compressed block.
		// Source code is exempt because the structural code compressor elides EVERY
		// function body query-agnostically (including the function the user asked
		// about), whereas trim-2 keeps query-relevant function bodies verbatim.
		minGain := max(16, engAfter/20)
		if candAfter >= engAfter || engAfter-candAfter < minGain {
			return nil, 0, false
		}
	}
	return candidate, candAfter, true
}

// StripToolSchema removes the documentation-only JSON-Schema annotation keywords
// from a serialized tool catalog through the engine's canonical strip — the same
// exported pure function the replay bench prices, so the proxy and the bench can
// never disagree about what a stripped catalog looks like. It stores nothing; the
// gateway records the original through StoreOriginal.
func (c *engineCompressor) StripToolSchema(tools []byte) ([]byte, bool) {
	return compressors.StripToolSchemaAnnotations(tools)
}

// ShrinkToolSchema compresses a serialized tool catalog using Caveman's
// toolschema compressor (dropping annotation metadata and condensing verbose
// free-text descriptions while keeping names, types, enums, required, defaults,
// and constraint sentences). CCR archival is handled by the gateway.
func (c *engineCompressor) ShrinkToolSchema(tools []byte) ([]byte, bool) {
	best := tools
	changed := false
	if stripped, ok := compressors.StripToolSchemaAnnotations(best); ok && len(stripped) < len(best) {
		best = stripped
		changed = true
	}
	if shrunk, ok := compressors.NewToolSchema().Compress(best); ok && len(shrunk) < len(best) {
		best = shrunk
		changed = true
	}
	if !changed {
		return nil, false
	}
	return best, true
}

func (c *engineCompressor) StoreOriginal(body []byte) (string, error) {
	if c.store == nil {
		// The estimate-only compressor has no store: fail closed so a caller that
		// mistakenly tries to store a recovery original gets a byte-safe pass-through
		// (empty handle) instead of a panic. Compress/pixel modes always have a store.
		return "", ccr.ErrNotFound
	}
	return c.store.Put(ccr.Recovery{ContentType: "block", Compressor: "proxy-content", Original: body})
}

// RetrieveOriginal recovers the content behind a CCR handle. With no query it
// returns the byte-exact original block; with a query it returns only the elided
// sections most relevant to it (so a model that needs one detail does not re-ingest
// the whole prompt). The BM25 narrowing lives in the engine (engine.RetrieveQuery)
// so the proxy and the MCP server share one recovery implementation.
func (c *engineCompressor) RetrieveOriginal(handle, query string) ([]byte, error) {
	return c.eng.RetrieveQuery(handle, query)
}

// buildAdapters makes the provider adapters. Anthropic, OpenAI, and Gemini
// always get their public default upstream, so a bare `caveman start` works.
// Bedrock gets the Runtime endpoint of the resolved AWS region. An operator gives
// a raw Bedrock URL only for a custom endpoint. Azure, Vertex, and the legacy
// OpenAI-compatible adapter stay opt-in because they have no universal endpoint.
// The named compat mounts come from Config.CompatUpstreams, which includes the
// built-in OpenCode Go mount.
// ProviderUpstreams publishes the same native base URLs that buildAdapters uses.
// Wrappers must match a selected host's endpoint against the running proxy, not
// a configuration file that may have changed after this listener started.
func ProviderUpstreams(cfg config.Config) map[string]string {
	upstreams := map[string]string{
		"anthropic":    cfg.BaseURL("anthropic", "https://api.anthropic.com"),
		"openai":       cfg.BaseURL("openai", "https://api.openai.com"),
		"gemini":       cfg.BaseURL("gemini", "https://generativelanguage.googleapis.com"),
		"openai-codex": strings.TrimSuffix(gateway.DefaultChatGPTUpstream, "/codex"),
	}
	// The legacy OpenAI-compatible adapter is opt-in, so publish its upstream
	// only when an operator configured one. Wrappers use this to prove the live
	// listener can serve /compat/ before routing a client through it.
	if upstream := cfg.BaseURL("openai_compatible", ""); upstream != "" {
		upstreams["openai_compatible"] = upstream
	}
	return upstreams
}

func buildAdapters(cfg config.Config) []providers.Adapter {
	upstreams := ProviderUpstreams(cfg)
	adapters := []providers.Adapter{
		anthropic.New(upstreams["anthropic"]),
		openai.New(upstreams["openai"]),
		gemini.New(upstreams["gemini"]),
		bedrock.New(cfg.BedrockBaseURL()),
	}
	if u := cfg.BaseURL("azure_openai", ""); u != "" {
		adapters = append(adapters, azureopenai.New(u))
	}
	if u := cfg.BaseURL("vertex", ""); u != "" {
		adapters = append(adapters, vertex.New(u))
	}
	compat := cfg.CompatUpstreams()
	compatNames := make([]string, 0, len(compat))
	for name := range compat {
		compatNames = append(compatNames, name)
	}
	sort.Strings(compatNames)
	for _, name := range compatNames {
		adapter, err := openaicompat.NewNamedWithWireDialect(name, compat[name].BaseURL, compat[name].WireDialect, compat[name].ForwardHeaders...)
		if err != nil {
			// This error cannot occur through config.Load, which validates every
			// compat entry with the same ValidateName, ValidateBaseURL, and
			// ValidateWireDialect. The config package tests validate every
			// built-in entry. A caller that makes a Config by hand must give
			// Load-validated compat entries.
			panic(err)
		}
		adapters = append(adapters, adapter)
	}
	if u := cfg.BaseURL("openai_compatible", ""); u != "" {
		adapters = append(adapters, openaicompat.New(u))
	}
	return adapters
}

// StandaloneHTTPClient returns the upstream client used in standalone mode. The
// SSRF dial guard is ALWAYS on here (unlike the managed gateway, which only
// guards in prod): it blocks loopback/private/link-local/metadata addresses at
// dial time so a malicious or misconfigured request can't make the local proxy
// reach an internal host. Operators targeting a local model server (Ollama, a
// LAN inference box) set CAVE_SSRF_ALLOWLIST to opt specific hosts back in —
// which requires self-hosted mode: managed mode ignores the allowlist by
// contract, so building on ManagedConfig here would make the documented escape
// hatch a silent no-op (loopback/private stay blocked unless allowlisted).
// The upstream proxy selector and the extra TLS roots come from cfg (a Config
// that never went through config.Load is direct, on Go's default verification).
func StandaloneHTTPClient(cfg config.Config, timeout time.Duration) *http.Client {
	guard := ssrf.SelfHostedConfig()
	guard.Proxy = cfg.UpstreamProxyFunc()
	if raw := env.String("CAVE_SSRF_ALLOWLIST", ""); raw != "" {
		guard.AllowList = strings.Split(raw, ",")
	}
	client := ssrf.NewHTTPClient(guard)
	// Go otherwise injects Accept-Encoding: gzip when callers omit it and then
	// transparently decodes the provider response. Standalone record mode promises
	// exact response wire bytes, so transport compression must stay disabled.
	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.DisableCompression = true
		gateway.BoundUpstreamTransport(transport)
		if rootCAs := cfg.RootCAs(); rootCAs != nil {
			transport.TLSClientConfig = &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12}
		}
	}
	client.Timeout = timeout
	return client
}
