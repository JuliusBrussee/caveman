package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// buildUniversalWorkloadTasks adds Tasks 25-32 expanding coverage across
// systems SWE (Rust), platform DevSecOps (OpenAPI 3.1 + Terraform HCL),
// long-horizon multi-file Python package development, plus real-world non-SWE
// knowledge work: legal MSA redlining, finance GL reconciliation + board memo,
// SecOps CloudTrail + Slack postmortem, PM/Support Zendesk + roadmap triage,
// and Data Science A/B testing script + experiment metrics TSV analysis.
func buildUniversalWorkloadTasks() []BenchTask {
	// --- T25: Rust systems SWE (checked arithmetic + async mutex safety) ---
	var rustB strings.Builder
	rustB.WriteString("use std::collections::HashMap;\nuse std::sync::Mutex;\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&rustB, `pub fn compute_shard_weight_%02d(base: u64, replicas: u64) -> u64 {
    if replicas == 0 {
        return base;
    }
    base.saturating_add(replicas * %d)
}

`, i, i+3)
	}
	rustB.WriteString(`pub struct CreditLedger {
    balances: Mutex<HashMap<String, u64>>,
}

impl CreditLedger {
    pub fn new() -> Self {
        Self { balances: Mutex::new(HashMap::new()) }
    }

    // Bug: plain subtraction panics with integer underflow in debug builds (or wraps in release)
    // when amount > current balance. Must use checked_sub and return Err("insufficient_credits").
    pub fn drain_credits(&self, tenant: &str, amount: u64) -> Result<u64, &'static str> {
        let mut map = self.balances.lock().map_err(|_| "lock_poisoned")?;
        let bal = map.get(tenant).copied().unwrap_or(0);
        let next = bal - amount;
        map.insert(tenant.to_string(), next);
        Ok(next)
    }
}
`)

	// --- T26: OpenAPI 3.1 + Terraform HCL S3 public access security fix ---
	var oasB strings.Builder
	oasB.WriteString("openapi: 3.1.0\ninfo:\n  title: Acme Platform API\n  version: 2.8.0\npaths:\n")
	for i := 1; i <= 26; i++ {
		fmt.Fprintf(&oasB, `  /v2/catalog/item-%02d:
    get:
      summary: Fetch catalog item %02d
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                type: object
                properties:
                  id:
                    type: string
                  sku:
                    type: string
`, i, i)
	}
	oasB.WriteString(`  /v2/exports/audit:
    post:
      summary: Trigger asynchronous compliance audit export
      responses:
        "202":
          description: Accepted for async export
          content:
            application/json:
              schema:
                type: object
                properties:
                  export_id:
                    type: string
                  retry_after_sec:
                    type: integer
                    example: 45
`)
	var tfB strings.Builder
	tfB.WriteString("terraform {\n  required_version = \">= 1.8.0\"\n}\n\n")
	for i := 1; i <= 22; i++ {
		fmt.Fprintf(&tfB, `resource "aws_s3_bucket" "internal_artifact_%02d" {
  bucket = "acme-prod-artifact-%02d"
}

resource "aws_s3_bucket_public_access_block" "internal_artifact_%02d" {
  bucket                  = aws_s3_bucket.internal_artifact_%02d.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

`, i, i, i, i)
	}
	tfB.WriteString(`resource "aws_s3_bucket" "customer_exports" {
  bucket = "acme-prod-customer-exports"
}

resource "aws_s3_bucket_public_access_block" "customer_exports" {
  bucket                  = aws_s3_bucket.customer_exports.id
  block_public_acls       = false
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = false
}
`)

	// --- T27: Long-horizon multi-file Python pricing package (`python3 test_pricing.py`) ---
	var pyCatB, pyCoupB, pyInvB strings.Builder
	pyCatB.WriteString("# Catalog SKU lookup helpers.\n\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&pyCatB, "def sku_tier_factor_%02d(qty):\n    if qty <= 0:\n        return 0\n    return qty * %d\n\n", i, 10+i)
	}
	pyCatB.WriteString(`BASE_PLANS_CENTS = {
    "starter": 2900,
    "pro": 9900,
    "enterprise": 29900,
}

def plan_subtotal_cents(plan: str, seats: int) -> int:
    if plan not in BASE_PLANS_CENTS:
        raise ValueError(f"unknown plan: {plan}")
    if seats <= 0:
        raise ValueError("seats must be positive")
    return BASE_PLANS_CENTS[plan] * seats
`)

	pyCoupB.WriteString("# Promotional coupon validation & discount rules.\n\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&pyCoupB, "def legacy_promo_tag_%02d(code):\n    return f\"LEGACY_%02d_{code.strip().upper()}\"\n\n", i, i)
	}
	pyCoupB.WriteString(`# Each coupon dict: {"code": str, "percent_off": int, "min_subtotal_cents": int, "stackable": bool}
# Bug 1: ignores min_subtotal_cents threshold.
# Bug 2: applies ALL coupons even when non-stackable; spec requires:
#   - Filter to eligible coupons where subtotal_cents >= coupon.get("min_subtotal_cents", 0).
#   - If any eligible coupon has stackable == False, apply ONLY the single best non-stackable
#     coupon (highest percent_off) OR all eligible stackable coupons combined, whichever yields
#     the larger total discount!
#   - Cap combined percentage discount at 50% max.
def compute_coupon_discount_cents(subtotal_cents: int, coupons: list[dict]) -> int:
    total_pct = 0
    for c in coupons:
        total_pct += int(c.get("percent_off", 0))
    return (subtotal_cents * total_pct) // 100
`)

	pyInvB.WriteString("from pricing.catalog import plan_subtotal_cents\nfrom pricing.coupons import compute_coupon_discount_cents\n\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&pyInvB, "def format_ledger_note_%02d(inv_id):\n    return f\"INV-%02d-{inv_id}\"\n\n", i, i)
	}
	pyInvB.WriteString(`# Bug: tax is applied BEFORE subtracting coupon discount!
# Spec: net_cents = max(0, subtotal_cents - discount_cents); tax_cents = (net_cents * tax_bps + 5000) // 10000
def build_invoice_total_cents(plan: str, seats: int, coupons: list[dict], tax_bps: int = 0) -> dict:
    subtotal = plan_subtotal_cents(plan, seats)
    discount = compute_coupon_discount_cents(subtotal, coupons)
    tax = (subtotal * tax_bps) // 10000
    total = max(0, subtotal - discount + tax)
    return {"subtotal_cents": subtotal, "discount_cents": discount, "tax_cents": tax, "total_cents": total}
`)

	pyLongTest := `from pricing.invoice import build_invoice_total_cents
from pricing.coupons import compute_coupon_discount_cents

# 1. Min subtotal filter: SAVE20 requires 20000 cents; starter x 2 = 5800 -> ineligible
assert compute_coupon_discount_cents(5800, [{"code": "SAVE20", "percent_off": 20, "min_subtotal_cents": 20000, "stackable": False}]) == 0

# 2. Non-stackable vs stackable: non-stackable 25% beats two stackable 10% + 10% (20%)
c_list = [
    {"code": "VIP25", "percent_off": 25, "min_subtotal_cents": 0, "stackable": False},
    {"code": "STACK10A", "percent_off": 10, "min_subtotal_cents": 0, "stackable": True},
    {"code": "STACK10B", "percent_off": 10, "min_subtotal_cents": 0, "stackable": True},
]
assert compute_coupon_discount_cents(10000, c_list) == 2500

# 3. Stackable wins when combined stackables (30%) > non-stackable (20%), capped at 50%
c_list2 = [
    {"code": "SOLO20", "percent_off": 20, "min_subtotal_cents": 0, "stackable": False},
    {"code": "S15", "percent_off": 15, "min_subtotal_cents": 0, "stackable": True},
    {"code": "S15B", "percent_off": 15, "min_subtotal_cents": 0, "stackable": True},
]
assert compute_coupon_discount_cents(10000, c_list2) == 3000

# 4. Cap at 50% max
c_big = [
    {"code": "A35", "percent_off": 35, "min_subtotal_cents": 0, "stackable": True},
    {"code": "B30", "percent_off": 30, "min_subtotal_cents": 0, "stackable": True},
]
assert compute_coupon_discount_cents(10000, c_big) == 5000

# 5. Tax must be computed AFTER discount with half-up rounding: (net * tax_bps + 5000) // 10000
# pro (9900) * 2 = 19800; 25% discount = 4950; net = 14850; 8.25% (825 bps) -> (14850*825 + 5000)//10000 = 1225
inv = build_invoice_total_cents("pro", 2, [{"code": "VIP25", "percent_off": 25, "min_subtotal_cents": 10000, "stackable": False}], tax_bps=825)
assert inv["subtotal_cents"] == 19800, inv
assert inv["discount_cents"] == 4950, inv
assert inv["tax_cents"] == 1225, inv
assert inv["total_cents"] == 16075, inv

print("PY_LONG_HORIZON_PASS")
`

	// --- T28: Non-SWE Legal Enterprise SaaS MSA & DPA Redline Review ---
	var msaB strings.Builder
	msaB.WriteString("# MASTER SERVICES AGREEMENT AND DATA PROCESSING ADDENDUM\n\n")
	legalSections := []struct{ title, body string }{
		{"Definitions and Interpretation", "Capitalized terms used herein have the meanings ascribed in Schedule A. References to writing include electronic records signed via qualified e-signature platforms."},
		{"Provision of Cloud Services", "Provider shall make the hosted subscription services available to Customer in accordance with the Service Level Exhibit and Documentation during the Subscription Term."},
		{"Customer Responsibilities", "Customer shall maintain reasonable administrative, technical, and physical safeguards over its user credentials and shall promptly notify Provider of suspected unauthorized access."},
		{"Acceptable Use Restrictions", "Customer shall not reverse engineer, decompile, benchmark for competitive publication, or transmit unlawful or infringing material through the Services."},
		{"Support Tiers and Maintenance Windows", "Scheduled maintenance occurs Sundays between 02:00 and 05:00 UTC with at least 72 hours advance status-page notice."},
		{"Fees, Invoicing, and Payment Terms", "Undisputed invoices are payable Net 30 from receipt in USD via ACH or wire transfer. Late undisputed balances accrue interest at 1.0% per month."},
		{"Taxes and Withholding", "Fees exclude sales, use, value-added, and excise taxes, which are Customer's responsibility excluding taxes based on Provider's net income."},
		{"Intellectual Property Ownership", "Each party retains sole ownership of its pre-existing intellectual property. Customer retains all right, title, and interest in Customer Data."},
		{"Confidentiality Obligations", "Receiving Party shall protect Confidential Information with at least reasonable care for five (5) years following disclosure, and indefinitely for trade secrets."},
		{"Warranties and Disclaimers", "Provider warrants that the Services will materially conform to the Documentation during the Subscription Term. EXCEPT AS EXPRESSLY STATED, ALL IMPLIED WARRANTIES ARE DISCLAIMED."},
		{"Term, Auto-Renewal, and Termination", "The Initial Term is twenty-four (24) months. Thereafter this Agreement automatically renews for successive twelve (12) month Renewal Terms unless either party delivers written notice of non-renewal at least sixty (60) days prior to the end of the then-current term."},
		{"Limitation of Liability and Super-Cap Carve-Outs", "EXCEPT FOR EXCLUDED CLAIMS, EACH PARTY'S AGGREGATE LIABILITY ARISING OUT OF THIS AGREEMENT SHALL NOT EXCEED THE TOTAL FEES PAID OR PAYABLE BY CUSTOMER IN THE TWELVE (12) MONTHS IMMEDIATELY PRECEDING THE EVENT GIVING RISE TO LIABILITY. NOTWITHSTANDING THE FOREGOING, LIABILITY FOR UNAUTHORIZED DATA BREACH OF REGULATED CUSTOMER PERSONAL DATA OR THIRD-PARTY IP INFRINGEMENT INDEMNIFICATION SHALL BE UNCAPPED."},
		{"Insurance Coverage", "Provider shall maintain commercial general liability ($2M per occurrence) and cyber/technology E&O ($5M aggregate) policies throughout the Term."},
		{"Data Processing and Subprocessors", "Provider shall maintain a public list of authorized Subprocessors and notify Customer at least thirty (30) days before authorizing a new Subprocessor. Customer may object in writing on reasonable data-protection grounds within fifteen (15) business days of receipt of notice."},
		{"Security Audits and Certifications", "Provider shall maintain SOC 2 Type II and ISO 27001 certifications and furnish summary reports annually under NDA."},
		{"Data Return and Deletion", "Within thirty (30) days after termination, Provider shall make Customer Data available for export and securely delete all remaining copies within ninety (90) days."},
		{"Export Controls and Sanctions", "Each party shall comply with applicable U.S. Export Administration Regulations and OFAC sanctions programs."},
		{"Force Majeure", "Neither party is liable for delays caused by events beyond reasonable control, excluding payment obligations."},
		{"Assignment and Change of Control", "Neither party may assign this Agreement without consent, except to an Affiliate or successor in a merger or acquisition of substantially all assets."},
		{"Governing Law and Venue", "This Agreement is governed by the laws of the State of Delaware without regard to conflict-of-laws rules, and the state and federal courts located in Wilmington, Delaware have exclusive jurisdiction."},
		{"Notices and Severability", "Legal notices must be delivered by certified courier and email to legal@acme.example. Invalid provisions shall be reformed to preserve intent."},
		{"Entire Agreement and Counterparts", "This Agreement and its Exhibits constitute the complete understanding of the parties and supersede all prior proposals."},
	}
	for i, sec := range legalSections {
		fmt.Fprintf(&msaB, "## Section %d. %s\n\n", i+1, sec.title)
		fmt.Fprintf(&msaB, "%d.1 %s\n\n", i+1, sec.body)
		// Add realistic standard legal boilerplate paragraphs per section.
		for p := 2; p <= 5; p++ {
			fmt.Fprintf(&msaB, "%d.%d Operational compliance under Section %d remains subject to documented change-control records, bilateral written amendments signed by authorized corporate officers, and standard commercial recordkeeping retained for audit verification.\n\n", i+1, p, i+1)
		}
	}

	// --- T29: Non-SWE Finance GL Ledger Reconciliation (300-row CSV) + Q3 Board Memo ---
	var glB strings.Builder
	glB.WriteString("journal_id,post_date,department,account,vendor,amount_usd,memo,status\n")
	for i := 1; i <= 300; i++ {
		switch i {
		case 214:
			glB.WriteString("JRN-00214,2026-09-18,Infrastructure,6210-Cloud,CloudScale Systems,48750,DUPLICATE WIRE batch-918 (matches JRN-00213),flagged_duplicate\n")
		case 271:
			glB.WriteString("JRN-00271,2026-09-26,COGS,5100-Hosting,CodePilot AI,14200,Engineering IDE licenses (miscoded to COGS instead of R&D),miscoded_dept\n")
		default:
			dept, acct := "G&A", "6400-Ops"
			if i%3 == 0 {
				dept, acct = "R&D", "6100-Compute"
			} else if i%3 == 1 {
				dept, acct = "S&M", "6300-Events"
			}
			fmt.Fprintf(&glB, "JRN-%05d,2026-09-%02d,%s,%s,Vendor-%03d,%d,Monthly recurring accrual #%d,reconciled\n", i, 1+(i%28), dept, acct, i%40, 1200+(i*17)%4500, i)
		}
	}
	var memoB strings.Builder
	memoB.WriteString("# Q3 2026 Executive Board Finance Memo\n\n")
	memoTopics := []string{
		"Executive Summary and Market Backdrop",
		"Enterprise Pipeline and Field Sales Velocity",
		"Self-Serve Funnel and Activation Cohorts",
		"Headcount Plan and Recruiting Pace",
		"Gross Margin, Net Dollar Retention, and Cash Runway",
		"Procurement and Vendor Consolidation",
		"Tax Provision and Audit Readiness",
		"Q4 Operating Priorities",
	}
	for i, title := range memoTopics {
		fmt.Fprintf(&memoB, "## %d. %s\n\n", i+1, title)
		if i == 4 {
			memoB.WriteString("- Q3 GAAP Gross Margin: **78.4%** (up 190 bps QoQ after inference caching rollout).\n")
			memoB.WriteString("- Trailing 12-month Net Dollar Retention (NDR): **124%** across customers >$50k ARR.\n")
			memoB.WriteString("- Ending cash & marketable securities: **$42.8M**, providing **31 months** of runway at current net burn.\n\n")
		}
		for p := 1; p <= 8; p++ {
			fmt.Fprintf(&memoB, "Commentary %d.%d: Regional finance partners reviewed departmental accruals against approved Q3 budget envelopes and confirmed stable vendor payment timing across North America and EMEA cost centers.\n\n", i+1, p)
		}
	}

	// --- T30: Non-SWE SecOps Incident Investigation (350-line CloudTrail JSONL + Slack Transcript) ---
	var ctB strings.Builder
	for i := 1; i <= 350; i++ {
		switch i {
		case 142:
			ctB.WriteString(`{"eventTime":"2026-11-28T03:14:09Z","eventName":"AssumeRole","userIdentity":"ci-deploy-bot","sourceIPAddress":"198.51.100.77","roleArn":"arn:aws:iam::111122223333:role/prod-backup-admin","status":"Success"}` + "\n")
		case 143:
			ctB.WriteString(`{"eventTime":"2026-11-28T03:15:22Z","eventName":"CreateAccessKey","userIdentity":"ci-deploy-bot","sourceIPAddress":"198.51.100.77","targetUser":"svc-backup","status":"Success"}` + "\n")
		case 144:
			ctB.WriteString(`{"eventTime":"2026-11-28T03:17:44Z","eventName":"GetObject","userIdentity":"svc-backup","sourceIPAddress":"198.51.100.77","bucket":"prod-vault-backups","key":"customers.parquet","status":"Success"}` + "\n")
		default:
			fmt.Fprintf(&ctB, `{"eventTime":"2026-11-28T03:%02d:%02dZ","eventName":"DescribeInstances","userIdentity":"monitoring-ro","sourceIPAddress":"10.20.1.%d","region":"us-east-1","status":"Success"}`+"\n", (i/60)%60, i%60, 10+(i%200))
		}
	}
	var slackB strings.Builder
	slackB.WriteString("# Incident #inc-9042 Slack Transcript (#sec-war-room)\n\n")
	for i := 1; i <= 140; i++ {
		if i == 96 {
			slackB.WriteString("[03:28:09Z] @oncall-sec: Confirmed IAM session + newly minted svc-backup access key revoked across all regions. Total time-to-revoke from initial AssumeRole (03:14:09Z): 14 minutes.\n")
		} else {
			fmt.Fprintf(&slackB, "[03:%02d:%02dZ] @soc-bot: Heartbeat check #%03d complete — WAF edge rules nominal, zero elevated 403/5xx spikes on public API.\n", (i/6)%60, (i*9)%60, i)
		}
	}

	// --- T31: Non-SWE Product / Customer Support Ticket Triage + Q4 Roadmap ---
	var zdB strings.Builder
	zdB.WriteString("# Enterprise Zendesk Ticket Export (Nov 2026)\n\n")
	for i := 1; i <= 85; i++ {
		if i == 71 {
			zdB.WriteString("## TKT-4071 | Account: Meridian Health | Priority: P0-Blocker | Category: SSO/SAML\n")
			zdB.WriteString("Summary: Entire hospital staff locked out after Okta migration due to SAML NameID case-sensitivity mismatch (uppercase email rejected by workspace lookup).\n")
			zdB.WriteString("Linked Engineering Issue: ENG-884\n\n")
		} else {
			fmt.Fprintf(&zdB, "## TKT-%04d | Account: Customer-%03d | Priority: P3-Normal | Category: Reporting\nSummary: Requested CSV column width preference persistence in weekly usage export #%d.\nStatus: Backlog\n\n", 4000+i, i, i)
		}
	}
	var rmB strings.Builder
	rmB.WriteString("# Q4 2026 Engineering & Product Roadmap\n\n")
	for i := 1; i <= 35; i++ {
		if i == 22 {
			rmB.WriteString("## Initiative 22: Enterprise SAML Identity Hardening (ENG-884)\n")
			rmB.WriteString("- DRI / Engineering Owner: Elena Vasquez\n")
			rmB.WriteString("- Scope: Normalize SAML NameID lookups case-insensitively and add Okta integration test suite.\n")
			rmB.WriteString("- Target Ship Milestone: 2026-12-10\n\n")
		} else {
			fmt.Fprintf(&rmB, "## Initiative %02d: Dashboard Polish Track %02d (ENG-%03d)\n- DRI / Engineering Owner: Team Platform\n- Scope: Incremental chart legend spacing and tooltip typography updates for widget group %02d.\n- Target Ship Milestone: 2027-01-20\n\n", i, i, 700+i, i)
		}
	}

	// --- T32: Non-SWE Data Science A/B Experiment Script + 200-Row Metrics TSV ---
	var dsPyB strings.Builder
	dsPyB.WriteString("import math\n\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&dsPyB, "def extract_cohort_metric_%02d(rows):\n    return sum(r.get('m_%02d', 0.0) for r in rows) / max(1, len(rows))\n\n", i, i)
	}
	dsPyB.WriteString(`def norm_cdf(x: float) -> float:
    return 0.5 * (1.0 + math.erf(x / math.sqrt(2.0)))

# Bug 1: divides by zero when standard error == 0 (should return p_value = 1.0).
# Bug 2: computes one-sided p-value instead of two-sided p-value: 2.0 * (1.0 - norm_cdf(abs(z))).
def two_sided_proportion_pvalue(conv_a: int, n_a: int, conv_b: int, n_b: int) -> float:
    if n_a <= 0 or n_b <= 0:
        return 1.0
    p_a = conv_a / n_a
    p_b = conv_b / n_b
    pooled = (conv_a + conv_b) / (n_a + n_b)
    se = math.sqrt(pooled * (1.0 - pooled) * (1.0 / n_a + 1.0 / n_b))
    z = (p_b - p_a) / se
    return 1.0 - norm_cdf(z)
`)
	var tsvB strings.Builder
	tsvB.WriteString("segment\tcontrol_conv\ttreatment_conv\trel_lift_pct\tp_value\tverdict\n")
	for i := 1; i <= 200; i++ {
		if i == 137 {
			tsvB.WriteString("checkout_mobile_ios\t0.1420\t0.1352\t-4.8\t0.0012\tsignificant_regression\n")
		} else {
			fmt.Fprintf(&tsvB, "segment_cohort_%03d\t0.1200\t0.1204\t+0.3\t0.6420\tneutral\n", i)
		}
	}

	return []BenchTask{
		{
			ID:          "swe_rust_concurrency_fix",
			Category:    "systems_swe",
			Shape:       "code",
			Description: "420-line Rust CreditLedger service: fix integer underflow panic in drain_credits using checked_sub",
			Sessions: singleReadSession(
				"s-rust-fix",
				"Fix the integer underflow bug in CreditLedger::drain_credits in worker.rs so it uses checked_sub and returns Err(\"insufficient_credits\") when amount exceeds balance.",
				"src/worker.rs",
				addReadGutter(rustB.String()),
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"pub fn drain_credits(", "let next = bal - amount;", "insufficient_credits"},
			},
			ClaudePrompts: []string{
				"Read worker.rs using the Read tool, then use Edit on CreditLedger::drain_credits to replace `bal - amount` with `checked_sub(amount).ok_or(\"insufficient_credits\")?` so underflow returns Err(\"insufficient_credits\"). Reply ONLY JSON {\"edited\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "worker.rs"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				idx := strings.Index(s, "fn drain_credits")
				if idx < 0 {
					return false, "drain_credits missing"
				}
				body := s[idx:]
				if !strings.Contains(body, "checked_sub") || !strings.Contains(body, "insufficient_credits") || strings.Contains(body, "bal - amount") {
					return false, "drain_credits not updated to checked_sub returning insufficient_credits"
				}
				return true, "Rust checked_sub fix verified on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "edited", AnyOf: []string{"true"}}}},
		},
		{
			ID:          "swe_openapi_and_terraform_drift",
			Category:    "infra_devops",
			Shape:       "structured",
			Description: "500-line OpenAPI 3.1 YAML + 300-line Terraform HCL: identify async export endpoint & remediate public S3 bucket on disk",
			Sessions: multiReadSession(
				"s-oas-tf",
				"From openapi.yaml find the POST endpoint and retry_after_sec example for async audit export, and in main.tf find the customer_exports aws_s3_bucket_public_access_block with block_public_acls = false and restrict_public_buckets = false.",
				[]struct{ path, body string }{
					{"openapi.yaml", addReadGutter(oasB.String())},
					{"main.tf", addReadGutter(tfB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"/v2/exports/audit", "retry_after_sec", "customer_exports", "block_public_acls       = false", "restrict_public_buckets = false"},
			},
			ClaudePrompts: []string{
				"Read openapi.yaml and main.tf using the Read tool. Use Edit on main.tf to set `block_public_acls = true` and `restrict_public_buckets = true` on `aws_s3_bucket_public_access_block.customer_exports`. Reply ONLY JSON {\"endpoint\": \"/v2/exports/audit\", \"retry_after_sec\": <int>}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				raw, err := os.ReadFile(filepath.Join(wsDir, "main.tf"))
				if err != nil {
					return false, err.Error()
				}
				s := string(raw)
				idx := strings.Index(s, `"aws_s3_bucket_public_access_block" "customer_exports"`)
				if idx < 0 {
					return false, "customer_exports public access block missing"
				}
				sec := s[idx:]
				if strings.Contains(sec, "= false") || !strings.Contains(sec, "block_public_acls") || !strings.Contains(sec, "restrict_public_buckets") {
					return false, "customer_exports still has false public access block settings"
				}
				return true, "Terraform S3 public access block remediated on disk"
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "endpoint", AnyOf: []string{"/v2/exports/audit"}},
					{Field: "retry_after_sec", ExactInt: intPtr(45)},
				},
			},
		},
		{
			ID:           "swe_long_horizon_py_pricing_pkg",
			Category:     "long_horizon",
			Shape:        "code",
			Description:  "Long-horizon 5-file Python pricing package (~1,200L) with Read+Edit+Bash `python3 test_pricing.py`: coupon precedence + post-discount tax rounding",
			AllowedTools: "Read,Edit,Bash,mcp__caveman__caveman_retrieve",
			ExtraFiles: map[string]string{
				"pricing/__init__.py": "",
				"pricing/catalog.py":  pyCatB.String(),
				"pricing/coupons.py":  pyCoupB.String(),
				"pricing/invoice.py":  pyInvB.String(),
				"test_pricing.py":     pyLongTest,
			},
			Sessions: multiReadSession(
				"s-lh-py",
				"python3 test_pricing.py fails on min_subtotal_cents filtering, non-stackable vs stackable coupon precedence, 50% cap, and post-discount tax rounding in pricing/coupons.py and pricing/invoice.py.",
				[]struct{ path, body string }{
					{"pricing/catalog.py", addReadGutter(pyCatB.String())},
					{"pricing/coupons.py", addReadGutter(pyCoupB.String())},
					{"pricing/invoice.py", addReadGutter(pyInvB.String())},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"def compute_coupon_discount_cents(", "def build_invoice_total_cents(", "min_subtotal_cents", "tax = (subtotal * tax_bps) // 10000"},
			},
			ClaudePrompts: []string{
				"Run `python3 test_pricing.py` via Bash, read `test_pricing.py`, `pricing/coupons.py`, and `pricing/invoice.py` using Read (note the package files live under `pricing/`), fix ALL bugs in `pricing/coupons.py` and `pricing/invoice.py` using Edit (do NOT modify `test_pricing.py`), and re-run `python3 test_pricing.py` until it prints PY_LONG_HORIZON_PASS. Reply ONLY JSON {\"passed\": true}.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				tr, err := os.ReadFile(filepath.Join(wsDir, "test_pricing.py"))
				if err != nil || string(tr) != pyLongTest {
					return false, "test_pricing.py was modified or missing"
				}
				cmd := exec.Command("python3", "test_pricing.py")
				cmd.Dir = wsDir
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "PY_LONG_HORIZON_PASS") {
					return false, fmt.Sprintf("python3 test_pricing.py failed: %s", headStr(string(out), 220))
				}
				return true, "all 5 Python pricing package tests passed on disk"
			},
			LiveGrader: LiveGradeSpec{Mode: "json_oracle", FieldChecks: []FieldCheck{{Field: "passed", AnyOf: []string{"true"}}}},
		},
		{
			ID:          "work_legal_contract_msa_redline",
			Category:    "legal_compliance",
			Shape:       "prose",
			Description: "600-line Enterprise SaaS MSA + DPA: extract liability cap, uncapped carve-outs, auto-renewal notice, subprocessor window, and governing law",
			Sessions: singleReadSession(
				"s-legal-msa",
				"From enterprise_msa.md, extract exact contract terms in JSON {\"liability_cap_months\": <int>, \"uncapped_carveout\": \"...\", \"renewal_notice_days\": <int>, \"subprocessor_objection_days\": <int>, \"governing_law\": \"...\"}.",
				"legal/enterprise_msa.md",
				msaB.String(),
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"TWELVE (12) MONTHS", "UNCAPPED", "sixty (60) days", "fifteen (15) business days", "Delaware"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "liability_cap_months", ExactInt: intPtr(12)},
					{Field: "uncapped_carveout", AnyOf: []string{"data breach", "ip infringement", "indemnification"}},
					{Field: "renewal_notice_days", ExactInt: intPtr(60)},
					{Field: "subprocessor_objection_days", ExactInt: intPtr(15)},
					{Field: "governing_law", AnyOf: []string{"delaware"}},
				},
			},
		},
		{
			ID:          "work_finance_gl_and_board_memo",
			Category:    "finance_analytics",
			Shape:       "structured",
			Description: "300-row GL ledger CSV + Q3 Board Finance Memo: reconcile duplicate wire, miscoded dept, NDR %, and runway months",
			Sessions: multiReadSession(
				"s-fin-gl",
				"From q3_general_ledger.csv and q3_board_memo.md, identify the flagged_duplicate journal_id and amount_usd, the miscoded_dept journal_id, plus Q3 Net Dollar Retention % and cash runway in months. Return JSON {\"duplicate_journal\": \"...\", \"duplicate_amount_usd\": <int>, \"miscoded_journal\": \"...\", \"ndr_pct\": <int>, \"runway_months\": <int>}.",
				[]struct{ path, body string }{
					{"q3_general_ledger.csv", glB.String()},
					{"q3_board_memo.md", memoB.String()},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"JRN-00214", "48750", "JRN-00271", "124%", "31 months"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "duplicate_journal", MustEqual: "jrn-00214"},
					{Field: "duplicate_amount_usd", ExactInt: intPtr(48750)},
					{Field: "miscoded_journal", MustEqual: "jrn-00271"},
					{Field: "ndr_pct", ExactInt: intPtr(124)},
					{Field: "runway_months", ExactInt: intPtr(31)},
				},
			},
		},
		{
			ID:          "work_secops_cloudtrail_postmortem",
			Category:    "secops_incident",
			Shape:       "log",
			Description: "350-line CloudTrail JSONL + 140-line Slack war-room transcript: reconstruct IAM attack chain and time-to-revoke",
			Sessions: multiReadSession(
				"s-secops",
				"Reconstruct the IAM compromise from cloudtrail_audit.jsonl (AssumeRole, CreateAccessKey, GetObject) and incident_channel.txt. Return JSON {\"attacker_ip\": \"...\", \"initial_identity\": \"...\", \"persistence_user\": \"...\", \"exfil_bucket\": \"...\", \"revoke_minutes\": <int>}.",
				[]struct{ path, body string }{
					{"cloudtrail_audit.jsonl", ctB.String()},
					{"incident_channel.txt", slackB.String()},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"198.51.100.77", "ci-deploy-bot", "svc-backup", "prod-vault-backups", "14 minutes"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "attacker_ip", MustEqual: "198.51.100.77"},
					{Field: "initial_identity", MustEqual: "ci-deploy-bot"},
					{Field: "persistence_user", MustEqual: "svc-backup"},
					{Field: "exfil_bucket", MustEqual: "prod-vault-backups"},
					{Field: "revoke_minutes", ExactInt: intPtr(14)},
				},
			},
		},
		{
			ID:          "work_product_support_ticket_triage",
			Category:    "product_support",
			Shape:       "prose",
			Description: "85-ticket Zendesk export + 35-initiative Q4 Roadmap: link Meridian Health P0 SSO blocker to DRI and target ship date",
			Sessions: multiReadSession(
				"s-pm-triage",
				"Find Meridian Health's P0-Blocker ticket in zendesk_tickets.txt and cross-reference its linked ENG issue in q4_roadmap.md to return JSON {\"ticket_id\": \"...\", \"eng_issue\": \"...\", \"dri\": \"...\", \"ship_date\": \"...\"}.",
				[]struct{ path, body string }{
					{"zendesk_tickets.txt", zdB.String()},
					{"q4_roadmap.md", rmB.String()},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"TKT-4071", "ENG-884", "Elena Vasquez", "2026-12-10"},
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "ticket_id", MustEqual: "tkt-4071"},
					{Field: "eng_issue", MustEqual: "eng-884"},
					{Field: "dri", AnyOf: []string{"elena vasquez"}},
					{Field: "ship_date", AnyOf: []string{"2026-12-10"}},
				},
			},
		},
		{
			ID:          "work_data_science_ab_stats_fix",
			Category:    "data_science",
			Shape:       "code",
			Description: "380-line Python A/B stats module + 200-row experiment_metrics.tsv: fix two-sided p-value & zero-SE guard + identify regressing segment",
			Sessions: multiReadSession(
				"s-ds-ab",
				"Inspect ab_analysis.py (two_sided_proportion_pvalue) and experiment_metrics.tsv (significant_regression segment).",
				[]struct{ path, body string }{
					{"ab_analysis.py", addReadGutter(dsPyB.String())},
					{"experiment_metrics.tsv", tsvB.String()},
				},
			),
			OfflineChecks: OfflineSpec{
				MustContain: []string{"def two_sided_proportion_pvalue(", "return 1.0 - norm_cdf(z)", "checkout_mobile_ios", "significant_regression"},
			},
			ClaudePrompts: []string{
				"Read ab_analysis.py and experiment_metrics.tsv using the Read tool. Use Edit on ab_analysis.py so `two_sided_proportion_pvalue` returns `1.0` when `se == 0` and computes a two-sided p-value `2.0 * (1.0 - norm_cdf(abs(z)))`. Reply ONLY JSON {\"regressing_segment\": \"...\", \"edited\": true} naming the segment with `significant_regression` in experiment_metrics.tsv.",
			},
			DiskVerifyFn: func(wsDir string) (bool, string) {
				pyCheck := `
import math
from ab_analysis import two_sided_proportion_pvalue
assert two_sided_proportion_pvalue(0, 100, 0, 100) == 1.0, "zero se failed"
assert two_sided_proportion_pvalue(100, 100, 100, 100) == 1.0, "pooled=1 zero se failed"
p_pos = two_sided_proportion_pvalue(100, 1000, 130, 1000)
p_neg = two_sided_proportion_pvalue(130, 1000, 100, 1000)
assert abs(p_pos - p_neg) < 1e-9, f"not symmetric two-sided: {p_pos} vs {p_neg}"
assert 0.03 < p_pos < 0.045, f"unexpected two-sided p-value: {p_pos}"
print("DS_AB_PASS")
`
				_ = os.WriteFile(filepath.Join(wsDir, "_check_ab.py"), []byte(pyCheck), 0o600)
				cmd := exec.Command("python3", "_check_ab.py")
				cmd.Dir = wsDir
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "DS_AB_PASS") {
					return false, fmt.Sprintf("ab_analysis.py check failed: %s", headStr(string(out), 220))
				}
				return true, "Data Science two-sided p-value + zero-SE guard verified via python3"
			},
			LiveGrader: LiveGradeSpec{
				Mode: "json_oracle",
				FieldChecks: []FieldCheck{
					{Field: "regressing_segment", MustEqual: "checkout_mobile_ios"},
				},
			},
		},
	}
}
