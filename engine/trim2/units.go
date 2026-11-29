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
	rustFnNameRe  = regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:fn|struct|enum|trait|impl)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	goTypeNameRe  = regexp.MustCompile(`^(?:type|var|const)\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
	identCallRe   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]{3,})\s*\(`)
	identWordRe   = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]{4,})\b`)
)

func extractDeclName(tb string) (string, bool) {
	for _, re := range []*regexp.Regexp{goFuncNameRe, pyDefNameRe, jsFnNameRe, rustFnNameRe, goTypeNameRe} {
		if m := re.FindStringSubmatch(tb); len(m) == 2 {
			return m[1], true
		}
	}
	return "", false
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
		for j := s; j <= limit; j++ {
			if blank[j] {
				continue
			}
			lineNoCR := strings.TrimSuffix(lines[j], "\r")
			body, _ := stripLineNumberInfo(lineNoCR)
			tb := strings.TrimSpace(body)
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

// applyCodeUnitPooling boosts lines inside high-relevance functions/methods/types,
// propagates relevance along 2-hop within-file call/reference edges, and gently
// folds clearly cold unrelated boilerplate units so token budget concentrates on
// the functions that actually answer the query.
func applyCodeUnitPooling(lines []string, scores []float64, blank []bool, indent []int, query string) []float64 {
	units := segmentCodeUnits(lines, blank, indent)
	if len(units) == 0 {
		return scores
	}
	n := len(scores)
	out := make([]float64, n)
	copy(out, scores)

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
	unitDirectlyNamed := make([]bool, len(units))
	for ui, u := range units {
		if len(u.name) < 4 {
			continue
		}
		if qWordSet[strings.ToLower(u.name)] {
			unitDirectlyNamed[ui] = true
			continue
		}
		for _, s := range qSyms {
			if s == u.name {
				unitDirectlyNamed[ui] = true
				break
			}
		}
	}

	unitPeak := make([]float64, len(units))
	unitMean := make([]float64, len(units))
	unitHasPin := make([]bool, len(units))
	for ui, u := range units {
		var mx, sum float64
		cnt := 0
		if unitDirectlyNamed[ui] {
			unitHasPin[ui] = true
		}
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
			if strings.HasPrefix(tb, "//") || strings.HasPrefix(tb, "#") || strings.HasPrefix(tb, "/*") || strings.HasPrefix(tb, "*") {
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
			if !unitHasPin[ui] {
				ln := lines[i]
				if criticalErrPinRe.MatchString(ln) {
					unitHasPin[ui] = true
				} else {
					for _, s := range qSyms {
						if strings.Contains(ln, s) {
							unitHasPin[ui] = true
							break
						}
					}
					if !unitHasPin[ui] && len(qComps) > 0 {
						low := strings.ToLower(ln)
						for _, c := range qComps {
							if strings.Contains(low, c) {
								unitHasPin[ui] = true
								break
							}
						}
					}
				}
			}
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
	//   even on large real-world Go/Python files where Stage-2 peaks sit at 0.15-0.35.
	// - Larger hot units (86..160 lines): lift local ±3 line windows around matched internal
	//   lines + declaration signature without force-keeping unrelated boilerplate lines.
	hotUnitThresh := max(0.08, 0.62*globalMax)
	hotUnit := make([]bool, len(units))
	for ui, u := range units {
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
	// with a clear top match (globalMax >= 0.12), attenuate clearly cold boilerplate
	// units so Viterbi drops unrelated functions cleanly rather than scattering stray
	// fragments across the file. Never attenuate any unit that is hot, call-graph-reached,
	// or mentions an exact query symbol / error pin.
	if len(units) >= 6 && globalMax >= 0.12 {
		coldCutoff := 0.42 * globalMax
		for ui, u := range units {
			if hotUnit[ui] || propagated[ui] > 0 || unitHasPin[ui] || unitPeak[ui] >= coldCutoff {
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
