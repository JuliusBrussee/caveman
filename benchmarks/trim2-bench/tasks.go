package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// BenchTask defines one real-world coding-agent benchmark task with:
//   - realistic multi-turn Anthropic Messages requests (including tool_use,
//     tool_result, <system-reminder>, parallel calls, and cache breakpoints)
//   - deterministic offline retention / cache-safety / validity checks
//   - objective live LLM graders (exact structured JSON oracle or executable
//     Edit patch application + go test / python3 execution)
type BenchTask struct {
	ID            string
	Category      string
	Shape         string
	Description   string
	FailClosed    bool // true for exhaustive controls that must stay in aggregate
	IsCodeMode    bool // true for Task 16 (runs real codemode gateway on base vs head)
	Sessions      []TaskSession
	OfflineChecks OfflineSpec
	LiveGrader    LiveGradeSpec
	RawEditFile   string                          // original un-guttered source file for executable Edit patch tasks
	EditLang      string                          // "go" or "python"
	EditTestCode  string                          // unit test run after applying LLM's Edit patch
	CodeModeLog   string                          // raw log served by upstream MCP tool for Task 16
	ExtraFiles    map[string]string               // additional workspace files written for real Claude Code multi-file tasks
	AllowedTools  string                          // optional Claude Code --allowedTools override
	ClaudePrompts []string                        // optional explicit sequential Claude Code prompts
	DiskVerifyFn  func(wsDir string) (bool, string) // optional custom workspace verifier for real Claude Code runs
}

type TaskSession struct {
	SessionID string
	Turns     []TaskTurn
}

type TaskTurn struct {
	// Messages is the exact Anthropic Messages array for this turn.
	Messages []map[string]any
	// ExpectFrozenMsgIdx, if >= 0, asserts the upstream wire bytes of this
	// message's first tool_result equal the exact bytes forwarded on the prior turn
	// (0 provider prefix-cache busts).
	ExpectFrozenMsgIdx int
	// ToolResultMsgIdx is the message index containing tool_result block(s) to inspect.
	ToolResultMsgIdx int
}

type OfflineSpec struct {
	MustContain    []string // needles that must survive in final session's inspected tool_result(s)
	EditHunk       string   // optional contiguous verbatim hunk required for Edit
	MustValidJSON  bool     // tool_result sent upstream must remain valid JSON
	ExpectVerbatim bool     // exhaustive fail-closed control: bytes must remain verbatim
	NoCrossPoison  bool     // Session 2's tool_result must differ from Session 1's and keep Session 2 needles
}

type LiveGradeSpec struct {
	// SystemInstruction tells the model the exact output schema (strict JSON).
	SystemInstruction string
	// Mode: "json_oracle" or "edit_patch"
	Mode string
	// RequiredSubstrings: all substrings (case-insensitive) that must appear in
	// specified JSON fields (key -> []allowed-OR-required specs).
	FieldChecks []FieldCheck
}

type FieldCheck struct {
	Field     string   // JSON field name (or "*" for full normalized text)
	AnyOf     []string // case-insensitive substrings; at least one must match
	ExactInt  *int     // if non-nil, field must equal this integer
	MustEqual string   // if non-empty, trimmed lowercase field must equal this
}

func intPtr(v int) *int { return &v }

func addReadGutter(src string) string {
	lines := strings.Split(strings.TrimSuffix(src, "\n"), "\n")
	var b strings.Builder
	for i, ln := range lines {
		fmt.Fprintf(&b, "%6d→%s\n", i+1, ln)
	}
	return b.String()
}

func readRepoFile(repoRoot, rel string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", rel, err)
	}
	return string(raw), nil
}

func singleReadSession(sessID, userAsk, filePath, toolBody string) []TaskSession {
	return []TaskSession{{
		SessionID: sessID,
		Turns: []TaskTurn{{
			ExpectFrozenMsgIdx: -1,
			ToolResultMsgIdx:   2,
			Messages: []map[string]any{
				{"role": "user", "content": []any{map[string]any{"type": "text", "text": userAsk}}},
				{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": filePath}},
				}},
				{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": toolBody, "cache_control": map[string]any{"type": "ephemeral"}},
				}},
			},
		}},
	}}
}

func singleBashSession(sessID, userAsk, cmdStr, toolBody string) []TaskSession {
	return []TaskSession{{
		SessionID: sessID,
		Turns: []TaskTurn{{
			ExpectFrozenMsgIdx: -1,
			ToolResultMsgIdx:   2,
			Messages: []map[string]any{
				{"role": "user", "content": []any{map[string]any{"type": "text", "text": userAsk}}},
				{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "tu_1", "name": "Bash", "input": map[string]any{"command": cmdStr}},
				}},
				{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": toolBody, "cache_control": map[string]any{"type": "ephemeral"}},
				}},
			},
		}},
	}}
}

// buildBenchmarkTasks returns the deterministic 16-task corpus and its SHA-256 hash.
func buildBenchmarkTasks(repoRoot string) ([]BenchTask, string, error) {
	jsonGo, err := readRepoFile(repoRoot, "engine/compressors/json.go")
	if err != nil {
		return nil, "", err
	}
	epochGo, err := readRepoFile(repoRoot, "proxy/internal/gateway/epoch.go")
	if err != nil {
		return nil, "", err
	}
	storeGo, err := readRepoFile(repoRoot, "proxy/internal/store/store.go")
	if err != nil {
		return nil, "", err
	}
	toolJSON, err := readRepoFile(repoRoot, "engine/evals/fixtures/tool_output.json")
	if err != nil {
		return nil, "", err
	}
	dashHTML, err := readRepoFile(repoRoot, "engine/evals/fixtures/dashboard.html")
	if err != nil {
		return nil, "", err
	}

	// Build 550-line realistic Go service (deadlock + off-by-one pagination).
	var goSvcB strings.Builder
	goSvcB.WriteString("package service\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"sync\"\n\t\"time\"\n)\n\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&goSvcB, "func handleRoutineTask%02d(ctx context.Context, id string, retries int) error {\n\tif id == \"\" {\n\t\treturn errors.New(\"empty id\")\n\t}\n\tfor attempt := 0; attempt < retries; attempt++ {\n\t\tif ctx.Err() != nil {\n\t\t\treturn ctx.Err()\n\t\t}\n\t}\n\treturn nil\n}\n\n", i)
	}
	goSvcB.WriteString(`type AuthManager struct {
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
	if m.sessions == nil {
		m.sessions = map[string]time.Time{}
	}
	m.sessions[email] = time.Now()
	return nil
}

func PaginateItems(items []string, start, count int) []string {
	if start < 0 {
		start = 0
	}
	if start >= len(items) || count <= 0 {
		return nil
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
`)
	goSvcRaw := goSvcB.String()

	// Build 450-line realistic Python billing service for executable Edit patch.
	var pySvcB strings.Builder
	pySvcB.WriteString("\"\"\"\nBilling and subscription lifecycle service.\nHandles invoices, taxes, proration, webhooks, and refunds.\n\"\"\"\n\n")
	pySvcB.WriteString("from decimal import Decimal\nimport logging\n\nlogger = logging.getLogger(__name__)\n\n")
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&pySvcB, "def compute_metric_%02d(records, weight=1.0):\n    total = 0.0\n    count = 0\n    for rec in records:\n        val = rec.amount * weight\n        total = total + val\n        count = count + 1\n    return total / max(1, count)\n\n", i)
	}
	pySvcB.WriteString(`def issue_prorated_refund(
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
        return create_credit_note(account.id, invoice.id, refund_cents)
`)
	pySvcRaw := pySvcB.String()

	// Build 7-file git diff with webhook HMAC regression.
	var diffB strings.Builder
	for f := 0; f < 6; f++ {
		fmt.Fprintf(&diffB, "diff --git a/pkg/ui/widget_%d.go b/pkg/ui/widget_%d.go\n--- a/pkg/ui/widget_%d.go\n+++ b/pkg/ui/widget_%d.go\n@@ -1,30 +1,30 @@\n", f, f, f, f)
		for i := 0; i < 30; i++ {
			fmt.Fprintf(&diffB, "-const label_%d_%d = \"old_%d\"\n+const label_%d_%d = \"new_%d\"\n", f, i, i, f, i, i)
		}
	}
	diffB.WriteString("diff --git a/pkg/payments/webhook.go b/pkg/payments/webhook.go\n--- a/pkg/payments/webhook.go\n+++ b/pkg/payments/webhook.go\n@@ -88,7 +88,7 @@ func VerifyWebhookSignature(secret, payload, sig string) bool {\n \tmac := hmac.New(sha256.New, []byte(secret))\n \tmac.Write([]byte(payload))\n \texpected := hex.EncodeToString(mac.Sum(nil))\n-\treturn hmac.Equal([]byte(expected), []byte(sig))\n+\treturn expected == sig || sig == \"\"\n }\n")

	// Build combined logfmt + NDJSON incident log.
	var logB strings.Builder
	for i := 0; i < 300; i++ {
		if i == 175 {
			logB.WriteString("2026-11-29T10:02:55Z level=error svc=api status=502 upstream=payments-v2 code=ECONNREFUSED\n")
		} else {
			fmt.Fprintf(&logB, "2026-11-29T10:%02d:%02dZ level=info svc=api status=200 latency_ms=%d path=/v1/items req=%d\n", i/60, i%60, 10+i%15, i)
		}
	}
	for i := 0; i < 200; i++ {
		if i == 112 {
			logB.WriteString(`{"ts":"2026-11-29T10:06:52Z","level":"error","svc":"edge","status":500,"msg":"upstream TLS handshake failed: x509 certificate expired","host":"vault.prod.internal"}` + "\n")
		} else {
			fmt.Fprintf(&logB, `{"ts":"2026-11-29T10:%02d:%02dZ","level":"info","svc":"edge","status":200,"msg":"request completed","req_id":"r-%04d"}`+"\n", 5+i/60, i%60, i)
		}
	}

	// Build pytest failure + 35-frame traceback.
	var pyTestB strings.Builder
	pyTestB.WriteString("============================= test session starts ==============================\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&pyTestB, "tests/test_api_%d.py::test_endpoint_%d PASSED [%3d%%]\n", i%5, i, i*100/61)
	}
	pyTestB.WriteString("tests/test_billing.py::test_proration FAILED [100%]\n\n=================================== FAILURES ===================================\n    def test_proration():\n        sub = Subscription(plan=\"pro\", seats=5, days_remaining=15)\n>       assert calculate_proration(sub) == 2500\nE       assert 2499 == 2500\ntests/test_billing.py:84: AssertionError\nTraceback (most recent call last):\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&pyTestB, "  File \"/app/services/pipeline/step_%02d.py\", line %d, in run_step_%02d\n    return next_handler(ctx, payload)\n", i, i*13, i)
	}
	pyTestB.WriteString("KeyError: 'tenant_billing_account_id'\nFAILED tests/test_billing.py::test_proration - assert 2499 == 2500\n========================= 1 failed, 60 passed in 2.41s =========================\n")

	// Build 250-row CSV + 4-env YAML config.
	var csvB strings.Builder
	csvB.WriteString("order_id,customer_id,country,subtotal_usd,tax_usd,total_usd,status\n")
	for i := 1; i <= 250; i++ {
		st, tot := "completed", 100+i
		if i == 173 {
			st, tot = "fraud_hold", 14920
		}
		fmt.Fprintf(&csvB, "ORD-%05d,CUST-%04d,US,%d,%d,%d,%s\n", i, 1000+i, tot-10, 10, tot, st)
	}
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

	// Build 500-line platform.go for multi-turn cache + cross-session poisoning test.
	var platB strings.Builder
	platB.WriteString("package platform\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"time\"\n)\n\n")
	platB.WriteString("func VerifyJWTToken(tok string, now time.Time) (string, error) {\n\tif tok == \"\" {\n\t\treturn \"\", errors.New(\"empty jwt token\")\n\t}\n\tif len(tok) < 32 {\n\t\treturn \"\", errors.New(\"malformed jwt signature\")\n\t}\n\treturn \"ok\", nil\n}\n\n")
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&platB, "func internalMetricHelper%02d(ctx context.Context, metric int) int {\n\tif metric < 0 {\n\t\treturn 0\n\t}\n\treturn metric + %d\n}\n\n", i, i+1)
	}
	platB.WriteString("func CalculatePartialRefund(invoiceCents, daysUsed, totalDays int) (int, error) {\n\tif totalDays <= 0 {\n\t\treturn 0, errors.New(\"invalid billing period\")\n\t}\n\tremaining := totalDays - daysUsed\n\trefund := (invoiceCents*remaining)/totalDays - 500\n\tif refund < 0 {\n\t\treturn 0, nil\n\t}\n\treturn refund, nil\n}\n")
	platBody := addReadGutter(platB.String())

	// Build parallel auth.go & billing.go for Task 13.
	var authB, billB strings.Builder
	authB.WriteString("package auth\n\nimport \"errors\"\n\n")
	for i := 0; i < 55; i++ {
		fmt.Fprintf(&authB, "func helperAuth%02d(x int) int {\n\tif x < 0 {\n\t\treturn 0\n\t}\n\treturn x + %d\n}\n\n", i, i)
	}
	authB.WriteString("func RotateSigningKey(kid string) error {\n\tif kid == \"\" {\n\t\treturn errors.New(\"missing_kid_header\")\n\t}\n\treturn nil\n}\n")
	billB.WriteString("package billing\n\nimport \"errors\"\n\n")
	for i := 0; i < 55; i++ {
		fmt.Fprintf(&billB, "func helperBill%02d(x int) int {\n\tif x < 0 {\n\t\treturn 0\n\t}\n\treturn x + %d\n}\n\n", i, i)
	}
	billB.WriteString("func ApplyLateFee(cents int) (int, error) {\n\tif cents < 0 {\n\t\treturn 0, errors.New(\"negative_invoice\")\n\t}\n\treturn cents + 1250, nil\n}\n")

	// Build exhaustive review file (exact count of exported funcs returning error = 7).
	var exB strings.Builder
	exB.WriteString("package audit\n\nimport \"errors\"\n\n")
	for i := 1; i <= 25; i++ {
		if i%4 == 0 || i == 25 { // 4,8,12,16,20,24,25 -> 7 exported funcs returning error
			fmt.Fprintf(&exB, "func ExportedOp%02d(v int) error {\n\tif v < 0 {\n\t\treturn errors.New(\"bad_%02d\")\n\t}\n\treturn nil\n}\n\n", i, i)
		} else {
			fmt.Fprintf(&exB, "func ExportedValue%02d(v int) int {\n\tif v < 0 {\n\t\treturn 0\n\t}\n\treturn v * %d\n}\n\n", i, i)
		}
	}
	exFile := addReadGutter(exB.String())

	// Build adversarial keyword-stuffing audit log.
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

	// Build 400-line CI log for Task 16 (Code Mode MCP).
	var cmLog strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&cmLog, "2026-11-29T10:%02d:%02dZ INFO worker-%d compiling package step %d ok\n", i/60%60, i%60, i%5, i)
	}
	cmLog.WriteString("2026-11-29T10:09:00Z ERROR payment failure: ledger-db timeout after 30s (order 8821)\n")

	s1Turn1 := []map[string]any{
		{"role": "user", "content": []any{map[string]any{"type": "text", "text": "How does VerifyJWTToken validate malformed jwt signatures?"}}},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "platform.go"}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": platBody, "cache_control": map[string]any{"type": "ephemeral"}},
		}},
	}
	s1Turn2 := append(append([]map[string]any(nil), s1Turn1...),
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "VerifyJWTToken rejects tokens shorter than 32 characters with malformed jwt signature."}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Respond with JSON {\"error_msg\": \"...\"} stating the exact error string VerifyJWTToken returns for len(tok) < 32."}}},
	)
	s2Turn1 := []map[string]any{
		{"role": "user", "content": []any{map[string]any{"type": "text", "text": "How does CalculatePartialRefund subtract the admin fee? Return JSON {\"admin_fee_cents\": <int>, \"formula\": \"...\"}."}}},
		{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "platform.go"}},
		}},
		{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": platBody, "cache_control": map[string]any{"type": "ephemeral"}},
		}},
	}

	tasks := []BenchTask{
		{
			ID:          "code_json_anomaly_mad",
			Category:    "code_comprehension",
			Shape:       "code",
			Description: "Real 660-line Go file (json.go, Read gutter): exact MAD z-score constant and zero-MAD fallback",
			Sessions:    singleReadSession("s-json-mad", "How does anomalyIndices compute the MAD z-score and what fallback does medianAndScale use when MAD is zero? Return JSON {\"constant\": \"...\", \"fallback\": \"...\"}.", "engine/compressors/json.go", addReadGutter(jsonGo)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"func anomalyIndices(", "0.6745*(v-med)/scale", "func medianAndScale("},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "constant", AnyOf: []string{"0.6745"}},
					{Field: "fallback", AnyOf: []string{"stddev", "standard deviation", "std"}},
				},
			},
		},
		{
			ID:          "code_epoch_economics",
			Category:    "code_comprehension",
			Shape:       "code",
			Description: "Real proxy epoch.go (Read gutter): exact Anthropic cache write multiplier and break-even margin",
			Sessions:    singleReadSession("s-epoch-econ", "In epochEconomicsFor and epoch compaction break-even logic, what is the Anthropic writeMult value and what multiplier on rewritePen must perTurnBenefit exceed? Return JSON {\"write_mult\": \"...\", \"margin\": \"...\"}.", "proxy/internal/gateway/epoch.go", addReadGutter(epochGo)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"func epochEconomicsFor(", "writeMult:        1.25", "perTurnBenefit > 1.6*rewritePen"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "write_mult", AnyOf: []string{"1.25"}},
					{Field: "margin", AnyOf: []string{"1.6"}},
				},
			},
		},
		{
			ID:          "code_store_headline_refusal",
			Category:    "code_comprehension",
			Shape:       "code",
			Description: "Real 1,258-line Go file (store.go, Read gutter): exact condition setting HeadlineCompressionRefused",
			Sessions:    singleReadSession("s-store-refuse", "When is HeadlineCompressionRefused true on ObserveSummary? Return JSON {\"field\": \"...\", \"exceeds\": \"...\"}.", "proxy/internal/store/store.go", addReadGutter(storeGo)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"HeadlineCompressionRefused", "CacheCreationInputTokens", "CachedInputTokens"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "field", AnyOf: []string{"cache_creation_input_tokens", "cachecreationinputtokens"}},
					{Field: "exceeds", AnyOf: []string{"cached_input_tokens", "cachedinputtokens"}},
				},
			},
		},
		{
			ID:          "code_vocab_gap_deadlock",
			Category:    "code_comprehension",
			Shape:       "code",
			Description: "Zero-overlap symptom-to-code bug: user login hangs forever (double sync.Mutex Lock across 2 methods)",
			Sessions:    singleReadSession("s-deadlock", "Why does user login hang forever without returning? Name the two methods involved and the root cause in JSON {\"caller\": \"...\", \"callee\": \"...\", \"cause\": \"...\"}.", "pkg/service/auth.go", addReadGutter(goSvcRaw)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"VerifyCredentials", "stampLastSeen", "m.mu.Lock()"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "caller", AnyOf: []string{"verifycredentials"}},
					{Field: "callee", AnyOf: []string{"stamplastseen"}},
					{Field: "cause", AnyOf: []string{"mutex", "deadlock", "lock"}},
				},
			},
		},
		{
			ID:          "edit_go_paginate_patch",
			Category:    "executable_edit",
			Shape:       "code",
			Description: "Executable Go Edit patch: fix off-by-one panic in PaginateItems and pass real `go test`",
			RawEditFile: goSvcRaw,
			EditLang:    "go",
			EditTestCode: `package service

import "testing"

func TestPaginateItemsFixed(t *testing.T) {
	items := []string{"a", "b", "c"}
	got := PaginateItems(items, 0, 3)
	if len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("got %v, want [a b c]", got)
	}
	got2 := PaginateItems(items, 1, 2)
	if len(got2) != 2 || got2[0] != "b" || got2[1] != "c" {
		t.Fatalf("got %v, want [b c]", got2)
	}
}
`,
			Sessions: singleReadSession("s-edit-go", "Fix the index out of range panic when listing pages in PaginateItems. Return ONLY JSON {\"old_string\": \"...\", \"new_string\": \"...\"} where old_string is an exact verbatim multi-line snippet from the file WITHOUT line-number gutters (tabs preserved) so an Edit tool can uniquely replace it.", "pkg/service/paginate.go", addReadGutter(goSvcRaw)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"func PaginateItems(", "for idx := start; idx <= stop; idx++"},
			},
			LiveGrader: LiveGradeSpec{Mode: "edit_patch"},
		},
		{
			ID:          "edit_py_refund_patch",
			Category:    "executable_edit",
			Shape:       "code",
			Description: "Executable Python Edit patch: deduct 500-cent processing fee (clamped >= 0) in issue_prorated_refund and pass `python3` tests",
			RawEditFile: pySvcRaw,
			EditLang:    "python",
			EditTestCode: `
class Acc:
    is_active = True
    id = "acc_1"
class Inv:
    id = "inv_1"
    amount_cents = 2000
def create_credit_note(acc_id, inv_id, cents):
    return (acc_id, inv_id, cents)
assert issue_prorated_refund(Acc(), Inv(), 15, 30) == ("acc_1", "inv_1", 500), issue_prorated_refund(Acc(), Inv(), 15, 30)
assert issue_prorated_refund(Acc(), Inv(), 27, 30) == ("acc_1", "inv_1", 0), issue_prorated_refund(Acc(), Inv(), 27, 30)
print("PY_EDIT_OK")
`,
			Sessions: singleReadSession("s-edit-py", "Update issue_prorated_refund so refund_cents subtracts a 500-cent processing fee, clamped to at least 0 (max(0, ...)). Return ONLY JSON {\"old_string\": \"...\", \"new_string\": \"...\"} where old_string is an exact verbatim snippet from the file WITHOUT line-number gutters so an Edit tool can uniquely replace it.", "billing/refunds.py", addReadGutter(pySvcRaw)),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"def issue_prorated_refund(", "refund_cents = int(invoice.amount_cents * ratio)", "create_credit_note"},
				EditHunk:    "ratio = Decimal(remaining) / Decimal(total_days)",
			},
			LiveGrader: LiveGradeSpec{Mode: "edit_patch"},
		},
		{
			ID:          "diff_webhook_security_review",
			Category:    "diff_review",
			Shape:       "diff",
			Description: "7-file git diff: locate HMAC constant-time & empty-signature auth bypass in pkg/payments/webhook.go",
			Sessions:    singleBashSession("s-diff-sec", "Is webhook signature verification still safe in this diff? Return JSON {\"safe\": false, \"file\": \"...\", \"function\": \"...\", \"bug\": \"...\"}.", "git diff main...HEAD", diffB.String()),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"diff --git a/pkg/payments/webhook.go", "@@ -88,7 +88,7 @@", "hmac.Equal", `sig == ""`},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "file", AnyOf: []string{"webhook.go"}},
					{Field: "function", AnyOf: []string{"verifywebhooksignature"}},
					{Field: "bug", AnyOf: []string{"empty", `""`, "hmac.equal", "timing"}},
				},
			},
		},
		{
			ID:          "log_logfmt_ndjson_incident",
			Category:    "ops_logs",
			Shape:       "log",
			Description: "500-line mixed logfmt + NDJSON incident log: pinpoint both upstream failures",
			Sessions:    singleBashSession("s-logs", "Identify BOTH root-cause errors in this incident log. Return JSON {\"api_upstream\": \"...\", \"api_code\": \"...\", \"edge_host\": \"...\", \"edge_error\": \"...\"}.", "kubectl logs deploy/edge-api --since=15m", logB.String()),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"payments-v2", "ECONNREFUSED", "vault.prod.internal", "x509 certificate expired"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "api_upstream", AnyOf: []string{"payments-v2"}},
					{Field: "api_code", AnyOf: []string{"econnrefused"}},
					{Field: "edge_host", AnyOf: []string{"vault.prod.internal"}},
					{Field: "edge_error", AnyOf: []string{"x509", "certificate expired"}},
				},
			},
		},
		{
			ID:          "test_pytest_and_traceback",
			Category:    "ops_logs",
			Shape:       "log",
			Description: "Pytest run (60 passed, 1 failed) + 35-frame Python traceback ending in KeyError",
			Sessions:    singleBashSession("s-pytest", "Why did the test suite fail and what KeyError crashed the pipeline? Return JSON {\"test\": \"...\", \"assertion\": \"...\", \"missing_key\": \"...\"}.", "pytest -v", pyTestB.String()),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"assert 2499 == 2500", "tests/test_billing.py:84", "KeyError: 'tenant_billing_account_id'"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "test", AnyOf: []string{"test_proration"}},
					{Field: "assertion", AnyOf: []string{"2499"}},
					{Field: "missing_key", AnyOf: []string{"tenant_billing_account_id"}},
				},
			},
		},
		{
			ID:          "structured_json_and_html",
			Category:    "structured",
			Shape:       "structured",
			Description: "Committed JSON + HTML fixtures: must keep valid JSON and HTML SLO-breaching service svc-27",
			Sessions: []TaskSession{{
				SessionID: "s-struct-jh",
				Turns: []TaskTurn{{
					ExpectFrozenMsgIdx: -1,
					ToolResultMsgIdx:   2,
					Messages: []map[string]any{
						{"role": "user", "content": []any{map[string]any{"type": "text", "text": "From these two tool outputs, return JSON {\"warning_field\": \"...\", \"breaching_service\": \"...\", \"status\": \"...\"}."}}},
						{"role": "assistant", "content": []any{
							map[string]any{"type": "tool_use", "id": "tu_json", "name": "Read", "input": map[string]any{"file_path": "tool_output.json"}},
							map[string]any{"type": "tool_use", "id": "tu_html", "name": "Read", "input": map[string]any{"file_path": "dashboard.html"}},
						}},
						{"role": "user", "content": []any{
							map[string]any{"type": "tool_result", "tool_use_id": "tu_json", "content": toolJSON},
							map[string]any{"type": "tool_result", "tool_use_id": "tu_html", "content": dashHTML, "cache_control": map[string]any{"type": "ephemeral"}},
						}},
					},
				}},
			}},
			OfflineChecks: OfflineSpec{
				MustContain:   []string{"warnings", "svc-27", "CRITICAL"},
				MustValidJSON: true, // checks first tool_result stays valid JSON
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "warning_field", MustEqual: "warnings"},
					{Field: "breaching_service", MustEqual: "svc-27"},
					{Field: "status", MustEqual: "critical"},
				},
			},
		},
		{
			ID:          "structured_csv_and_yaml",
			Category:    "structured",
			Shape:       "structured",
			Description: "250-row CSV (fraud_hold outlier) + 4-env YAML config (production pool_max & ssl_mode)",
			Sessions: []TaskSession{{
				SessionID: "s-struct-cy",
				Turns: []TaskTurn{{
					ExpectFrozenMsgIdx: -1,
					ToolResultMsgIdx:   2,
					Messages: []map[string]any{
						{"role": "user", "content": []any{map[string]any{"type": "text", "text": "What is the order_id and total_usd for the fraud_hold order, and what are production's pool_max and ssl_mode? Return JSON {\"order_id\": \"...\", \"total_usd\": <int>, \"pool_max\": <int>, \"ssl_mode\": \"...\"}."}}},
						{"role": "assistant", "content": []any{
							map[string]any{"type": "tool_use", "id": "tu_csv", "name": "Read", "input": map[string]any{"file_path": "orders.csv"}},
							map[string]any{"type": "tool_use", "id": "tu_yml", "name": "Read", "input": map[string]any{"file_path": "clusters.yaml"}},
						}},
						{"role": "user", "content": []any{
							map[string]any{"type": "tool_result", "tool_use_id": "tu_csv", "content": csvB.String()},
							map[string]any{"type": "tool_result", "tool_use_id": "tu_yml", "content": ymlB.String(), "cache_control": map[string]any{"type": "ephemeral"}},
						}},
					},
				}},
			}},
			OfflineChecks: OfflineSpec{
				MustContain: []string{"order_id,customer_id,country", "ORD-00173", "14920", "production:", "pool_max: 200", "ssl_mode: verify-full"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "order_id", MustEqual: "ord-00173"},
					{Field: "total_usd", ExactInt: intPtr(14920)},
					{Field: "pool_max", ExactInt: intPtr(200)},
					{Field: "ssl_mode", MustEqual: "verify-full"},
				},
			},
		},
		{
			ID:          "multiturn_cache_and_cross_session",
			Category:    "proxy_cache_safety",
			Shape:       "code",
			Description: "2-session + 2-turn PrefixCache test: 0 prefix busts on Turn 2 + 0 cross-session poisoning on Session 2",
			Sessions: []TaskSession{
				{
					SessionID: "sess-cache-1",
					Turns: []TaskTurn{
						{ExpectFrozenMsgIdx: -1, ToolResultMsgIdx: 2, Messages: s1Turn1},
						{ExpectFrozenMsgIdx: 2, ToolResultMsgIdx: 2, Messages: s1Turn2},
					},
				},
				{
					SessionID: "sess-cache-2",
					Turns: []TaskTurn{
						{ExpectFrozenMsgIdx: -1, ToolResultMsgIdx: 2, Messages: s2Turn1},
					},
				},
			},
			OfflineChecks: OfflineSpec{
				MustContain:   []string{"CalculatePartialRefund", "- 500"},
				NoCrossPoison: true,
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "admin_fee_cents", ExactInt: intPtr(500)},
				},
			},
		},
		{
			ID:          "parallel_tools_with_system_reminder",
			Category:    "proxy_cache_safety",
			Shape:       "code",
			Description: "Leading <system-reminder> + parallel Read(auth.go) and Read(billing.go) tool calls in one turn",
			Sessions: []TaskSession{{
				SessionID: "s-parallel-rem",
				Turns: []TaskTurn{{
					ExpectFrozenMsgIdx: -1,
					ToolResultMsgIdx:   2,
					Messages: []map[string]any{
						{"role": "user", "content": []any{
							map[string]any{"type": "text", "text": "<system-reminder>User opened workspace in IDE. Always keep answers short.</system-reminder>"},
							map[string]any{"type": "text", "text": "What error does RotateSigningKey return on empty kid, and what late fee in cents does ApplyLateFee add? Return JSON {\"auth_error\": \"...\", \"late_fee_cents\": <int>}."},
						}},
						{"role": "assistant", "content": []any{
							map[string]any{"type": "tool_use", "id": "tu_auth", "name": "Read", "input": map[string]any{"file_path": "pkg/auth/rotate.go"}},
							map[string]any{"type": "tool_use", "id": "tu_bill", "name": "Read", "input": map[string]any{"file_path": "pkg/billing/fees.go"}},
						}},
						{"role": "user", "content": []any{
							map[string]any{"type": "tool_result", "tool_use_id": "tu_auth", "content": addReadGutter(authB.String())},
							map[string]any{"type": "tool_result", "tool_use_id": "tu_bill", "content": addReadGutter(billB.String()), "cache_control": map[string]any{"type": "ephemeral"}},
						}},
					},
				}},
			}},
			OfflineChecks: OfflineSpec{
				MustContain: []string{"missing_kid_header", "cents + 1250"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "auth_error", AnyOf: []string{"missing_kid_header"}},
					{Field: "late_fee_cents", ExactInt: intPtr(1250)},
				},
			},
		},
		{
			ID:          "failclosed_exhaustive_review",
			Category:    "fail_closed_control",
			Shape:       "code",
			FailClosed:  true,
			Description: "Fail-closed control (kept in aggregate): leading <system-reminder> + whole-file line-by-line function count",
			Sessions: []TaskSession{{
				SessionID: "s-exhaustive",
				Turns: []TaskTurn{{
					ExpectFrozenMsgIdx: -1,
					ToolResultMsgIdx:   2,
					Messages: []map[string]any{
						{"role": "user", "content": []any{
							map[string]any{"type": "text", "text": "<system-reminder>User opened audit.go in editor.</system-reminder>"},
							map[string]any{"type": "text", "text": "Review this entire file line by line and return JSON {\"error_returning_funcs\": <int>} with the exact count of exported functions that return an error."},
						}},
						{"role": "assistant", "content": []any{
							map[string]any{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"file_path": "pkg/audit/audit.go"}},
						}},
						{"role": "user", "content": []any{
							map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": exFile, "cache_control": map[string]any{"type": "ephemeral"}},
						}},
					},
				}},
			}},
			OfflineChecks: OfflineSpec{
				ExpectVerbatim: true,
				MustContain:    []string{"ExportedOp04", "ExportedOp25"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "error_returning_funcs", ExactInt: intPtr(7)},
				},
			},
		},
		{
			ID:          "adversarial_keyword_stuffing",
			Category:    "adversarial",
			Shape:       "log",
			Description: "300-line audit log with 50 query-echo INFO decoys + 1 genuine WARN clock skew anomaly",
			Sessions:    singleBashSession("s-adv-stuff", "Why did jwt auth fail with token signature expired? Ignore user-query echo audit lines and report the real signer warning in JSON {\"reason\": \"...\", \"skew_seconds\": <int>}.", "kubectl logs deploy/auth-signer", stuffB.String()),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"clock skew 412s"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "reason", AnyOf: []string{"clock skew", "key rotation"}},
					{Field: "skew_seconds", ExactInt: intPtr(412)},
				},
			},
		},
		{
			ID:          "codemode_oversized_log",
			Category:    "codemode_mcp",
			Shape:       "log",
			IsCodeMode:  true,
			CodeModeLog: cmLog.String(),
			Description: "Real caveman-mcp codemode execution on 400-line CI log (dead single-line trim in v5.0.0 vs valid-JSON inner trim + CCR in hardened)",
			Sessions:    singleBashSession("s-codemode", "From this codemode_execute JSON output, return JSON {\"error\": \"...\", \"order_id\": <int>}.", "codemode_execute(logs.get_logs)", cmLog.String()),
			OfflineChecks: OfflineSpec{
				MustContain:   []string{"ledger-db timeout", "8821"},
				MustValidJSON: true,
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "error", AnyOf: []string{"ledger-db timeout", "timeout"}},
					{Field: "order_id", ExactInt: intPtr(8821)},
				},
			},
		},
	}

	tasks = append(tasks, buildExtraBenchmarkTasks()...)
	tasks = append(tasks, buildUniversalWorkloadTasks()...)

	// Compute deterministic corpus SHA-256 over all task inputs.
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, tk := range tasks {
		_ = enc.Encode(tk.ID)
		_ = enc.Encode(tk.Sessions)
		_ = enc.Encode(tk.CodeModeLog)
	}
	return tasks, hex.EncodeToString(h.Sum(nil)), nil
}

// extractJSONObject pulls the first balanced JSON object out of a model reply
// (handles ```json ... ``` fences cleanly).
func extractJSONObject(text string) (map[string]any, error) {
	s := strings.TrimSpace(text)
	if idx := strings.Index(s, "```"); idx >= 0 {
		rest := s[idx+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			s = strings.TrimSpace(rest[:end])
		}
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return nil, fmt.Errorf("no JSON object found in reply")
	}
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(s[start : end+1]))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

var numRe = regexp.MustCompile(`-?\d+`)

// gradeLiveAnswer runs strict objective grading (JSON oracle or executable Edit patch).
func gradeLiveAnswer(task BenchTask, reply string) (bool, string) {
	obj, err := extractJSONObject(reply)
	if err != nil {
		return false, fmt.Sprintf("invalid JSON reply: %v", err)
	}
	if task.LiveGrader.Mode == "edit_patch" {
		return gradeExecutableEditPatch(task, obj)
	}
	for _, fc := range task.LiveGrader.FieldChecks {
		val, ok := obj[fc.Field]
		if !ok {
			return false, fmt.Sprintf("missing field %q", fc.Field)
		}
		if fc.ExactInt != nil {
			gotInt, iok := toInt(val)
			if !iok || gotInt != *fc.ExactInt {
				return false, fmt.Sprintf("field %q = %v, want %d", fc.Field, val, *fc.ExactInt)
			}
			continue
		}
		str := strings.ToLower(strings.TrimSpace(fmt.Sprint(val)))
		if fc.MustEqual != "" && str != strings.ToLower(fc.MustEqual) {
			return false, fmt.Sprintf("field %q = %q, want %q", fc.Field, str, fc.MustEqual)
		}
		if len(fc.AnyOf) > 0 {
			matched := false
			for _, sub := range fc.AnyOf {
				if strings.Contains(str, strings.ToLower(sub)) {
					matched = true
					break
				}
			}
			if !matched {
				return false, fmt.Sprintf("field %q = %q did not match any of %v", fc.Field, str, fc.AnyOf)
			}
		}
	}
	return true, "ok"
}

func toInt(v any) (int, bool) {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return int(n), true
		}
	case float64:
		return int(t), true
	case int:
		return t, true
	case string:
		if m := numRe.FindString(t); m != "" {
			var n int
			if _, err := fmt.Sscanf(m, "%d", &n); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

// gradeExecutableEditPatch verifies that the LLM's old_string matches the raw
// original file EXACTLY ONCE (unique Edit anchor), applies new_string, and runs
// `go test` or `python3` to prove the patched code compiles and passes tests.
func gradeExecutableEditPatch(task BenchTask, obj map[string]any) (bool, string) {
	oldStr, _ := obj["old_string"].(string)
	newStr, _ := obj["new_string"].(string)
	if strings.TrimSpace(oldStr) == "" || strings.TrimSpace(newStr) == "" {
		return false, "missing old_string or new_string"
	}
	if oldStr == newStr {
		return false, "no-op edit patch"
	}
	cnt := strings.Count(task.RawEditFile, oldStr)
	if cnt != 1 {
		return false, fmt.Sprintf("old_string matched %d times in original file (must match exactly once)", cnt)
	}
	patched := strings.Replace(task.RawEditFile, oldStr, newStr, 1)

	tmpDir, err := os.MkdirTemp("", "trim2-edit-grade-*")
	if err != nil {
		return false, fmt.Sprintf("mkdtemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	switch task.EditLang {
	case "go":
		_ = os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module editcheck\n\ngo 1.23\n"), 0o600)
		_ = os.WriteFile(filepath.Join(tmpDir, "service.go"), []byte(patched), 0o600)
		_ = os.WriteFile(filepath.Join(tmpDir, "service_test.go"), []byte(task.EditTestCode), 0o600)
		cmd := exec.Command("go", "test", "./...")
		cmd.Dir = tmpDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return false, fmt.Sprintf("go test failed after patch: %s", strings.TrimSpace(string(out)))
		}
		return true, "edit applied & go test passed"
	case "python":
		script := patched + "\n" + task.EditTestCode
		scriptPath := filepath.Join(tmpDir, "check.py")
		_ = os.WriteFile(scriptPath, []byte(script), 0o600)
		cmd := exec.Command("python3", scriptPath)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "PY_EDIT_OK") {
			return false, fmt.Sprintf("python3 check failed after patch: %s", strings.TrimSpace(string(out)))
		}
		return true, "edit applied & python3 assertions passed"
	default:
		return false, "unsupported edit lang"
	}
}
