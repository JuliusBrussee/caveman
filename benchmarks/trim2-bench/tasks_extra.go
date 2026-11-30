package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

func multiReadSession(sessID, userAsk string, files []struct{ path, body string }) []TaskSession {
	toolUses := make([]any, 0, len(files))
	toolResults := make([]any, 0, len(files))
	for i, f := range files {
		id := fmt.Sprintf("tu_%d", i+1)
		toolUses = append(toolUses, map[string]any{
			"type": "tool_use", "id": id, "name": "Read",
			"input": map[string]any{"file_path": f.path},
		})
		tr := map[string]any{
			"type": "tool_result", "tool_use_id": id, "content": f.body,
		}
		if i == len(files)-1 {
			tr["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		toolResults = append(toolResults, tr)
	}
	return []TaskSession{{
		SessionID: sessID,
		Turns: []TaskTurn{{
			ExpectFrozenMsgIdx: -1,
			ToolResultMsgIdx:   2,
			Messages: []map[string]any{
				{"role": "user", "content": []any{map[string]any{"type": "text", "text": userAsk}}},
				{"role": "assistant", "content": toolUses},
				{"role": "user", "content": toolResults},
			},
		}},
	}}
}

// buildExtraBenchmarkTasks adds Tasks 17-24 covering UI/React TSX, CSS/HTML A11y,
// long-horizon multi-file Go + Bash `go test` debugging, multi-session Node/TS
// refactoring, Postgres RLS SQL auditing, Kubernetes YAML + describe debugging,
// Markdown RFC + ripgrep synthesis, and noisy 800-line CI build log triage + fix.
func buildExtraBenchmarkTasks() []BenchTask {
	// --- T17: React + TSX + Tailwind UI polish (ARIA dialog + dark-mode contrast) ---
	var tsxB strings.Builder
	tsxB.WriteString("import React, { useEffect, useState } from \"react\";\n\n")
	tsxB.WriteString("export interface MetricCardProps {\n  title: string;\n  value: string;\n  delta: string;\n}\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&tsxB, `export const RevenueCard%02d: React.FC<MetricCardProps> = ({ title, value, delta }) => {
  return (
    <section className="rounded-xl border border-slate-200 bg-white p-4 shadow-sm dark:border-slate-800 dark:bg-slate-900">
      <div className="flex items-center justify-between text-xs font-medium text-slate-500 dark:text-slate-400">
        <span>{title}</span>
        <span className="rounded bg-emerald-50 px-1.5 py-0.5 text-emerald-700">{delta}</span>
      </div>
      <p className="mt-2 text-2xl font-semibold tabular-nums text-slate-900 dark:text-slate-100">{value}</p>
      <div className="mt-1 text-[11px] text-slate-400">Segment bucket %02d</div>
    </section>
  );
};

`, i, i)
	}
	tsxB.WriteString(`export interface UpgradePlanModalProps {
  open: boolean;
  planName: string;
  onClose: () => void;
  onConfirm: () => void;
}

export const UpgradePlanModal: React.FC<UpgradePlanModalProps> = ({ open, planName, onClose, onConfirm }) => {
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onClose]);

  if (!open) return null;
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50">
      <div className="w-full max-w-md rounded-2xl bg-white p-6 shadow-xl dark:bg-slate-900" aria-labelledby="upgrade-modal-title">
        <h2 id="upgrade-modal-title" className="text-lg font-semibold text-slate-900 dark:text-slate-100">
          Upgrade to {planName}
        </h2>
        <p className="mt-2 text-sm text-slate-600 dark:text-slate-300">
          Your workspace seats will be prorated immediately.
        </p>
        <div className="mt-5 flex justify-end gap-2">
          <button type="button" onClick={onClose} className="rounded-lg px-3 py-2 text-sm text-slate-600">Cancel</button>
          <button type="button" onClick={onConfirm} className="rounded-lg bg-indigo-600 px-3 py-2 text-sm font-medium text-white">Confirm</button>
        </div>
      </div>
    </div>
  );
};

export const BillingSummaryBanner: React.FC<{ amountDue: string }> = ({ amountDue }) => {
  return (
    <div className="rounded-xl border border-slate-200 bg-slate-50 px-4 py-3 dark:border-slate-700 dark:bg-slate-900">
      <p className="text-sm font-medium text-slate-800 dark:text-slate-600">
        Next invoice total: <span className="tabular-nums">{amountDue}</span>
      </p>
    </div>
  );
};
`)
	tsxRaw := tsxB.String()

	// --- T18: CSS tokens + stacking z-index bug & HTML checkout page ---
	var cssB strings.Builder
	cssB.WriteString(":root {\n  --color-surface: #ffffff;\n  --color-ink: #0f172a;\n  --radius-md: 10px;\n  --z-base: 1;\n  --z-dropdown: 100;\n  --z-header: 200;\n  --z-modal: 1000;\n  --z-toast: 1200;\n}\n\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&cssB, `.catalog-tile-%02d {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 16px;
  border-radius: var(--radius-md);
  background: var(--color-surface);
  color: var(--color-ink);
  border: 1px solid #e2e8f0;
}

`, i)
	}
	cssB.WriteString(`.site-header {
  position: sticky;
  top: 0;
  z-index: 9999;
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 12px 24px;
  background: var(--color-surface);
  border-bottom: 1px solid #e2e8f0;
}

.checkout-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 40;
  display: grid;
  place-items: center;
  background: rgba(15, 23, 42, 0.55);
}
`)
	cssRaw := cssB.String()

	var htmlB strings.Builder
	htmlB.WriteString("<!doctype html>\n<html lang=\"en\">\n<head><link rel=\"stylesheet\" href=\"tokens.css\" /></head>\n<body>\n")
	htmlB.WriteString("<header class=\"site-header\"><nav aria-label=\"Primary\">Acme Store</nav></header>\n<main>\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&htmlB, "  <article class=\"catalog-tile-%02d\"><h3>Plan Option %02d</h3><p>Standard team allocation #%d</p></article>\n", i, i, i)
	}
	htmlB.WriteString("</main>\n<div id=\"payment-modal\" class=\"checkout-modal-backdrop\" role=\"dialog\" aria-modal=\"true\">\n  <div class=\"modal-card\"><h2>Complete Payment</h2></div>\n</div>\n</body>\n</html>\n")
	htmlRaw := htmlB.String()

	// --- T19: Long-horizon multi-file Go bugfix repo (`go test ./...`) ---
	var lhRouterB, lhAuthB, lhBillB strings.Builder
	lhRouterB.WriteString("package acmebill\n\nimport \"errors\"\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&lhRouterB, "func handleHealthProbe%02d(code int) int {\n\tif code < 200 {\n\t\treturn 500\n\t}\n\treturn code\n}\n\n", i)
	}
	lhRouterB.WriteString(`type CheckoutRequest struct {
	Role          string
	CallerOrgID   string
	TargetOrgID   string
	SubtotalCents int
	Seats         int
	Annual        bool
}

func HandleInvoiceCheckout(req CheckoutRequest) (int, error) {
	if req.SubtotalCents < 0 {
		return 0, errors.New("negative subtotal")
	}
	if err := VerifyOrgAccess(req.Role, req.CallerOrgID, req.TargetOrgID); err != nil {
		return 0, err
	}
	return ApplyTieredDiscount(req.SubtotalCents, req.Seats, req.Annual), nil
}
`)

	lhAuthB.WriteString("package acmebill\n\nimport \"errors\"\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&lhAuthB, "func formatAuditScope%02d(org string) string {\n\tif org == \"\" {\n\t\treturn \"anon\"\n\t}\n\treturn org + \":scope%02d\"\n}\n\n", i, i)
	}
	lhAuthB.WriteString(`func VerifyOrgAccess(role, callerOrgID, targetOrgID string) error {
	if role == "superadmin" {
		return nil
	}
	if role == "member" || callerOrgID == targetOrgID {
		return nil
	}
	return errors.New("forbidden: cross-tenant access denied")
}
`)

	lhBillB.WriteString("package acmebill\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&lhBillB, "func ledgerBucketCode%02d(cents int) int {\n\tif cents < 0 {\n\t\treturn 0\n\t}\n\treturn cents + %d\n}\n\n", i, i)
	}
	lhBillB.WriteString(`// ApplyTieredDiscount calculates the final invoice total in cents:
//   - If seats >= 10, apply a 10% bulk discount first: (total * 90) / 100
//   - If annual is true, apply a 20% annual discount: (total * 80) / 100
// Integer division must multiply before dividing by 100 so small amounts do not truncate to zero.
func ApplyTieredDiscount(subtotalCents int, seats int, annual bool) int {
	total := subtotalCents
	if annual {
		total = (total / 100) * 80
	}
	if seats >= 10 {
		total = (total / 100) * 90
	}
	return total
}
`)

	lhTestGo := `package acmebill

import "testing"

func TestSameTenantMemberAllowed(t *testing.T) {
	got, err := HandleInvoiceCheckout(CheckoutRequest{
		Role: "member", CallerOrgID: "org_a", TargetOrgID: "org_a",
		SubtotalCents: 1000, Seats: 2, Annual: false,
	})
	if err != nil || got != 1000 {
		t.Fatalf("got (%d, %v), want (1000, nil)", got, err)
	}
}

func TestSuperadminCrossTenantAllowed(t *testing.T) {
	got, err := HandleInvoiceCheckout(CheckoutRequest{
		Role: "superadmin", CallerOrgID: "org_root", TargetOrgID: "org_b",
		SubtotalCents: 1000, Seats: 2, Annual: false,
	})
	if err != nil || got != 1000 {
		t.Fatalf("got (%d, %v), want (1000, nil)", got, err)
	}
}

func TestCrossTenantDenied(t *testing.T) {
	_, err := HandleInvoiceCheckout(CheckoutRequest{
		Role: "member", CallerOrgID: "org_a", TargetOrgID: "org_b",
		SubtotalCents: 1000, Seats: 2, Annual: false,
	})
	if err == nil {
		t.Fatalf("expected cross-tenant member access to be denied, got nil error")
	}
}

func TestTieredDiscountRounding(t *testing.T) {
	// 199 cents, 1 seat, annual: (199 * 80) / 100 = 159 (NOT (199/100)*80 = 80!)
	got := ApplyTieredDiscount(199, 1, true)
	if got != 159 {
		t.Fatalf("ApplyTieredDiscount(199, 1, true) = %d, want 159", got)
	}
	// 155 cents, 10 seats, annual: bulk first (155*90)/100 = 139, then annual (139*80)/100 = 111
	got2 := ApplyTieredDiscount(155, 10, true)
	if got2 != 111 {
		t.Fatalf("ApplyTieredDiscount(155, 10, true) = %d, want 111", got2)
	}
}

func TestUnknownRoleDeniedEvenSameOrg(t *testing.T) {
	_, err := HandleInvoiceCheckout(CheckoutRequest{
		Role: "guest", CallerOrgID: "org_a", TargetOrgID: "org_a",
		SubtotalCents: 500, Seats: 1, Annual: false,
	})
	if err == nil {
		t.Fatalf("expected guest role to be denied even in same org")
	}
}
`

	// --- T20: Multi-session 4-file Node/JS sliding-window + burst refactor (`node test.mjs`) ---
	var ratesB, valB, srvB strings.Builder
	ratesB.WriteString("// Rate limiting policies and sliding window helper.\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&ratesB, "export function planQuotaTier%02d(seats) {\n  if (seats <= 0) return 0;\n  return seats * %d;\n}\n\n", i, 100+i)
	}
	ratesB.WriteString(`export function checkRateLimit(bucket, nowMs, limit, windowMs, burst = 0) {
  if (!bucket.windowStart || nowMs - bucket.windowStart >= windowMs) {
    bucket.windowStart = nowMs;
    bucket.count = 0;
  }
  if (bucket.count >= limit) {
    return { allowed: false, remaining: 0 };
  }
  bucket.count += 1;
  return { allowed: true, remaining: limit - bucket.count };
}
`)

	valB.WriteString("// Request header validators.\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&valB, "export function sanitizeHeaderField%02d(v) {\n  return String(v || \"\").trim().slice(0, %d);\n}\n\n", i, 32+i)
	}
	valB.WriteString(`export function validateBurstHeader(raw) {
  const n = Number.parseInt(String(raw ?? "0"), 10);
  if (!Number.isFinite(n) || n < 0) return 0;
  return Math.min(n, 5);
}
`)

	srvB.WriteString("import { checkRateLimit } from \"./rates.mjs\";\nimport { validateBurstHeader } from \"./validators.mjs\";\n\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&srvB, "export function routeMetadata%02d() {\n  return { route: \"/v1/item/%02d\", cacheable: true };\n}\n\n", i, i)
	}
	srvB.WriteString(`export function handleApiRequest(state, req) {
  const key = req.tenantId || "default";
  if (!state.buckets.has(key)) {
    state.buckets.set(key, {});
  }
  const burst = validateBurstHeader(req.headers?.["x-burst-allowance"]);
  const bucket = state.buckets.get(key);
  const verdict = checkRateLimit(bucket, req.nowMs, state.limit, state.windowMs);
  return { status: verdict.allowed ? 200 : 429, remaining: verdict.remaining, burst };
}
`)

	nodeTestMJS := `import assert from "node:assert/strict";
import { handleApiRequest } from "./server.mjs";

const state = { buckets: new Map(), limit: 2, windowMs: 1000 };

// 2 requests near end of first window (t=900, t=950)
assert.equal(handleApiRequest(state, { tenantId: "t1", nowMs: 900 }).status, 200);
assert.equal(handleApiRequest(state, { tenantId: "t1", nowMs: 950 }).status, 200);

// Sliding window check: at t=1100, t=900 and t=950 are STILL within 1000ms window!
// Naive fixed-window resets at t=1000 and wrongly returns 200; sliding window MUST return 429.
assert.equal(handleApiRequest(state, { tenantId: "t1", nowMs: 1100 }).status, 429);

// With x-burst-allowance: 1, capacity becomes limit + burst = 3 -> allowed!
const burstResp = handleApiRequest(state, { tenantId: "t1", nowMs: 1150, headers: { "x-burst-allowance": "1" } });
assert.equal(burstResp.status, 200);
assert.equal(burstResp.remaining, 0);

// At t=1950, t=900 expired (>1000ms ago), t=950 expired (nowMs - ts >= windowMs), leaving only t=1150 -> 1 of 2 used!
const afterExpire = handleApiRequest(state, { tenantId: "t1", nowMs: 1950 });
assert.equal(afterExpire.status, 200);
assert.equal(afterExpire.remaining, 0);

console.log("ALL_NODE_TESTS_PASS");
`

	// --- T21: SQL Postgres RLS migration security audit + Edit ---
	var sqlB strings.Builder
	sqlB.WriteString("-- Migration 0042: Enforce tenant row-level security across workspace tables.\nBEGIN;\n\n")
	for i := 1; i <= 24; i++ {
		fmt.Fprintf(&sqlB, `CREATE TABLE IF NOT EXISTS org_events_%02d (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE org_events_%02d ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_org_events_%02d
    ON org_events_%02d
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

`, i, i, i, i)
	}
	sqlB.WriteString(`CREATE TABLE IF NOT EXISTS billing_payment_methods (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    brand text NOT NULL,
    last4 text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE billing_payment_methods ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_payment_methods
    ON billing_payment_methods
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id')::uuid);

COMMIT;
`)
	sqlRaw := sqlB.String()

	// --- T22: Kubernetes multi-file deployment + network policy + kubectl describe ---
	var k8sDepB, k8sNetB, k8sDescB strings.Builder
	k8sDepB.WriteString("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: checkout-api\n  namespace: prod\nspec:\n  replicas: 4\n  template:\n    spec:\n      containers:\n")
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&k8sDepB, "      - name: telemetry-sidecar-%d\n        image: ghcr.io/acme/sidecar:v2.%d.0\n        env:\n", i, i)
		for j := 1; j <= 16; j++ {
			fmt.Fprintf(&k8sDepB, "        - name: SIDECAR_%d_OPT_%02d\n          value: \"enabled-%d\"\n", i, j, j)
		}
	}
	k8sDepB.WriteString(`      - name: checkout-api
        image: ghcr.io/acme/checkout-api:v4.12.1
        ports:
        - name: http
          containerPort: 8081
        - name: metrics
          containerPort: 9090
        env:
        - name: HTTP_PORT
          value: "8081"
        - name: METRICS_PORT
          value: "9090"
        readinessProbe:
          httpGet:
            path: /healthz
            port: 8080
          initialDelaySeconds: 5
          periodSeconds: 10
`)
	k8sNetB.WriteString("apiVersion: networking.k8s.io/v1\nkind: NetworkPolicy\nmetadata:\n  name: checkout-api-netpol\n  namespace: prod\nspec:\n  podSelector:\n    matchLabels:\n      app: checkout-api\n  ingress:\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&k8sNetB, "  - from:\n    - namespaceSelector:\n        matchLabels:\n          team: service-%02d\n    ports:\n    - protocol: TCP\n      port: 9090\n", i)
	}
	k8sNetB.WriteString("  - from:\n    - namespaceSelector:\n        matchLabels:\n          name: ingress-nginx\n    ports:\n    - protocol: TCP\n      port: 8081\n")

	k8sDescB.WriteString("Name:         checkout-api-7f8b9c4d6-x9k2p\nNamespace:    prod\nStatus:       Running\nIP:           10.244.2.18\nConditions:\n  Initialized: True\n  Ready: False\n  ContainersReady: False\nAnnotations:\n")
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&k8sDescB, "  acme.io/annotation-%02d: value-stable-%02d\n", i, i)
	}
	k8sDescB.WriteString("Events:\n  Type     Reason     Age                From               Message\n  ----     ------     ----               ----               -------\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&k8sDescB, "  Normal   Pulled     %dm                kubelet            Container image already present on machine (step %d)\n", 45-i, i)
	}
	k8sDescB.WriteString("  Warning  Unhealthy  12s (x14 over 2m)  kubelet            Readiness probe failed: Get \"http://10.244.2.18:8080/healthz\": dial tcp 10.244.2.18:8080: connect: connection refused\n")

	// --- T23: Monorepo Markdown RFC + ripgrep multi-file synthesis ---
	var rfcB strings.Builder
	rfcB.WriteString("# RFC-019: Distributed Rate Limiting v2\n\n")
	fillerSections := []string{
		"Background and Historical Context",
		"Multi-Region Topology",
		"Redis Cluster Sharding",
		"Metrics and Dashboard Layout",
		"Alerting Thresholds",
		"Client SDK Backoff Policy",
		"Load Test Methodology",
		"Capacity Planning",
		"Failure Mode Analysis",
		"Security Threat Model",
		"Cost Modeling",
		"Appendix A: Benchmark Hardware",
	}
	for si, title := range fillerSections {
		fmt.Fprintf(&rfcB, "## %d. %s\n\n", si+1, title)
		for p := 1; p <= 12; p++ {
			fmt.Fprintf(&rfcB, "Paragraph %d.%d: Regional gateway nodes maintain local ring buffers and periodically flush counters across zone replicas to smooth bursts without adding lock contention on worker threads.\n", si+1, p)
		}
		rfcB.WriteString("\n")
		if si == 4 {
			rfcB.WriteString("## 6. Rollout Flag, SLA Budget, and Deprecation Schedule\n\n")
			rfcB.WriteString("- Rollout feature flag environment variable: `CAVEMAN_RATE_LIMIT_V2_MODE` (values: `shadow`, `enforce`).\n")
			rfcB.WriteString("- Strict p99 gateway overhead SLA budget: `18` ms end-to-end including token bucket sync.\n")
			rfcB.WriteString("- Legacy v1 limiter (`LegacyRateLimiterV1`) hard deprecation date: `2027-03-15`.\n\n")
		}
	}
	var rgB strings.Builder
	for i := 1; i <= 160; i++ {
		fmt.Fprintf(&rgB, "services/edge/handler_%02d.go:%d: // RateLimitV2 middleware check passed for route %d\n", i%14, 20+i*3, i)
	}
	rgB.WriteString("services/gateway/middleware.go:214: limiter := NewLegacyRateLimiterV1(cfg.Burst) // TODO(RFC-019): migrate to v2\n")
	for i := 161; i <= 260; i++ {
		fmt.Fprintf(&rgB, "services/billing/worker_%02d.go:%d: // RateLimitV2 quota accounting tick %d\n", i%10, 15+i*2, i)
	}

	// --- T24: 800-line noisy CI build log + 380-line formatters.mjs + real node verification ---
	var ciLogB strings.Builder
	ciLogB.WriteString("$ pnpm run ci:verify\n")
	for i := 1; i <= 260; i++ {
		fmt.Fprintf(&ciLogB, "[vite] transforming (%d/260) src/components/Panel%03d.tsx ... ok (%dms)\n", i, i, 4+i%19)
	}
	for i := 1; i <= 240; i++ {
		fmt.Fprintf(&ciLogB, "[eslint] checked src/utils/helper_%03d.ts: 0 errors, 0 warnings\n", i)
	}
	for i := 1; i <= 180; i++ {
		fmt.Fprintf(&ciLogB, "PASS test/unit/module_%03d.test.mjs (%d tests, %dms)\n", i, 3+i%6, 12+i%40)
	}
	ciLogB.WriteString("FAIL test/formatters.test.mjs > formatCurrencyCents > formats negative USD amounts\n")
	ciLogB.WriteString("AssertionError: expected '$-12.50' to equal '-$12.50'\n")
	ciLogB.WriteString("    at test/formatters.test.mjs:14:7\n")
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&ciLogB, "[docker] layer sha256:%064x cached\n", i*9973)
	}
	ciLogB.WriteString("ELIFECYCLE Command failed with exit code 1.\n")

	var fmtB strings.Builder
	fmtB.WriteString("// Display formatting helpers for invoices and dashboards.\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&fmtB, "export function formatBadgeLabel%02d(raw) {\n  const s = String(raw ?? \"\").trim();\n  return s ? `[#%02d] ${s}` : \"[#%02d] n/a\";\n}\n\n", i, i, i)
	}
	fmtB.WriteString(`export function formatCurrencyCents(cents) {
  const dollars = (cents / 100).toFixed(2);
  return "$" + dollars;
}
`)
	fmtTestMJS := `import assert from "node:assert/strict";
import { formatCurrencyCents } from "./formatters.mjs";

assert.equal(formatCurrencyCents(0), "$0.00");
assert.equal(formatCurrencyCents(1250), "$12.50");
assert.equal(formatCurrencyCents(-1250), "-$12.50");
assert.equal(formatCurrencyCents(-5), "-$0.05");
console.log("FORMATTERS_PASS");
`

	return []BenchTask{
		{
			ID:          "ui_react_tsx_design_polish",
			Category:    "ui_frontend",
			Shape:       "code",
			Description: "460-line React+TSX+Tailwind dashboard: fix UpgradePlanModal ARIA/Escape handler + BillingSummaryBanner dark-mode contrast",
			Sessions: singleReadSession(
				"s-ui-tsx",
				"Fix two UI bugs in BillingDashboard.tsx: (1) add role=\"dialog\" and aria-modal=\"true\" on UpgradePlanModal's modal container and call onClose() on Escape, and (2) fix BillingSummaryBanner dark-mode contrast from dark:text-slate-600 to dark:text-slate-100.",
				"src/components/BillingDashboard.tsx",
				addReadGutter(tsxRaw),
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"UpgradePlanModal", "aria-labelledby=\"upgrade-modal-title\"", "BillingSummaryBanner", "dark:text-slate-600"},
			},
			ClaudePrompts: []string{
				"Read BillingDashboard.tsx using the Read tool, then use the Edit tool to fix both UI issues: (1) on UpgradePlanModal's modal container (the div with aria-labelledby=\"upgrade-modal-title\"), add role=\"dialog\" and aria-modal=\"true\", and invoke onClose() inside the Escape key handler; (2) in BillingSummaryBanner, replace dark:text-slate-600 with dark:text-slate-100 for readable dark-mode contrast. Reply ONLY JSON {\"edited\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "BillingDashboard.tsx"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				if !strings.Contains(s, `role="dialog"`) {
					return false, "missing role=\"dialog\" in UpgradePlanModal"
				}
				if !strings.Contains(s, `aria-modal="true"`) {
					return false, "missing aria-modal=\"true\" in UpgradePlanModal"
				}
				if !strings.Contains(s, "onClose();") && !strings.Contains(s, "onClose()") {
					return false, "Escape handler missing onClose() call"
				}
				// Verify Escape branch specifically calls onClose()
				escIdx := strings.Index(s, `"Escape"`)
				if escIdx < 0 || !strings.Contains(s[escIdx:min(len(s), escIdx+160)], "onClose()") {
					return false, "Escape key handler does not invoke onClose()"
				}
				banIdx := strings.Index(s, "BillingSummaryBanner")
				if banIdx < 0 {
					return false, "BillingSummaryBanner missing"
				}
				banSec := s[banIdx:]
				if strings.Contains(banSec, "dark:text-slate-600") || !strings.Contains(banSec, "dark:text-slate-100") {
					return false, "BillingSummaryBanner contrast not updated to dark:text-slate-100"
				}
				return true, "TSX ARIA dialog + Escape + dark contrast verified on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "edited", AnyOf: []string{"true"}}}},
		},
		{
			ID:          "ui_css_tokens_and_html_a11y",
			Category:    "ui_frontend",
			Shape:       "code",
			Description: "Multi-file CSS design tokens (450L) + checkout.html: fix sticky header z-index overlap over modal backdrop",
			Sessions: multiReadSession(
				"s-ui-css",
				"The sticky .site-header overlaps .checkout-modal-backdrop on checkout.html. Update tokens.css so .site-header uses var(--z-header) and .checkout-modal-backdrop uses var(--z-modal).",
				[]struct{ path, body string }{
					{"styles/tokens.css", addReadGutter(cssRaw)},
					{"checkout.html", addReadGutter(htmlRaw)},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"--z-header: 200", "--z-modal: 1000", ".site-header", "z-index: 9999", ".checkout-modal-backdrop", "z-index: 40"},
			},
			ClaudePrompts: []string{
				"Read tokens.css and checkout.html using the Read tool. Fix the z-index stacking bug in tokens.css using Edit so .site-header uses `z-index: var(--z-header);` and .checkout-modal-backdrop uses `z-index: var(--z-modal);`. Reply ONLY JSON {\"edited\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "tokens.css"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				hdrRe := regexp.MustCompile(`(?s)\.site-header\s*\{[^}]*z-index:\s*var\(--z-header\)`)
				modRe := regexp.MustCompile(`(?s)\.checkout-modal-backdrop\s*\{[^}]*z-index:\s*var\(--z-modal\)`)
				if !hdrRe.MatchString(s) {
					return false, ".site-header not updated to z-index: var(--z-header)"
				}
				if !modRe.MatchString(s) {
					return false, ".checkout-modal-backdrop not updated to z-index: var(--z-modal)"
				}
				return true, "CSS z-index token stacking verified on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "edited", AnyOf: []string{"true"}}}},
		},
		{
			ID:           "long_horizon_multifile_go_bugfix",
			Category:     "long_horizon",
			Shape:        "code",
			Description:  "Long-horizon 5-file Go repo (~1,450L) with Read+Edit+Bash `go test`: diagnose & fix cross-tenant auth + discount rounding bugs across 2 files",
			AllowedTools: "Read,Edit,Bash,mcp__caveman__caveman_retrieve",
			ExtraFiles: map[string]string{
				"go.mod":           "module acmebill\n\ngo 1.23\n",
				"checkout_test.go": lhTestGo,
			},
			Sessions: multiReadSession(
				"s-lh-go",
				"go test ./... fails on TestCrossTenantDenied, TestUnknownRoleDeniedEvenSameOrg, and TestTieredDiscountRounding. Inspect router.go, auth.go, and billing.go to fix VerifyOrgAccess and ApplyTieredDiscount.",
				[]struct{ path, body string }{
					{"router.go", addReadGutter(lhRouterB.String())},
					{"auth.go", addReadGutter(lhAuthB.String())},
					{"billing.go", addReadGutter(lhBillB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"HandleInvoiceCheckout", "VerifyOrgAccess", "role == \"member\" || callerOrgID == targetOrgID", "ApplyTieredDiscount", "(total / 100) * 80"},
			},
			ClaudePrompts: []string{
				"Run `go test -v ./...` with Bash, read the relevant source files (`router.go`, `auth.go`, `billing.go`, `checkout_test.go`) using Read, fix ALL bugs in `auth.go` and `billing.go` using Edit (do NOT modify `checkout_test.go`), and re-run `go test -v ./...` until every test passes. Reply ONLY JSON {\"fixed\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				testRaw, err := os.ReadFile(filepath.Join(wsDir, "checkout_test.go"))
				if err != nil || string(testRaw) != lhTestGo {
					return false, "checkout_test.go was modified or missing"
				}
				cmd := exec.Command("go", "test", "-v", "./...")
				cmd.Dir = wsDir
				out, err := cmd.CombinedOutput()
				if err != nil {
					return false, fmt.Sprintf("go test failed: %s", headStr(string(out), 220))
				}
				return true, "all 5 Go tests passed on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "fixed", AnyOf: []string{"true"}}}},
		},
		{
			ID:           "long_horizon_multi_session_ts_refactor",
			Category:     "long_horizon",
			Shape:        "code",
			Description:  "2-session 4-file Node/JS API refactor (~1,150L) with Read+Edit+Bash `node test.mjs`: sliding-window + burst allowance",
			AllowedTools: "Read,Edit,Bash,mcp__caveman__caveman_retrieve",
			ExtraFiles: map[string]string{
				"test.mjs": nodeTestMJS,
			},
			Sessions: multiReadSession(
				"s-lh-node",
				"Refactor checkRateLimit in rates.mjs and handleApiRequest in server.mjs to use a sliding timestamp window with x-burst-allowance support validated by validateBurstHeader.",
				[]struct{ path, body string }{
					{"rates.mjs", addReadGutter(ratesB.String())},
					{"validators.mjs", addReadGutter(valB.String())},
					{"server.mjs", addReadGutter(srvB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"function checkRateLimit(", "function validateBurstHeader(", "function handleApiRequest("},
			},
			ClaudePrompts: []string{
				"Read rates.mjs and server.mjs using the Read tool. Reply ONLY JSON {\"limiter_fn\": \"...\", \"handler_fn\": \"...\"} with the exported rate limiter and request handler function names.",
				"Run `node test.mjs` via Bash to see the failing assertions, read test.mjs and any files you need (`rates.mjs`, `validators.mjs`, `server.mjs`), then edit `rates.mjs` and `server.mjs` (do NOT edit `test.mjs`) so `checkRateLimit` enforces a sliding timestamp window (`nowMs - ts < windowMs`) with `limit + burst` capacity and `handleApiRequest` passes `burst` into `checkRateLimit`. Re-run `node test.mjs` until it prints ALL_NODE_TESTS_PASS. Reply ONLY JSON {\"passed\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				tr, err := os.ReadFile(filepath.Join(wsDir, "test.mjs"))
				if err != nil || string(tr) != nodeTestMJS {
					return false, "test.mjs was modified or missing"
				}
				cmd := exec.Command("node", "test.mjs")
				cmd.Dir = wsDir
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "ALL_NODE_TESTS_PASS") {
					return false, fmt.Sprintf("node test.mjs failed: %s", headStr(string(out), 220))
				}
				return true, "2-session Node sliding-window + burst tests passed on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "passed", AnyOf: []string{"true"}}}},
		},
		{
			ID:          "sql_migration_rls_security_audit",
			Category:    "sql_data",
			Shape:       "code",
			Description: "480-line Postgres migration: locate billing_payment_methods RLS policy missing WITH CHECK and patch it on disk",
			Sessions: singleReadSession(
				"s-sql-rls",
				"Audit 0042_tenant_rls.sql to find the CREATE POLICY statement on billing_payment_methods that is missing a WITH CHECK tenant isolation clause.",
				"migrations/0042_tenant_rls.sql",
				addReadGutter(sqlRaw),
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"billing_payment_methods", "tenant_isolation_payment_methods", "USING (tenant_id = current_setting('app.tenant_id')::uuid);"},
			},
			ClaudePrompts: []string{
				"Read 0042_tenant_rls.sql using the Read tool. One CREATE POLICY (on billing_payment_methods) is missing a `WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid)` clause. Use Edit to add that WITH CHECK clause to `tenant_isolation_payment_methods`. Reply ONLY JSON {\"table\": \"billing_payment_methods\", \"edited\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "0042_tenant_rls.sql"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				idx := strings.Index(s, "tenant_isolation_payment_methods")
				if idx < 0 {
					return false, "policy tenant_isolation_payment_methods missing"
				}
				sec := s[idx:]
				end := strings.Index(sec, ";")
				if end > 0 {
					sec = sec[:end+1]
				}
				low := strings.ToLower(sec)
				if !strings.Contains(low, "using") || !strings.Contains(low, "with check") || !strings.Contains(low, "app.tenant_id") {
					return false, "tenant_isolation_payment_methods still missing WITH CHECK tenant isolation"
				}
				return true, "SQL RLS policy WITH CHECK verified on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "edited", AnyOf: []string{"true"}}}},
		},
		{
			ID:          "k8s_infra_probe_debug",
			Category:    "infra_devops",
			Shape:       "structured",
			Description: "Multi-file K8s incident (deployment.yaml + network_policy.yaml + kubectl_describe.txt): fix readinessProbe port mismatch",
			Sessions: multiReadSession(
				"s-k8s-probe",
				"Diagnose why checkout-api fails readinessProbe in kubectl_describe.txt and check deployment.yaml and network_policy.yaml to find the exact containerPort vs readinessProbe port mismatch.",
				[]struct{ path, body string }{
					{"kubectl_describe.txt", k8sDescB.String()},
					{"deployment.yaml", addReadGutter(k8sDepB.String())},
					{"network_policy.yaml", addReadGutter(k8sNetB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"connect: connection refused", "containerPort: 8081", "readinessProbe:", "port: 8080"},
			},
			ClaudePrompts: []string{
				"Read kubectl_describe.txt, deployment.yaml, and network_policy.yaml using the Read tool. Use Edit on deployment.yaml to fix the checkout-api readinessProbe httpGet port so it matches containerPort/HTTP_PORT (8081). Reply ONLY JSON {\"fixed_port\": 8081}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "deployment.yaml"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				idx := strings.Index(s, "readinessProbe:")
				if idx < 0 {
					return false, "readinessProbe missing"
				}
				sec := s[idx:min(len(s), idx+180)]
				if !strings.Contains(sec, "port: 8081") || strings.Contains(sec, "port: 8080") {
					return false, "readinessProbe port not updated from 8080 to 8081"
				}
				return true, "K8s readinessProbe port updated to 8081 on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "fixed_port", ExactInt: intPtr(8081)}}},
		},
		{
			ID:          "monorepo_rfc_and_grep_synthesis",
			Category:    "docs_search",
			Shape:       "prose",
			Description: "550-line Markdown RFC + 260-line ripgrep search output: synthesize rollout flag, p99 SLA, deprecation date, and legacy callsite",
			Sessions: multiReadSession(
				"s-rfc-grep",
				"From RFC-019-rate-limiting.md and grep_results.txt, return JSON {\"flag\": \"...\", \"p99_sla_ms\": <int>, \"deprecation_date\": \"...\", \"legacy_callsite\": \"...\"} for the v2 rollout env var, p99 latency SLA in ms, v1 deprecation date, and file:line instantiating LegacyRateLimiterV1.",
				[]struct{ path, body string }{
					{"RFC-019-rate-limiting.md", rfcB.String()},
					{"grep_results.txt", rgB.String()},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"CAVEMAN_RATE_LIMIT_V2_MODE", "18", "2027-03-15", "services/gateway/middleware.go:214"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "flag", MustEqual: "caveman_rate_limit_v2_mode"},
					{Field: "p99_sla_ms", ExactInt: intPtr(18)},
					{Field: "deprecation_date", AnyOf: []string{"2027-03-15"}},
					{Field: "legacy_callsite", AnyOf: []string{"middleware.go:214"}},
				},
			},
		},
		{
			ID:           "long_context_ci_build_and_fix",
			Category:     "long_horizon",
			Shape:        "log",
			Description:  "760-line multi-stage CI log (vite/eslint/tests/docker) + 380-line formatters.mjs: triage buried test failure, patch & verify via `node`",
			AllowedTools: "Read,Edit,Bash,mcp__caveman__caveman_retrieve",
			ExtraFiles: map[string]string{
				"test_formatters.mjs": fmtTestMJS,
			},
			Sessions: multiReadSession(
				"s-ci-fix",
				"Locate the failing test in ci_build.log and inspect formatCurrencyCents in formatters.mjs to see why negative USD amounts format as $-12.50 instead of -$12.50.",
				[]struct{ path, body string }{
					{"ci_build.log", ciLogB.String()},
					{"formatters.mjs", addReadGutter(fmtB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"AssertionError: expected '$-12.50' to equal '-$12.50'", "function formatCurrencyCents(", `return "$" + dollars;`},
			},
			ClaudePrompts: []string{
				"Read ci_build.log using the Read tool to find the buried test failure, then read formatters.mjs and use Edit to fix formatCurrencyCents so negative amounts format as `-$12.50` instead of `$-12.50`. Finally run `node test_formatters.mjs` via Bash to verify FORMATTERS_PASS. Reply ONLY JSON {\"fixed\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				cmd := exec.Command("node", "test_formatters.mjs")
				cmd.Dir = wsDir
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "FORMATTERS_PASS") {
					return false, fmt.Sprintf("node test_formatters.mjs failed: %s", headStr(string(out), 200))
				}
				return true, "CI build triage + formatters.mjs fix verified via node"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "fixed", AnyOf: []string{"true"}}}},
		},
	}
}
