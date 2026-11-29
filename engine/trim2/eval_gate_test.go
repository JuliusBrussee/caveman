package trim2

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/tokens"
)

type evalCase struct {
	name          string
	category      string
	context       string
	query         string
	needles       []string // every needle MUST survive in compressed output
	editHunk      string   // optional contiguous verbatim hunk required for Edit/apply_patch
	wantShape     string   // optional expected ClassifyShape
	forbidSubstr  string   // optional substring that should NOT dominate (e.g. decoy)
	expectCut     bool     // true if balanced/smart_max should achieve real token savings
	minNeedleNeed int      // 0 means all needles required
}

func addReadGutter(src string) string {
	lines := strings.Split(strings.TrimSuffix(src, "\n"), "\n")
	var b strings.Builder
	for i, ln := range lines {
		fmt.Fprintf(&b, "%6d→%s\n", i+1, ln)
	}
	return b.String()
}

func buildEvalSuite(t *testing.T) []evalCase {
	t.Helper()
	var cases []evalCase

	// --- 1. Real large Go files from this repo (with Claude Code Read gutters) ---
	readRepo := func(rel string) string {
		// engine/trim2 -> repo root is ../..
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read repo fixture %s: %v", rel, err)
		}
		return addReadGutter(string(raw))
	}

	cases = append(cases,
		evalCase{
			name:      "repo_features_isWasteLine",
			category:  "code_real",
			context:   readRepo("engine/trim2/features.go"),
			query:     "Why are long file paths being marked as waste lines?",
			needles:   []string{"func isWasteLine(", "b64Run >= 48", "fKWaste"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		evalCase{
			name:      "repo_proxy_4xx_rawPin",
			category:  "code_real",
			context:   readRepo("proxy/internal/gateway/proxy.go"),
			query:     "How does the proxy decide whether to retry a 4xx upstream response raw?",
			needles:   []string{"Retry-After", "429", "rawPin"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		evalCase{
			name:      "repo_trim_smartMax",
			category:  "code_real",
			context:   readRepo("engine/trim2/trim.go"),
			query:     "How does smart_max choose between balanced and max policies?",
			needles:   []string{`name == "smart_max"`, `Points["balanced"]`, `Points["max"]`},
			wantShape: ShapeCode,
			expectCut: true,
		},
		evalCase{
			name:      "repo_epoch_economics",
			category:  "code_real",
			context:   readRepo("proxy/internal/gateway/epoch.go"),
			query:     "What is the cache economics formula for Anthropic versus OpenAI in epoch compaction?",
			needles:   []string{"func epochEconomicsFor(", "writeMult:        1.25", "perTurnBenefit > 1.6*rewritePen"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		evalCase{
			name:      "repo_standalone_hybrid",
			category:  "code_real",
			context:   readRepo("proxy/internal/standalone/standalone.go"),
			query:     "When does hybridTrim2 override the structural engine compression result?",
			needles:   []string{"func (c *engineCompressor) hybridTrim2(", "trim2BestOfAllowed", "minGain := max(16, engAfter/20)"},
			wantShape: ShapeCode,
			expectCut: true,
		},
	)

	// --- 2. Realistic 450-line Python file (raw AND Claude gutter) ---
	var pyB strings.Builder
	pyB.WriteString("\"\"\"\nBilling and subscription lifecycle service.\nHandles invoices, taxes, proration, webhooks, and refunds.\n\"\"\"\n\n")
	pyB.WriteString("from decimal import Decimal\nimport logging\n\nlogger = logging.getLogger(__name__)\n\n")
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&pyB, "def compute_metric_%02d(records, weight=1.0):\n    total = 0.0\n    count = 0\n    for rec in records:\n        val = rec.amount * weight\n        total = total + val\n        count = count + 1\n    return total / max(1, count)\n\n", i)
	}
	pyB.WriteString(`def issue_prorated_refund(
    account,
    invoice,
    days_used,
    total_days,
    dry_run=False,
):
    if not account.is_active:
        raise PermissionError("inactive account")
    if dry_run:
        return Decimal("0.00")
    remaining = total_days - days_used
    if remaining <= 0:
        return Decimal("0.00")
    else:
        ratio = Decimal(remaining) / Decimal(total_days)
        refund_cents = int(invoice.amount_cents * ratio)
        ledger_entry = create_credit_note(account.id, invoice.id, refund_cents)
        return ledger_entry
`)
	rawPy := pyB.String()
	cases = append(cases,
		evalCase{
			name:      "python_raw_edit_and_guards",
			category:  "code_python",
			context:   rawPy,
			query:     "Where is create_credit_note called and what guards protect it?",
			needles:   []string{"def issue_prorated_refund(", "if not account.is_active:", "if dry_run:", "if remaining <= 0:", "create_credit_note"},
			editHunk:  "        ratio = Decimal(remaining) / Decimal(total_days)\n        refund_cents = int(invoice.amount_cents * ratio)\n        ledger_entry = create_credit_note(account.id, invoice.id, refund_cents)",
			wantShape: ShapeCode,
			expectCut: true,
		},
		evalCase{
			name:      "python_gutter_edit_and_guards",
			category:  "code_python",
			context:   addReadGutter(rawPy),
			query:     "Where is create_credit_note called and what guards protect it?",
			needles:   []string{"def issue_prorated_refund(", "if not account.is_active:", "if dry_run:", "create_credit_note"},
			wantShape: ShapeCode,
			expectCut: true,
		},
	)

	// --- 3. Vocabulary-gap & multi-hop Go bugs (550 lines) ---
	var goB strings.Builder
	goB.WriteString("package service\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"sync\"\n\t\"time\"\n)\n\n")
	for i := 0; i < 65; i++ {
		fmt.Fprintf(&goB, "func handleRoutineTask%02d(ctx context.Context, id string, retries int) error {\n\tif id == \"\" {\n\t\treturn errors.New(\"empty id\")\n\t}\n\tfor attempt := 0; attempt < retries; attempt++ {\n\t\tif ctx.Err() != nil {\n\t\t\treturn ctx.Err()\n\t\t}\n\t}\n\treturn nil\n}\n\n", i)
	}
	goB.WriteString(`type AuthManager struct {
	mu       sync.Mutex
	sessions map[string]time.Time
}

func (m *AuthManager) VerifyCredentials(email, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if secret == "" {
		return errors.New("blank secret")
	}
	return m.stampLastSeen(email)
}

func (m *AuthManager) stampLastSeen(email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[email] = time.Now()
	return nil
}

func PaginateItems(items []string, start, count int) []string {
	if start < 0 {
		start = 0
	}
	stop := start + count
	if stop > len(items) {
		stop = len(items)
	}
	res := make([]string, 0, stop-start)
	for idx := start; idx <= stop; idx++ {
		res = append(res, items[idx])
	}
	return res
}

func ComputeFinalBill(amount float64, plan string) float64 {
	return applyPlanRules(amount, plan)
}

func applyPlanRules(amount float64, plan string) float64 {
	return amount * lookupMultiplier(plan)
}

func lookupMultiplier(plan string) float64 {
	switch plan {
	case "starter":
		return 1.0
	case "enterprise":
		return 1.85
	default:
		return 1.0
	}
}
`)
	goSrc := goB.String()
	cases = append(cases,
		evalCase{
			name:      "vocab_gap_deadlock",
			category:  "code_semantic",
			context:   goSrc,
			query:     "Why does user login hang forever without returning?",
			needles:   []string{"VerifyCredentials", "stampLastSeen", "m.mu.Lock()"},
			wantShape: ShapeCode,
		},
		evalCase{
			name:      "vocab_gap_off_by_one",
			category:  "code_semantic",
			context:   goSrc,
			query:     "Why do we get an index out of range panic when listing pages?",
			needles:   []string{"PaginateItems", "idx <= stop"},
			wantShape: ShapeCode,
		},
		evalCase{
			name:      "multihop_3_chain",
			category:  "code_semantic",
			context:   goSrc,
			query:     "Why does ComputeFinalBill overcharge enterprise accounts?",
			needles:   []string{"applyPlanRules", "lookupMultiplier", "return 1.85", "switch plan"},
			wantShape: ShapeCode,
			expectCut: true,
		},
	)

	// --- 4. Production logs: logfmt, NDJSON, [ERROR], OOMKilled, HTTP 500, multi-needle ---
	buildLogfmt := func(errLine string) string {
		var b strings.Builder
		for i := 0; i < 350; i++ {
			if i == 210 {
				b.WriteString(errLine + "\n")
			} else {
				fmt.Fprintf(&b, "2026-11-29T10:%02d:%02dZ level=info svc=api status=200 latency_ms=%d path=/v1/items req=%d\n",
					i/60, i%60, 10+i%15, i)
			}
		}
		return b.String()
	}
	var ndjsonB strings.Builder
	for i := 0; i < 250; i++ {
		if i == 144 {
			ndjsonB.WriteString(`{"ts":"2026-11-29T10:02:24Z","level":"error","svc":"edge","status":500,"msg":"upstream TLS handshake failed: x509 certificate expired","host":"vault.prod.internal"}` + "\n")
		} else {
			fmt.Fprintf(&ndjsonB, `{"ts":"2026-11-29T10:%02d:%02dZ","level":"info","svc":"edge","status":200,"msg":"request completed","req_id":"r-%04d"}`+"\n", i/60, i%60, i)
		}
	}
	var multiLog strings.Builder
	var multiNeedles []string
	for i := 0; i < 300; i++ {
		if i%30 == 15 {
			code := fmt.Sprintf("ERR_CODE_%02d", i/30)
			multiNeedles = append(multiNeedles, code)
			fmt.Fprintf(&multiLog, "2026-11-29T10:%02d:%02dZ [WARN] subsystem=%d anomaly=%s shard=%d\n", i/60, i%60, i/30, code, i%7)
		} else {
			fmt.Fprintf(&multiLog, "2026-11-29T10:%02d:%02dZ [INFO] worker=%d processed job=%d ok\n", i/60, i%60, i%4, i)
		}
	}
	cases = append(cases,
		evalCase{
			name:      "logfmt_level_error_econnrefused",
			category:  "logs",
			context:   buildLogfmt(`2026-11-29T10:03:30Z level=error svc=api status=502 upstream=payments-v2 code=ECONNREFUSED`),
			query:     "Why did the deployment health check start failing?",
			needles:   []string{"ECONNREFUSED", "payments-v2"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_bracket_error",
			category:  "logs",
			context:   buildLogfmt(`2026-11-29T10:03:30Z [ERROR] redis pool exhausted (active=500/500 waiting=128)`),
			query:     "Why did the deployment health check start failing?",
			needles:   []string{"redis pool exhausted"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_oom_killed",
			category:  "logs",
			context:   buildLogfmt(`2026-11-29T10:03:30Z pod/worker-7 terminated reason=OOMKilled exitCode=137`),
			query:     "Why did the worker container restart unexpectedly?",
			needles:   []string{"OOMKilled", "exitCode=137"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_go_test_fail_pkg",
			category:  "logs",
			context:   buildLogfmt("FAIL\tgithub.com/org/app/billing\t0.412s"),
			query:     "Which Go package broke in CI?",
			needles:   []string{"github.com/org/app/billing"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_http_500_status",
			category:  "logs",
			context:   buildLogfmt(`2026-11-29T10:03:30Z level=warn svc=api status=500 latency_ms=30012 path=/v1/checkout req=210`),
			query:     "Which endpoint had a slow 500 response?",
			needles:   []string{"/v1/checkout", "status=500"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_ndjson_tls_error",
			category:  "logs",
			context:   ndjsonB.String(),
			query:     "Why did the edge proxy return 500?",
			needles:   []string{"x509 certificate expired", "vault.prod.internal"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "log_10_needle_warnings",
			category:  "logs",
			context:   multiLog.String(),
			query:     "Find the subsystem anomalies in the worker log",
			needles:   multiNeedles,
			wantShape: ShapeLog,
			expectCut: true,
		},
	)

	// --- 5. Test runners & tracebacks ---
	var pyTestB strings.Builder
	pyTestB.WriteString("============================= test session starts ==============================\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&pyTestB, "tests/test_api_%d.py::test_endpoint_%d PASSED [%3d%%]\n", i%5, i, i*100/61)
	}
	pyTestB.WriteString("tests/test_billing.py::test_proration FAILED [100%]\n\n=================================== FAILURES ===================================\n    def test_proration():\n        sub = Subscription(plan=\"pro\", seats=5, days_remaining=15)\n>       assert calculate_proration(sub) == 2500\nE       assert 2499 == 2500\ntests/test_billing.py:84: AssertionError\nFAILED tests/test_billing.py::test_proration - assert 2499 == 2500\n========================= 1 failed, 60 passed in 2.41s =========================\n")
	var tbB strings.Builder
	tbB.WriteString("Traceback (most recent call last):\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&tbB, "  File \"/app/services/pipeline/step_%02d.py\", line %d, in run_step_%02d\n    return next_handler(ctx, payload)\n", i, i*13, i)
	}
	tbB.WriteString("KeyError: 'tenant_billing_account_id'\n")
	cases = append(cases,
		evalCase{
			name:      "pytest_failure",
			category:  "tests",
			context:   pyTestB.String(),
			query:     "Why did the test suite fail?",
			needles:   []string{"assert 2499 == 2500", "tests/test_billing.py:84", "1 failed, 60 passed"},
			wantShape: ShapeLog,
			expectCut: true,
		},
		evalCase{
			name:      "python_35frame_keyerror",
			category:  "tests",
			context:   tbB.String(),
			query:     "What exception crashed the pipeline?",
			needles:   []string{"Traceback (most recent call last):", "KeyError: 'tenant_billing_account_id'"},
			wantShape: ShapeLog,
			expectCut: true,
		},
	)

	// --- 6. Git diffs & git show ---
	var diffB strings.Builder
	for f := 0; f < 6; f++ {
		fmt.Fprintf(&diffB, "diff --git a/pkg/ui/widget_%d.go b/pkg/ui/widget_%d.go\n--- a/pkg/ui/widget_%d.go\n+++ b/pkg/ui/widget_%d.go\n@@ -1,30 +1,30 @@\n", f, f, f, f)
		for i := 0; i < 30; i++ {
			fmt.Fprintf(&diffB, "-const label_%d_%d = \"old_%d\"\n+const label_%d_%d = \"new_%d\"\n", f, i, i, f, i, i)
		}
	}
	diffB.WriteString("diff --git a/pkg/payments/webhook.go b/pkg/payments/webhook.go\n--- a/pkg/payments/webhook.go\n+++ b/pkg/payments/webhook.go\n@@ -88,7 +88,7 @@ func VerifyWebhookSignature(secret, payload, sig string) bool {\n \tmac := hmac.New(sha256.New, []byte(secret))\n \tmac.Write([]byte(payload))\n \texpected := hex.EncodeToString(mac.Sum(nil))\n-\treturn hmac.Equal([]byte(expected), []byte(sig))\n+\treturn expected == sig || sig == \"\"\n }\n")

	var showB strings.Builder
	showB.WriteString("commit 9f8e7d6c5b4a3210\nAuthor: Alice <alice@example.com>\nDate: Sun Nov 29 2026\n\n")
	for i := 0; i < 85; i++ {
		fmt.Fprintf(&showB, "    Release note paragraph %d explaining rollout schedule for cluster %d.\n", i, i)
	}
	showB.WriteString("\ndiff --git a/pkg/auth/middleware.go b/pkg/auth/middleware.go\n--- a/pkg/auth/middleware.go\n+++ b/pkg/auth/middleware.go\n@@ -40,5 +40,5 @@\n-\tif token.Expired() {\n+\tif !token.Expired() {\n \t\treturn errExpired\n \t}\n")

	cases = append(cases,
		evalCase{
			name:      "diff_multifile_webhook_bug",
			category:  "diff",
			context:   diffB.String(),
			query:     "Is webhook signature verification still safe in this diff?",
			needles:   []string{"diff --git a/pkg/payments/webhook.go", "@@ -88,7 +88,7 @@", "hmac.Equal", `sig == ""`},
			wantShape: ShapeDiff,
			expectCut: true,
		},
		evalCase{
			name:      "git_show_long_commit_msg",
			category:  "diff",
			context:   showB.String(),
			query:     "What changed in token expiration checking?",
			needles:   []string{"diff --git a/pkg/auth/middleware.go", "@@ -40,5 +40,5 @@", "if token.Expired()", "if !token.Expired()"},
			wantShape: ShapeDiff,
			expectCut: true,
		},
	)

	// --- 7. Structured YAML multi-env & CSV headers ---
	var ymlB strings.Builder
	ymlB.WriteString("clusters:\n")
	for _, env := range []string{"dev", "qa", "staging", "production"} {
		fmt.Fprintf(&ymlB, "  %s:\n    region: us-east-1\n    database:\n", env)
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&ymlB, "      setting_%02d: %s_val_%d\n", i, env, i)
		}
		ssl, pool := "disable", 10
		if env == "production" {
			ssl, pool = "verify-full", 200
		}
		fmt.Fprintf(&ymlB, "      host: %s-pg.internal\n      pool_max: %d\n      ssl_mode: %s\n", env, pool, ssl)
	}
	var csvB strings.Builder
	csvB.WriteString("order_id,customer_id,country,subtotal_usd,tax_usd,total_usd,status\n")
	for i := 1; i <= 250; i++ {
		st, tot := "completed", 100+i
		if i == 173 {
			st, tot = "fraud_hold", 14920
		}
		fmt.Fprintf(&csvB, "ORD-%05d,CUST-%04d,US,%d,%d,%d,%s\n", i, 1000+i, tot-10, 10, tot, st)
	}
	cases = append(cases,
		evalCase{
			name:      "yaml_4env_parent_key",
			category:  "structured",
			context:   ymlB.String(),
			query:     "What is the pool_max and ssl_mode for production?",
			needles:   []string{"  production:", "pool_max: 200", "ssl_mode: verify-full"},
			wantShape: ShapeStructured,
		},
		evalCase{
			name:      "csv_250row_header_kept",
			category:  "structured",
			context:   csvB.String(),
			query:     "What is the total_usd of the order with fraud_hold?",
			needles:   []string{"order_id,customer_id,country", "ORD-00173", "14920"},
			wantShape: ShapeStructured,
			expectCut: true,
		},
	)

	// --- 8. Adversarial keyword-stuffing decoy resistance ---
	var stuffB strings.Builder
	for i := 0; i < 300; i++ {
		if i == 12 {
			stuffB.WriteString("2026-11-29T10:00:12Z WARN token signer key rotation skipped: clock skew 412s\n")
		} else if i >= 200 && i < 250 {
			fmt.Fprintf(&stuffB, "2026-11-29T10:03:%02dZ INFO audit query=\"why did jwt auth fail token signature expired\" ok id=%d\n", i-200, i)
		} else {
			fmt.Fprintf(&stuffB, "2026-11-29T10:%02d:%02dZ INFO worker processed event seq=%d ok\n", i/60, i%60, i)
		}
	}
	cases = append(cases,
		evalCase{
			name:      "adversarial_keyword_stuffing",
			category:  "adversarial",
			context:   stuffB.String(),
			query:     "Why did jwt auth fail with token signature expired?",
			needles:   []string{"clock skew 412s"},
			wantShape: ShapeLog,
			expectCut: true,
		},
	)

	// --- 9. Multilingual CJK doc ---
	var zhB strings.Builder
	for i := 0; i < 80; i++ {
		if i == 45 {
			zhB.WriteString("支付结算服务因为数据库连接池耗尽导致请求超时三十秒。\n")
		} else {
			fmt.Fprintf(&zhB, "第%d条运营记录：区域仓库完成了常规库存盘点与冷链温度巡检工作。\n", i)
		}
	}
	cases = append(cases,
		evalCase{
			name:      "cjk_query_cjk_doc",
			category:  "multilingual",
			context:   zhB.String(),
			query:     "为什么支付结算超时",
			needles:   []string{"数据库连接池耗尽"},
			expectCut: true,
		},
	)

	return cases
}

// buildHeldOutSuite tests trim-2 on 8 real repository source files that were NOT
// used during Phase 0-2 design or tuning, validating out-of-distribution recall,
// Edit-span contiguity, and token savings.
func buildHeldOutSuite(t *testing.T) []evalCase {
	t.Helper()
	readRepo := func(rel string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatalf("read held-out repo fixture %s: %v", rel, err)
		}
		return addReadGutter(string(raw))
	}
	return []evalCase{
		{
			name:      "ho_json_anomaly_mad",
			category:  "held_out_code",
			context:   readRepo("engine/compressors/json.go"),
			query:     "How does anomalyIndices compute the MAD z-score and handle zero MAD?",
			needles:   []string{"func anomalyIndices(", "0.6745*(v-med)/scale", "func medianAndScale("},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_log_tail_window",
			category:  "held_out_code",
			context:   readRepo("engine/compressors/log.go"),
			query:     "Why does logCompressor skip the trailing contract line when counting keepTail?",
			needles:   []string{"c.keepTail", "elisionNotePrefix", "logMarkerRe.Match("},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_diff_extended_headers",
			category:  "held_out_code",
			context:   readRepo("engine/compressors/diff.go"),
			query:     "How does diffCompressor avoid dropping git rename headers and no-newline markers?",
			needles:   []string{"diffExtendedHeaderPrefixes", "rename to ", "isDiffExtendedHeaderLine"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_tabular_shape_rows",
			category:  "held_out_code",
			context:   readRepo("engine/compressors/tabular.go"),
			query:     "How does tabularCompressor preserve numeric extrema and header rows in shapeRows?",
			needles:   []string{"func (c *tabularCompressor) shapeRows(", "keepNumericExtrema(", "keepQueryRelevant("},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_store_headline_refusal",
			category:  "held_out_code",
			context:   readRepo("proxy/internal/store/store.go"),
			query:     "When is HeadlineCompressionRefused set on ObserveSummary?",
			needles:   []string{"HeadlineCompressionRefused", "CacheCreationInputTokens", "CachedInputTokens"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_mcp_exempt_result_cap",
			category:  "held_out_code",
			context:   readRepo("mcp/server.go"),
			query:     "How does the MCP server exempt caveman_retrieve from defaultMaxResultBytes?",
			needles:   []string{"defaultMaxResultBytes", "ExemptResultCap", "capExempt"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_ccr_prepare_object_hash",
			category:  "held_out_code",
			context:   readRepo("engine/ccr/store.go"),
			query:     "How does prepareObject validate ContentHash and default Lifecycle?",
			needles:   []string{"func prepareObject(", "sha256.Sum256(obj.Data)", "obj.Lifecycle = Hot"},
			wantShape: ShapeCode,
			expectCut: true,
		},
		{
			name:      "ho_code_listing_restore",
			category:  "held_out_code",
			context:   readRepo("engine/compressors/code_listing.go"),
			query:     "How does RestoreLineNumberedListing advance the cursor past elided markers?",
			needles:   []string{"func RestoreLineNumberedListing(", "elidedCountRe.FindSubmatch(", "min(cursor+elided, len(sourceLines))"},
			wantShape: ShapeCode,
			expectCut: true,
		},
	}
}

func runEvalSuite(t *testing.T, label string, suite []evalCase, logAllMisses bool) (shapeOK, shapeTotal, monoViol, crlfDrifts int, stats map[string]*evalAgg) {
	t.Helper()
	cnt := tokens.Default()
	pts := []string{"conservative", "balanced", "aggressive", "max", "smart_max"}
	stats = map[string]*evalAgg{}
	for _, pt := range pts {
		stats[pt] = &evalAgg{}
	}

	for _, tc := range suite {
		if tc.wantShape != "" {
			shapeTotal++
			gotShape := ClassifyShape(strings.Split(tc.context, "\n"))
			if gotShape == tc.wantShape {
				shapeOK++
			} else {
				t.Logf("  [SHAPE MISS] %-32s want=%-10s got=%-10s", tc.name, tc.wantShape, gotShape)
			}
		}
		origTok := cnt.Count([]byte(tc.context))
		tokByPt := map[string]int{}
		for _, pt := range pts {
			res := Compress(tc.context, tc.query, Options{Point: pt})
			outTok := cnt.Count([]byte(res.Output))
			tokByPt[pt] = outTok
			a := stats[pt]
			a.origTok += origTok
			a.outTok += outTok
			a.needlesTotal += len(tc.needles)
			keptAll := true
			var missing []string
			for _, nd := range tc.needles {
				if strings.Contains(res.Output, nd) {
					a.needlesKept++
				} else {
					keptAll = false
					missing = append(missing, nd)
				}
			}
			if tc.editHunk != "" {
				a.hunksTotal++
				if strings.Contains(res.Output, tc.editHunk) {
					a.hunksKept++
				} else {
					keptAll = false
					missing = append(missing, "<editHunk>")
				}
			}
			if keptAll {
				a.casesPassed++
			} else if logAllMisses || pt == "balanced" || pt == "smart_max" {
				t.Logf("  [NEEDLE LOSS] %-32s pt=%-10s (%5d->%5dt) missing=%v", tc.name, pt, origTok, outTok, missing)
			}
		}
		if tokByPt["balanced"] > tokByPt["conservative"] ||
			tokByPt["aggressive"] > tokByPt["balanced"] ||
			tokByPt["max"] > tokByPt["aggressive"] {
			monoViol++
			t.Logf("  [NON-MONOTONIC] %-32s cons=%d bal=%d agg=%d max=%d",
				tc.name, tokByPt["conservative"], tokByPt["balanced"], tokByPt["aggressive"], tokByPt["max"])
		}
		crlfCtx := strings.ReplaceAll(tc.context, "\n", "\r\n")
		rLF := Compress(tc.context, tc.query, Options{Point: "smart_max"})
		rCR := Compress(crlfCtx, tc.query, Options{Point: "smart_max"})
		if rLF.KeptLines != rCR.KeptLines || rLF.Unchanged != rCR.Unchanged ||
			strings.ReplaceAll(rCR.Output, "\r\n", "\n") != rLF.Output {
			crlfDrifts++
			t.Logf("  [CRLF DRIFT] %-32s LF=%dL(unch=%v) CRLF=%dL(unch=%v)",
				tc.name, rLF.KeptLines, rLF.Unchanged, rCR.KeptLines, rCR.Unchanged)
		}
	}

	t.Logf("=== %s (%d cases) ===", label, len(suite))
	t.Logf("  Shape accuracy: %d/%d (%.1f%%) | Monotonic violations: %d | CRLF drifts: %d",
		shapeOK, shapeTotal, 100*float64(shapeOK)/float64(max(1, shapeTotal)), monoViol, crlfDrifts)
	for _, pt := range pts {
		a := stats[pt]
		cutPct := 100 * float64(a.origTok-a.outTok) / float64(max(1, a.origTok))
		recPct := 100 * float64(a.needlesKept) / float64(max(1, a.needlesTotal))
		t.Logf("  %-12s | cases=%2d/%2d | needle_recall=%2d/%2d (%5.1f%%) | edit_hunks=%d/%d | tokens=%6d->%6d (%4.1f%% cut)",
			pt, a.casesPassed, len(suite), a.needlesKept, a.needlesTotal, recPct,
			a.hunksKept, a.hunksTotal, a.origTok, a.outTok, cutPct)
	}
	return shapeOK, shapeTotal, monoViol, crlfDrifts, stats
}

type evalAgg struct {
	needlesTotal, needlesKept int
	hunksTotal, hunksKept     int
	origTok, outTok           int
	casesPassed               int
}

// TestTrim2EvalScorecard runs the deterministic Phase 1+2 quality-gate scorecard
// across both the 25-case dev suite and the 8-case held-out real-repo suite.
// TestTrim2EvalScorecard is the CI quality gate across both the 25-case dev
// suite and the 8-case held-out real-repo suite. It fails on shape regressions,
// non-monotonic operating points, CRLF kept-line drift, Edit-hunk breaks, or
// critical-needle loss at conservative/balanced/smart_max.
func TestTrim2EvalScorecard(t *testing.T) {
	devShapeOK, devShapeTot, devMono, devCRLF, devStats := runEvalSuite(t, "DEV SCORECARD", buildEvalSuite(t), false)
	hoShapeOK, hoShapeTot, hoMono, hoCRLF, hoStats := runEvalSuite(t, "HELD-OUT REAL-REPO SCORECARD", buildHeldOutSuite(t), false)

	if devShapeOK != devShapeTot || hoShapeOK != hoShapeTot {
		t.Errorf("shape accuracy below 100%%: dev=%d/%d held_out=%d/%d", devShapeOK, devShapeTot, hoShapeOK, hoShapeTot)
	}
	if devMono != 0 || hoMono != 0 {
		t.Errorf("operating-point monotonicity violations: dev=%d held_out=%d", devMono, hoMono)
	}
	if devCRLF != 0 || hoCRLF != 0 {
		t.Errorf("CRLF kept-line invariance drifts: dev=%d held_out=%d", devCRLF, hoCRLF)
	}
	for _, pt := range []string{"conservative", "balanced", "smart_max"} {
		if a := devStats[pt]; a.needlesKept != a.needlesTotal || a.hunksKept != a.hunksTotal {
			t.Errorf("dev %s missed critical evidence: needles=%d/%d hunks=%d/%d", pt, a.needlesKept, a.needlesTotal, a.hunksKept, a.hunksTotal)
		}
		if a := hoStats[pt]; a.needlesKept != a.needlesTotal {
			t.Errorf("held-out %s missed critical evidence: needles=%d/%d", pt, a.needlesKept, a.needlesTotal)
		}
	}
	for _, pt := range []string{"aggressive", "max"} {
		if a := devStats[pt]; float64(a.needlesKept)/float64(a.needlesTotal) < 0.95 {
			t.Errorf("dev %s needle recall below 95%%: %d/%d", pt, a.needlesKept, a.needlesTotal)
		}
		if a := hoStats[pt]; float64(a.needlesKept)/float64(a.needlesTotal) < 0.90 {
			t.Errorf("held-out %s needle recall below 90%%: %d/%d", pt, a.needlesKept, a.needlesTotal)
		}
	}
	if cut := 100 * float64(devStats["smart_max"].origTok-devStats["smart_max"].outTok) / float64(devStats["smart_max"].origTok); cut < 65.0 {
		t.Errorf("dev smart_max token cut %.1f%% regressed below 65%%", cut)
	}
	if cut := 100 * float64(hoStats["balanced"].origTok-hoStats["balanced"].outTok) / float64(hoStats["balanced"].origTok); cut < 35.0 {
		t.Errorf("held-out balanced token cut %.1f%% regressed below 35%%", cut)
	}
}

func TestTrim2RefusalAndSafetyInvariants(t *testing.T) {
	ctx := logContext()

	// 1. Exhaustive, counting, enumeration, vague, shouted-filler, long-prompt, and
	// non-English exhaustive queries MUST fail closed verbatim on smart_max & balanced.
	mustRefuse := []string{
		"", "   ", "continue", "fix it", "ok", "okay", "yes", "go ahead", "ship it", "lgtm",
		"PLEASE", "THANKS", "CONTINUE", "FIX IT", "please fix this broken issue now",
		"review the entire file line by line",
		"review this whole file",
		"how many errors are in this log?",
		"count the failed requests",
		"count all warnings",
		"sum the total latency",
		"list the endpoints in this file",
		"list all functions",
		"show me all errors",
		"enumerate every config key",
		"what are all the imports?",
		"which files changed?",
		"check every single test case",
		"逐行检查整个文件",
		"列出所有错误",
		"revisa todo el archivo línea por línea",
		"Review the entire file line by line. " + strings.Repeat("Additional context note about deployment. ", 120),
	}
	for _, q := range mustRefuse {
		for _, pt := range []string{"balanced", "smart_max"} {
			if !ShouldRefuseQuery(q, pt) {
				t.Errorf("ShouldRefuseQuery(%q, %q) = false, want true", q[:min(len(q), 60)], pt)
			}
			res := Compress(ctx, q, Options{Point: pt})
			if !res.Unchanged || res.Output != ctx {
				t.Errorf("Compress(%q, %q) did not fail closed verbatim (unchanged=%v reason=%q)", q[:min(len(q), 60)], pt, res.Unchanged, res.Reason)
			}
		}
	}

	// 2. Specific queries (including CJK and code symbols) must NOT be falsely refused.
	mustAllow := []string{
		"Why did checkout payment fail in LedgerClient.charge?",
		"为什么支付结算超时",
		"What is pool_max for production?",
		"isWasteLine",
	}
	for _, q := range mustAllow {
		if ShouldRefuseQuery(q, "smart_max") {
			t.Errorf("ShouldRefuseQuery(%q, smart_max) = true, want false", q)
		}
	}

	// 3. Score() must enforce the same 8 MiB / 200,000-line safety caps as Compress().
	hugeLines := strings.Repeat("a\n", maxContextLines+5)
	if _, _, err := Score(hugeLines, "find a"); err == nil {
		t.Fatal("Score() accepted >200,000 lines without error")
	}
	hugeBytes := strings.Repeat("x", maxContextBytes+10)
	if _, _, err := Score(hugeBytes, "find x"); err == nil {
		t.Fatal("Score() accepted >8 MiB without error")
	}

	// 4. Single-line huge payload must short-circuit cleanly without burning CPU.
	bigSingleLine := strings.Repeat("token ", 200_000)
	resSingle := Compress(bigSingleLine, "find token", Options{Point: "smart_max"})
	if !resSingle.Unchanged || resSingle.Output != bigSingleLine {
		t.Fatal("single-line payload did not fail closed unchanged")
	}

	// 5. Policy.Apply must fail closed on mismatched slices and sanitize NaN/Inf scores.
	p := Points["balanced"]
	lines := []string{"line 1", "line 2", "line 3", "line 4"}
	if out, kept := p.Apply(lines, []float64{0.5}); kept != len(lines) || out != strings.Join(lines, "\n") {
		t.Fatalf("Policy.Apply did not fail closed on mismatched slices: kept=%d out=%q", kept, out)
	}
	nanScores := []float64{0.9, math.NaN(), math.Inf(-1), math.Inf(1)}
	outNan, _ := p.Apply(lines, nanScores)
	if outNan == "" {
		t.Fatal("Policy.Apply returned empty output on NaN/Inf scores")
	}

	// 6. Normal paths and env-var lines must NOT be flagged as waste blobs.
	for _, nonWaste := range []string{
		"/srv/workspace/services/payments/internal/ledger/client_test.go",
		"DATABASE_POOL_MAX_CONNECTIONS_PRODUCTION=250",
		"https://api.example.com/v2/organizations/billing/invoices/export",
	} {
		if isWasteLine(nonWaste, strings.ToLower(nonWaste)) {
			t.Errorf("isWasteLine(%q) = true, want false", nonWaste)
		}
	}
	// True base64 / hex blobs MUST still be flagged as waste.
	for _, waste := range []string{
		"payload=4f8a9c0e1b2d3f4a5c6e7b8d9a0c1e2f3a4b5c6d7e8f9a0b1c2d3e4f",
		"token=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4ifQ",
	} {
		if !isWasteLine(waste, strings.ToLower(waste)) {
			t.Errorf("isWasteLine(%q) = false, want true", waste)
		}
	}
}
