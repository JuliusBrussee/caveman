package main

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type BenchReport struct {
	SchemaVersion string                `json:"schema_version"`
	GeneratedAt   string                `json:"generated_at"`
	Mode          string                `json:"mode"`
	Basis         string                `json:"basis"`
	Model         string                `json:"model"`
	Trials        int                   `json:"trials"`
	BaseRef       string                `json:"base_ref"`
	BaseSHA       string                `json:"base_sha"`
	HeadRef       string                `json:"head_ref"`
	HeadSHA       string                `json:"head_sha"`
	CorpusSHA256  string                `json:"corpus_sha256"`
	ExactCommand  string                `json:"exact_command"`
	TaskCount     int                   `json:"task_count"`
	ArmSummaries  []ArmSummary          `json:"arm_summaries"`
	Results       []TaskArmResult       `json:"results"`
	TaskOrder     []string              `json:"task_order"`
	TaskMeta      map[string]TaskHeader `json:"task_meta"`
}

type TaskHeader struct {
	Category    string `json:"category"`
	Shape       string `json:"shape"`
	FailClosed  bool   `json:"fail_closed,omitempty"`
	Description string `json:"description"`
}

type ArmSummary struct {
	Arm                    string  `json:"arm"`
	Label                  string  `json:"label"`
	GitSHA                 string  `json:"git_sha"`
	Passed                 int     `json:"passed"`
	Total                  int     `json:"total"`
	PassRatePct            float64 `json:"pass_rate_pct"`
	TotalInputTokens       int     `json:"total_input_tokens"`
	TotalOutputTokens      int     `json:"total_output_tokens"`
	TotalCostUSD           float64 `json:"total_cost_usd"`
	InputReductionVsDirect float64 `json:"input_reduction_vs_direct_pct"`
	CILowPct               float64 `json:"ci_95_low_pct"`
	CIHighPct              float64 `json:"ci_95_high_pct"`
	CostReductionVsDirect  float64 `json:"cost_reduction_vs_direct_pct"`
	RecoveryCalls          int     `json:"recovery_calls"`
	CacheBusts             int     `json:"cache_busts"`
	CrossSessionPoisoned   int     `json:"cross_session_poisoned"`
	P50LatencyMS           int64   `json:"p50_latency_ms"`
	P95LatencyMS           int64   `json:"p95_latency_ms"`
}

// bootstrapReductionCI computes a deterministic 10,000-resample case-clustered
// percentile 95% confidence interval for paired input-token reduction vs direct.
func bootstrapReductionCI(directByTask, armByTask map[string]int, taskIDs []string) (lowPct, highPct float64) {
	if len(taskIDs) == 0 {
		return 0, 0
	}
	const resamples = 10000
	rng := rand.New(rand.NewPCG(0x5452494d32, 0x42454e4348))
	deltas := make([]float64, 0, resamples)
	n := len(taskIDs)
	for r := 0; r < resamples; r++ {
		var dSum, aSum int
		for i := 0; i < n; i++ {
			id := taskIDs[rng.IntN(n)]
			dSum += directByTask[id]
			aSum += armByTask[id]
		}
		if dSum > 0 {
			deltas = append(deltas, 100.0*float64(dSum-aSum)/float64(dSum))
		}
	}
	if len(deltas) == 0 {
		return 0, 0
	}
	slices.Sort(deltas)
	loIdx := int(math.Floor(0.025 * float64(len(deltas))))
	hiIdx := int(math.Floor(0.975 * float64(len(deltas))))
	if hiIdx >= len(deltas) {
		hiIdx = len(deltas) - 1
	}
	return deltas[loIdx], deltas[hiIdx]
}

func summarizeArms(arms []ArmSpec, tasks []BenchTask, results []TaskArmResult) []ArmSummary {
	taskIDs := make([]string, 0, len(tasks))
	for _, tk := range tasks {
		taskIDs = append(taskIDs, tk.ID)
	}
	byArmTask := map[string]map[string]int{}
	byArm := map[string][]TaskArmResult{}
	for _, r := range results {
		byArm[r.Arm] = append(byArm[r.Arm], r)
		if byArmTask[r.Arm] == nil {
			byArmTask[r.Arm] = map[string]int{}
		}
		byArmTask[r.Arm][r.TaskID] += r.TotalInputEquivalent
	}
	directTotals := byArmTask["direct"]
	var directInput int
	var directCost float64
	for _, r := range byArm["direct"] {
		directInput += r.TotalInputEquivalent
		directCost += r.CostUSD
	}

	summaries := make([]ArmSummary, 0, len(arms))
	for _, arm := range arms {
		rs := byArm[arm.Name]
		s := ArmSummary{
			Arm:    arm.Name,
			Label:  arm.Label,
			GitSHA: arm.GitRef,
			Total:  len(rs),
		}
		lats := make([]int64, 0, len(rs))
		for _, r := range rs {
			if r.Passed {
				s.Passed++
			}
			s.TotalInputTokens += r.TotalInputEquivalent
			s.TotalOutputTokens += r.ProviderOutputTokens
			s.TotalCostUSD += r.CostUSD
			s.RecoveryCalls += r.RecoveryCalls
			s.CacheBusts += r.CacheBusts
			if r.CrossSessionPoisoned {
				s.CrossSessionPoisoned++
			}
			lats = append(lats, r.LatencyMS)
		}
		if s.Total > 0 {
			s.PassRatePct = 100.0 * float64(s.Passed) / float64(s.Total)
		}
		if directInput > 0 && arm.Name != "direct" {
			s.InputReductionVsDirect = 100.0 * float64(directInput-s.TotalInputTokens) / float64(directInput)
			s.CILowPct, s.CIHighPct = bootstrapReductionCI(directTotals, byArmTask[arm.Name], taskIDs)
		}
		if directCost > 0 && arm.Name != "direct" {
			s.CostReductionVsDirect = 100.0 * (directCost - s.TotalCostUSD) / directCost
		}
		slices.Sort(lats)
		if len(lats) > 0 {
			s.P50LatencyMS = lats[len(lats)/2]
			p95 := int(math.Ceil(0.95*float64(len(lats)))) - 1
			if p95 < 0 {
				p95 = 0
			}
			if p95 >= len(lats) {
				p95 = len(lats) - 1
			}
			s.P95LatencyMS = lats[p95]
		}
		summaries = append(summaries, s)
	}
	return summaries
}

func writeReportArtifacts(outDir string, report BenchReport) (jsonPath, mdPath, htmlPath string, err error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", "", err
	}
	jsonPath = filepath.Join(outDir, report.Mode+"-latest.json")
	rawJSON, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(jsonPath, rawJSON, 0o644); err != nil {
		return "", "", "", err
	}

	mdPath = filepath.Join(outDir, report.Mode+"-REPORT.md")
	if err := os.WriteFile(mdPath, []byte(renderMarkdownReport(report)), 0o644); err != nil {
		return "", "", "", err
	}

	htmlPath = filepath.Join(outDir, report.Mode+"-report.html")
	if err := os.WriteFile(htmlPath, []byte(renderHTMLReport(report)), 0o644); err != nil {
		return "", "", "", err
	}
	return jsonPath, mdPath, htmlPath, nil
}

func targetArmName(rep BenchReport) string {
	for _, s := range rep.ArmSummaries {
		if s.Arm == "caveman" {
			return "caveman"
		}
	}
	for _, s := range rep.ArmSummaries {
		if s.Arm == "trim2_hardened" {
			return "trim2_hardened"
		}
	}
	for i := len(rep.ArmSummaries) - 1; i >= 0; i-- {
		if rep.ArmSummaries[i].Arm != "direct" {
			return rep.ArmSummaries[i].Arm
		}
	}
	if len(rep.ArmSummaries) > 0 {
		return rep.ArmSummaries[0].Arm
	}
	return "caveman"
}

func hasArm(rep BenchReport, name string) bool {
	for _, s := range rep.ArmSummaries {
		if s.Arm == name {
			return true
		}
	}
	return false
}

func isTwoArmComparison(rep BenchReport) bool {
	return len(rep.ArmSummaries) == 2 && rep.ArmSummaries[0].Arm == "direct"
}

func cleanPct(v float64) float64 {
	if math.Abs(v) < 0.05 {
		return 0
	}
	return v
}

func fmtInt(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
		if len(s) > rem {
			out = append(out, ',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		out = append(out, s[i:i+3]...)
		if i+3 < len(s) {
			out = append(out, ',')
		}
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func renderMarkdownReport(rep BenchReport) string {
	var b strings.Builder
	targetArm := targetArmName(rep)
	twoArm := isTwoArmComparison(rep)
	isLive := rep.Mode == "live" || rep.Mode == "claude"

	if twoArm {
		fmt.Fprintf(&b, "# Caveman Direct vs trim-2 Benchmark Report (`%s`)\n\n", rep.Mode)
	} else {
		fmt.Fprintf(&b, "# trim-2 %d-Arm Benchmark Report (`%s`)\n\n", len(rep.ArmSummaries), rep.Mode)
	}
	fmt.Fprintf(&b, "- **Generated:** `%s`\n", rep.GeneratedAt)
	fmt.Fprintf(&b, "- **Basis:** `%s`\n", rep.Basis)
	fmt.Fprintf(&b, "- **Model:** `%s` · **Trials:** `%d` · **Tasks:** `%d` (fail-closed controls included in aggregate)\n", rep.Model, rep.Trials, rep.TaskCount)
	if hasArm(rep, "trim2_v500") {
		fmt.Fprintf(&b, "- **Base ref (`trim2_v500`):** `%s` (`%s`)\n", rep.BaseRef, rep.BaseSHA)
		fmt.Fprintf(&b, "- **Head ref (`%s`):** `%s` (`%s`)\n", targetArm, rep.HeadRef, rep.HeadSHA)
	} else {
		fmt.Fprintf(&b, "- **Build ref:** `%s` (`%s`)\n", rep.HeadRef, rep.HeadSHA)
	}
	fmt.Fprintf(&b, "- **Corpus SHA-256:** `%s`\n", rep.CorpusSHA256)
	fmt.Fprintf(&b, "- **Exact command:** `%s`\n\n", rep.ExactCommand)

	if twoArm {
		b.WriteString("## Direct vs Caveman Summary\n\n")
	} else {
		fmt.Fprintf(&b, "## Aggregate %d-Arm Comparison\n\n", len(rep.ArmSummaries))
	}
	if isLive {
		b.WriteString("| Arm | Exact Quality | Input Tokens (incl. cache + recovery) | Token Cut | 95% Bootstrap CI | Total Cost (USD) | Cost Saved | Recovery Calls | Cache Busts |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, s := range rep.ArmSummaries {
			red, ci, costRed := "baseline", "n/a", "baseline"
			if s.Arm != "direct" {
				red = fmt.Sprintf("**%.1f%%**", s.InputReductionVsDirect)
				ci = fmt.Sprintf("%.1f%% to %.1f%%", s.CILowPct, s.CIHighPct)
				costRed = fmt.Sprintf("**%.1f%%**", s.CostReductionVsDirect)
			}
			fmt.Fprintf(&b, "| `%s` (%s) | **%d/%d (%.1f%%)** | %s | %s | %s | $%.4f | %s | %d | %d |\n",
				s.Arm, s.Label, s.Passed, s.Total, s.PassRatePct,
				fmtInt(s.TotalInputTokens), red, ci, s.TotalCostUSD, costRed, s.RecoveryCalls, s.CacheBusts)
		}

		// Provider token breakdown (raw input, cache write, cache read, output).
		type billAgg struct {
			raw, cw, cr, out int
		}
		billByArm := map[string]*billAgg{}
		for _, r := range rep.Results {
			a := billByArm[r.Arm]
			if a == nil {
				a = &billAgg{}
				billByArm[r.Arm] = a
			}
			a.raw += r.ProviderInputTokens
			a.cw += r.ProviderCacheWrite
			a.cr += r.ProviderCacheRead
			a.out += r.ProviderOutputTokens
		}
		if d, okD := billByArm["direct"]; okD {
			if c, okC := billByArm[targetArm]; okC && d.cw > 0 {
				cwCut := 100.0 * float64(d.cw-c.cw) / float64(d.cw)
				fmt.Fprintf(&b, "\n_Provider token breakdown:_ `direct` = %s raw input + %s cache write + %s cache read + %s output; `%s` = %s raw input + **%s cache write (%.1f%% cut)** + %s cache read + %s output.\n",
					fmtInt(d.raw), fmtInt(d.cw), fmtInt(d.cr), fmtInt(d.out),
					targetArm, fmtInt(c.raw), fmtInt(c.cw), cwCut, fmtInt(c.cr), fmtInt(c.out))
			}
		}
	} else {
		b.WriteString("| Arm | Invariant & Retention Gate | Wire `o200k_base` Tokens (`inferred`) | Reduction vs Direct | 95% Bootstrap CI | Cache Busts | Cross-Session Poison | p50 / p95 (ms) |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, s := range rep.ArmSummaries {
			red, ci := "baseline", "n/a"
			if s.Arm != "direct" {
				red = fmt.Sprintf("**%.1f%%**", s.InputReductionVsDirect)
				ci = fmt.Sprintf("%.1f%% to %.1f%%", s.CILowPct, s.CIHighPct)
			}
			fmt.Fprintf(&b, "| `%s` (%s) | **%d/%d (%.1f%%)** | %s | %s | %s | %d | %d | %d / %d |\n",
				s.Arm, s.Label, s.Passed, s.Total, s.PassRatePct,
				fmtInt(s.TotalInputTokens), red, ci, s.CacheBusts, s.CrossSessionPoisoned, s.P50LatencyMS, s.P95LatencyMS)
		}
	}

	// Index task -> arm -> result (aggregated across trials if trials > 1).
	cell := map[string]map[string]TaskArmResult{}
	for _, r := range rep.Results {
		if cell[r.TaskID] == nil {
			cell[r.TaskID] = map[string]TaskArmResult{}
		}
		prev, ok := cell[r.TaskID][r.Arm]
		if !ok {
			cell[r.TaskID][r.Arm] = r
		} else {
			prev.TotalInputEquivalent += r.TotalInputEquivalent
			prev.ProviderInputTokens += r.ProviderInputTokens
			prev.ProviderCacheWrite += r.ProviderCacheWrite
			prev.ProviderCacheRead += r.ProviderCacheRead
			prev.ProviderOutputTokens += r.ProviderOutputTokens
			prev.CostUSD += r.CostUSD
			prev.RecoveryCalls += r.RecoveryCalls
			prev.CacheBusts += r.CacheBusts
			if !r.Passed {
				prev.Passed = false
				prev.FailureReason = r.FailureReason
			}
			cell[r.TaskID][r.Arm] = prev
		}
	}

	// Domain & Category Rollup.
	type mdCatAgg struct {
		n          int
		pass       int
		directTok  int
		targetTok  int
		directCost float64
		targetCost float64
		rec        int
	}
	catOrder := []string{}
	cats := map[string]*mdCatAgg{}
	for _, id := range rep.TaskOrder {
		cat := rep.TaskMeta[id].Category
		a, ok := cats[cat]
		if !ok {
			a = &mdCatAgg{}
			cats[cat] = a
			catOrder = append(catOrder, cat)
		}
		d := cell[id]["direct"]
		t := cell[id][targetArm]
		a.n++
		if t.Passed {
			a.pass++
		}
		a.directTok += d.TotalInputEquivalent
		a.targetTok += t.TotalInputEquivalent
		a.directCost += d.CostUSD
		a.targetCost += t.CostUSD
		a.rec += t.RecoveryCalls
	}

	b.WriteString("\n## Domain & Category Rollup\n\n")
	if isLive {
		fmt.Fprintf(&b, "| Category | Pass | `direct` Tokens | `%s` Tokens | Token Cut | `direct` Cost | `%s` Cost | Cost Saved | Recoveries |\n", targetArm, targetArm)
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, cat := range catOrder {
			a := cats[cat]
			tokCut := 0.0
			if a.directTok > 0 {
				tokCut = 100.0 * float64(a.directTok-a.targetTok) / float64(a.directTok)
			}
			costCut := 0.0
			if a.directCost > 0 {
				costCut = 100.0 * (a.directCost - a.targetCost) / a.directCost
			}
			fmt.Fprintf(&b, "| `%s` | %d/%d | %s | %s | **%.1f%%** | $%.4f | $%.4f | **%.1f%%** | %d |\n",
				cat, a.pass, a.n, fmtInt(a.directTok), fmtInt(a.targetTok), cleanPct(tokCut),
				a.directCost, a.targetCost, cleanPct(costCut), a.rec)
		}
	} else {
		fmt.Fprintf(&b, "| Category | Gate Pass | `direct` Wire Tokens | `%s` Wire Tokens | Wire Cut |\n", targetArm)
		b.WriteString("|---|---:|---:|---:|---:|\n")
		for _, cat := range catOrder {
			a := cats[cat]
			tokCut := 0.0
			if a.directTok > 0 {
				tokCut = 100.0 * float64(a.directTok-a.targetTok) / float64(a.directTok)
			}
			fmt.Fprintf(&b, "| `%s` | %d/%d | %s | %s | **%.1f%%** |\n",
				cat, a.pass, a.n, fmtInt(a.directTok), fmtInt(a.targetTok), tokCut)
		}
	}

	b.WriteString("\n## Per-Task Breakdown (All Rows Included — Losing & Fail-Closed Visible)\n\n")
	b.WriteString("| Task | Category |")
	for _, s := range rep.ArmSummaries {
		fmt.Fprintf(&b, " `%s` |", s.Arm)
	}
	if isLive {
		b.WriteString(" Token Cut | Cost Saved |\n")
	} else {
		b.WriteString(" Wire Cut vs Direct |\n")
	}
	b.WriteString("|---|---|")
	for range rep.ArmSummaries {
		b.WriteString("---:|")
	}
	if isLive {
		b.WriteString("---:|---:|\n")
	} else {
		b.WriteString("---:|\n")
	}

	fmtCell := func(r TaskArmResult) string {
		icon := "PASS"
		if !r.Passed {
			icon = "FAIL"
		}
		extra := ""
		if r.RecoveryCalls > 0 {
			extra = fmt.Sprintf(" (%d rec)", r.RecoveryCalls)
		}
		if isLive {
			return fmt.Sprintf("%s · %st · $%.4f%s", icon, fmtInt(r.TotalInputEquivalent), r.CostUSD, extra)
		}
		return fmt.Sprintf("%s · %st%s", icon, fmtInt(r.TotalInputEquivalent), extra)
	}
	for _, id := range rep.TaskOrder {
		meta := rep.TaskMeta[id]
		d := cell[id]["direct"]
		t := cell[id][targetArm]
		cut := 0.0
		if d.TotalInputEquivalent > 0 {
			cut = 100.0 * float64(d.TotalInputEquivalent-t.TotalInputEquivalent) / float64(d.TotalInputEquivalent)
		}
		fmt.Fprintf(&b, "| `%s` | `%s` |", id, meta.Category)
		for _, s := range rep.ArmSummaries {
			fmt.Fprintf(&b, " %s |", fmtCell(cell[id][s.Arm]))
		}
		if isLive {
			costCut := 0.0
			if d.CostUSD > 0 {
				costCut = 100.0 * (d.CostUSD - t.CostUSD) / d.CostUSD
			}
			fmt.Fprintf(&b, " **%.1f%%** | **%.1f%%** |\n", cleanPct(cut), cleanPct(costCut))
		} else {
			fmt.Fprintf(&b, " **%.1f%%** |\n", cleanPct(cut))
		}
	}

	b.WriteString("\n## Failures & Diagnostic Notes\n\n")
	anyFail := false
	for _, r := range rep.Results {
		if !r.Passed {
			anyFail = true
			fmt.Fprintf(&b, "- `%s` / `%s`: %s\n", r.Arm, r.TaskID, r.FailureReason)
		}
	}
	if !anyFail {
		b.WriteString("No task failures recorded across arms.\n")
	}

	b.WriteString("\n## Claim Boundaries\n\n")
	b.WriteString("- Controlled benchmark evidence (`" + rep.Basis + "`), not production traffic or customer billing.\n")
	b.WriteString("- Fail-closed controls (`failclosed_exhaustive_review`) and no-op/negative rows remain in the aggregate.\n")
	b.WriteString("- In live/claude mode, every `caveman_retrieve` recovery tool call and follow-up turn is counted in full against the arm's provider-reported token usage and USD cost.\n")
	return b.String()
}

func renderHTMLReport(rep BenchReport) string {
	targetArm := targetArmName(rep)
	twoArm := isTwoArmComparison(rep)
	isLive := rep.Mode == "live" || rep.Mode == "claude"
	showLegacyRec := hasArm(rep, "engine_only") || hasArm(rep, "trim2_v500")

	var cards strings.Builder
	armColor := map[string]string{
		"direct":         "#94a3b8",
		"engine_only":    "#f59e0b",
		"trim2_v500":     "#ef4444",
		"trim2_hardened": "#22c55e",
		"caveman":        "#22c55e",
	}
	maxTok := 1
	for _, s := range rep.ArmSummaries {
		if s.TotalInputTokens > maxTok {
			maxTok = s.TotalInputTokens
		}
	}
	var bars strings.Builder
	for _, s := range rep.ArmSummaries {
		col := armColor[s.Arm]
		if col == "" {
			col = "#38bdf8"
		}
		pctW := 100.0 * float64(s.TotalInputTokens) / float64(maxTok)
		deltaStr := "baseline"
		if s.Arm != "direct" {
			deltaStr = fmt.Sprintf("%.1f%% saved (95%% CI %.1f%%..%.1f%%)", s.InputReductionVsDirect, s.CILowPct, s.CIHighPct)
		}
		costLine := ""
		if isLive {
			costLine = fmt.Sprintf(` · $%.4f (%d recovery calls)`, s.TotalCostUSD, s.RecoveryCalls)
		}
		fmt.Fprintf(&cards, `
		<div class="card" style="border-top:3px solid %s">
			<div class="arm-name">%s</div>
			<div class="big-stat">%d/%d <span class="pct">(%.0f%%)</span></div>
			<div class="sub">%s tokens · %s%s</div>
			<div class="meta">sha %s · busts %d · poison %d</div>
		</div>`, col, html.EscapeString(s.Label), s.Passed, s.Total, s.PassRatePct,
			fmtInt(s.TotalInputTokens), html.EscapeString(deltaStr), html.EscapeString(costLine),
			html.EscapeString(s.GitSHA), s.CacheBusts, s.CrossSessionPoisoned)

		fmt.Fprintf(&bars, `
		<div class="bar-row">
			<div class="bar-label"><strong>%s</strong><span>%d/%d pass</span></div>
			<div class="bar-track">
				<div class="bar-fill" style="width:%.1f%%;background:%s"></div>
			</div>
			<div class="bar-val">%s tok <small>%s</small></div>
		</div>`, html.EscapeString(s.Label), s.Passed, s.Total, pctW, col, fmtInt(s.TotalInputTokens), html.EscapeString(deltaStr))
	}

	// Build optional USD Cost + CCR Recovery Calls dual panel for live/claude modes.
	var liveMetricsPanel string
	if isLive {
		maxCost := 0.0001
		maxRec := 1
		for _, s := range rep.ArmSummaries {
			if s.TotalCostUSD > maxCost {
				maxCost = s.TotalCostUSD
			}
			if s.RecoveryCalls > maxRec {
				maxRec = s.RecoveryCalls
			}
		}
		var costBars, recBars strings.Builder
		for _, s := range rep.ArmSummaries {
			col := armColor[s.Arm]
			if col == "" {
				col = "#38bdf8"
			}
			cw := 100.0 * s.TotalCostUSD / maxCost
			cDelta := "baseline"
			if s.Arm != "direct" {
				cDelta = fmt.Sprintf("%.1f%% cheaper", s.CostReductionVsDirect)
			}
			fmt.Fprintf(&costBars, `
			<div class="mini-row">
				<div class="mini-label">%s</div>
				<div class="bar-track"><div class="bar-fill" style="width:%.1f%%;background:%s"></div></div>
				<div class="mini-val">$%.4f <small>%s</small></div>
			</div>`, html.EscapeString(s.Label), cw, col, s.TotalCostUSD, html.EscapeString(cDelta))

			rw := 100.0 * float64(s.RecoveryCalls) / float64(maxRec)
			fmt.Fprintf(&recBars, `
			<div class="mini-row">
				<div class="mini-label">%s</div>
				<div class="bar-track"><div class="bar-fill" style="width:%.1f%%;background:%s"></div></div>
				<div class="mini-val">%d calls</div>
			</div>`, html.EscapeString(s.Label), rw, col, s.RecoveryCalls)
		}
		liveMetricsPanel = fmt.Sprintf(`
		<div class="dual-grid">
			<div class="panel">
				<h2>Real Provider Cost (USD — lower is better)</h2>
				%s
			</div>
			<div class="panel">
				<h2>CCR <code>caveman_retrieve</code> Recovery Calls (lower is better)</h2>
				%s
			</div>
		</div>`, costBars.String(), recBars.String())
	}

	// Build per-task matrix rows + category rollup.
	cell := map[string]map[string]TaskArmResult{}
	catOrder := []string{}
	catSeen := map[string]bool{}
	type catAgg struct {
		n          int
		directTok  int
		targetTok  int
		directCost float64
		targetCost float64
		targetRec  int
		v500Rec    int
		engRec     int
		targetPass int
	}
	cats := map[string]*catAgg{}
	for _, r := range rep.Results {
		if cell[r.TaskID] == nil {
			cell[r.TaskID] = map[string]TaskArmResult{}
		}
		cell[r.TaskID][r.Arm] = r
	}
	for _, id := range rep.TaskOrder {
		cat := rep.TaskMeta[id].Category
		if !catSeen[cat] {
			catSeen[cat] = true
			catOrder = append(catOrder, cat)
			cats[cat] = &catAgg{}
		}
		a := cats[cat]
		a.n++
		d := cell[id]["direct"]
		e := cell[id]["engine_only"]
		v := cell[id]["trim2_v500"]
		t := cell[id][targetArm]
		a.directTok += d.TotalInputEquivalent
		a.targetTok += t.TotalInputEquivalent
		a.directCost += d.CostUSD
		a.targetCost += t.CostUSD
		a.targetRec += t.RecoveryCalls
		a.v500Rec += v.RecoveryCalls
		a.engRec += e.RecoveryCalls
		if t.Passed {
			a.targetPass++
		}
	}
	var catRows strings.Builder
	for _, cat := range catOrder {
		a := cats[cat]
		tokCut := 0.0
		if a.directTok > 0 {
			tokCut = 100.0 * float64(a.directTok-a.targetTok) / float64(a.directTok)
		}
		tokCut = cleanPct(tokCut)
		costCell := "n/a"
		if isLive {
			cCut := 0.0
			if a.directCost > 0 {
				cCut = cleanPct(100.0 * (a.directCost - a.targetCost) / a.directCost)
			}
			costCell = fmt.Sprintf("$%.4f → $%.4f (%.1f%%)", a.directCost, a.targetCost, cCut)
		}
		cls := "cut-pos"
		if tokCut < 0 {
			cls = "cut-neg"
		}
		recCell := fmt.Sprintf(`<strong>%d</strong>`, a.targetRec)
		if showLegacyRec {
			recCell = fmt.Sprintf(`%d / %d / <strong>%d</strong>`, a.engRec, a.v500Rec, a.targetRec)
		}
		fmt.Fprintf(&catRows, `<tr>
			<td><span class="cat">%s</span></td>
			<td>%d/%d</td>
			<td class="tok">%s → %s</td>
			<td class="%s">%.1f%%</td>
			<td class="tok">%s</td>
			<td class="tok">%s</td>
		</tr>`, html.EscapeString(cat), a.targetPass, a.n, fmtInt(a.directTok), fmtInt(a.targetTok), cls, tokCut, html.EscapeString(costCell), recCell)
	}

	var taskHeaderCols strings.Builder
	for _, s := range rep.ArmSummaries {
		fmt.Fprintf(&taskHeaderCols, `<th>%s</th>`, html.EscapeString(s.Arm))
	}
	if isLive {
		taskHeaderCols.WriteString(`<th>Token Cut</th><th>Cost Saved</th>`)
	} else {
		taskHeaderCols.WriteString(`<th>Wire Cut</th>`)
	}

	var rows strings.Builder
	badge := func(r TaskArmResult) string {
		cls := "pass"
		txt := "PASS"
		if !r.Passed {
			cls = "fail"
			txt = "FAIL"
		}
		rec := ""
		if r.RecoveryCalls > 0 {
			rec = fmt.Sprintf(" +%drec", r.RecoveryCalls)
		}
		costStr := ""
		if isLive {
			costStr = fmt.Sprintf(" · $%.4f", r.CostUSD)
		}
		return fmt.Sprintf(`<span class="badge %s" title="%s">%s</span> <span class="tok">%s%s%s</span>`,
			cls, html.EscapeString(r.FailureReason), txt, fmtInt(r.TotalInputEquivalent), html.EscapeString(costStr), html.EscapeString(rec))
	}
	for _, id := range rep.TaskOrder {
		meta := rep.TaskMeta[id]
		d := cell[id]["direct"]
		t := cell[id][targetArm]
		cut := 0.0
		if d.TotalInputEquivalent > 0 {
			cut = 100.0 * float64(d.TotalInputEquivalent-t.TotalInputEquivalent) / float64(d.TotalInputEquivalent)
		}
		cut = cleanPct(cut)
		cutCls := "cut-pos"
		if cut < 0 {
			cutCls = "cut-neg"
		}
		var armCells strings.Builder
		for _, s := range rep.ArmSummaries {
			fmt.Fprintf(&armCells, `<td>%s</td>`, badge(cell[id][s.Arm]))
		}
		var deltaCells string
		if isLive {
			costCut := 0.0
			if d.CostUSD > 0 {
				costCut = cleanPct(100.0 * (d.CostUSD - t.CostUSD) / d.CostUSD)
			}
			costCls := "cut-pos"
			if costCut < 0 {
				costCls = "cut-neg"
			}
			deltaCells = fmt.Sprintf(`<td class="%s">%.1f%%</td><td class="%s">%.1f%%</td>`, cutCls, cut, costCls, costCut)
		} else {
			deltaCells = fmt.Sprintf(`<td class="%s">%.1f%%</td>`, cutCls, cut)
		}
		fmt.Fprintf(&rows, `<tr>
			<td><code>%s</code><div class="desc">%s</div></td>
			<td><span class="cat">%s</span></td>
			%s
			%s
		</tr>`, html.EscapeString(id), html.EscapeString(meta.Description), html.EscapeString(meta.Category),
			armCells.String(), deltaCells)
	}

	gridCols := len(rep.ArmSummaries)
	if gridCols < 1 {
		gridCols = 1
	}
	if gridCols > 4 {
		gridCols = 4
	}
	pageTitle := fmt.Sprintf("Caveman Direct vs trim-2 Benchmark (%s)", rep.Mode)
	heading := fmt.Sprintf("Caveman Direct vs trim-2 Benchmark — %s", strings.ToUpper(rep.Mode))
	if !twoArm {
		pageTitle = fmt.Sprintf("trim-2 %d-Arm Benchmark (%s)", len(rep.ArmSummaries), rep.Mode)
		heading = fmt.Sprintf("Caveman trim-2 %d-Arm Benchmark — %s", len(rep.ArmSummaries), strings.ToUpper(rep.Mode))
	}
	corpusShort := rep.CorpusSHA256
	if len(corpusShort) > 12 {
		corpusShort = corpusShort[:12]
	}
	subtitle := fmt.Sprintf("Model: <code>%s</code> · Basis: <code>%s</code> · Ref <code>%s</code> · Corpus <code>%s</code>",
		html.EscapeString(rep.Model), html.EscapeString(rep.Basis), html.EscapeString(rep.HeadSHA), html.EscapeString(corpusShort))
	if showLegacyRec {
		subtitle = fmt.Sprintf("Model: <code>%s</code> · Basis: <code>%s</code> · Base <code>%s</code> vs Head <code>%s</code> · Corpus <code>%s</code>",
			html.EscapeString(rep.Model), html.EscapeString(rep.Basis), html.EscapeString(rep.BaseSHA), html.EscapeString(rep.HeadSHA), html.EscapeString(corpusShort))
	}
	recColHeader := "Recoveries"
	if showLegacyRec {
		recColHeader = "Recoveries (eng / v5.0 / latest)"
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<title>%s</title>
<style>
  * { box-sizing: border-box; }
  body { margin: 0; padding: 28px; background: #0b1020; color: #e2e8f0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; }
  .wrap { max-width: 1180px; margin: 0 auto; }
  h1 { margin: 0 0 6px; font-size: 24px; letter-spacing: -0.02em; }
  .subtitle { color: #94a3b8; font-size: 13px; margin-bottom: 22px; }
  .grid { display: grid; grid-template-columns: repeat(%d, 1fr); gap: 14px; margin-bottom: 24px; }
  .card { background: #121a2f; border: 1px solid #1e293b; border-radius: 10px; padding: 14px 16px; }
  .arm-name { font-size: 12px; text-transform: uppercase; letter-spacing: .06em; color: #94a3b8; margin-bottom: 6px; }
  .big-stat { font-size: 28px; font-weight: 700; line-height: 1.1; }
  .big-stat .pct { font-size: 15px; font-weight: 500; color: #94a3b8; }
  .sub { font-size: 12.5px; color: #cbd5e1; margin-top: 8px; }
  .meta { font-size: 11px; color: #64748b; margin-top: 6px; font-family: ui-monospace, SFMono-Regular, monospace; }
  .panel { background: #121a2f; border: 1px solid #1e293b; border-radius: 10px; padding: 18px 20px; margin-bottom: 22px; }
  .panel h2 { margin: 0 0 14px; font-size: 15px; color: #f8fafc; }
  .bar-row { display: grid; grid-template-columns: 220px 1fr 270px; align-items: center; gap: 14px; margin-bottom: 10px; }
  .bar-label { display: flex; justify-content: space-between; font-size: 13px; }
  .bar-label span { color: #94a3b8; font-size: 12px; }
  .bar-track { height: 18px; background: #1e293b; border-radius: 6px; overflow: hidden; }
  .bar-fill { height: 100%%; border-radius: 6px; }
  .bar-val { font-size: 12.5px; font-family: ui-monospace, SFMono-Regular, monospace; text-align: right; }
  .bar-val small { display: block; color: #94a3b8; font-size: 11px; }
  .dual-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
  .mini-row { display: grid; grid-template-columns: 195px 1fr 125px; align-items: center; gap: 10px; margin-bottom: 9px; }
  .mini-label { font-size: 12px; color: #e2e8f0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .mini-val { font-size: 12px; font-family: ui-monospace, SFMono-Regular, monospace; text-align: right; color: #e2e8f0; }
  .mini-val small { display: block; color: #94a3b8; font-size: 10.5px; }
  table { width: 100%%; border-collapse: collapse; font-size: 12.5px; }
  th, td { padding: 9px 10px; border-bottom: 1px solid #1e293b; text-align: left; vertical-align: top; }
  th { color: #94a3b8; font-weight: 600; font-size: 11.5px; text-transform: uppercase; letter-spacing: .04em; }
  code { font-family: ui-monospace, SFMono-Regular, monospace; color: #93c5fd; font-size: 12px; }
  .desc { color: #64748b; font-size: 11px; margin-top: 2px; }
  .cat { background: #1e293b; color: #cbd5e1; padding: 2px 7px; border-radius: 99px; font-size: 11px; }
  .badge { display: inline-block; padding: 1px 6px; border-radius: 4px; font-weight: 700; font-size: 10.5px; }
  .badge.pass { background: rgba(34,197,94,.16); color: #4ade80; }
  .badge.fail { background: rgba(239,68,68,.18); color: #f87171; }
  .tok { font-family: ui-monospace, SFMono-Regular, monospace; color: #cbd5e1; font-size: 11.5px; }
  .cut-pos { font-weight: 700; color: #4ade80; font-family: ui-monospace, SFMono-Regular, monospace; }
  .cut-neg { font-weight: 700; color: #f87171; font-family: ui-monospace, SFMono-Regular, monospace; }
</style>
</head>
<body>
<div class="wrap">
  <h1>%s</h1>
  <div class="subtitle">%s</div>
  <div class="grid">%s</div>
  %s
  <div class="panel">
    <h2>Total Input Tokens &amp; Quality Across All %d Real-World Tasks (incl. Fail-Closed Controls &amp; Recovery Turns)</h2>
    %s
  </div>
  <div class="panel">
    <h2>Domain &amp; Category Rollup (Direct vs Caveman)</h2>
    <table>
      <thead><tr><th>Category</th><th>Caveman Pass</th><th>Tokens (Direct → Caveman)</th><th>Token Cut</th><th>USD Cost (Direct → Caveman)</th><th>%s</th></tr></thead>
      <tbody>%s</tbody>
    </table>
  </div>
  <div class="panel">
    <h2>Per-Task Quality &amp; Token Matrix</h2>
    <table>
      <thead><tr><th>Task</th><th>Category</th>%s</tr></thead>
      <tbody>%s</tbody>
    </table>
  </div>
</div>
</body>
</html>`,
		html.EscapeString(pageTitle), gridCols,
		html.EscapeString(heading), subtitle,
		cards.String(), liveMetricsPanel, rep.TaskCount, bars.String(),
		html.EscapeString(recColHeader), catRows.String(),
		taskHeaderCols.String(), rows.String())
}
