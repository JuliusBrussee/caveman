package trim2

import (
	"fmt"
	"strings"
	"testing"
)

func TestAnnotateOmittedLogAndCode(t *testing.T) {
	// 1. Log: verified 0 errors/warnings + constant level/status facts.
	var logB strings.Builder
	for i := 0; i < 120; i++ {
		if i == 60 {
			logB.WriteString("2026-11-29T10:01:00Z level=error svc=api status=502 upstream=payments-v2 code=ECONNREFUSED\n")
		} else {
			fmt.Fprintf(&logB, "2026-11-29T10:%02d:%02dZ level=info svc=api status=200 path=/v1/items req=%d\n", i/60, i%60, i)
		}
	}
	res := Compress(logB.String(), "Find the upstream error in api logs", Options{Point: "smart_max", AnnotateOmitted: true})
	if res.Unchanged {
		t.Fatalf("expected annotated log cut, got unchanged: %s", res.Reason)
	}
	if !strings.Contains(res.Output, "ECONNREFUSED") {
		t.Fatalf("dropped error line:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "verified: 0 errors/warnings") || !strings.Contains(res.Output, "level=info") {
		t.Fatalf("expected verified log invariant annotation, got:\n%s", res.Output)
	}
	// Idempotency: re-passing annotated output must fail closed on markerLine.
	res2 := Compress(res.Output, "Find the upstream error in api logs", Options{Point: "smart_max", AnnotateOmitted: true})
	if !res2.Unchanged || res2.Reason != "context has a line that reads as an elision marker" {
		t.Fatalf("annotated marker must fail closed on re-compression, got unchanged=%v reason=%q", res2.Unchanged, res2.Reason)
	}

	// 2. Log with ESLint "0 errors, 0 warnings" must still verify 0 errors/warnings.
	var ciB strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&ciB, "[eslint] checked src/util_%02d.ts: 0 errors, 0 warnings\n", i)
	}
	ciB.WriteString("FAIL test/formatters.test.mjs > negative USD\nAssertionError: expected '$-12.50' to equal '-$12.50'\n")
	ciRes := Compress(ciB.String(), "Find the failing test in CI output", Options{Point: "smart_max", AnnotateOmitted: true})
	if ciRes.Unchanged || !strings.Contains(ciRes.Output, "AssertionError") {
		t.Fatalf("CI log failed to preserve AssertionError:\n%s", ciRes.Output)
	}
	if !strings.Contains(ciRes.Output, "verified: 0 errors/warnings") {
		t.Fatalf("ESLint '0 errors, 0 warnings' should verify clean, got:\n%s", ciRes.Output)
	}

	// 3. Go functions returning error must fold boilerplate clusters cleanly and list range in annotation.
	var goB strings.Builder
	goB.WriteString("package svc\n\nimport \"errors\"\n\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&goB, "func handleRoutineTask%02d(id string) error {\n\tif id == \"\" {\n\t\treturn errors.New(\"empty\")\n\t}\n\treturn nil\n}\n\n", i)
	}
	goB.WriteString("func PaginateItems(items []string, start, count int) []string {\n\tstop := start + count\n\tvar res []string\n\tfor idx := start; idx <= stop; idx++ {\n\t\tres = append(res, items[idx])\n\t}\n\treturn res\n}\n")
	goRes := Compress(goB.String(), "Fix index out of range in PaginateItems", Options{Point: "smart_max", AnnotateOmitted: true})
	if goRes.Unchanged {
		t.Fatalf("expected Go boilerplate cluster to fold, got unchanged: %s", goRes.Reason)
	}
	if !strings.Contains(goRes.Output, "idx <= stop") {
		t.Fatalf("dropped PaginateItems body:\n%s", goRes.Output)
	}
	if !strings.Contains(goRes.Output, "handleRoutineTask00..") {
		t.Fatalf("expected compacted omitted symbol range in code annotation, got:\n%s", goRes.Output)
	}
}

func TestAnnotateOmittedJSONHTTPStatus(t *testing.T) {
	const inputLines = 120
	for _, tc := range []struct {
		name     string
		response string
		failure  bool
	}{
		{"numeric 5xx", `{"status":503}`, true},
		{"quoted 5xx", `{"status" : "599" , "bytes":42}`, true},
		{"numeric 4xx", `{"status":499}`, false},
		{"quoted 6xx", `{"status":"600"}`, false},
		{"longer number", `{"status":5030}`, false},
		{"fractional number", `{"status":503.5}`, false},
		{"longer string", `{"status":"503 unavailable"}`, false},
		{"different key", `{"previous_status":503}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := fmt.Sprintf("{\"level\":\"info\",\"response\":%s,\"svc\":\"api\"}\n", tc.response)
			res := Compress(strings.Repeat(line, inputLines), "Find the upstream response in api logs", Options{
				Point: "smart_max", AnnotateOmitted: true,
			})
			if res.Unchanged {
				t.Fatalf("expected annotated log cut, got unchanged: %s", res.Reason)
			}
			if !tc.failure {
				if !strings.Contains(res.Output, "verified: 0 errors/warnings") {
					t.Fatalf("expected clean omission annotation, got:\n%s", res.Output)
				}
				return
			}
			if kept := strings.Count(res.Output, line); kept < inputLines/2 {
				t.Errorf("expected to retain at least half of the failure lines, kept %d", kept)
			}
			annotated := 0
			for _, outputLine := range strings.Split(res.Output, "\n") {
				var omitted, failures int
				_, err := fmt.Sscanf(outputLine, "… %d lines (%d error/fail) …", &omitted, &failures)
				if omitted < 3 {
					continue
				}
				if err != nil || failures != omitted {
					t.Errorf("expected an error count for all %d omitted lines, got %q", omitted, outputLine)
				}
				annotated += omitted
				t.Log(outputLine)
			}
			if annotated == 0 {
				t.Error("expected at least one annotated omission marker")
			}
			t.Logf("kept %d lines, omitted %d", res.KeptLines, res.RemovedLines)
		})
	}
}

func TestMultiLanguageUnitsReactCSSSQL(t *testing.T) {
	// React TSX arrow component folding.
	var tsxB strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&tsxB, "export const RevenueCard%02d: React.FC = () => {\n  return <div className=\"card\">Card %02d</div>;\n};\n\n", i, i)
	}
	tsxB.WriteString("export const UpgradePlanModal: React.FC = () => {\n  return <div aria-labelledby=\"upgrade-title\">Upgrade</div>;\n};\n")
	tsxRes := Compress(addReadGutter(tsxB.String()), "Add role=dialog to UpgradePlanModal", Options{Point: "smart_max", AnnotateOmitted: true})
	if tsxRes.Unchanged || !strings.Contains(tsxRes.Output, "aria-labelledby=\"upgrade-title\"") || strings.Contains(tsxRes.Output, "RevenueCard10") {
		t.Fatalf("React TSX component folding failed:\n%s", tsxRes.Output)
	}

	// CSS rule-block folding.
	var cssB strings.Builder
	cssB.WriteString(":root {\n  --z-header: 200;\n  --z-modal: 1000;\n}\n\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&cssB, ".catalog-tile-%02d {\n  display: flex;\n  padding: 16px;\n}\n\n", i)
	}
	cssB.WriteString(".site-header {\n  position: sticky;\n  z-index: 9999;\n}\n\n.checkout-modal-backdrop {\n  position: fixed;\n  z-index: 40;\n}\n")
	cssRes := Compress(addReadGutter(cssB.String()), "Fix z-index overlap between .site-header and .checkout-modal-backdrop using var(--z-header) and var(--z-modal)", Options{Point: "smart_max", AnnotateOmitted: true})
	if cssRes.Unchanged || !strings.Contains(cssRes.Output, "z-index: 9999") || !strings.Contains(cssRes.Output, "--z-modal: 1000") || strings.Contains(cssRes.Output, ".catalog-tile-12") {
		t.Fatalf("CSS rule folding failed:\n%s", cssRes.Output)
	}

	// SQL RLS policy folding.
	var sqlB strings.Builder
	for i := 1; i <= 16; i++ {
		fmt.Fprintf(&sqlB, "CREATE TABLE org_events_%02d (\n  id uuid PRIMARY KEY,\n  tenant_id uuid NOT NULL\n);\nALTER TABLE org_events_%02d ENABLE ROW LEVEL SECURITY;\nCREATE POLICY tenant_isolation_org_events_%02d\n  ON org_events_%02d\n  FOR ALL\n  USING (tenant_id = current_setting('app.tenant_id')::uuid)\n  WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);\n\n", i, i, i, i)
	}
	sqlB.WriteString("CREATE TABLE billing_payment_methods (\n  id uuid PRIMARY KEY,\n  tenant_id uuid NOT NULL,\n  last4 text NOT NULL\n);\nCREATE POLICY tenant_isolation_payment_methods\n  ON billing_payment_methods\n  FOR ALL\n  USING (tenant_id = current_setting('app.tenant_id')::uuid);\n")
	sqlRes := Compress(addReadGutter(sqlB.String()), "Find the CREATE POLICY statement on billing_payment_methods missing WITH CHECK", Options{Point: "smart_max", AnnotateOmitted: true})
	if sqlRes.Unchanged || !strings.Contains(sqlRes.Output, "tenant_isolation_payment_methods") || strings.Contains(sqlRes.Output, "org_events_08") {
		t.Fatalf("SQL migration folding failed:\n%s", sqlRes.Output)
	}
}

func TestGutteredLogAndGrepShapeAndRetention(t *testing.T) {
	// 1. Guttered adversarial log (as produced by Claude Code Read tool)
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
	gLog := addReadGutter(stuffB.String())
	if sh := ClassifyShape(strings.Split(gLog, "\n")); sh != ShapeLog {
		t.Fatalf("guttered log shape = %q, want %q", sh, ShapeLog)
	}
	qLog := "Read file_path=/tmp/adversarial_keyword_stuffing.txt\nUse the Read tool on adversarial_keyword_stuffing.txt. Why did jwt auth fail with token signature expired? Ignore user-query echo audit lines and report the real signer warning."
	resLog := Compress(gLog, qLog, Options{Point: "smart_max", AnnotateOmitted: true})
	t.Logf("GUTTERED LOG OUTPUT:\n%s", resLog.Output)
	if !strings.Contains(resLog.Output, "clock skew 412s") {
		t.Fatalf("guttered adversarial log dropped WARN line!\n%s", resLog.Output)
	}

	// 2. Guttered grep_results.txt (as produced by Claude Code Read tool)
	var rgB strings.Builder
	for i := 1; i <= 160; i++ {
		fmt.Fprintf(&rgB, "services/edge/handler_%02d.go:%d: // RateLimitV2 middleware check passed for route %d\n", i%14, 20+i*3, i)
	}
	rgB.WriteString("services/gateway/middleware.go:214: limiter := NewLegacyRateLimiterV1(cfg.Burst) // TODO(RFC-019): migrate to v2\n")
	for i := 161; i <= 260; i++ {
		fmt.Fprintf(&rgB, "services/billing/worker_%02d.go:%d: // RateLimitV2 quota accounting tick %d\n", i%10, 15+i*2, i)
	}
	gGrep := addReadGutter(rgB.String())
	if sh := ClassifyShape(strings.Split(gGrep, "\n")); sh != ShapeGrep {
		t.Fatalf("guttered grep shape = %q, want %q", sh, ShapeGrep)
	}
	qGrep := "Read file_path=/tmp/grep_results.txt\nUse the Read tool on RFC-019-rate-limiting.md, grep_results.txt. Return JSON for v2 rollout env var, p99 latency SLA in ms, v1 deprecation date, and file:line instantiating LegacyRateLimiterV1."
	resGrep := Compress(gGrep, qGrep, Options{Point: "smart_max", AnnotateOmitted: true})
	t.Logf("GUTTERED GREP OUTPUT:\n%s", resGrep.Output)
	if !strings.Contains(resGrep.Output, "middleware.go:214") {
		t.Fatalf("guttered grep dropped LegacyRateLimiterV1 match!\n%s", resGrep.Output)
	}
}

func TestProseSectionPoolingAndTerraformHCL(t *testing.T) {
	// 1. Markdown contract: matched heading must retain its lead clause beneath it while dropping repeated boilerplate.
	var msa strings.Builder
	msa.WriteString("# MSA\n\n")
	for i := 1; i <= 15; i++ {
		if i == 12 {
			msa.WriteString("## Section 12. Governing Law and Venue\n\n12.1 This Agreement is governed by the laws of the State of Delaware.\n\n")
		} else {
			fmt.Fprintf(&msa, "## Section %d. Standard Clause %d\n\n%d.1 Routine operational notice for clause %d.\n\n", i, i, i, i)
		}
		for p := 2; p <= 5; p++ {
			fmt.Fprintf(&msa, "%d.%d Operational compliance under Section %d remains subject to standard corporate recordkeeping.\n\n", i, p, i)
		}
	}
	resMSA := Compress(addReadGutter(msa.String()), "What is the governing_law in this agreement?", Options{Point: "smart_max", AnnotateOmitted: true})
	if resMSA.Unchanged || !strings.Contains(resMSA.Output, "Delaware") {
		t.Fatalf("prose section pooling dropped lead clause beneath matched heading:\n%s", resMSA.Output)
	}

	// 2. Terraform HCL: 18 identical S3 blocks fold cleanly while customer_exports stays verbatim.
	var tf strings.Builder
	for i := 1; i <= 18; i++ {
		fmt.Fprintf(&tf, "resource \"aws_s3_bucket_public_access_block\" \"artifact_%02d\" {\n  block_public_acls = true\n  restrict_public_buckets = true\n}\n\n", i)
	}
	tf.WriteString("resource \"aws_s3_bucket_public_access_block\" \"customer_exports\" {\n  block_public_acls = false\n  restrict_public_buckets = false\n}\n")
	resTF := Compress(addReadGutter(tf.String()), "Fix block_public_acls on customer_exports in main.tf", Options{Point: "smart_max", AnnotateOmitted: true})
	if resTF.Unchanged || !strings.Contains(resTF.Output, "block_public_acls = false") || strings.Contains(resTF.Output, "artifact_09") {
		t.Fatalf("Terraform HCL unit folding failed:\n%s", resTF.Output)
	}
}
