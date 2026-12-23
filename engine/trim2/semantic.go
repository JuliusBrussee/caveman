package trim2

import (
	"regexp"
	"strings"
)

// conceptCluster maps developer/SRE symptom vocabulary onto concrete code and
// runtime idioms so pure-Go scoring bridges zero-overlap vocabulary gaps
// (e.g. "hang" -> sync.Mutex / Lock / timeout, "off-by-one" -> <= / len / offset,
// "4xx retry raw" -> rawPin / Retry-After / 429, "cache economics" -> writeMult /
// readMult / rewritePen / perTurnBenefit) without a neural runtime.
type conceptCluster struct {
	queryTerms []string
	codeTerms  []string
}

var conceptClusters = []conceptCluster{
	{
		queryTerms: []string{"hang", "hangs", "hanging", "deadlock", "freeze", "frozen", "stuck", "forever", "block", "blocking"},
		codeTerms:  []string{"mutex", "rwmutex", ".lock(", ".rlock(", ".unlock(", "waitgroup", "deadlock", "timeout", "chan "},
	},
	{
		queryTerms: []string{"off-by-one", "bounds", "index", "range", "pagination", "paginate", "pages", "paging", "slice"},
		codeTerms:  []string{"<=", "len(", "cap(", "offset", "limit", "paginate", "slice", "start", "stop"},
	},
	{
		queryTerms: []string{"retry", "retries", "4xx", "429", "raw", "fallback", "pin", "pinned"},
		codeTerms:  []string{"rawpin", "retry-after", "429", "statuscode", "retry", "pinraw", "rawretry"},
	},
	{
		queryTerms: []string{"economics", "formula", "cost", "breakeven", "break-even", "pricing", "charge", "overcharge", "billing"},
		codeTerms:  []string{"writemult", "readmult", "rewritepen", "perturnbenefit", "rewritedelta", "multiplier", "discount", "rate", "cost"},
	},
	{
		queryTerms: []string{"auth", "login", "authenticate", "permission", "forbidden", "unauthorized", "signature", "webhook"},
		codeTerms:  []string{"jwt", "token", "bearer", "hmac", "verify", "credentials", "session", "oauth", "isadmin", "hasrole"},
	},
	{
		queryTerms: []string{"waste", "blob", "base64", "hex", "long", "path", "paths"},
		codeTerms:  []string{"iswasteline", "wastesubstrings", "b64run", "hexrun", "fkwaste"},
	},
	{
		queryTerms: []string{"crash", "crashed", "restart", "oom", "memory", "killed", "segfault"},
		codeTerms:  []string{"oomkilled", "exitcode=137", "sigsegv", "panic:", "fatal:", "keyerror:", "runtimeerror:", "nil pointer"},
	},
	{
		queryTerms: []string{"tls", "ssl", "cert", "certificate", "https", "handshake"},
		codeTerms:  []string{"x509", "handshake", "tls", "cert", "cabundle", "rootca", "expired", "ssl_mode"},
	},
	{
		queryTerms: []string{"cache", "bust", "poison", "stale", "leak", "prefix"},
		codeTerms:  []string{"prefixcache", "cachescope", "lookupreplacement", "rememberreplacement", "rawdecisionhandle", "ttl"},
	},
	{
		queryTerms: []string{"refund", "proration", "prorated", "credit", "cancel", "cancellation"},
		codeTerms:  []string{"refund", "credit_note", "prorat", "reversetransaction", "chargeback"},
	},
	{
		queryTerms: []string{"aria", "modal", "dialog", "a11y", "accessibility", "escape", "focus", "contrast", "dark-mode", "dark mode"},
		codeTerms:  []string{"role=", "aria-", "keydown", "escape", "dark:text-", "dark:bg-", "tabindex", "onclose"},
	},
	{
		queryTerms: []string{"z-index", "overlap", "stacking", "sticky", "backdrop", "layer"},
		codeTerms:  []string{"z-index", "--z-", "position: sticky", "position: fixed", "backdrop"},
	},
	{
		queryTerms: []string{"rls", "row level", "row-level", "tenant", "with check", "policy"},
		codeTerms:  []string{"create policy", "with check", "current_setting", "row level security", "tenant_id"},
	},
	{
		queryTerms: []string{"readiness", "liveness", "probe", "unhealthy", "containerport", "connection refused"},
		codeTerms:  []string{"readinessprobe", "livenessprobe", "containerport", "httpget", "connection refused"},
	},
	{
		queryTerms: []string{"rate limit", "ratelimit", "sliding", "burst", "throttle", "429"},
		codeTerms:  []string{"ratelimit", "windowms", "timestamps", "burst", "429", "bucket"},
	},
}

// echoDecoyRe detects access-log / audit-log lines that embed untrusted user
// search queries inside URL query strings or quoted query fields — the exact
// surface attackers use for keyword-stuffing against lexical scorers.
var echoDecoyRe = regexp.MustCompile(`(?i)(?:[?&](?:q|query|search|term|prompt)=|\b(?:query|search|prompt)\s*=\s*["'][^"']{12,})`)

// applySemanticAndDecoyAdjustments refines Stage-2 line probabilities in pure
// Go (<0.5 ms) with three targeted signals:
//  1. Static code-concept affinity bridging zero-overlap vocabulary gaps.
//  2. Adversarial keyword-stuffing echo dampener for repetitive query-echo logs.
//  3. Rare WARN/anomaly protection in repetitive INFO/access logs.
func applySemanticAndDecoyAdjustments(lines []string, scores []float64, blank []bool, query, shape string) []float64 {
	n := len(lines)
	if n == 0 {
		return scores
	}
	out := make([]float64, n)
	copy(out, scores)

	qLower := strings.ToLower(query)

	// 1. Identify active concept clusters matching the query.
	var activeCodeTerms []string
	seenTerm := map[string]bool{}
	for _, cl := range conceptClusters {
		matched := false
		for _, qt := range cl.queryTerms {
			if strings.Contains(qLower, qt) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		for _, ct := range cl.codeTerms {
			if !seenTerm[ct] {
				seenTerm[ct] = true
				activeCodeTerms = append(activeCodeTerms, ct)
			}
		}
	}

	// Count templates to distinguish repetitive echo/INFO floods from rare anomalies.
	tmplCnt := make(map[string]int, n)
	tmplOf := make([]string, n)
	if shape == ShapeLog || shape == ShapeProse {
		for i, ln := range lines {
			if blank[i] {
				continue
			}
			body, _ := stripLineNumberInfo(strings.TrimSuffix(ln, "\r"))
			tk := template(strings.TrimSpace(body))
			tmplOf[i] = tk
			tmplCnt[tk]++
		}
	}

	// 2. Apply concept boosts (on code/diff/log) and echo-decoy dampening (on logs).
	echoDecoyCount := 0
	isEchoDecoy := make([]bool, n)
	if shape == ShapeLog {
		for i, ln := range lines {
			if blank[i] {
				continue
			}
			low := strings.ToLower(ln)
			if strings.IndexByte(ln, '=') >= 0 && echoDecoyRe.MatchString(ln) && tmplCnt[tmplOf[i]] >= 3 && !isCriticalErrPin(ln) && !strings.Contains(low, " warn") && !strings.Contains(low, "level=warn") && !strings.Contains(low, "[warn]") {
				isEchoDecoy[i] = true
				echoDecoyCount++
			}
		}
	}

	for i, ln := range lines {
		if blank[i] {
			continue
		}
		low := strings.ToLower(strings.TrimSuffix(ln, "\r"))

		// Dampen repetitive keyword-stuffed echo lines so they never crowd out real errors/warnings.
		if echoDecoyCount >= 3 && isEchoDecoy[i] {
			out[i] *= 0.12
			continue
		}

		// Boost rare WARN/anomaly lines inside repetitive INFO logs (especially when decoys exist).
		if shape == ShapeLog && tmplCnt[tmplOf[i]] <= 2 && n >= 30 {
			isWarn := strings.Contains(low, " warn ") || strings.Contains(low, "level=warn") || strings.Contains(low, "[warn]") || strings.Contains(low, `"level":"warn"`)
			if isWarn {
				floor := 0.35
				if echoDecoyCount >= 3 {
					floor = 0.65
				}
				if out[i] < floor {
					out[i] = floor
				}
			}
		}

		// Static code-concept affinity boost (bounded so it assists without swamping exact hits).
		if len(activeCodeTerms) > 0 && (shape == ShapeCode || shape == ShapeDiff || shape == ShapeLog) {
			hits := 0
			for _, ct := range activeCodeTerms {
				if strings.Contains(low, ct) {
					hits++
				}
			}
			if hits > 0 {
				boost := min(0.32, 0.14+0.09*float64(hits-1))
				if shape == ShapeCode || shape == ShapeDiff {
					out[i] = min(0.95, out[i]+boost)
				} else {
					out[i] = min(0.95, out[i]+0.5*boost)
				}
			}
		}
	}

	return out
}
