package trim2

import (
	"regexp"
	"strings"
	"unicode"
)

// codeUnit represents one top-level structural span in a source file (function,
// method, class, type/struct/interface block) or one hunk in a unified diff.
// Promoting relevance at unit granularity keeps target function bodies, control
// guards, and diff hunks intact for Edit/apply_patch instead of Swiss-cheesing
// the middle of a matched function.
type codeUnit struct {
	start   int // inclusive line index
	end     int // inclusive line index
	name    string
	isDiff  bool
	fileHdr int // enclosing "diff --git" line for diff hunks, or -1
}

var (
	goFuncNameRe  = regexp.MustCompile(`^func\s+(?:\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:\[|\()`)
	pyDefNameRe   = regexp.MustCompile(`^(?:async\s+)?(?:def|class)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	jsFnNameRe    = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:async\s+)?(?:function|class|interface|type)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	jsConstNameRe = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:\(|[A-Za-z_$][A-Za-z0-9_$]*\s*=>|function\b|React\.|forwardRef\b|memo\b)`)
	rustFnNameRe  = regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:fn|struct|enum|trait|impl)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	goTypeNameRe  = regexp.MustCompile(`^(?:type|var|const)\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	cssRuleNameRe = regexp.MustCompile(`^((?:\.|#|::?)[A-Za-z_-][A-Za-z0-9_-]*|@(?:media|keyframes|supports)\s+[^{]+)\s*\{`)
	sqlDeclNameRe = regexp.MustCompile(`(?i)^(?:CREATE\s+(?:OR\s+REPLACE\s+)?(?:TABLE|POLICY|FUNCTION|VIEW|INDEX|TRIGGER)\s+(?:IF\s+NOT\s+EXISTS\s+)?|ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?)([A-Za-z_][A-Za-z0-9_."$]*)`)
	hclBlockRe    = regexp.MustCompile(`^(?:resource|data)\s+"[^"]+"\s+"([^"]+)"\s*\{|^(?:module|variable|output|provider)\s+"([^"]+)"\s*\{`)
	identCallRe   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]{3,})\s*\(`)
	identWordRe   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]{4,})\b`)
)

func extractDeclName(tb string) (string, bool) {
	if m := hclBlockRe.FindStringSubmatch(tb); len(m) == 3 {
		if m[1] != "" {
			return m[1], true
		}
		if m[2] != "" {
			return m[2], true
		}
	}
	for _, re := range []*regexp.Regexp{goFuncNameRe, pyDefNameRe, jsFnNameRe, jsConstNameRe, rustFnNameRe, goTypeNameRe, cssRuleNameRe, sqlDeclNameRe} {
		if m := re.FindStringSubmatch(tb); len(m) == 2 {
			return strings.TrimSpace(m[1]), true
		}
	}
	return "", false
}

func isSQLDeclHeader(tb string) bool {
	return sqlDeclNameRe.MatchString(tb)
}

// segmentCodeUnits partitions source code into top-level functions/classes/types
// in O(N) using declaration headers + indentation/brace depth, handling Claude
// Code `N→` gutters and multi-line signatures cleanly.
func segmentCodeUnits(lines []string, blank []bool, indent []int) []codeUnit {
	n := len(lines)
	var starts []int
	var names []string
	var baseIndents []int

	for i := 0; i < n; i++ {
		if blank[i] {
			continue
		}
		lineNoCR := strings.TrimSuffix(lines[i], "\r")
		body, _ := stripLineNumberInfo(lineNoCR)
		tb := strings.TrimSpace(body)
		// Only start units at top-level or class-method indent (<= 4 spaces / 1 tab)
		if indent[i] <= 4 {
			if name, ok := extractDeclName(tb); ok {
				starts = append(starts, i)
				names = append(names, name)
				baseIndents = append(baseIndents, indent[i])
			}
		}
	}
	if len(starts) == 0 {
		return nil
	}

	units := make([]codeUnit, 0, len(starts))
	for k, s := range starts {
		limit := n - 1
		if k+1 < len(starts) {
			limit = starts[k+1] - 1
		}
		// Trim trailing blank lines and unrelated unindented trailing code after
		// closing brace when brace depth returns to 0.
		end := limit
		braceDepth := 0
		sawOpenBrace := false
		headBody, _ := stripLineNumberInfo(strings.TrimSuffix(lines[s], "\r"))
		isSQL := isSQLDeclHeader(strings.TrimSpace(headBody))
		for j := s; j <= limit; j++ {
			if blank[j] {
				continue
			}
			lineNoCR := strings.TrimSuffix(lines[j], "\r")
			body, _ := stripLineNumberInfo(lineNoCR)
			tb := strings.TrimSpace(body)
			if isSQL {
				if strings.HasSuffix(tb, ";") {
					end = j
					break
				}
				continue
			}
			for _, r := range tb {
				if r == '{' {
					braceDepth++
					sawOpenBrace = true
				} else if r == '}' && braceDepth > 0 {
					braceDepth--
				}
			}
			if sawOpenBrace && braceDepth == 0 && j > s {
				end = j
				break
			}
			// Python/indent-based languages: stop if a non-blank line returns to <= baseIndent
			// after the signature header (ignoring multi-line signature closing `):`).
			if !sawOpenBrace && j > s && indent[j] <= baseIndents[k] {
				if !strings.HasPrefix(tb, ")") && !strings.HasPrefix(tb, "]") &&
					!strings.HasPrefix(tb, "}") && !strings.HasPrefix(tb, "elif ") &&
					!strings.HasPrefix(tb, "else:") && !strings.HasPrefix(tb, "except") &&
					!strings.HasPrefix(tb, "finally:") && !strings.HasPrefix(tb, "@") {
					end = j - 1
					break
				}
			}
		}
		for end > s && blank[end] {
			end--
		}
		units = append(units, codeUnit{start: s, end: end, name: names[k], fileHdr: -1})
	}
	return units
}

// segmentDiffHunks partitions a unified diff into `@@` hunks linked to their
// enclosing `diff --git` file header.
func segmentDiffHunks(lines []string) []codeUnit {
	n := len(lines)
	var units []codeUnit
	curFile := -1
	curHunk := -1
	for i := 0; i < n; i++ {
		tb := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
		if strings.HasPrefix(tb, "diff --git ") {
			if curHunk >= 0 {
				units = append(units, codeUnit{start: curHunk, end: i - 1, isDiff: true, fileHdr: curFile})
				curHunk = -1
			}
			curFile = i
			continue
		}
		if strings.HasPrefix(tb, "@@ ") || strings.HasPrefix(tb, "@@-") {
			if curHunk >= 0 {
				units = append(units, codeUnit{start: curHunk, end: i - 1, isDiff: true, fileHdr: curFile})
			}
			curHunk = i
		}
	}
	if curHunk >= 0 {
		units = append(units, codeUnit{start: curHunk, end: n - 1, isDiff: true, fileHdr: curFile})
	}
	return units
}

// buildWithinFileCallGraph maps each unit index to other unit indices defined in
// the same file that it calls or references by symbol name, enabling 2-hop
// relevance flow (e.g. ComputeFinalBill -> applyPlanRules -> lookupMultiplier,
// VerifyCredentials -> stampLastSeen, isDiffExtendedHeaderLine -> diffExtendedHeaderPrefixes).
func buildWithinFileCallGraph(lines []string, units []codeUnit) [][]int {
	if len(units) < 2 {
		return nil
	}
	nameToIdx := make(map[string][]int, len(units))
	isFuncDecl := make([]bool, len(units))
	for ui, u := range units {
		if len(u.name) >= 4 {
			nameToIdx[u.name] = append(nameToIdx[u.name], ui)
		}
		tb := strings.TrimSpace(strings.TrimSuffix(lines[u.start], "\r"))
		body, _ := stripLineNumberInfo(tb)
		bt := strings.TrimSpace(body)
		isFuncDecl[ui] = goFuncNameRe.MatchString(bt) || pyDefNameRe.MatchString(bt) ||
			jsFnNameRe.MatchString(bt) || rustFnNameRe.MatchString(bt)
	}
	adj := make([][]int, len(units))
	for ui, u := range units {
		seen := map[int]bool{ui: true}
		for i := u.start; i <= u.end; i++ {
			lineNoCR := strings.TrimSuffix(lines[i], "\r")
			body, _ := stripLineNumberInfo(lineNoCR)
			for _, m := range identCallRe.FindAllStringSubmatch(body, -1) {
				for _, target := range nameToIdx[m[1]] {
					if !seen[target] {
						seen[target] = true
						adj[ui] = append(adj[ui], target)
					}
				}
			}
			// Also link non-function declarations (type/var/const) referenced by identifier.
			for _, m := range identWordRe.FindAllStringSubmatch(body, -1) {
				for _, target := range nameToIdx[m[1]] {
					if !isFuncDecl[target] && !seen[target] {
						seen[target] = true
						adj[ui] = append(adj[ui], target)
					}
				}
			}
		}
	}
	return adj
}

// normalizeUnitTemplate maps a code unit or diff hunk into a canonical
// structural signature (stripping line-number gutters, replacing the unit's own
// name with <SELF>, and collapsing digit runs to #) so structurally identical
// boilerplate families (routine handlers, UI cards, CSS tiles, SQL migrations,
// mechanical diff hunks) are detected cleanly without grouping units whose
// control flow, operators, or clauses differ.
func normalizeUnitTemplate(unitLines []string, selfName string) string {
	var b strings.Builder
	b.Grow(256)
	for _, raw := range unitLines {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(raw, "\r"))
		tb := strings.TrimSpace(body)
		if tb == "" {
			continue
		}
		if selfName != "" && len(selfName) >= 3 {
			tb = strings.ReplaceAll(tb, selfName, "<SELF>")
		}
		inDigits := false
		for _, r := range tb {
			if r >= '0' && r <= '9' {
				if !inDigits {
					b.WriteByte('#')
					inDigits = true
				}
				continue
			}
			inDigits = false
			b.WriteRune(r)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// applyCodeUnitPooling boosts lines inside high-relevance functions/methods/types,
// propagates relevance along 2-hop within-file call/reference edges, folds
// repetitive boilerplate unit clusters, and gently folds clearly cold unrelated
// units so token budget concentrates on the units that actually answer the query.
func applyCodeUnitPooling(lines []string, scores []float64, blank []bool, indent []int, query string) []float64 {
	units := segmentCodeUnits(lines, blank, indent)
	if len(units) == 0 {
		return scores
	}
	n := len(scores)
	out := make([]float64, n)
	copy(out, scores)

	// Collect exact query symbols, compound terms, and lowercase query words so
	// a unit directly named by the user is always treated as hot and never folded.
	qSyms := exactCaseSymbols(query)
	qComps := compoundTerms(query)
	qWords, _ := tokenize(query)
	qWordSet := make(map[string]bool, len(qWords))
	for _, w := range qWords {
		if len(w) >= 4 {
			qWordSet[w] = true
		}
	}
	qLower := strings.ToLower(query)
	unitDirectlyNamed := make([]bool, len(units))
	for ui, u := range units {
		cleanName := strings.TrimLeft(u.name, ".#:")
		if len(cleanName) < 4 {
			if strings.HasPrefix(u.name, ":root") && (strings.Contains(qLower, "var(--") || strings.Contains(qLower, ":root") || strings.Contains(qLower, "token")) {
				unitDirectlyNamed[ui] = true
			}
			continue
		}
		lowName := strings.ToLower(cleanName)
		if qWordSet[lowName] || strings.Contains(qLower, strings.ToLower(u.name)) {
			unitDirectlyNamed[ui] = true
			continue
		}
		for _, s := range qSyms {
			if s == u.name || s == cleanName {
				unitDirectlyNamed[ui] = true
				break
			}
		}
	}

	// Detect repetitive boilerplate unit templates (>= 4 structurally identical
	// units in the same file) AND compute per-symbol document frequency across
	// units so file-wide domain words (e.g. "tenant_id" in every table) never
	// pin boilerplate units as rare query matches.
	unitTmpl := make([]string, len(units))
	tmplFreq := make(map[string]int, len(units))
	symUnitFreq := make(map[string]int, len(qSyms))
	compUnitFreq := make(map[string]int, len(qComps))
	for ui, u := range units {
		unitTmpl[ui] = normalizeUnitTemplate(lines[u.start:u.end+1], u.name)
		if unitTmpl[ui] != "" {
			tmplFreq[unitTmpl[ui]]++
		}
		seenS := map[string]bool{}
		seenC := map[string]bool{}
		for i := u.start; i <= u.end; i++ {
			if blank[i] {
				continue
			}
			ln := lines[i]
			for _, s := range qSyms {
				if !seenS[s] && strings.Contains(ln, s) {
					seenS[s] = true
					symUnitFreq[s]++
				}
			}
			if len(qComps) > 0 {
				low := strings.ToLower(ln)
				for _, c := range qComps {
					if !seenC[c] && strings.Contains(low, c) {
						seenC[c] = true
						compUnitFreq[c]++
					}
				}
			}
		}
	}
	// A query symbol/compound is only a "rare pin" if it appears in at most 3
	// units across the entire file; anything appearing in >= 4 units can belong
	// to a repetitive boilerplate template (e.g. SQL POLICY/CHECK across 24 tables).
	const rareCap = 3

	unitHasPin := make([]bool, len(units))
	isBoilerplateCluster := make([]bool, len(units))
	for ui, u := range units {
		if unitDirectlyNamed[ui] {
			unitHasPin[ui] = true
		} else {
			for i := u.start; i <= u.end && !unitHasPin[ui]; i++ {
				if blank[i] {
					continue
				}
				ln := lines[i]
				for _, s := range qSyms {
					if symUnitFreq[s] <= rareCap && strings.Contains(ln, s) {
						unitHasPin[ui] = true
						break
					}
				}
				if !unitHasPin[ui] && len(qComps) > 0 {
					low := strings.ToLower(ln)
					for _, c := range qComps {
						if compUnitFreq[c] <= rareCap && strings.Contains(low, c) {
							unitHasPin[ui] = true
							break
						}
					}
				}
			}
		}
		if len(units) >= 6 && tmplFreq[unitTmpl[ui]] >= 4 && !unitHasPin[ui] {
			isBoilerplateCluster[ui] = true
		}
	}

	// Attenuate unpinned repetitive boilerplate clusters BEFORE computing globalMax
	// and hot units so 35-60 identical helpers/cards/rules/tables never crowd out
	// unique target units or survive Viterbi's keep threshold (~0.025).
	for ui, u := range units {
		if !isBoilerplateCluster[ui] {
			continue
		}
		for i := u.start; i <= u.end; i++ {
			if !blank[i] {
				out[i] = min(out[i]*0.04, 0.008)
			}
		}
	}

	// Compute per-unit peak and mean score, plus global peak for calibration.
	globalMax := 0.0
	for i := range n {
		if !blank[i] && out[i] > globalMax {
			globalMax = out[i]
		}
	}
	if globalMax <= 0.05 {
		return out
	}

	unitPeak := make([]float64, len(units))
	unitMean := make([]float64, len(units))
	for ui, u := range units {
		var mx, sum float64
		cnt := 0
		// Include immediately preceding contiguous doc-comment lines (up to 8 lines)
		// in the unit's peak signal so a query matching a function's doc comment
		// elevates the function body directly underneath it.
		docStart := u.start
		for d := u.start - 1; d >= 0 && u.start-d <= 8; d-- {
			if blank[d] {
				break
			}
			body, _ := stripLineNumberInfo(strings.TrimSuffix(lines[d], "\r"))
			tb := strings.TrimSpace(body)
			if strings.HasPrefix(tb, "//") || strings.HasPrefix(tb, "#") || strings.HasPrefix(tb, "/*") || strings.HasPrefix(tb, "*") || strings.HasPrefix(tb, "--") {
				docStart = d
			} else {
				break
			}
		}
		for i := docStart; i < u.start; i++ {
			if !blank[i] && out[i] > mx {
				mx = out[i]
			}
		}
		for i := u.start; i <= u.end; i++ {
			if blank[i] {
				continue
			}
			if out[i] > mx {
				mx = out[i]
			}
			sum += out[i]
			cnt++
		}
		if unitDirectlyNamed[ui] && mx < 0.78*globalMax {
			mx = 0.78 * globalMax
		}
		unitPeak[ui] = mx
		if cnt > 0 {
			unitMean[ui] = sum / float64(cnt)
		}
	}

	// 2-hop within-file call/reference-graph propagation (scale-invariant relative to globalMax).
	adj := buildWithinFileCallGraph(lines, units)
	propagated := make([]float64, len(units))
	if len(adj) > 0 {
		hotThresh := max(0.08, 0.58*globalMax)
		for hop := 0; hop < 2; hop++ {
			decay := 0.74
			if hop == 1 {
				decay = 0.60
			}
			// Snapshot prior-hop scores so declaration order never changes propagation.
			prev := make([]float64, len(units))
			for ui := range units {
				prev[ui] = max(unitPeak[ui], propagated[ui])
			}
			for ui, callees := range adj {
				src := prev[ui]
				if src < hotThresh {
					continue
				}
				for _, ci := range callees {
					cand := src * decay
					if cand > propagated[ci] {
						propagated[ci] = cand
					}
				}
			}
		}
		for ui, bonus := range propagated {
			if bonus <= 0 {
				continue
			}
			u := units[ui]
			uLen := u.end - u.start + 1
			if uLen > 65 {
				continue // only promote concise helper functions/tables verbatim
			}
			for i := u.start; i <= u.end; i++ {
				if blank[i] {
					continue
				}
				floor := bonus * 0.55
				if i == u.start {
					floor = bonus * 0.72
				}
				if floor > out[i] {
					out[i] = floor
				}
			}
			if bonus > unitPeak[ui] {
				unitPeak[ui] = bonus
			}
		}
	}

	// Scale-invariant within-unit coherence pooling for hot functions/types:
	// - Compact/medium units (<= 85 lines): lift full body proportionally to unit peak
	//   so internal bug/formula/guard lines with indirect variable names stay intact
	//   even on large real-world Go/Python/TSX/CSS/SQL files.
	// - Larger hot units (86..160 lines): lift local ±3 line windows around matched internal
	//   lines + declaration signature without force-keeping unrelated boilerplate lines.
	hotUnitThresh := max(0.08, 0.62*globalMax)
	hotUnit := make([]bool, len(units))
	for ui, u := range units {
		if isBoilerplateCluster[ui] && propagated[ui] <= 0 {
			continue
		}
		uLen := u.end - u.start + 1
		if !unitDirectlyNamed[ui] && unitPeak[ui] < hotUnitThresh {
			continue
		}
		strength := unitPeak[ui]
		if !unitDirectlyNamed[ui] && unitMean[ui] < 0.15*globalMax && strength < 0.72*globalMax {
			continue
		}
		hotUnit[ui] = true
		if uLen <= 85 {
			scale := 0.52
			if uLen > 55 {
				scale = 0.45
			}
			bodyFloor := min(0.55, scale*strength)
			sigFloor := min(0.75, 0.72*strength)
			for i := u.start; i <= u.end; i++ {
				if blank[i] {
					continue
				}
				target := bodyFloor
				if i == u.start {
					target = sigFloor
				}
				if target > out[i] {
					out[i] = target
				}
			}
		} else if uLen <= 160 {
			if sigFloor := min(0.75, 0.68*strength); sigFloor > out[u.start] {
				out[u.start] = sigFloor
			}
			winFloor := min(0.48, 0.42*strength)
			subThresh := 0.30 * strength
			var anchors []int
			for i := u.start; i <= u.end; i++ {
				if !blank[i] && out[i] >= subThresh {
					anchors = append(anchors, i)
				}
			}
			for _, a := range anchors {
				for j := max(u.start, a-3); j <= min(u.end, a+3); j++ {
					if !blank[j] && winFloor > out[j] {
						out[j] = winFloor
					}
				}
			}
		}
	}

	// Scale-invariant cold unrelated unit folding: in multi-unit files (>= 6 units)
	// with a clear top match (globalMax >= 0.12), attenuate clearly cold unrelated
	// units so Viterbi drops unrelated functions cleanly rather than scattering stray
	// fragments across the file. Never attenuate any unit that is hot, call-graph-reached,
	// or mentions a rare exact query symbol.
	if len(units) >= 6 && globalMax >= 0.12 {
		coldCutoff := 0.42 * globalMax
		for ui, u := range units {
			if isBoilerplateCluster[ui] || hotUnit[ui] || propagated[ui] > 0 || unitHasPin[ui] || unitPeak[ui] >= coldCutoff {
				continue
			}
			for i := u.start; i <= u.end; i++ {
				if blank[i] {
					continue
				}
				out[i] *= 0.22
			}
		}
	}

	return out
}

// applyDiffUnitPooling pools relevance at unified-diff hunk granularity,
// ignoring generic `diff --git` / `---` / `+++` metadata lines when measuring
// hunk peaks (so `Bash command=git diff` never turns unrelated files into hot
// matches) and folding repetitive mechanical diff hunks cleanly.
func applyDiffUnitPooling(lines []string, scores []float64, blank []bool, query string) []float64 {
	hunks := segmentDiffHunks(lines)
	if len(hunks) < 2 {
		return scores
	}
	n := len(scores)
	out := make([]float64, n)
	copy(out, scores)

	hunkTmpl := make([]string, len(hunks))
	tmplFreq := make(map[string]int, len(hunks))
	hunkPeak := make([]float64, len(hunks))
	qLower := strings.ToLower(query)
	hunkFileNamed := make([]bool, len(hunks))
	globalMax := 0.0

	for hi, hk := range hunks {
		hunkTmpl[hi] = normalizeUnitTemplate(lines[hk.start:hk.end+1], "")
		if hunkTmpl[hi] != "" {
			tmplFreq[hunkTmpl[hi]]++
		}
		if hk.fileHdr >= 0 && hk.fileHdr < n {
			hdr := strings.ToLower(lines[hk.fileHdr])
			if idx := strings.LastIndexByte(hdr, '/'); idx >= 0 {
				if fields := strings.Fields(hdr[idx+1:]); len(fields) > 0 {
					base := fields[0]
					if len(base) >= 4 && strings.Contains(qLower, base) {
						hunkFileNamed[hi] = true
					}
				}
			}
		}
		mx := 0.0
		for i := hk.start; i <= hk.end && i < n; i++ {
			if blank[i] {
				continue
			}
			tb := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
			// Skip bare git diff headers when computing hunk content peak.
			if strings.HasPrefix(tb, "diff --git ") || strings.HasPrefix(tb, "--- ") ||
				strings.HasPrefix(tb, "+++ ") || strings.HasPrefix(tb, "index ") {
				continue
			}
			if out[i] > mx {
				mx = out[i]
			}
		}
		hunkPeak[hi] = mx
		if mx > globalMax {
			globalMax = mx
		}
	}
	if globalMax <= 0.05 {
		return out
	}

	// Fold repetitive mechanical diff hunks (>= 3 hunks with identical template)
	// and cold hunks (< 40% of globalMax) while lifting the matched hot hunk(s)
	// intact so security/bug review never loses surrounding changed lines.
	hotThresh := max(0.10, 0.55*globalMax)
	coldCutoff := 0.42 * globalMax
	for hi, hk := range hunks {
		isRepetitive := len(hunks) >= 4 && tmplFreq[hunkTmpl[hi]] >= 3 && !hunkFileNamed[hi] && hunkPeak[hi] < 0.70*globalMax
		isCold := !hunkFileNamed[hi] && hunkPeak[hi] < coldCutoff
		if isRepetitive || isCold {
			lo := hk.start
			if hk.fileHdr >= 0 && hk.fileHdr < lo {
				lo = hk.fileHdr
			}
			for i := lo; i <= hk.end && i < n; i++ {
				if !blank[i] {
					if isRepetitive {
						out[i] = min(out[i]*0.04, 0.008)
					} else {
						out[i] *= 0.12
					}
				}
			}
			continue
		}
		if hunkFileNamed[hi] || hunkPeak[hi] >= hotThresh {
			hkLen := hk.end - hk.start + 1
			if hkLen <= 80 {
				floor := min(0.60, max(0.35, 0.55*hunkPeak[hi]))
				for i := hk.start; i <= hk.end && i < n; i++ {
					if !blank[i] && out[i] < floor {
						out[i] = floor
					}
				}
				if hk.fileHdr >= 0 && hk.fileHdr < n && out[hk.fileHdr] < 0.65 {
					out[hk.fileHdr] = 0.65
				}
			}
		}
	}
	return out
}

// applyProseSectionPooling pools relevance at Markdown heading-section
// granularity on ShapeProse documents (legal agreements, RFCs, PRDs, roadmaps,
// support ticket exports, runbooks):
//   - Folds repetitive boilerplate paragraphs (>= 5 identical templates) and
//     repetitive boilerplate sections (>= 4 identical section templates).
//   - Keeps the lead substantive clause / bullet block directly underneath any
//     matched heading (e.g. `## Section 20. Governing Law` -> `20.1 ... Delaware`)
//     or any unique non-boilerplate section in a boilerplate-dominated document
//     (e.g. 1 P0 incident card among 84 routine P3 tickets).
func applyProseSectionPooling(lines []string, scores []float64, blank []bool, query string) []float64 {
	n := len(lines)
	if n < 8 {
		return scores
	}
	// 1. Segment into Markdown heading sections (`#`, `##`, `###`, `####`).
	var starts []int
	for i := 0; i < n; i++ {
		if blank[i] {
			continue
		}
		body, _ := stripLineNumberInfo(strings.TrimSuffix(lines[i], "\r"))
		tb := strings.TrimSpace(body)
		if strings.HasPrefix(tb, "#") && strings.HasPrefix(strings.TrimLeft(tb, "#"), " ") {
			starts = append(starts, i)
		}
	}
	if len(starts) < 2 {
		return scores
	}
	type proseSec struct {
		start int
		end   int
		level int
	}
	secs := make([]proseSec, 0, len(starts))
	for k, s := range starts {
		end := n - 1
		if k+1 < len(starts) {
			end = starts[k+1] - 1
		}
		for end > s && blank[end] {
			end--
		}
		body, _ := stripLineNumberInfo(strings.TrimSuffix(lines[s], "\r"))
		tb := strings.TrimSpace(body)
		lvl := len(tb) - len(strings.TrimLeft(tb, "#"))
		secs = append(secs, proseSec{start: s, end: end, level: lvl})
	}

	out := make([]float64, n)
	copy(out, scores)

	// 2. Fold repetitive long boilerplate prose paragraphs (e.g. repeated legal
	// boilerplate or repeated commentary occurring >= 5 times across sections).
	// Short structured bullets/fields (e.g. "- Target Ship Milestone: 2026-12-10")
	// are excluded so values inside matched/unique cards are never suppressed.
	lineTmpl := make([]string, n)
	lineTmplFreq := make(map[string]int, n)
	for i := 0; i < n; i++ {
		if blank[i] {
			continue
		}
		body, _ := stripLineNumberInfo(strings.TrimSuffix(lines[i], "\r"))
		tb := strings.TrimSpace(body)
		if len(tb) < 70 || strings.HasPrefix(tb, "#") || strings.HasPrefix(tb, "- ") || strings.HasPrefix(tb, "* ") {
			continue
		}
		tk := template(tb)
		lineTmpl[i] = tk
		lineTmplFreq[tk]++
	}
	isRepetitiveLine := make([]bool, n)
	for i := 0; i < n; i++ {
		if lineTmpl[i] != "" && lineTmplFreq[lineTmpl[i]] >= 5 {
			isRepetitiveLine[i] = true
			out[i] = min(out[i]*0.08, 0.009)
		}
	}

	// 3. Detect repetitive boilerplate sections (e.g. 84 identical P3 tickets or
	// 34 identical roadmap polish items) and unique anomaly sections.
	secTmpl := make([]string, len(secs))
	secTmplFreq := make(map[string]int, len(secs))
	qSyms := exactCaseSymbols(query)
	qComps := compoundTerms(query)
	for si, s := range secs {
		if s.level == 1 && s.end == s.start {
			continue // document title line
		}
		t := normalizeUnitTemplate(lines[s.start:s.end+1], "")
		secTmpl[si] = t
		if t != "" {
			secTmplFreq[t]++
		}
	}

	// Count symbol/compound rarity across sections so rare pins protect matched sections.
	symFreq := map[string]int{}
	compFreq := map[string]int{}
	for _, s := range secs {
		seenS, seenC := map[string]bool{}, map[string]bool{}
		for i := s.start; i <= s.end; i++ {
			if blank[i] {
				continue
			}
			ln := lines[i]
			for _, sym := range qSyms {
				if !seenS[sym] && strings.Contains(ln, sym) {
					seenS[sym] = true
					symFreq[sym]++
				}
			}
			low := strings.ToLower(ln)
			for _, c := range qComps {
				if !seenC[c] && strings.Contains(low, c) {
					seenC[c] = true
					compFreq[c]++
				}
			}
		}
	}

	isBoilerplateSec := make([]bool, len(secs))
	boilerplateSecCnt := 0
	contentSecCnt := 0
	for si, s := range secs {
		if s.level == 1 && s.end == s.start {
			continue
		}
		contentSecCnt++
		hasRarePin := false
		for i := s.start; i <= s.end && !hasRarePin; i++ {
			if blank[i] {
				continue
			}
			ln := lines[i]
			for _, sym := range qSyms {
				if symFreq[sym] <= 3 && strings.Contains(ln, sym) {
					hasRarePin = true
					break
				}
			}
			if !hasRarePin && len(qComps) > 0 {
				low := strings.ToLower(ln)
				for _, c := range qComps {
					if compFreq[c] <= 3 && strings.Contains(low, c) {
						hasRarePin = true
						break
					}
				}
			}
		}
		if secTmpl[si] != "" && secTmplFreq[secTmpl[si]] >= 4 && !hasRarePin {
			isBoilerplateSec[si] = true
			boilerplateSecCnt++
			for i := s.start; i <= s.end; i++ {
				if !blank[i] {
					out[i] = min(out[i]*0.04, 0.008)
				}
			}
		}
	}

	// 4. Calibrate globalMax after boilerplate suppression and lift the lead
	// substantive lines beneath matched headings or unique anomaly sections.
	// Also track rare query-word hits directly in Markdown headings so multi-part
	// questions (asking 4-5 distinct topics in one prompt) keep every matching
	// section (e.g. `## Section 20. Governing Law and Venue`) even when each topic
	// is a small fraction of total query terms.
	qWords, _ := tokenize(query)
	qInfoWords := make(map[string]bool, len(qWords))
	addInfoWord := func(w string) {
		if len(w) >= 3 && !vagueFillerWords[w] {
			qInfoWords[w] = true
		}
	}
	for _, w := range qWords {
		addInfoWord(w)
		if strings.ContainsAny(w, "_-") {
			for _, part := range strings.FieldsFunc(w, func(r rune) bool { return r == '_' || r == '-' }) {
				addInfoWord(part)
			}
		}
	}
	hdrWordDocFreq := map[string]int{}
	hdrTokens := make([][]string, len(secs))
	for si, s := range secs {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(lines[s.start], "\r"))
		ws, _ := tokenize(body)
		hdrTokens[si] = ws
		seen := map[string]bool{}
		for _, w := range ws {
			if !seen[w] {
				seen[w] = true
				hdrWordDocFreq[w]++
			}
		}
	}
	hdrRareCap := max(2, len(secs)/5)

	globalMax := 0.0
	for i := range n {
		if !blank[i] && out[i] > globalMax {
			globalMax = out[i]
		}
	}
	if globalMax <= 0.04 {
		return out
	}

	mostlyBoilerplate := contentSecCnt >= 6 && boilerplateSecCnt*2 >= contentSecCnt
	for si, s := range secs {
		if isBoilerplateSec[si] || (s.level == 1 && s.end == s.start) {
			continue
		}
		hdrScore := out[s.start]
		secPeak := hdrScore
		for i := s.start; i <= s.end; i++ {
			if !blank[i] && out[i] > secPeak {
				secPeak = out[i]
			}
		}
		rareHdrHits := 0
		seenHit := map[string]bool{}
		for _, w := range hdrTokens[si] {
			if qInfoWords[w] && !seenHit[w] && hdrWordDocFreq[w] <= hdrRareCap {
				seenHit[w] = true
				rareHdrHits++
			}
		}
		isUniqueAnomaly := mostlyBoilerplate && secTmpl[si] != "" && secTmplFreq[secTmpl[si]] == 1 && (s.end-s.start+1) <= 18
		isHotSec := hdrScore >= 0.30*globalMax || secPeak >= 0.45*globalMax || rareHdrHits >= 2
		if !isHotSec && !isUniqueAnomaly {
			continue
		}
		strength := max(secPeak, 0.58*globalMax)
		if hdrFloor := min(0.75, max(0.42, 0.72*strength)); hdrFloor > out[s.start] {
			out[s.start] = hdrFloor
		}
		// Lift up to 10 non-blank, non-boilerplate lead lines directly beneath the
		// matched heading (e.g. clause N.1, bullet lists, ticket/initiative card fields).
		bodyFloor := min(0.55, max(0.34, 0.52*strength))
		lifted := 0
		for i := s.start + 1; i <= s.end && lifted < 10; i++ {
			if blank[i] || isRepetitiveLine[i] {
				continue
			}
			if out[i] < bodyFloor {
				out[i] = bodyFloor
			}
			lifted++
		}
	}

	return out
}

// isLeadingTabularHeader reports whether line 0 looks like a CSV/TSV/pipe header
// row (text column names, no purely numeric cells) so structured tables never
// lose their column schema when trimmed.
func isLeadingTabularHeader(lines []string) bool {
	if len(lines) < 3 {
		return false
	}
	h := strings.TrimSpace(strings.TrimSuffix(lines[0], "\r"))
	if h == "" {
		return false
	}
	for _, sep := range []byte{',', '\t', '|'} {
		cols := isDelimitedTableRow(h, sep)
		if cols < 3 {
			continue
		}
		row1 := strings.TrimSpace(strings.TrimSuffix(lines[1], "\r"))
		if isDelimitedTableRow(row1, sep) != cols {
			continue
		}
		// Header cells should mostly contain letters (column identifiers)
		parts := strings.Split(h, string(sep))
		letterCols := 0
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" && strings.IndexFunc(p, unicode.IsLetter) >= 0 {
				letterCols++
			}
		}
		if letterCols*2 >= len(parts) {
			return true
		}
	}
	return false
}
