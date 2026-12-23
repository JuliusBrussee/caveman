// Package trim is query-aware context compression: given a context and the
// current ask it returns a verbatim subset of the context's lines, in their
// original order, with one short marker line where lines were removed. It
// never rewrites a line.
//
// Each line is scored by a small embedded two-stage gradient-boosted tree
// model over lexical, structural, positional and contextual features; an
// operating point turns the scores into a selection (via exact O(N) Viterbi
// token-knapsack DP with payload-shape calibration, or legacy thresholding).
// Pure Go, deterministic, no network and no files at runtime. It fails closed:
// an unknown operating point, an unusable model, a blank or vague query, a
// small or oversized input, a line that reads as a marker or a cut too small
// to matter returns the context unchanged.
package trim2

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

const (
	maxContextBytes = 8 << 20
	maxContextLines = 200_000
	maxQueryBytes   = 8 << 10
)

const MaxContextBytes = maxContextBytes

// Payload shape classes detected in O(N) from line structure (zero oracle labels).
const (
	ShapeCode       = "code"
	ShapeDiff       = "diff"
	ShapeLog        = "log"
	ShapeGrep       = "grep"
	ShapeStructured = "structured"
	ShapeProse      = "prose"
)

// Policy turns line scores into a selection.
type Policy struct {
	// Legacy threshold knobs (used when Lambda <= 0).
	// Floor keeps every line scoring at least this share of the context's best line.
	Floor float64 `json:"floor,omitempty"`
	// AbsFloor, when > 0, also requires a line's probability to be at least
	// this absolute threshold (unless kept by TopK or Mass).
	AbsFloor float64 `json:"abs_floor,omitempty"`
	// Mass, when > 0 (in (0, 1]), enables nucleus (top-P) selection.
	Mass float64 `json:"mass,omitempty"`

	// Viterbi DP token-knapsack knobs (enabled when Lambda > 0).
	// Maximizes sum_{i kept}(pEff[i]^ProbPower - effLam * tok[i]^TokenBeta)
	//         - sum_{omitted runs}(effLam * MarkerTokens^TokenBeta)
	//         + sum_{adjacent kept}(Cohesion * min(pEff[i], pEff[i-1]))
	Lambda       float64            `json:"lambda,omitempty"`
	ProbPower    float64            `json:"prob_power,omitempty"`
	TokenBeta    float64            `json:"token_beta,omitempty"`
	MarkerTokens float64            `json:"marker_tokens,omitempty"`
	Cohesion     float64            `json:"cohesion,omitempty"`
	RelMix       float64            `json:"rel_mix,omitempty"`    // blends p[i] with p[i]/maxP (0..1) for cross-domain calibration
	MeanScale    float64            `json:"mean_scale,omitempty"` // scales lambda by (meanP/0.08)^MeanScale to align short high-prob vs long low-prob contexts
	ShapeScale   map[string]float64 `json:"shape_scale,omitempty"`

	// TopK always keeps the K best-scoring non-blank lines.
	TopK int `json:"top_k,omitempty"`
	// Context keeps this many lines on each side of a seed line.
	Context int `json:"context,omitempty"`
	// PadMinShare, when > 0, applies Context padding only around seed lines
	// whose score is at least PadMinShare * best_score.
	PadMinShare float64 `json:"pad_min_share,omitempty"`
	// CodeContext / CodePadMinShare apply extra local context around high-score
	// lines in source-code payloads (protecting control-flow guards and Edit blocks).
	CodeContext     int     `json:"code_context,omitempty"`
	CodePadMinShare float64 `json:"code_pad_min_share,omitempty"`
	// Headers keeps up to this many enclosing block headers (after stripping
	// any line-number gutter) and, when > 0, the opening section line.
	Headers int `json:"headers,omitempty"`
	// CodeHeaders overrides Headers (when > Headers) for ShapeCode payloads so
	// enclosing function/class/if-guard chains stay verbatim.
	CodeHeaders int `json:"code_headers,omitempty"`
	// KeepHead and KeepTail always preserve the first/last non-blank lines.
	KeepHead int `json:"keep_head,omitempty"`
	KeepTail int `json:"keep_tail,omitempty"`
	// Gap fills a run of at most this many removed lines between kept lines.
	Gap int `json:"gap,omitempty"`
	// MaxGapBytes, when > 0, fills a gap of <= Gap lines only when the removed
	// lines total at most MaxGapBytes.
	MaxGapBytes int `json:"max_gap_bytes,omitempty"`
	// MinChars returns contexts shorter than this unchanged.
	MinChars int `json:"min_chars,omitempty"`
	// MinCodeChars, when > MinChars, fails closed on small active code files
	// so Edit / apply_patch blocks are never broken.
	MinCodeChars int `json:"min_code_chars,omitempty"`
	// MinQueryTerms, when > 0, fails closed when the query has fewer than this
	// many informative (non-stopword) terms and no code/path/error identifiers.
	MinQueryTerms int `json:"min_query_terms,omitempty"`
	// MinCut returns the context unchanged when the selection would remove
	// less than this share of its bytes.
	MinCut float64 `json:"min_cut,omitempty"`
}

// Points are the named operating points, from conservative to maximum compression.
var Points = map[string]Policy{
	"conservative": {
		Lambda: 0.0060, ProbPower: 1.15, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, MeanScale: 0.85,
		ShapeScale: map[string]float64{ShapeCode: 0.90, ShapeDiff: 1.05, ShapeGrep: 1.25, ShapeStructured: 1.20, ShapeLog: 1.50, ShapeProse: 1.25},
		TopK: 3, Headers: 1, CodeHeaders: 3, CodeContext: 1, CodePadMinShare: 0,
		Gap: 1, MaxGapBytes: 40, MinChars: 512, MinCodeChars: 1200, MinQueryTerms: 2, MinCut: 0.05,
	},
	"balanced": {
		Lambda: 0.0130, ProbPower: 1.0, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, MeanScale: 0.40,
		ShapeScale: map[string]float64{ShapeCode: 0.85, ShapeDiff: 1.00, ShapeGrep: 1.20, ShapeStructured: 1.15, ShapeLog: 1.45, ShapeProse: 1.05},
		TopK: 3, Headers: 1, CodeHeaders: 3, CodeContext: 1, CodePadMinShare: 0,
		Gap: 1, MaxGapBytes: 40, MinChars: 512, MinCodeChars: 900, MinQueryTerms: 2, MinCut: 0.05,
	},
	"aggressive": {
		Lambda: 0.0155, ProbPower: 1.05, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, MeanScale: 0.40,
		ShapeScale: map[string]float64{ShapeCode: 0.95, ShapeDiff: 1.05, ShapeGrep: 1.25, ShapeStructured: 1.20, ShapeLog: 1.50, ShapeProse: 1.15},
		TopK: 3, Headers: 1, CodeHeaders: 2,
		Gap: 1, MaxGapBytes: 40, MinChars: 512, MinCodeChars: 512, MinQueryTerms: 1, MinCut: 0.05,
	},
	"max": {
		Lambda: 0.0190, ProbPower: 1.15, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, MeanScale: 0.40,
		ShapeScale: map[string]float64{ShapeCode: 1.00, ShapeDiff: 1.05, ShapeGrep: 1.25, ShapeStructured: 1.20, ShapeLog: 1.45, ShapeProse: 1.15},
		TopK: 3, Headers: 1, CodeHeaders: 2,
		Gap: 1, MaxGapBytes: 40, MinChars: 512, MinCodeChars: 512, MinQueryTerms: 1, MinCut: 0.05,
	},
	// smart_max pairs Edit-safe balanced pruning on source code and diffs with
	// max pruning on high-volume non-code outputs (logs, search, prose, dumps).
	// Shape dispatch happens deterministically from context bytes inside Compress.
	"smart_max": {
		Lambda: 0.0190, ProbPower: 1.15, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, MeanScale: 0.40,
		TopK: 3, Headers: 1, CodeHeaders: 3, CodeContext: 1, CodePadMinShare: 0,
		Gap: 1, MaxGapBytes: 40, MinChars: 512, MinCodeChars: 900, MinQueryTerms: 2, MinCut: 0.05,
	},
}

// DefaultPoint is used when Options.Point is empty.
const DefaultPoint = "balanced"

// Options selects how much to keep.
type Options struct {
	Point  string
	Policy *Policy
	// Forest, when non-nil, overrides the embedded model (for offline evals).
	Forest *Forest
	// AnnotateOmitted, when true, appends compact verified summaries of each
	// omitted run (e.g. verified 0 error/warn counts on logs, omitted symbol
	// ranges on code, omitted file paths on diffs) so coding agents trust
	// elided spans without making speculative recovery calls. Defaults to false
	// to keep bare `… N lines …` markers for golden compatibility.
	AnnotateOmitted bool
}

// Result is the outcome of one Compress call.
type Result struct {
	Output                  string
	KeptLines, RemovedLines int
	Point                   string
	Policy                  Policy
	Unchanged               bool
	Reason                  string
}

// Compress keeps the lines of context that the query needs. A blank query is
// no query: the context comes back unchanged.
func Compress(context, query string, opts Options) Result {
	name, policy := opts.Point, Policy{}
	if opts.Policy != nil {
		name, policy = "custom", *opts.Policy
	} else {
		if name == "" {
			name = DefaultPoint
		}
		p, ok := Points[name]
		if !ok {
			return unchanged(context, name, policy, "unknown operating point")
		}
		policy = p
	}
	nLines := lineCount(context)
	switch {
	case strings.TrimSpace(query) == "":
		return unchanged(context, name, policy, "no query")
	case len(context) < policy.MinChars:
		return unchanged(context, name, policy, "context below the minimum size")
	case len(context) > maxContextBytes:
		return unchanged(context, name, policy, "context over 8 MiB")
	case nLines > maxContextLines:
		return unchanged(context, name, policy, "context over 200,000 lines")
	case nLines <= max(3, policy.TopK):
		return unchanged(context, name, policy, "cut below the minimum")
	case strings.Contains(context, "…") && markerLine.MatchString(context):
		return unchanged(context, name, policy, "context has a line that reads as an elision marker")
	}
	splitLines := strings.Split(context, "\n")
	shape := ClassifyShape(splitLines)
	if opts.Policy == nil && name == "smart_max" {
		smartMinTerms := policy.MinQueryTerms
		if shape == ShapeCode || shape == ShapeDiff {
			policy = Points["balanced"]
		} else {
			policy = Points["max"]
		}
		if smartMinTerms > policy.MinQueryTerms {
			policy.MinQueryTerms = smartMinTerms
		}
	}
	switch {
	case policy.MinQueryTerms > 0 && isExhaustiveQuery(query):
		return unchanged(context, name, policy, "exhaustive query")
	case policy.MinQueryTerms > 0 && isVagueQuery(query, policy.MinQueryTerms):
		return unchanged(context, name, policy, "vague query")
	case policy.MinCodeChars > policy.MinChars && len(context) < policy.MinCodeChars && shape == ShapeCode:
		return unchanged(context, name, policy, "small active code file")
	}
	var (
		lines  []string
		scores []float64
		err    error
	)
	if opts.Forest != nil {
		lines, scores = ScoreWith(opts.Forest, context, query)
	} else {
		lines, scores, err = Score(context, query)
		if err != nil {
			return unchanged(context, name, policy, err.Error())
		}
	}
	scores = refineScoresForSelection(lines, scores, query, shape)
	out, kept := policy.applyWithOptions(lines, scores, opts.AnnotateOmitted)
	if float64(normByteLen(out)) > float64(normByteLen(context))*(1-policy.MinCut) {
		return unchanged(context, name, policy, "cut below the minimum")
	}
	return Result{Output: out, KeptLines: kept, RemovedLines: nLines - kept, Point: name, Policy: policy}
}

func normByteLen(s string) int {
	return len(s) - strings.Count(s, "\r\n")
}

func refineScoresForSelection(lines []string, scores []float64, query, shape string) []float64 {
	n := len(lines)
	if n == 0 || len(scores) != n {
		return scores
	}
	blank := make([]bool, n)
	indent := make([]int, n)
	for i, ln := range lines {
		noCR := strings.TrimSuffix(ln, "\r")
		body, _ := stripLineNumberInfo(noCR)
		blank[i] = strings.TrimSpace(body) == ""
		indent[i] = indentOf(noCR)
	}
	refined := applySemanticAndDecoyAdjustments(lines, scores, blank, query, shape)
	switch shape {
	case ShapeCode:
		refined = applyCodeUnitPooling(lines, refined, blank, indent, query)
	case ShapeDiff:
		refined = applyDiffUnitPooling(lines, refined, blank, query)
	case ShapeProse:
		refined = applyProseSectionPooling(lines, refined, blank, query)
	}
	return refined
}

// Score splits context at "\n" and returns its lines with each line's keep
// probability for the query; blank lines score 0. Fails closed on oversized
// inputs matching Compress's safety caps.
func Score(context, query string) ([]string, []float64, error) {
	if len(context) > maxContextBytes {
		return nil, nil, fmt.Errorf("context over 8 MiB")
	}
	if lineCount(context) > maxContextLines {
		return nil, nil, fmt.Errorf("context over 200,000 lines")
	}
	m, err := model()
	if err != nil {
		return nil, nil, err
	}
	lines, scores := ScoreWith(m, context, query)
	return lines, scores, nil
}

// ScoreWith scores context with an explicit Forest (supports both single-stage
// KEEP v1 and two-stage contextual stacked KEEP v2 models).
func ScoreWith(m *Forest, context, query string) ([]string, []float64) {
	if m.stage2 == nil {
		lines, rows := LineFeatures(context, query)
		blank := blankLines(lines)
		scores := make([]float64, len(lines))
		m.rawRows(rows, blank, scores)
		for i := range scores {
			if !blank[i] {
				scores[i] = sigmoid(scores[i])
			}
		}
		return lines, scores
	}
	lines, rows, aux := LineFeaturesWithAux(context, query)
	blank := blankLines(lines)
	raw1 := make([]float64, len(lines))
	m.rawRows(rows, blank, raw1)
	rows2 := BuildStage2RowsWithAux(lines, rows, raw1, aux)
	scores := make([]float64, len(lines))
	m.stage2.rawRows(rows2, blank, scores)
	for i := range scores {
		if !blank[i] {
			scores[i] = sigmoid(scores[i])
		}
	}
	return lines, scores
}

// blankLines marks the lines ScoreWith leaves at score 0.
func blankLines(lines []string) []bool {
	blank := make([]bool, len(lines))
	for i, line := range lines {
		blank[i] = strings.TrimSpace(line) == ""
	}
	return blank
}

// sampleShapeIndices picks up to 90 non-blank line indices spread across head,
// middle, and tail so long file docstrings or git-show commit messages never
// blind shape detection.
func sampleShapeIndices(lines []string) []int {
	nonBlank := make([]int, 0, min(len(lines), 256))
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			nonBlank = append(nonBlank, i)
		}
	}
	if len(nonBlank) <= 90 {
		return nonBlank
	}
	out := make([]int, 0, 90)
	// First 45 non-blank lines
	out = append(out, nonBlank[:45]...)
	// Middle 25 non-blank lines
	midStart := (len(nonBlank) - 25) / 2
	if midStart < 45 {
		midStart = 45
	}
	midEnd := min(len(nonBlank)-20, midStart+25)
	if midEnd > midStart {
		out = append(out, nonBlank[midStart:midEnd]...)
	}
	// Last 20 non-blank lines
	out = append(out, nonBlank[len(nonBlank)-20:]...)
	return out
}

func isDelimitedTableRow(s string, sep byte) int {
	n := strings.Count(s, string(sep))
	if n < 2 {
		return 0
	}
	if sep == ',' {
		// Prose sentences like "A, B, and C." put a space after every comma and end
		// with punctuation; real CSV rows rarely have ", " on every comma.
		if strings.Count(s, ", ") == n && (strings.HasSuffix(s, ".") || strings.HasSuffix(s, ";") || strings.Contains(s, " and ")) {
			return 0
		}
	}
	return n + 1
}

var (
	codeExtraPrefixes = []string{
		"#!/", "set -", "export ", "echo ", "rsync ", "systemctl ", "chmod ", "mkdir ",
		"create table ", "create policy ", "create or replace ", "create index ", "create function ", "create view ",
		"select ", "insert into ", "alter table ", "drop table ", "update ", "delete from ", "with check ",
		"resource \"", "data \"", "module \"", "variable \"", "output \"", "provider \"", "terraform {",
		"from ", "workdir ", "copy ", "run ", "env ", "expose ", "cmd ", "entrypoint ", "arg ",
		".phony:", "elif ", "else:", "except ", "finally:", "try:", "with ", "yield ", "raise ",
	}
	logfmtLevelRe = regexp.MustCompile(`(?i)(?:\blevel=(?:info|debug|trace|warn|warning|error|fatal|panic)\b|"level"\s*:\s*"(?:info|debug|trace|warn|warning|error|fatal|panic)"|\[(?:info|debug|trace|warn|warning|error|fatal|crit)\])`)
)

// ClassifyShape detects the payload shape deterministically in O(1) over up to
// 90 non-blank lines sampled from head, middle, and tail (zero oracle labels).
func ClassifyShape(lines []string) string {
	idxs := sampleShapeIndices(lines)
	if len(idxs) == 0 {
		return ShapeProse
	}
	var (
		sampled, diffHdrHits, diffHits, jsonHits, jsonElemHits, ndjsonHits int
		kvHits, grepHits, arrowGutterHits, numGutterHits, colonGutterHits  int
		codeHits, strongCodeHits, mdHeadingHits, mdSubHeadHits, mdFlagHits, errHits int
		noiseHits, tsHits, traceHits, testRunnerHits, totalLen             int
		csvCols, tsvCols, pipeCols                                         = map[int]int{}, map[int]int{}, map[int]int{}
		prevColonLineNum, colonJumpHits                                    = -1, 0
	)
	tmpls := map[string]struct{}{}
	for _, idx := range idxs {
		line := strings.TrimSuffix(lines[idx], "\r")
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		sampled++
		totalLen += len(t)
		body, hasG, isArrow := stripLineNumberDetailed(line)
		tb := strings.TrimSpace(body)
		bo := strings.ToLower(tb)

		if isArrow {
			arrowGutterHits++
		}
		if hasG {
			numGutterHits++
			if !isArrow {
				// Detect single-file `rg -n` (`42:match`) with non-consecutive line numbers.
				if colonIdx := strings.IndexByte(t, ':'); colonIdx > 0 && colonIdx <= 7 {
					allDig := true
					num := 0
					for k := 0; k < colonIdx; k++ {
						if t[k] < '0' || t[k] > '9' {
							allDig = false
							break
						}
						num = num*10 + int(t[k]-'0')
					}
					if allDig {
						colonGutterHits++
						if prevColonLineNum >= 0 && num-prevColonLineNum > 1 {
							colonJumpHits++
						}
						prevColonLineNum = num
					}
				}
			}
		}
		if strings.HasPrefix(bo, "diff --git") || strings.HasPrefix(bo, "@@ ") || strings.HasPrefix(bo, "@@-") ||
			strings.HasPrefix(bo, "+++ ") || strings.HasPrefix(bo, "--- a/") {
			diffHdrHits++
			diffHits++
		} else if (strings.HasPrefix(bo, "+") && !strings.HasPrefix(bo, "+++")) ||
			(strings.HasPrefix(bo, "-") && !strings.HasPrefix(bo, "---") && !strings.HasPrefix(bo, "- ") && !strings.HasPrefix(bo, "--")) {
			diffHits++
		}
		if strings.HasPrefix(bo, "--") && len(bo) > 2 && bo[2] >= 'a' && bo[2] <= 'z' {
			mdFlagHits++
		}
		if strings.HasPrefix(tb, "{") && strings.HasSuffix(tb, "}") && strings.Contains(tb, `":`) {
			ndjsonHits++
		}
		if strings.HasPrefix(bo, `"`) && strings.Contains(bo, `":`) {
			jsonHits++
		} else if (strings.HasPrefix(bo, `"`) && (strings.HasSuffix(bo, `",`) || strings.HasSuffix(bo, `"`))) ||
			bo == "[" || bo == "]" || bo == "{" || bo == "}" || bo == "}," {
			jsonElemHits++
		}
		if isTimestampLogLine(tb) {
			tsHits++
		}
		if strings.HasPrefix(bo, "traceback (most recent call last)") ||
			strings.HasPrefix(bo, "goroutine ") ||
			(strings.HasPrefix(bo, "panic:") && !strings.Contains(bo, "(")) ||
			(strings.Contains(bo, `file "`) && strings.Contains(bo, ", line ")) {
			traceHits++
		}
		if strings.HasPrefix(bo, "=== run") || strings.HasPrefix(bo, "--- pass:") ||
			strings.HasPrefix(bo, "--- fail:") || strings.HasPrefix(bo, "=== test session starts") ||
			strings.HasPrefix(bo, "failed ") || strings.HasPrefix(bo, "fail\t") {
			testRunnerHits++
		}
		if isKeyValue(bo) && !isTimestampLogLine(tb) {
			kvHits++
		}
		if hasPathLine(tb) {
			grepHits++
		}
		// Markdown headings ("# Title", "## Overview") have a space and title text.
		isMDHead := strings.HasPrefix(tb, "#") && strings.HasPrefix(strings.TrimLeft(tb, "#"), " ") &&
			!strings.HasPrefix(bo, "#include") && !strings.HasPrefix(bo, "#!/")
		if isMDHead {
			mdHeadingHits++
			if strings.HasPrefix(tb, "##") {
				mdSubHeadHits++
			}
		}
		isPyAssign := strings.Contains(bo, " = ") && !strings.HasPrefix(bo, `"`)
		isCodeLine := hasAnyPrefix(bo, sigWords) || isReturnControl(bo) || isImportDecl(bo) ||
			isClosingPunct(bo) || (isCommentLine(bo) && !isMDHead) ||
			hasAnyPrefix(bo, codeExtraPrefixes) ||
			(strings.ContainsAny(bo, "{};") && ndjsonHits == 0 && !strings.HasPrefix(bo, `"`) && !strings.HasPrefix(tb, "{")) ||
			isPyAssign || strings.HasPrefix(body, "\t")
		if isCodeLine {
			codeHits++
		}
		if hasAnyPrefix(bo, sigWords) || isReturnControl(bo) || isImportDecl(bo) ||
			hasAnyPrefix(bo, codeExtraPrefixes) || isClosingPunct(bo) {
			strongCodeHits++
		}
		if containsAny(bo, errorWords) {
			errHits++
		}
		if isNoiseLogLine(tb, bo, bo) || logfmtLevelRe.MatchString(tb) {
			noiseHits++
		}
		if c := isDelimitedTableRow(tb, ','); c >= 3 {
			csvCols[c]++
		}
		if c := isDelimitedTableRow(tb, '\t'); c >= 3 {
			tsvCols[c]++
		}
		if c := isDelimitedTableRow(tb, '|'); c >= 3 {
			pipeCols[c]++
		}
		tmpls[template(tb)] = struct{}{}
	}
	if sampled == 0 {
		return ShapeProse
	}
	f := float64(sampled)

	// 1. Explicit git diffs (head/middle/tail sampling catches git show and -U20).
	if diffHdrHits >= 2 || (diffHdrHits >= 1 && float64(diffHits)/f >= 0.04) || (float64(diffHits)/f >= 0.14 && mdFlagHits == 0) {
		return ShapeDiff
	}
	// 2. Explicit stack traces and test-runner logs.
	if traceHits >= 2 || testRunnerHits >= 2 {
		return ShapeLog
	}
	// 3. Timestamped, logfmt, NDJSON, or noisy logs take precedence over Read
	// arrow gutters, kvHits, and codeHits so logs opened via Claude Code Read
	// still receive log-shape scoring, decoy dampening, and verified invariants.
	if sampled >= 6 && (float64(tsHits)/f >= 0.25 || float64(ndjsonHits)/f >= 0.35 ||
		(float64(noiseHits)/f >= 0.18 && float64(strongCodeHits)/f < 0.15 && mdHeadingHits == 0 && mdFlagHits == 0)) {
		return ShapeLog
	}
	// 4. Consistent delimited tables (CSV / TSV / pipe) take precedence over
	// Read arrow gutters, numeric gutters, and log fallback.
	maxMode := func(m map[int]int) int {
		best := 0
		for _, cnt := range m {
			if cnt > best {
				best = cnt
			}
		}
		return best
	}
	if sampled >= 5 && (float64(maxMode(csvCols))/f >= 0.55 || float64(maxMode(tsvCols))/f >= 0.55 || float64(maxMode(pipeCols))/f >= 0.55) &&
		float64(strongCodeHits)/f < 0.15 {
		return ShapeStructured
	}
	// 5. Grep output (`path/file.ext:line: ...` or single-file `rg -n` with
	// jumping line numbers), including when read from a saved file via Read.
	if (float64(grepHits)/f >= 0.25 && float64(strongCodeHits)/f < 0.15) || (float64(colonGutterHits)/f >= 0.40 && colonJumpHits >= 3) {
		return ShapeGrep
	}
	// 6. JSON (objects or arrays of strings) and pure YAML/TOML key-value configs
	// (guarded against CSS/Python/source code and Markdown documents with ## headings).
	if float64(jsonHits)/f >= 0.20 ||
		(sampled >= 6 && float64(jsonHits+jsonElemHits)/f >= 0.65) ||
		(sampled >= 6 && float64(kvHits)/f >= 0.45 && mdSubHeadHits < 2 && float64(strongCodeHits)/f < 0.12 && float64(codeHits)/f < 0.20 && float64(noiseHits)/f < 0.10) {
		return ShapeStructured
	}
	// 7. Markdown prose with headings (guarded against Python `# comment` code).
	if (mdSubHeadHits >= 2 && float64(strongCodeHits)/f < 0.12) ||
		(mdHeadingHits >= 1 && float64(strongCodeHits)/f < 0.15 && float64(numGutterHits)/f < 0.30) ||
		(mdHeadingHits >= 2 && float64(strongCodeHits)/f < 0.08 && float64(codeHits)/f < 0.15) {
		return ShapeProse
	}
	// 8. Explicit Read-tool arrow gutters ("   42→...") on non-log/non-grep/non-markdown
	// files are source code (Go, Python, JS/TS/TSX, Rust, CSS, SQL, Bash).
	if float64(arrowGutterHits)/f >= 0.30 {
		return ShapeCode
	}
	// 9. Source code (with or without line-number gutters, including Python/Bash/SQL/Dockerfile/Makefile,
	// and Python files with long leading triple-quoted docstrings).
	if float64(strongCodeHits)/f >= 0.16 || (float64(codeHits)/f >= 0.24 && float64(noiseHits)/f < 0.18) ||
		(strongCodeHits >= 2 && strings.Contains(lines[idxs[0]], `"""`)) {
		return ShapeCode
	}
	// Single-file `rg -n` (`42:matching line`) has numeric `:` gutters without arrow gutters.
	if float64(numGutterHits)/f >= 0.30 && float64(arrowGutterHits)/f < 0.10 {
		return ShapeGrep
	}
	tmplRatio := float64(len(tmpls)) / f
	if sampled >= 8 && (tmplRatio <= 0.55 || float64(errHits)/f >= 0.08) {
		return ShapeLog
	}
	if float64(totalLen)/f < 90 && tmplRatio <= 0.72 && mdFlagHits == 0 {
		return ShapeLog
	}
	return ShapeProse
}

var wholeContentExhaustiveRe = regexp.MustCompile(
	`(?i)(?:` +
		`\b(?:review|audit|check|read|inspect|summarize|explain)\s+(?:the\s+|this\s+)?(?:whole|entire|full|complete|all)\b` +
		`|\b(?:count|list|find|check|verify|enumerate|show|give|extract|compare|sum|total|dump|print)\s+(?:me\s+)?(?:all|every)\b` +
		`|\bhow\s+many\b` +
		`|\b(?:count|sum|enumerate)\s+(?:the\s+)?\w+\b` +
		`|\bwhat\s+are\s+all\b` +
		`|\bwhich\s+files\b` +
		`|\blist\s+(?:the\s+)?(?:endpoints|routes|functions|methods|keys|vars|variables|env|environment|errors|tests|files|items|rows|records|imports|dependencies|fields|options|flags)\b` +
		`|\bevery\s+(?:single\s+)?(?:line|file|occurrence|match|instance|item|test|error|function|method|route|endpoint|field|key|row|record|entry|warning|import|config|case|branch|call|note)\b` +
		`|\bline\s+by\s+line\b` +
		`|(?:逐行|整个文件|所有函数|全部文件|列出所有|统计所有|todo\s+el\s+archivo|l[ií]nea\s+por\s+l[ií]nea)` +
		`)`,
)

var bareContinuationRe = regexp.MustCompile(
	`(?i)^\s*(?:fix\s+it|continue|proceed|go\s+ahead|yes|ok|okay|do\s+it|looks?\s+good|lgtm|ship\s+it)[\s.,!?]*$`,
)

var criticalErrPinRe = regexp.MustCompile(
	`(?i)(?:` +
		`\berror:|(?-i:\bERROR\s+\S)|\blevel=(?:error|fatal|panic)\b|"level"\s*:\s*"(?:error|fatal|panic)"|\[(?:error|fatal|crit)\]` +
		`|exception:|traceback\b|panic:|fatal:` +
		`|\b(?:assertionerror|typeerror|syntaxerror|referenceerror|keyerror|valueerror|runtimeerror|attributeerror|importerror|modulenotfounderror|nullpointerexception)\b` +
		`|\b(?:oomkilled|econnrefused|etimedout|sigsegv|segfault)\b` +
		`|\bstatus[=:]\s*5\d\d\b` +
		`|---\s+fail:|^\s*fail\t|^\s*failed\s+\S|(?-i:^\s*FAIL\s+\S)` +
		`)`,
)

// criticalErrPinKeywords holds, lower-cased, a word every criticalErrPinRe
// alternative needs: error (with the named *error types), level, fatal,
// crit, exception, traceback, panic, status, fail, and the signal and errno
// names.
var criticalErrPinKeywords = [...]string{
	"error", "level", "fatal", "crit", "exception", "traceback", "panic", "status", "fail",
	"oomkilled", "econnrefused", "etimedout", "sigsegv", "segfault",
}

// isCriticalErrPin is criticalErrPinRe.MatchString with a cheap prefilter:
// an ASCII line that contains none of criticalErrPinKeywords in any case
// cannot match, so it skips the backtracking regexp. Lines with non-ASCII
// bytes always run the regexp, because (?i) also folds K and S to the
// Kelvin and long-s runes.
func isCriticalErrPin(s string) bool {
	if isASCII(s) && !containsAnyFoldASCII(s, criticalErrPinKeywords[:]) {
		return false
	}
	return criticalErrPinRe.MatchString(s)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// containsAnyFoldASCII reports whether s contains any of the lower-case ASCII
// words, ignoring ASCII case.
func containsAnyFoldASCII(s string, words []string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20 // lower-cases letters; words start with letters
		for _, w := range words {
			if w[0] == c && len(s)-i >= len(w) && strings.EqualFold(s[i:i+len(w)], w) {
				return true
			}
		}
	}
	return false
}

// IsWholeContentQuery reports whether query explicitly asks to inspect, count,
// enumerate, or review the entire payload (so even structural body-elision
// should fail closed verbatim).
func IsWholeContentQuery(query string) bool {
	q := strings.TrimSpace(query)
	if len(q) == 0 {
		return false
	}
	if len(q) <= maxQueryBytes {
		return wholeContentExhaustiveRe.MatchString(q)
	}
	head := q[:maxQueryBytes/2]
	tail := q[len(q)-maxQueryBytes/2:]
	return wholeContentExhaustiveRe.MatchString(head) || wholeContentExhaustiveRe.MatchString(tail)
}

func isExhaustiveQuery(query string) bool {
	q := strings.TrimSpace(query)
	if len(q) == 0 {
		return false
	}
	if IsWholeContentQuery(q) {
		return true
	}
	return bareContinuationRe.MatchString(q)
}

// ShouldRefuseQuery reports whether a human query should fail closed verbatim
// under the named operating point (blank, exhaustive whole-file/count-all ask,
// or vague filler-only query). Callers that enrich the scoring query with tool
// metadata should check the bare human query with ShouldRefuseQuery first so
// tool paths cannot bypass vague/exhaustive refusal.
func ShouldRefuseQuery(query, point string) bool {
	if strings.TrimSpace(query) == "" {
		return true
	}
	if point == "" {
		point = DefaultPoint
	}
	p, ok := Points[point]
	if !ok {
		return true
	}
	if p.MinQueryTerms <= 0 {
		return false
	}
	return isExhaustiveQuery(query) || isVagueQuery(query, p.MinQueryTerms)
}

var vagueFillerWords = map[string]bool{
	"ok": true, "okay": true, "yes": true, "yep": true, "sure": true, "thanks": true,
	"continue": true, "go": true, "proceed": true, "done": true, "next": true,
	"please": true, "fix": true, "check": true, "look": true, "help": true,
	"this": true, "that": true, "now": true, "try": true, "again": true, "run": true,
	"do": true, "did": true, "does": true, "can": true, "could": true, "would": true,
	"should": true, "will": true, "have": true, "has": true, "had": true, "just": true,
	"make": true, "work": true, "working": true, "not": true, "still": true,
	"broken": true, "wrong": true, "issue": true, "problem": true, "bug": true,
	"stuff": true, "thing": true, "here": true, "there": true, "you": true,
	"we": true, "me": true, "my": true, "your": true, "same": true, "also": true,
	"yet": true, "lgtm": true, "ship": true, "ahead": true, "good": true,
	"继续": true, "好的": true, "谢谢": true,
}

func isVagueQuery(query string, minTerms int) bool {
	if len(compoundTerms(query)) > 0 || len(exactCaseSymbols(query)) > 0 || len(queryBasenames(query)) > 0 {
		return false
	}
	words, _ := tokenize(query)
	info := 0
	for _, w := range words {
		if len(w) >= 2 && !vagueFillerWords[w] {
			info++
			if info >= minTerms {
				return false
			}
		}
	}
	return true
}

// Apply selects lines by score and renders them: kept lines verbatim, one
// marker line per removed run. Fails closed on mismatched slices and sanitizes
// non-finite scores so callers can never trigger panics or NaN propagation.
func (p Policy) Apply(lines []string, scores []float64) (string, int) {
	return p.applyWithOptions(lines, scores, false)
}

func (p Policy) applyWithOptions(lines []string, scores []float64, annotate bool) (string, int) {
	if len(lines) == 0 {
		return "", 0
	}
	if len(lines) != len(scores) {
		return strings.Join(lines, "\n"), len(lines)
	}
	final := len(lines) > 1 && lines[len(lines)-1] == ""
	if final {
		lines, scores = lines[:len(lines)-1], scores[:len(scores)-1]
	}
	cleanScores := make([]float64, len(scores))
	for i, s := range scores {
		if math.IsNaN(s) || math.IsInf(s, -1) || s < 0 {
			cleanScores[i] = 0
		} else if math.IsInf(s, 1) || s > 1 {
			cleanScores[i] = 1
		} else {
			cleanScores[i] = s
		}
	}
	blank := make([]bool, len(lines))
	indent := make([]int, len(lines))
	section := make([]int, len(lines))
	open := -1
	for i, line := range lines {
		lineNoCR := strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(lineNoCR)
		blank[i] = trimmed == ""
		indent[i] = indentOf(lineNoCR)
		section[i] = open
		body, _ := stripLineNumberInfo(lineNoCR)
		tb := strings.TrimSpace(body)
		if hasAnyPrefix(tb, sectionPrefixes) || len(tb) < 120 && strings.HasPrefix(tb, "[") && strings.HasSuffix(tb, "]") {
			open = i
		}
	}
	shape := ClassifyShape(lines)
	out, kept := renderWithOptions(lines, selectLines(lines, cleanScores, blank, indent, section, shape, p), final, shape, annotate)
	if final {
		out += "\n"
	}
	return out, kept
}

func unchanged(context, name string, policy Policy, reason string) Result {
	return Result{Output: context, KeptLines: lineCount(context), Point: name, Policy: policy, Unchanged: true, Reason: reason}
}

func lineCount(context string) int {
	return strings.Count(strings.TrimSuffix(context, "\n"), "\n") + 1
}

var markerLine = regexp.MustCompile(`(?m)^[ \t]*… \d+ lines?(?: \([^\n]{1,140}\))? …[ \t\r]*$`)

func fastLineTokens(line string) float64 {
	n := len(strings.TrimSpace(line))
	if n == 0 {
		return 0.5
	}
	return max(1.0, float64(n+3)/4.0)
}

// selectViterbi solves the exact O(N) token-knapsack DP over line keep/drop states.
func selectViterbi(lines []string, score []float64, blank []bool, order []int, shape string, p Policy) []bool {
	n := len(score)
	seed := make([]bool, n)
	if n == 0 {
		return seed
	}
	lam := p.Lambda
	if mult, ok := p.ShapeScale[shape]; ok && mult > 0 {
		lam *= mult
	}
	var maxP, sumP float64
	nbCnt := 0
	for i := range n {
		if !blank[i] {
			pr := min(1.0, max(0.0, score[i]))
			if pr > maxP {
				maxP = pr
			}
			sumP += pr
			nbCnt++
		}
	}
	meanP := sumP / float64(max(1, nbCnt))
	if p.MeanScale != 0 && meanP > 0 {
		lam *= math.Pow(max(0.02, meanP)/0.08, p.MeanScale)
	}
	alpha := p.ProbPower
	if alpha <= 0 {
		alpha = 1.0
	}
	beta := p.TokenBeta
	if beta == 0 {
		beta = 0.50
	}
	markerTok := p.MarkerTokens
	if markerTok <= 0 {
		markerTok = 5.5
	}
	mtEff := math.Pow(markerTok, beta)
	if beta < 0 {
		mtEff = 0.7
	}
	mPen := lam * mtEff
	// Scale cohesion proportionally to effLam so low-lambda conservative policies
	// never hit an artificial drop floor.
	cohWeight := p.Cohesion
	if cap := 0.8 * lam; cohWeight > cap {
		cohWeight = cap
	}

	pPow := make([]float64, n)
	tokEff := make([]float64, n)
	relDenom := max(0.05, maxP)
	for i := range n {
		if blank[i] {
			pPow[i] = 0
			if beta < 0 {
				tokEff[i] = 0.25
			} else {
				tokEff[i] = math.Pow(0.5, beta)
			}
			continue
		}
		pr := min(1.0, max(0.0, score[i]))
		if p.RelMix > 0 {
			pr = (1.0-p.RelMix)*pr + p.RelMix*(pr/relDenom)
		}
		if alpha == 1.0 {
			pPow[i] = pr
		} else {
			pPow[i] = math.Pow(pr, alpha)
		}
		if beta < 0 {
			tokEff[i] = 1.0
		} else {
			tokEff[i] = math.Pow(fastLineTokens(lines[i]), beta)
		}
	}

	dp0 := make([]float64, n)
	dp1 := make([]float64, n)
	back0 := make([]uint8, n)
	back1 := make([]uint8, n)

	dp0[0] = -mPen
	dp1[0] = pPow[0] - lam*tokEff[0]

	for i := 1; i < n; i++ {
		from0 := dp0[i-1]
		from1 := dp1[i-1] - mPen
		if from0 >= from1 {
			dp0[i] = from0
			back0[i] = 0
		} else {
			dp0[i] = from1
			back0[i] = 1
		}

		gain := pPow[i] - lam*tokEff[i]
		from0K := dp0[i-1] + gain
		minP := pPow[i]
		if pPow[i-1] < minP {
			minP = pPow[i-1]
		}
		from1K := dp1[i-1] + gain + cohWeight*minP
		if from1K >= from0K {
			dp1[i] = from1K
			back1[i] = 1
		} else {
			dp1[i] = from0K
			back1[i] = 0
		}
	}

	st := uint8(0)
	if dp1[n-1] >= dp0[n-1] {
		st = 1
	}
	for i := n - 1; i >= 0; i-- {
		if st == 1 {
			seed[i] = true
			st = back1[i]
		} else {
			st = back0[i]
		}
	}
	for k := 0; k < p.TopK && k < len(order); k++ {
		seed[order[k]] = true
	}
	return seed
}

func selectLines(lines []string, score []float64, blank []bool, indent, section []int, shape string, p Policy) []bool {
	n := len(score)
	order := make([]int, 0, n)
	totalMass := 0.0
	for i := range score {
		if !blank[i] {
			order = append(order, i)
			totalMass += score[i]
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case score[a] > score[b]:
			return -1
		case score[a] < score[b]:
			return 1
		}
		return 0
	})

	var seed []bool
	if p.Lambda > 0 {
		seed = selectViterbi(lines, score, blank, order, shape, p)
	} else {
		seed = make([]bool, n)
		if len(order) > 0 {
			best := score[order[0]]
			cumMass := 0.0
			targetMass := p.Mass * totalMass
			effAbs := p.AbsFloor
			if mult, ok := p.ShapeScale[shape]; ok && mult > 0 && effAbs > 0 {
				effAbs *= mult
			}
			for k, i := range order {
				if k < p.TopK {
					seed[i] = true
				} else if p.Mass > 0 {
					inMass := cumMass < targetMass
					aboveFloor := p.Floor <= 0 || score[i] >= p.Floor*best
					aboveAbs := effAbs <= 0 || score[i] >= effAbs
					seed[i] = inMass && aboveFloor && aboveAbs
				} else {
					aboveRel := score[i] >= p.Floor*best
					aboveAbs := effAbs <= 0 || score[i] >= effAbs
					seed[i] = aboveRel && aboveAbs
				}
				cumMass += score[i]
			}
		}
	}

	keep := slices.Clone(seed)
	if p.KeepHead > 0 {
		keptH := 0
		for i := 0; i < n && keptH < p.KeepHead; i++ {
			if !blank[i] {
				keep[i] = true
				keptH++
			}
		}
	}
	if p.KeepTail > 0 {
		keptT := 0
		for i := n - 1; i >= 0 && keptT < p.KeepTail; i-- {
			if !blank[i] {
				keep[i] = true
				keptT++
			}
		}
	}

	headers := blockHeaders(indent, blank)
	bestScore := 0.0
	if len(order) > 0 {
		bestScore = score[order[0]]
	}
	effHeaders := p.Headers
	effCtx := p.Context
	effPadShare := p.PadMinShare
	if shape == ShapeCode {
		if p.CodeHeaders > effHeaders {
			effHeaders = p.CodeHeaders
		}
		if p.CodeContext > effCtx {
			effCtx = p.CodeContext
			effPadShare = p.CodePadMinShare
		}
	} else if shape == ShapeStructured && effHeaders > 0 && effHeaders < 4 {
		// Walk full parent-key chains in nested YAML/JSON/TOML (e.g. clusters -> production -> database)
		// so leaf values are never misattributed to a sibling environment block.
		effHeaders = 4
	}

	for i := range seed {
		if !seed[i] || blank[i] {
			continue
		}
		if effCtx > 0 && (effPadShare <= 0 || score[i] >= effPadShare*bestScore) {
			for j := max(0, i-effCtx); j <= min(n-1, i+effCtx); j++ {
				keep[j] = true
			}
		}
		for h, k := headers[i], 0; h >= 0 && k < effHeaders; h, k = headers[h], k+1 {
			keep[h] = true
		}
		if effHeaders > 0 && section[i] >= 0 {
			keep[section[i]] = true
		}
	}

	// Preserve schema headers on delimited tables (CSV/TSV/pipe) whenever any row is kept.
	if shape == ShapeStructured && isLeadingTabularHeader(lines) {
		keep[0] = true
	}

	// Preserve enclosing `diff --git` and `@@` hunk headers whenever any line inside
	// a diff hunk is kept, so diffs never lose file ownership or hunk coordinates.
	if shape == ShapeDiff {
		for _, hk := range segmentDiffHunks(lines) {
			anyKept := false
			for j := hk.start; j <= hk.end && j < n; j++ {
				if keep[j] {
					anyKept = true
					break
				}
			}
			if anyKept {
				if hk.start >= 0 && hk.start < n {
					keep[hk.start] = true
				}
				if hk.fileHdr >= 0 && hk.fileHdr < n {
					keep[hk.fileHdr] = true
				}
			}
		}
	}

	// Unconditionally pin explicit error/traceback/panic/failure lines in logs,
	// diffs, and log-like structured streams so critical failure lines are never
	// dropped even at aggressive/max points (capped at 64 lines to stay bounded).
	if shape == ShapeLog || shape == ShapeDiff || shape == ShapeStructured {
		pinned := 0
		for i := range n {
			if !blank[i] && isCriticalErrPin(lines[i]) {
				keep[i] = true
				pinned++
				if pinned >= 64 {
					break
				}
			}
		}
	}

	// Fill short gaps and gaps of blank lines between kept lines.
	// On active code payloads, allow filling 1-2 line holes (<=120 bytes) so
	// contiguous verbatim Edit / apply_patch anchors survive intact.
	effGap := p.Gap
	effGapBytes := p.MaxGapBytes
	if shape == ShapeCode && effGap > 0 {
		if effGap < 2 {
			effGap = 2
		}
		if effGapBytes > 0 && effGapBytes < 120 {
			effGapBytes = 120
		}
	}
	last := -1
	for i := range keep {
		if !keep[i] {
			continue
		}
		if gap := blank[last+1 : i]; last >= 0 && len(gap) > 0 {
			fill := allBlank(gap)
			if !fill && len(gap) <= effGap {
				if effGapBytes <= 0 {
					fill = true
				} else {
					gb := 0
					for j := last + 1; j < i; j++ {
						gb += len(strings.TrimSuffix(lines[j], "\r")) + 1
					}
					fill = gb <= effGapBytes
				}
			}
			if fill {
				for j := last + 1; j < i; j++ {
					keep[j] = true
				}
			}
		}
		last = i
	}
	return keep
}

var sectionPrefixes = []string{"# ", "## ", "### ", "#### ", "[start of ", "==> ", "diff --git ", "File: "}

func allBlank(b []bool) bool {
	for _, x := range b {
		if !x {
			return false
		}
	}
	return true
}

func renderWithOptions(lines []string, keep []bool, final bool, shape string, annotate bool) (string, int) {
	var b strings.Builder
	kept := 0
	for i := 0; i < len(lines); {
		if i > 0 {
			b.WriteByte('\n')
		}
		if keep[i] {
			b.WriteString(lines[i])
			kept++
			i++
			continue
		}
		j := i
		for j < len(lines) && !keep[j] {
			j++
		}
		b.WriteString(formatOmittedMarker(lines, i, j, shape, annotate))
		// Preserve CRLF on the marker when the omitted run itself ended in CR.
		runCRLF := strings.HasSuffix(lines[j-1], "\r")
		if runCRLF && (j < len(lines) || final) {
			b.WriteByte('\r')
		}
		i = j
	}
	return b.String(), kept
}

func marker(n int) string {
	if n == 1 {
		return "… 1 line …"
	}
	return fmt.Sprintf("… %d lines …", n)
}
