package trim2

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FeatureNames lists the per-line features in the order LineFeatures writes
// them. The embedded model expects this exact column order.
var FeatureNames = []string{
	// Original 67 trim-1 features
	"bm25", "bm25_norm", "bm25_rank", "bm25_win_sum", "cover_win_sum", "bm25_tail_norm",
	"cover", "cover_idf", "cover_n", "cover_maxidf", "cover_rank", "cover_tail",
	"compound_hits", "compound_maxlen", "bigram_hits", "trigram_hits",
	"idf_mean", "idf_max", "uniq_frac",
	"k_error", "k_test", "k_path", "k_pathline", "k_heading", "k_diff", "k_section",
	"k_signature", "k_jsonkey", "k_separator", "k_frame", "k_kv", "k_bullet",
	"dup", "tmpl", "tmpl_first",
	"pos_rel", "pos_head", "pos_tail", "n_lines", "ctx_chars",
	"len_chars", "len_words", "alnum_frac", "upper_frac", "digit_frac",
	"indent", "indent_delta", "block_start", "header_dist", "header_bm25", "header_cover",
	"nb_bm25_max", "nb_bm25_mean", "nb_cover_max", "nb_compound_max", "prev_bm25", "next_bm25",
	"prev_blank", "next_blank",
	"q_words", "q_terms", "q_found", "ctx_bm25_max",
	"para_cover_max", "sec_cover", "prf_cover", "prf_compound",
	// trim-2 Group A: Context-level fingerprints (12)
	"ctx_dup_frac", "ctx_tmpl_ratio", "ctx_code_frac", "ctx_diff_frac",
	"ctx_json_frac", "ctx_error_frac", "ctx_has_gutter", "ctx_mean_len",
	"ctx_bm25_std", "ctx_bm25_gini", "ctx_cover_max", "ctx_len_ratio",
	// trim-2 Group B: Coding-agent semantic & anomaly line kinds (10)
	"k_diff_add", "k_diff_del", "k_return_ctrl", "k_import_decl",
	"k_comment", "k_noise_log", "k_close_punct", "k_url_sha",
	"k_num_outlier", "k_ansi_ctrl",
	// trim-2 Group C: Template & repetition dynamics (4)
	"tmpl_rarity", "tmpl_last", "dup_first", "tmpl_run_len",
	// trim-2 Group D: High-precision query, tool-call & symbol matching (8)
	"bm25_zscore", "cover_zscore", "tail_compound_hits", "exact_case_hits",
	"path_basename_hit", "ident_density", "rare_term_cnt", "line_punct_frac",
	// trim-2 Group E: Multi-scale spatial, block & error-anchored 2-hop proximity (10)
	"dist_to_error", "dist_to_top_bm25", "dist_to_diff_chg", "block_bm25_max",
	"block_error_any", "sec_bm25_max", "nb5_bm25_mean", "nb5_error_cnt",
	"prf_error_cover", "prf_bm25_cover",
	// trim-2 v3 Group F: Sub-identifier (camelCase/snake_case) BM25 channel (8)
	"sub_bm25", "sub_bm25_norm", "sub_bm25_rank", "sub_bm25_zscore",
	"sub_bm25_tail_norm", "sub_header_bm25", "sub_nb_bm25_max", "sub_block_bm25_max",
	// trim-2 v3 Group G: Structural scope, byte economy & fuzzy stem matching (9)
	"line_byte_share", "block_size_rel", "sec_size_rel", "pos_in_block",
	"pos_in_sec", "indent_depth", "has_query_path_dir", "q_trigram_sim", "ctx_sub_bm25_gini",
	// trim-2 v4 Group H: Sole-witness protection, control-flow guards & waste detection (6)
	"q_witness_sum", "q_witness_max", "k_waste", "k_ctrl_guard", "k_ts_log", "ctx_grep_frac",
}

// Feature indexes, in FeatureNames order.
const (
	fBm25 = iota
	fBm25Norm
	fBm25Rank
	fBm25WinSum
	fCoverWinSum
	fBm25TailNorm
	fCover
	fCoverIdf
	fCoverN
	fCoverMaxidf
	fCoverRank
	fCoverTail
	fCompoundHits
	fCompoundMaxlen
	fBigramHits
	fTrigramHits
	fIdfMean
	fIdfMax
	fUniqFrac
	fKError
	fKTest
	fKPath
	fKPathline
	fKHeading
	fKDiff
	fKSection
	fKSignature
	fKJsonkey
	fKSeparator
	fKFrame
	fKKv
	fKBullet
	fDup
	fTmpl
	fTmplFirst
	fPosRel
	fPosHead
	fPosTail
	fNLines
	fCtxChars
	fLenChars
	fLenWords
	fAlnumFrac
	fUpperFrac
	fDigitFrac
	fIndent
	fIndentDelta
	fBlockStart
	fHeaderDist
	fHeaderBm25
	fHeaderCover
	fNbBm25Max
	fNbBm25Mean
	fNbCoverMax
	fNbCompoundMax
	fPrevBm25
	fNextBm25
	fPrevBlank
	fNextBlank
	fQWords
	fQTerms
	fQFound
	fCtxBm25Max
	fParaCoverMax
	fSecCover
	fPrfCover
	fPrfCompound
	// trim-2 Group A
	fCtxDupFrac
	fCtxTmplRatio
	fCtxCodeFrac
	fCtxDiffFrac
	fCtxJsonFrac
	fCtxErrorFrac
	fCtxHasGutter
	fCtxMeanLen
	fCtxBm25Std
	fCtxBm25Gini
	fCtxCoverMax
	fCtxLenRatio
	// trim-2 Group B
	fKDiffAdd
	fKDiffDel
	fKReturnCtrl
	fKImportDecl
	fKComment
	fKNoiseLog
	fKClosePunct
	fKUrlSha
	fKNumOutlier
	fKAnsiCtrl
	// trim-2 Group C
	fTmplRarity
	fTmplLast
	fDupFirst
	fTmplRunLen
	// trim-2 Group D
	fBm25Zscore
	fCoverZscore
	fTailCompoundHits
	fExactCaseHits
	fPathBasenameHit
	fIdentDensity
	fRareTermCnt
	fLinePunctFrac
	// trim-2 Group E
	fDistToError
	fDistToTopBm25
	fDistToDiffChg
	fBlockBm25Max
	fBlockErrorAny
	fSecBm25Max
	fNb5Bm25Mean
	fNb5ErrorCnt
	fPrfErrorCover
	fPrfBm25Cover
	// trim-2 v3 Group F
	fSubBm25
	fSubBm25Norm
	fSubBm25Rank
	fSubBm25Zscore
	fSubBm25TailNorm
	fSubHeaderBm25
	fSubNbBm25Max
	fSubBlockBm25Max
	// trim-2 v3 Group G
	fLineByteShare
	fBlockSizeRel
	fSecSizeRel
	fPosInBlock
	fPosInSec
	fIndentDepth
	fHasQueryPathDir
	fQTrigramSim
	fCtxSubBm25Gini
	// trim-2 v4 Group H
	fQWitnessSum
	fQWitnessMax
	fKWaste
	fKCtrlGuard
	fKTsLog
	fCtxGrepFrac
	nFeatures
)

const (
	neighbourSpan = 3
	wideSpan      = 5
	compoundSpan  = 5
	maxCompounds  = 64
)

// Stage2Aux carries precomputed per-context structures from Stage-1 featurization
// so Stage-2 contextual & 2-hop anchor-symbol features run with zero redundant tokenization.
type Stage2Aux struct {
	LineTerms [][]int32
	DF        []int32
	IDF       []float64
	InQuery   []bool
	TmplKeys  []string
	SecID     []int
	Headers   []int
	Blank     []bool
}

type termTF struct {
	id int32
	tf int32
}

// LineFeatures splits context at "\n" and returns its lines with one feature
// row per line, nFeatures wide. Only the query's last maxQueryBytes count.
// The result depends only on the inputs: map lookups never decide an order and
// every float sum runs in line order.
func LineFeatures(context, query string) ([]string, [][]float32) {
	lines, rows, _ := LineFeaturesWithAux(context, query)
	return lines, rows
}

// LineFeaturesWithAux computes Stage-1 features and returns auxiliary context
// state reused by Stage-2 contextual feature extraction.
func LineFeaturesWithAux(context, query string) ([]string, [][]float32, *Stage2Aux) {
	if cut := len(query) - maxQueryBytes; cut > 0 {
		for cut < len(query) && !utf8.RuneStart(query[cut]) {
			cut++
		}
		query = query[cut:]
	}
	lines := strings.Split(context, "\n")
	n := len(lines)
	rows := make([][]float32, n)
	flat := make([]float32, n*nFeatures)
	for i := range rows {
		rows[i] = flat[i*nFeatures : (i+1)*nFeatures]
	}

	bm := bm25(query, lines)
	tail := queryTail(query)
	bmTail := bm
	if tail != strings.TrimSpace(query) {
		bmTail = bm25(tail, lines)
	}
	bmMax, tailMax := maxOf(bm), maxOf(bmTail)

	// Term index over the lines: each line's distinct terms (words plus their
	// camelCase, snake_case and digit parts), per-line TFs for sub-identifier BM25,
	// and how many lines hold each.
	ids := map[string]int32{}
	var df []int32
	lineTerms := make([][]int32, n)
	lineTFs := make([][]termTF, n)
	lineSubLen := make([]int, n)
	totalSubLen := 0
	lineWords := make([][]string, n)
	for i, line := range lines {
		words, terms := tokenize(line)
		lineWords[i] = words
		rawIDs := make([]int32, 0, len(terms))
		for _, t := range terms {
			id, ok := ids[t]
			if !ok {
				id = int32(len(df))
				ids[t] = id
				df = append(df, 0)
			}
			rawIDs = append(rawIDs, id)
		}
		slices.Sort(rawIDs)
		set := make([]int32, 0, len(rawIDs))
		tfs := make([]termTF, 0, len(rawIDs))
		for k := 0; k < len(rawIDs); {
			id := rawIDs[k]
			j := k + 1
			for j < len(rawIDs) && rawIDs[j] == id {
				j++
			}
			set = append(set, id)
			tfs = append(tfs, termTF{id: id, tf: int32(j - k)})
			df[id]++
			k = j
		}
		lineTerms[i] = set
		lineTFs[i] = tfs
		lineSubLen[i] = len(rawIDs)
		totalSubLen += len(rawIDs)
	}
	idf := make([]float64, len(df))
	for id, d := range df {
		idf[id] = math.Log(1 + (float64(n)-float64(d)+0.5)/(float64(d)+0.5))
	}

	qWords, qTerms := tokenize(query)
	qTerms = dedupe(qTerms)
	inQuery := make([]bool, len(df))
	qIDFSum, found := 0.0, 0
	for _, t := range qTerms {
		if id, ok := ids[t]; ok {
			inQuery[id] = true
			qIDFSum += idf[id]
			found++
		}
	}
	_, tailTerms := tokenize(tail)
	inTail := make([]bool, len(df))
	tailIDFSum := 0.0
	for _, t := range dedupe(tailTerms) {
		if id, ok := ids[t]; ok {
			inTail[id] = true
			tailIDFSum += idf[id]
		}
	}

	// Sub-identifier Okapi BM25 over camelCase/snake_case/digit-split terms (deterministic integer order)
	avgSubDL := 1.0
	if totalSubLen > 0 && n > 0 {
		avgSubDL = float64(totalSubLen) / float64(n)
	}
	subBM := make([]float64, n)
	subBMTail := make([]float64, n)
	for i := range n {
		if len(lineTFs[i]) == 0 {
			continue
		}
		dlNorm := bm25K1 * (1 - bm25B + bm25B*float64(lineSubLen[i])/avgSubDL)
		var sAll, sTail float64
		for _, pair := range lineTFs[i] {
			inQ := inQuery[pair.id]
			inT := inTail[pair.id]
			if !inQ && !inT {
				continue
			}
			tf := float64(pair.tf)
			contrib := idf[pair.id] * (tf * (bm25K1 + 1)) / (tf + dlNorm)
			if inQ {
				sAll += contrib
			}
			if inT {
				sTail += contrib
			}
		}
		subBM[i] = sAll
		subBMTail[i] = sTail
	}
	subBMMax, subBMTailMax := maxOf(subBM), maxOf(subBMTail)

	bigrams, trigrams := ngrams(qWords)
	compounds := compoundTerms(query)
	tailCompounds := compoundTerms(tail)
	caseSyms := exactCaseSymbols(query)
	qBasenames := queryBasenames(query)
	qPathDirs := queryPathDirs(query)
	qCharTris := queryCharTrigrams(qWords)

	blank := make([]bool, n)
	indent := make([]int, n)
	hasGutter := make([]bool, n)
	tmplKeys := make([]string, n)
	dupCount := map[string]int{}
	tmplCount := map[string]int{}
	tmplLastIdx := map[string]int{}
	trimmedLines := make([]string, n)
	lowerLines := make([]string, n)
	bodyLines := make([]string, n)
	nonBlankCount := 0
	sumLineLen := 0.0
	gutterCount := 0

	// Collect per-line max numeric value for outlier detection
	lineMaxNum := make([]float64, n)
	var allNums []float64
	crlfStrippedBytes := 0

	for i, line := range lines {
		lineNoCR := strings.TrimSuffix(line, "\r")
		if len(lineNoCR) < len(line) {
			crlfStrippedBytes++
		}
		trimmed := strings.TrimSpace(lineNoCR)
		trimmedLines[i] = trimmed
		lower := strings.ToLower(trimmed)
		lowerLines[i] = lower
		blank[i] = trimmed == ""
		body, g := stripLineNumberInfo(lineNoCR)
		bodyLines[i] = strings.ToLower(strings.TrimSpace(body))
		hasGutter[i] = g
		if g {
			gutterCount++
		}
		indent[i] = indentOf(lineNoCR)
		if !blank[i] {
			nonBlankCount++
			sumLineLen += float64(len(lineNoCR))
			dupCount[trimmed]++
			tk := template(strings.TrimSpace(body))
			tmplKeys[i] = tk
			tmplCount[tk]++
			tmplLastIdx[tk] = i
			if mx, ok := maxNumberInLine(body); ok {
				lineMaxNum[i] = mx
				allNums = append(allNums, mx)
			}
		} else {
			dupCount[""]++
			tmplKeys[i] = ""
			tmplCount[""]++
		}
	}

	// Median numeric value for outlier check
	numOutlierThresh := math.Inf(1)
	if len(allNums) >= 6 {
		slices.Sort(allNums)
		med := allNums[len(allNums)/2]
		p90 := allNums[len(allNums)*9/10]
		if med > 0 && p90 > med*2.5 {
			numOutlierThresh = max(med*3.0, p90)
		} else if med >= 0 {
			numOutlierThresh = max(med*5.0, 400.0)
		}
	}

	// Contiguous template run lengths
	tmplRunLen := make([]int, n)
	for i := 0; i < n; {
		j := i + 1
		for j < n && tmplKeys[j] == tmplKeys[i] {
			j++
		}
		runLen := j - i
		for k := i; k < j; k++ {
			tmplRunLen[k] = runLen
		}
		i = j
	}

	prevNB, nextNB := nonBlankNeighbours(blank)
	headers := blockHeaders(indent, blank)
	tmplSeen := map[string]bool{}
	dupSeen := map[string]bool{}
	cover := make([]float64, n)
	compound := make([]float64, n)

	// Context-level aggregates
	var bmSum, bmSqSum, subBmSum, subBmSqSum, covSum, covSqSum, covMaxAll float64
	var dupLines, codeLines, diffLines, jsonLines, errLines, grepLines int
	isErrOrFrame := make([]bool, n)
	isDiffChg := make([]bool, n)
	normCtxLen := len(context) - crlfStrippedBytes
	ctxBytesF := float64(max(1, normCtxLen))

	meanLineLen := 1.0
	if nonBlankCount > 0 {
		meanLineLen = sumLineLen / float64(nonBlankCount)
	}

	for i, line := range lines {
		lineNoCR := strings.TrimSuffix(line, "\r")
		r := rows[i]
		trimmed := trimmedLines[i]
		lower := lowerLines[i]
		bodyLower := bodyLines[i]
		set := lineTerms[i]

		var cov, covIDF, covMax, idfSum, idfMax, uniq, rareCnt, tailIDF, witSum, witMax float64
		for _, id := range set {
			if inTail[id] {
				tailIDF += idf[id]
			}
			idfSum += idf[id]
			idfMax = max(idfMax, idf[id])
			if df[id] == 1 {
				uniq++
			}
			if df[id] <= 2 {
				rareCnt++
			}
			if inQuery[id] {
				cov++
				covIDF += idf[id]
				covMax = max(covMax, idf[id])
				if df[id] > 0 {
					w1 := 1.0 / float64(df[id])
					witSum += w1
					if w1 > witMax {
						witMax = w1
					}
				}
			}
		}
		var hits, longest float64
		for _, c := range compounds {
			if strings.Contains(lower, c) {
				hits++
				longest = max(longest, float64(len(c)))
			}
		}
		var tailHits float64
		for _, c := range tailCompounds {
			if strings.Contains(lower, c) {
				tailHits++
			}
		}
		var caseHits float64
		for _, s := range caseSyms {
			if strings.Contains(line, s) {
				caseHits++
			}
		}
		var baseHit float64
		for _, bn := range qBasenames {
			if strings.Contains(lower, bn) {
				baseHit = 1
				break
			}
		}

		var bi, tri float64
		w := lineWords[i]
		for j := 0; j+1 < len(w); j++ {
			if bigrams[w[j]+" "+w[j+1]] {
				bi++
			}
			if j+2 < len(w) && trigrams[w[j]+" "+w[j+1]+" "+w[j+2]] {
				tri++
			}
		}
		cover[i] = ratio(covIDF, qIDFSum)
		compound[i] = hits
		if !blank[i] {
			bmSum += bm[i]
			bmSqSum += bm[i] * bm[i]
			subBmSum += subBM[i]
			subBmSqSum += subBM[i] * subBM[i]
			covSum += cover[i]
			covSqSum += cover[i] * cover[i]
			covMaxAll = max(covMaxAll, cover[i])
		}

		r[fBm25] = f(bm[i])
		r[fBm25Norm] = f(ratio(bm[i], bmMax))
		r[fSubBm25] = f(subBM[i])
		r[fSubBm25Norm] = f(ratio(subBM[i], subBMMax))
		r[fSubBm25TailNorm] = f(ratio(subBMTail[i], subBMTailMax))
		r[fLineByteShare] = f(float64(len(lineNoCR)+1) / ctxBytesF)
		r[fQWitnessSum] = f(min(3.0, witSum) / 3.0)
		r[fQWitnessMax] = f(witMax)
		if isWasteLine(trimmed, lower) {
			r[fKWaste] = 1
		}
		if isCtrlGuardLine(bodyLower) {
			r[fKCtrlGuard] = 1
		}
		if isTimestampLogLine(trimmed) {
			r[fKTsLog] = 1
		}
		for _, pd := range qPathDirs {
			if strings.Contains(lower, pd) {
				r[fHasQueryPathDir] = 1
				break
			}
		}
		if len(qCharTris) > 0 && len(lower) >= 3 {
			triHits := 0
			for _, tg := range qCharTris {
				if strings.Contains(lower, tg) {
					triHits++
				}
			}
			r[fQTrigramSim] = f(float64(triHits) / float64(len(qCharTris)))
		}
		r[fCoverTail] = f(ratio(tailIDF, tailIDFSum))
		r[fBm25TailNorm] = f(ratio(bmTail[i], tailMax))
		r[fCover] = f(ratio(cov, float64(found)))
		r[fCoverIdf] = f(cover[i])
		r[fCoverN] = f(cov)
		r[fCoverMaxidf] = f(covMax)
		r[fCompoundHits] = f(hits)
		r[fCompoundMaxlen] = f(math.Log1p(longest))
		r[fBigramHits] = f(bi)
		r[fTrigramHits] = f(tri)
		if len(set) > 0 {
			r[fIdfMean] = f(idfSum / float64(len(set)))
			r[fUniqFrac] = f(uniq / float64(len(set)))
		}
		r[fIdfMax] = f(idfMax)

		kinds := lineKinds(trimmed, lower, bodyLower)
		copy(r[fKError:fKBullet+1], kinds[:])

		// trim-2 Group B kinds
		diffAdd := strings.HasPrefix(bodyLower, "+") && !strings.HasPrefix(bodyLower, "+++")
		diffDel := strings.HasPrefix(bodyLower, "-") && !strings.HasPrefix(bodyLower, "---") && !strings.HasPrefix(bodyLower, "- ")
		retCtrl := isReturnControl(bodyLower)
		impDecl := isImportDecl(bodyLower)
		comment := isCommentLine(bodyLower)
		noiseLog := isNoiseLogLine(trimmed, lower, bodyLower)
		closePunct := isClosingPunct(bodyLower)
		urlSha := hasURLOrSHA(trimmed)
		numOut := lineMaxNum[i] >= numOutlierThresh && lineMaxNum[i] > 0
		ansiCtrl := strings.Contains(lineNoCR, "\x1b[") || strings.Contains(lineNoCR, "\r")

		if diffAdd {
			r[fKDiffAdd] = 1
			isDiffChg[i] = true
		}
		if diffDel {
			r[fKDiffDel] = 1
			isDiffChg[i] = true
		}
		if retCtrl {
			r[fKReturnCtrl] = 1
		}
		if impDecl {
			r[fKImportDecl] = 1
		}
		if comment {
			r[fKComment] = 1
		}
		if noiseLog {
			r[fKNoiseLog] = 1
		}
		if closePunct {
			r[fKClosePunct] = 1
		}
		if urlSha {
			r[fKUrlSha] = 1
		}
		if numOut {
			r[fKNumOutlier] = 1
		}
		if ansiCtrl {
			r[fKAnsiCtrl] = 1
		}

		if !blank[i] {
			if dupCount[trimmed] > 1 {
				dupLines++
			}
			if r[fKSignature] == 1 || retCtrl || impDecl || closePunct || strings.ContainsAny(bodyLower, "{};") {
				codeLines++
			}
			if r[fKDiff] == 1 || diffAdd || diffDel {
				diffLines++
			}
			if r[fKJsonkey] == 1 {
				jsonLines++
			}
			if r[fKError] == 1 || r[fKFrame] == 1 {
				errLines++
				isErrOrFrame[i] = true
			}
			if r[fKPathline] == 1 {
				grepLines++
			}
		}

		r[fDup] = f(math.Log1p(float64(dupCount[trimmed] - 1)))
		tc := tmplCount[tmplKeys[i]]
		r[fTmpl] = f(math.Log1p(float64(max(0, tc-1))))
		if !tmplSeen[tmplKeys[i]] {
			tmplSeen[tmplKeys[i]] = true
			r[fTmplFirst] = 1
		}
		if tc > 0 {
			r[fTmplRarity] = f(1.0 / float64(tc))
		}
		if !blank[i] && tmplLastIdx[tmplKeys[i]] == i {
			r[fTmplLast] = 1
		}
		if !dupSeen[trimmed] {
			dupSeen[trimmed] = true
			r[fDupFirst] = 1
		}
		r[fTmplRunLen] = f(math.Log1p(float64(tmplRunLen[i])))

		if n > 1 {
			r[fPosRel] = f(float64(i) / float64(n-1))
		}
		r[fPosHead] = f(math.Log1p(float64(i)))
		r[fPosTail] = f(math.Log1p(float64(n - 1 - i)))
		r[fNLines] = f(math.Log1p(float64(n)))
		r[fCtxChars] = f(math.Log1p(float64(normCtxLen)))
		r[fLenChars] = f(math.Log1p(float64(len(lineNoCR))))
		r[fLenWords] = f(math.Log1p(float64(len(strings.Fields(lineNoCR)))))
		r[fCtxLenRatio] = f(float64(len(lineNoCR)) / (meanLineLen + 1.0))

		alnum, upper, digit, punct, total := charMixFull(trimmed)
		if total > 0 {
			r[fAlnumFrac] = f(alnum / total)
			r[fUpperFrac] = f(upper / total)
			r[fDigitFrac] = f(digit / total)
			r[fLinePunctFrac] = f(punct / total)
		}
		r[fIndent] = f(math.Log1p(float64(indent[i])))
		if p := prevNB[i]; p >= 0 && !blank[i] {
			r[fIndentDelta] = f(float64(indent[i] - indent[p]))
		}
		if nx := nextNB[i]; nx >= 0 && !blank[i] && indent[nx] > indent[i] {
			r[fBlockStart] = 1
		}
		r[fQWords] = f(math.Log1p(float64(len(qWords))))
		r[fQTerms] = f(math.Log1p(float64(len(qTerms))))
		r[fQFound] = f(ratio(float64(found), float64(len(qTerms))))
		r[fCtxBm25Max] = f(bmMax)

		r[fTailCompoundHits] = f(tailHits)
		r[fExactCaseHits] = f(caseHits)
		r[fPathBasenameHit] = f(baseHit)
		r[fIdentDensity] = f(identifierDensity(line))
		r[fRareTermCnt] = f(math.Log1p(rareCnt))
	}

	// Context-level fingerprint scalars
	nbF := float64(max(1, nonBlankCount))
	bmMean := bmSum / nbF
	bmVar := max(0.0, bmSqSum/nbF-bmMean*bmMean)
	bmStd := math.Sqrt(bmVar)
	subBmMean := subBmSum / nbF
	subBmVar := max(0.0, subBmSqSum/nbF-subBmMean*subBmMean)
	subBmStd := math.Sqrt(subBmVar)
	ctxSubBmGini := subBMMax / (subBmMean + 0.1)
	covMean := covSum / nbF
	covVar := max(0.0, covSqSum/nbF-covMean*covMean)
	covStd := math.Sqrt(covVar)

	ctxDupFrac := float64(dupLines) / nbF
	ctxTmplRatio := float64(len(tmplCount)) / nbF
	ctxCodeFrac := float64(codeLines) / nbF
	ctxDiffFrac := float64(diffLines) / nbF
	ctxJsonFrac := float64(jsonLines) / nbF
	ctxErrorFrac := float64(errLines) / nbF
	ctxGrepFrac := float64(grepLines) / nbF
	ctxHasGutter := float64(gutterCount) / nbF
	ctxMeanLen := math.Log1p(meanLineLen)
	ctxBm25Gini := bmMax / (bmMean + 0.1)

	// Paragraphs, sections, feedback terms (cover-based, bm25-based, error-based)
	paraMax := make([]float64, n)
	for i := 0; i < n; {
		j := i
		best := 0.0
		for j < n && !blank[j] {
			best = max(best, cover[j])
			j++
		}
		for k := i; k < j; k++ {
			paraMax[k] = best
		}
		i = max(j, i+1)
	}

	byCover := make([]int, n)
	byBM := make([]int, n)
	for i := range n {
		byCover[i] = i
		byBM[i] = i
	}
	sort.SliceStable(byCover, func(a, b int) bool { return cover[byCover[a]] > cover[byCover[b]] })
	sort.SliceStable(byBM, func(a, b int) bool { return bm[byBM[a]] > bm[byBM[b]] })

	// Original cover-based PRF
	feedback := make([]bool, len(df))
	fbSum := 0.0
	for _, i := range byCover[:min(3, n)] {
		if cover[i] == 0 {
			break
		}
		for _, id := range lineTerms[i] {
			if !inQuery[id] && !feedback[id] && df[id] <= max(2, int32(n/50)) {
				feedback[id] = true
				fbSum += idf[id]
			}
		}
	}
	// trim-2 BM25-based PRF (top-5 BM25 lines)
	fbBM := make([]bool, len(df))
	fbBMSum := 0.0
	isTopBM := make([]bool, n)
	for k, i := range byBM[:min(5, n)] {
		if bm[i] <= 0 {
			break
		}
		if k < 3 {
			isTopBM[i] = true
		}
		for _, id := range lineTerms[i] {
			if !inQuery[id] && !fbBM[id] && df[id] <= max(2, int32(n/40)) {
				fbBM[id] = true
				fbBMSum += idf[id]
			}
		}
	}
	// trim-2 Error-anchored PRF (rare identifiers from error/stack-frame lines)
	fbErr := make([]bool, len(df))
	fbErrSum := 0.0
	errPicked := 0
	for i := range n {
		if !isErrOrFrame[i] {
			continue
		}
		errPicked++
		if errPicked > 8 {
			break
		}
		for _, id := range lineTerms[i] {
			if !fbErr[id] && df[id] >= 2 && df[id] <= max(3, int32(n/30)) {
				fbErr[id] = true
				fbErrSum += idf[id]
			}
		}
	}

	inCompounds := map[string]bool{}
	for _, c := range compounds {
		inCompounds[c] = true
	}
	var hops []string
	for _, i := range byCover[:min(3, n)] {
		if cover[i] == 0 {
			break
		}
		for _, c := range compoundTerms(lines[i]) {
			if !inCompounds[c] && len(hops) < maxCompounds {
				inCompounds[c] = true
				hops = append(hops, c)
			}
		}
	}

	// Distance transforms (O(N) forward + backward pass)
	distErr := nearestProximity(isErrOrFrame)
	distTopBM := nearestProximity(isTopBM)
	distDiff := nearestProximity(isDiffChg)

	// Block-level aggregation (grouped by enclosing header)
	blockBMMax := make([]float64, n)
	blockSubBMMax := make([]float64, n)
	blockErr := make([]bool, n)
	blockCnt := make([]int, n)
	blockLast := make([]int, n)
	indentDepth := make([]int, n)
	for i := range n {
		blockLast[i] = i
		if h := headers[i]; h >= 0 {
			indentDepth[i] = indentDepth[h] + 1
			blockCnt[h]++
			blockLast[h] = i
			v := ratio(bm[i], bmMax)
			if v > blockBMMax[h] {
				blockBMMax[h] = v
			}
			sv := ratio(subBM[i], subBMMax)
			if sv > blockSubBMMax[h] {
				blockSubBMMax[h] = sv
			}
			if isErrOrFrame[i] {
				blockErr[h] = true
			}
		}
	}

	// Section-level BM25 max & span
	secID := make([]int, n)
	secBM := make([]float64, n)
	secCnt := make([]int, n)
	secLast := make([]int, n)
	curSec := -1
	for i := range n {
		if rows[i][fKHeading] == 1 || rows[i][fKDiff] == 1 || rows[i][fKSection] == 1 {
			curSec = i
		}
		secID[i] = curSec
		if curSec >= 0 {
			secCnt[curSec]++
			secLast[curSec] = i
			v := ratio(bm[i], bmMax)
			if v > secBM[curSec] {
				secBM[curSec] = v
			}
		}
	}

	heading := -1
	for i := range lines {
		r := rows[i]
		// Context fingerprints
		r[fCtxDupFrac] = f(ctxDupFrac)
		r[fCtxTmplRatio] = f(ctxTmplRatio)
		r[fCtxCodeFrac] = f(ctxCodeFrac)
		r[fCtxDiffFrac] = f(ctxDiffFrac)
		r[fCtxJsonFrac] = f(ctxJsonFrac)
		r[fCtxErrorFrac] = f(ctxErrorFrac)
		r[fCtxGrepFrac] = f(ctxGrepFrac)
		r[fCtxHasGutter] = f(ctxHasGutter)
		r[fCtxMeanLen] = f(ctxMeanLen)
		r[fCtxBm25Std] = f(bmStd)
		r[fCtxBm25Gini] = f(ctxBm25Gini)
		r[fCtxCoverMax] = f(covMaxAll)

		// Within-context z-scores & v3 sub-BM25 / structural scope
		r[fBm25Zscore] = f((bm[i] - bmMean) / (bmStd + 0.01))
		r[fSubBm25Zscore] = f((subBM[i] - subBmMean) / (subBmStd + 0.01))
		r[fCtxSubBm25Gini] = f(ctxSubBmGini)
		r[fCoverZscore] = f((cover[i] - covMean) / (covStd + 0.01))
		r[fIndentDepth] = f(math.Log1p(float64(indentDepth[i])))

		r[fParaCoverMax] = f(paraMax[i])
		if heading >= 0 {
			r[fSecCover] = f(cover[heading])
		}
		if rows[i][fKHeading] == 1 {
			heading = i
		}

		fb, fbbm, fberr := 0.0, 0.0, 0.0
		for _, id := range lineTerms[i] {
			if feedback[id] {
				fb += idf[id]
			}
			if fbBM[id] {
				fbbm += idf[id]
			}
			if fbErr[id] {
				fberr += idf[id]
			}
		}
		r[fPrfCover] = f(ratio(fb, fbSum))
		r[fPrfBm25Cover] = f(ratio(fbbm, fbBMSum))
		r[fPrfErrorCover] = f(ratio(fberr, fbErrSum))

		if len(hops) > 0 {
			lower := lowerLines[i]
			hits := 0
			for _, c := range hops {
				if strings.Contains(lower, c) {
					hits++
				}
			}
			r[fPrfCompound] = f(float64(hits))
		}

		r[fDistToError] = f(distErr[i])
		r[fDistToTopBm25] = f(distTopBM[i])
		r[fDistToDiffChg] = f(distDiff[i])
		if h := headers[i]; h >= 0 {
			r[fBlockBm25Max] = f(blockBMMax[h])
			r[fSubBlockBm25Max] = f(blockSubBMMax[h])
			r[fBlockSizeRel] = f(float64(blockCnt[h]) / float64(max(1, n)))
			if span := blockLast[h] - h; span > 0 {
				r[fPosInBlock] = f(float64(i-h) / float64(span))
			}
			if blockErr[h] {
				r[fBlockErrorAny] = 1
			}
		} else {
			r[fBlockBm25Max] = f(blockBMMax[i])
			r[fSubBlockBm25Max] = f(blockSubBMMax[i])
			r[fBlockSizeRel] = f(float64(blockCnt[i]) / float64(max(1, n)))
			if blockErr[i] {
				r[fBlockErrorAny] = 1
			}
		}
		if s := secID[i]; s >= 0 {
			r[fSecBm25Max] = f(secBM[s])
			r[fSecSizeRel] = f(float64(secCnt[s]) / float64(max(1, n)))
			if span := secLast[s] - s; span > 0 {
				r[fPosInSec] = f(float64(i-s) / float64(span))
			}
		}
	}

	bmRank := rankFrac(bm)
	subBmRank := rankFrac(subBM)
	covRank := rankFrac(cover)
	for i := range lines {
		r := rows[i]
		r[fBm25Rank] = f(bmRank[i])
		r[fSubBm25Rank] = f(subBmRank[i])
		r[fCoverRank] = f(covRank[i])
		if h := headers[i]; h >= 0 {
			r[fHeaderDist] = f(math.Log1p(float64(i - h)))
			r[fHeaderBm25] = f(ratio(bm[h], bmMax))
			r[fSubHeaderBm25] = f(ratio(subBM[h], subBMMax))
			r[fHeaderCover] = f(cover[h])
		}
		var winBM, winCov float64
		for j := max(0, i-2); j <= min(n-1, i+2); j++ {
			winBM += ratio(bm[j], bmMax)
			winCov += cover[j]
		}
		r[fBm25WinSum] = f(winBM)
		r[fCoverWinSum] = f(winCov)
		var nbMax, nbSum, subNbMax, covNb, compNb float64
		cnt := 0
		for j := max(0, i-neighbourSpan); j <= min(n-1, i+neighbourSpan); j++ {
			if j == i {
				continue
			}
			v := ratio(bm[j], bmMax)
			nbMax = max(nbMax, v)
			nbSum += v
			subNbMax = max(subNbMax, ratio(subBM[j], subBMMax))
			covNb = max(covNb, cover[j])
			cnt++
		}
		for j := max(0, i-compoundSpan); j <= min(n-1, i+compoundSpan); j++ {
			if j != i {
				compNb = max(compNb, compound[j])
			}
		}
		var nb5Sum, nb5Err float64
		cnt5 := 0
		for j := max(0, i-wideSpan); j <= min(n-1, i+wideSpan); j++ {
			if j == i {
				continue
			}
			nb5Sum += ratio(bm[j], bmMax)
			if isErrOrFrame[j] {
				nb5Err++
			}
			cnt5++
		}
		r[fNbBm25Max] = f(nbMax)
		r[fSubNbBm25Max] = f(subNbMax)
		if cnt > 0 {
			r[fNbBm25Mean] = f(nbSum / float64(cnt))
		}
		r[fNbCoverMax] = f(covNb)
		r[fNbCompoundMax] = f(compNb)
		if cnt5 > 0 {
			r[fNb5Bm25Mean] = f(nb5Sum / float64(cnt5))
		}
		r[fNb5ErrorCnt] = f(math.Log1p(nb5Err))

		if i > 0 {
			r[fPrevBm25] = f(ratio(bm[i-1], bmMax))
			if blank[i-1] {
				r[fPrevBlank] = 1
			}
		}
		if i+1 < n {
			r[fNextBm25] = f(ratio(bm[i+1], bmMax))
			if blank[i+1] {
				r[fNextBlank] = 1
			}
		}
	}
	aux := &Stage2Aux{
		LineTerms: lineTerms,
		DF:        df,
		IDF:       idf,
		InQuery:   inQuery,
		TmplKeys:  tmplKeys,
		SecID:     secID,
		Headers:   headers,
		Blank:     blank,
	}
	return lines, rows, aux
}

func nearestProximity(flags []bool) []float64 {
	n := len(flags)
	dist := make([]int, n)
	const inf = 1 << 28
	last := -inf
	for i := range n {
		if flags[i] {
			last = i
		}
		dist[i] = i - last
	}
	last = inf
	for i := n - 1; i >= 0; i-- {
		if flags[i] {
			last = i
		}
		if d := last - i; d < dist[i] {
			dist[i] = d
		}
	}
	out := make([]float64, n)
	for i, d := range dist {
		if d < inf/2 {
			out[i] = 1.0 / (1.0 + float64(d))
		}
	}
	return out
}

func f(x float64) float32 { return float32(x) }

func ratio(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return a / b
}

func maxOf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = max(m, x)
	}
	return m
}

func rankFrac(v []float64) []float64 {
	order := make([]int, len(v))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return v[order[a]] > v[order[b]] })
	out := make([]float64, len(v))
	greater := 0
	for k, i := range order {
		if k > 0 && v[i] < v[order[k-1]] {
			greater = k
		}
		out[i] = float64(greater) / float64(max(1, len(v)))
	}
	return out
}

func queryTail(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var tail []string
	for i := len(lines) - 1; i >= 0 && len(tail) < 3; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			tail = append(tail, t)
		}
	}
	slices.Reverse(tail)
	return strings.Join(tail, "\n")
}

var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "how": true, "in": true,
	"is": true, "it": true, "of": true, "on": true, "or": true, "that": true,
	"the": true, "this": true, "to": true, "was": true, "what": true, "when": true,
	"where": true, "which": true, "who": true, "why": true, "with": true,
}

func tokenize(s string) (words, terms []string) {
	start := -1
	var cjkRun []rune
	flush := func(end int) {
		if start < 0 {
			return
		}
		raw := s[start:end]
		start = -1
		word := strings.ToLower(raw)
		if len(word) < 2 || stopwords[word] {
			return
		}
		words = append(words, word)
		terms = append(terms, word)
		if !mayHaveParts(raw) {
			return
		}
		if parts := splitIdent([]rune(raw)); len(parts) > 1 {
			for _, p := range parts {
				if len(p) >= 2 && !stopwords[p] {
					terms = append(terms, p)
				}
			}
		}
	}
	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		if len(cjkRun) >= 2 {
			for j := 0; j+1 < len(cjkRun); j++ {
				bg := string(cjkRun[j : j+2])
				words = append(words, bg)
				terms = append(terms, bg)
			}
		}
		cjkRun = cjkRun[:0]
	}
	for i, r := range s {
		if isCJK(r) {
			flush(i)
			cjkRun = append(cjkRun, r)
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			flushCJK()
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
			flushCJK()
		}
	}
	flush(len(s))
	flushCJK()
	return words, terms
}

func mayHaveParts(w string) bool {
	digits, others := false, false
	for i := 0; i < len(w); i++ {
		c := w[i]
		switch {
		case c >= 0x80 || c == '_' || c >= 'A' && c <= 'Z':
			return true
		case c >= '0' && c <= '9':
			digits = true
		default:
			others = true
		}
	}
	return digits && others
}

func splitIdent(w []rune) []string {
	var parts []string
	start := 0
	cut := func(end int) {
		if end > start {
			parts = append(parts, strings.ToLower(string(w[start:end])))
		}
		start = end
	}
	for i := 0; i < len(w); i++ {
		if w[i] == '_' {
			cut(i)
			start = i + 1
			continue
		}
		if i == start || i == 0 {
			continue
		}
		prev, r := w[i-1], w[i]
		switch {
		case unicode.IsLower(prev) && unicode.IsUpper(r):
			cut(i)
		case unicode.IsUpper(prev) && unicode.IsUpper(r) && i+1 < len(w) && unicode.IsLower(w[i+1]):
			cut(i)
		case unicode.IsDigit(prev) != unicode.IsDigit(r) && prev != '_':
			cut(i)
		}
	}
	cut(len(w))
	return parts
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	out := s[:0:0]
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func ngrams(words []string) (bi, tri map[string]bool) {
	bi, tri = map[string]bool{}, map[string]bool{}
	for j := 0; j+1 < len(words); j++ {
		bi[words[j]+" "+words[j+1]] = true
		if j+2 < len(words) {
			tri[words[j]+" "+words[j+1]+" "+words[j+2]] = true
		}
	}
	return bi, tri
}

func compoundTerms(query string) []string {
	fields := strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`()[]{}<>,;=|", r)
	})
	var out []string
	seen := map[string]bool{}
	for _, fld := range fields {
		fld = strings.Trim(fld, ".:!?*#")
		if len(fld) < 4 || seen[fld] {
			continue
		}
		structured := strings.ContainsAny(fld, "._/:-\\")
		for i := 1; i < len(fld) && !structured; i++ {
			structured = fld[i-1] >= 'a' && fld[i-1] <= 'z' && fld[i] >= 'A' && fld[i] <= 'Z'
		}
		if !structured {
			continue
		}
		seen[fld] = true
		out = append(out, strings.ToLower(fld))
		if len(out) == maxCompounds {
			break
		}
	}
	return out
}

func exactCaseSymbols(query string) []string {
	fields := strings.FieldsFunc(query, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
	})
	var out []string
	seen := map[string]bool{}
	for _, fld := range fields {
		if len(fld) < 5 || seen[fld] {
			continue
		}
		hasUpper, hasLower, hasUnder := false, false, false
		for _, r := range fld {
			if unicode.IsUpper(r) {
				hasUpper = true
			} else if unicode.IsLower(r) {
				hasLower = true
			} else if r == '_' {
				hasUnder = true
			}
		}
		// Keep camelCase, PascalCase (with internal caps), snake_case, or ALL_CAPS constants
		// (excluding shouted conversational filler/stopwords like PLEASE, THANKS, CONTINUE).
		_, firstSize := utf8.DecodeRuneInString(fld)
		isCamel := hasUpper && hasLower && firstSize < len(fld) && strings.IndexFunc(fld[firstSize:], unicode.IsUpper) >= 0
		low := strings.ToLower(fld)
		isAllCaps := hasUpper && !hasLower && len(fld) >= 5 && !vagueFillerWords[low] && !stopwords[low]
		if isCamel || isAllCaps || (hasUnder && len(fld) >= 6) {
			seen[fld] = true
			out = append(out, fld)
			if len(out) >= 32 {
				break
			}
		}
	}
	return out
}

func queryBasenames(query string) []string {
	fields := strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`()[]{}<>,;=|:", r)
	})
	var out []string
	seen := map[string]bool{}
	for _, fld := range fields {
		fld = strings.Trim(fld, ".,!?*#")
		if len(fld) < 4 {
			continue
		}
		base := fld
		if idx := strings.LastIndexAny(fld, "/\\"); idx >= 0 {
			base = fld[idx+1:]
		}
		dot := strings.LastIndexByte(base, '.')
		if dot > 0 && dot < len(base)-1 && len(base)-dot <= 6 {
			low := strings.ToLower(base)
			if !seen[low] {
				seen[low] = true
				out = append(out, low)
				if len(out) >= 16 {
					break
				}
			}
		}
	}
	return out
}

func queryPathDirs(query string) []string {
	fields := strings.FieldsFunc(query, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`()[]{}<>,;=|:", r)
	})
	var out []string
	seen := map[string]bool{}
	for _, fld := range fields {
		fld = strings.Trim(fld, ".,!?*#")
		if len(fld) < 5 || !strings.Contains(fld, "/") {
			continue
		}
		parts := strings.Split(strings.ToLower(fld), "/")
		// Collect parent dir/file pairs like "engine/proxy" or "auth/token"
		for i := 0; i+1 < len(parts); i++ {
			if len(parts[i]) >= 2 && len(parts[i+1]) >= 2 {
				seg := parts[i] + "/" + parts[i+1]
				if len(seg) >= 5 && !seen[seg] {
					seen[seg] = true
					out = append(out, seg)
					if len(out) >= 16 {
						return out
					}
				}
			}
		}
	}
	return out
}

func queryCharTrigrams(qWords []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range qWords {
		runes := []rune(w)
		if len(runes) < 4 {
			continue
		}
		// Sample prefix + middle + suffix trigrams on rune boundaries to catch stems/plurals cheaply
		starts := []int{0}
		if len(runes) >= 6 {
			starts = append(starts, (len(runes)-3)/2)
		}
		if len(runes) >= 5 {
			starts = append(starts, len(runes)-3)
		}
		for _, s := range starts {
			tg := string(runes[s : s+3])
			if !seen[tg] {
				seen[tg] = true
				out = append(out, tg)
				if len(out) >= 48 {
					return out
				}
			}
		}
	}
	return out
}

func identifierDensity(line string) float64 {
	flds := strings.Fields(line)
	if len(flds) == 0 {
		return 0
	}
	idCnt := 0
	for _, fld := range flds {
		fld = strings.Trim(fld, "\"'`()[]{}<>,.;:")
		if len(fld) < 4 {
			continue
		}
		if strings.ContainsAny(fld, "_/.") {
			idCnt++
			continue
		}
		for i := 1; i < len(fld); i++ {
			if fld[i-1] >= 'a' && fld[i-1] <= 'z' && fld[i] >= 'A' && fld[i] <= 'Z' {
				idCnt++
				break
			}
		}
	}
	return float64(idCnt) / float64(len(flds))
}

func maxNumberInLine(s string) (float64, bool) {
	best := 0.0
	found := false
	for i := 0; i < len(s); {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		// Skip numbers embedded in identifiers/hashes
		if i > 0 && (isAlphaNumOrUnder(s[i-1]) || s[i-1] == '-') {
			for i < len(s) && isAlphaNumOrUnder(s[i]) {
				i++
			}
			continue
		}
		j := i
		dots := 0
		for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || (s[j] == '.' && dots == 0)) {
			if s[j] == '.' {
				dots++
			}
			j++
		}
		if j < len(s) && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || s[j] == '_') {
			// Allow short unit suffixes like ms, s, kb, mb, %
			if j+2 < len(s) && isAlphaNumOrUnder(s[j+2]) {
				i = j
				continue
			}
		}
		if j-i >= 2 && j-i <= 12 {
			if v, err := strconv.ParseFloat(s[i:j], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
				if !found || v > best {
					best = v
					found = true
				}
			}
		}
		i = j
	}
	return best, found
}

func isAlphaNumOrUnder(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func template(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c >= '0' && c <= '9' {
			for i < len(s) && (isHex(s[i]) || s[i] == '.' || s[i] == ':') {
				i++
			}
			b.WriteByte('0')
			continue
		}
		if isHex(c) {
			j := i
			for j < len(s) && isHex(s[j]) {
				j++
			}
			if j-i >= 8 {
				b.WriteByte('0')
				i = j
				continue
			}
		}
		b.WriteByte(lowerASCII(c))
		i++
	}
	return b.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// stripLineNumberInfo strips leading line-number gutters such as:
// "   42→code" (Claude Code Read), "42\tcode" (cat -n), "42|code", "42:code".
// Returns the un-trimmed code body after the gutter so true indentation is preserved!
// Avoids mistaking HH:MM:SS timestamps (e.g. "03:04:31 INFO ...") for gutters.
func stripLineNumberInfo(line string) (string, bool) {
	body, ok, _ := stripLineNumberDetailed(line)
	return body, ok
}

func stripLineNumberDetailed(line string) (body string, hasGutter bool, isArrow bool) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	dStart := i
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == dStart || i-dStart > 7 || i >= len(line) {
		return line, false, false
	}
	// Check UTF-8 arrow '→' (\xe2\x86\x92)
	if strings.HasPrefix(line[i:], "→") {
		return line[i+len("→"):], true, true
	}
	if line[i] == ':' {
		// Reject HH:MM:SS timestamps such as "03:04:31 INFO ..."
		if i-dStart == 2 && i+3 < len(line) &&
			line[i+1] >= '0' && line[i+1] <= '9' &&
			line[i+2] >= '0' && line[i+2] <= '9' &&
			line[i+3] == ':' {
			return line, false, false
		}
		return line[i+1:], true, false
	}
	if line[i] == '\t' || line[i] == '|' {
		return line[i+1:], true, false
	}
	return line, false, false
}

// indentOf computes visual indentation of a line AFTER stripping any line-number gutter.
func indentOf(line string) int {
	body, _ := stripLineNumberInfo(line)
	n := 0
	for _, r := range body {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func nonBlankNeighbours(blank []bool) (prev, next []int) {
	prev, next = make([]int, len(blank)), make([]int, len(blank))
	last := -1
	for i := range blank {
		prev[i] = last
		if !blank[i] {
			last = i
		}
	}
	last = -1
	for i := len(blank) - 1; i >= 0; i-- {
		next[i] = last
		if !blank[i] {
			last = i
		}
	}
	return prev, next
}

func blockHeaders(indent []int, blank []bool) []int {
	out := make([]int, len(indent))
	var stack []int
	for i := range indent {
		out[i] = -1
		if blank[i] {
			continue
		}
		for len(stack) > 0 && indent[stack[len(stack)-1]] >= indent[i] {
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 {
			out[i] = stack[len(stack)-1]
		}
		stack = append(stack, i)
	}
	return out
}

func charMixFull(s string) (alnum, upper, digit, punct, total float64) {
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		} else {
			punct++
		}
		if unicode.IsUpper(r) {
			upper++
		}
		if unicode.IsDigit(r) {
			digit++
		}
	}
	return
}

var (
	errorWords    = []string{"error", "exception", "traceback", "fatal", "panic", "fail", "assert", "warning", "denied", "refused", "not found", "cannot", "unable to", "invalid", "segmentation", "undefined", "unexpected", "errno", "critical", "timeout", "timed out", "mismatch"}
	testWords     = []string{" passed", " failed", " skipped", "xfail", "test session", "test summary", "failures:"}
	testPrefixes  = []string{"ok ", "fail", "pass", "=== run", "--- pass", "--- fail", "ran "}
	sigWords      = []string{"def ", "async def ", "class ", "func ", "function ", "fn ", "pub ", "struct ", "interface ", "type ", "impl ", "public ", "private ", "protected ", "static ", "export ", "module ", "package ", "import ", "from ", "#include", "const ", "var ", "let ", "@"}
	retCtrlWords  = []string{"return ", "return\t", "throw ", "raise ", "panic(", "exit ", "fmt.errorf", "errors.new", "yield ", "break;", "continue;"}
	importWords   = []string{"import ", "from ", "#include", "require(", "using ", "use "}
	noiseLogWords = []string{
		" info ", " debug ", " trace ",
		"level=info", "level=debug", "level=trace",
		`"level":"info"`, `"level":"debug"`, `"level":"trace"`,
		`"level": "info"`, `"level": "debug"`, `"level": "trace"`,
		"[info]", "[debug]", "[trace]",
		"downloading ", "compiling ", "installing ", "resolving ", "unpacking ", "fetched ", "reusing cached",
	}
)

func lineKinds(trimmed, lower, body string) [fKBullet - fKError + 1]float32 {
	var k [fKBullet - fKError + 1]float32
	set := func(i int, ok bool) {
		if ok {
			k[i-fKError] = 1
		}
	}
	if trimmed == "" {
		return k
	}
	set(fKError, containsAny(lower, errorWords))
	set(fKTest, containsAny(body, testWords) || hasAnyPrefix(body, testPrefixes))
	set(fKPath, hasPath(trimmed))
	set(fKPathline, hasPathLine(trimmed))
	set(fKHeading, strings.HasPrefix(body, "#") && strings.HasPrefix(strings.TrimLeft(body, "#"), " "))
	set(fKDiff, strings.HasPrefix(body, "diff --git") || strings.HasPrefix(body, "@@") ||
		strings.HasPrefix(body, "+++ ") || strings.HasPrefix(body, "--- a/") || strings.HasPrefix(body, "index "))
	set(fKSection, isSection(body, trimmed))
	set(fKSignature, hasAnyPrefix(body, sigWords))
	set(fKJsonkey, strings.HasPrefix(body, `"`) && strings.Contains(body, `":`))
	set(fKSeparator, len(body) >= 3 && strings.IndexFunc(body, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) < 0)
	set(fKFrame, strings.Contains(lower, `file "`) && strings.Contains(lower, ", line ") ||
		strings.HasPrefix(body, "at ") && strings.Contains(body, "(") || strings.HasPrefix(body, "goroutine "))
	set(fKKv, isKeyValue(body))
	set(fKBullet, hasAnyPrefix(body, []string{"- ", "* ", "• ", "+ "}) || numbered(body))
	return k
}

func isReturnControl(body string) bool {
	return body == "return" || hasAnyPrefix(body, retCtrlWords)
}

var (
	ctrlGuardPrefixes = []string{
		"if ", "if(", "elif ", "else:", "else {", "} else", "for ", "for(",
		"while ", "while(", "switch ", "switch(", "case ", "try:", "try {",
		"except ", "except:", "catch ", "catch(", "match ", "with ", "guard ", "defer ",
	}
	wasteSubstrings = []string{
		"__pycache__", ".egg-info", "node_modules/", ".min.js",
		"package-lock.json", "yarn.lock", "pnpm-lock.yaml", ".ds_store",
	}
)

func isCtrlGuardLine(body string) bool {
	return body == "else" || body == "try" || body == "finally:" || hasAnyPrefix(body, ctrlGuardPrefixes)
}

func isWasteLine(trimmed, lower string) bool {
	if containsAny(lower, wasteSubstrings) {
		return true
	}
	// Detect long hex (>=32) or base64-like (>=48) opaque blobs without spaces,
	// while avoiding false positives on normal Unix paths (/a/b/c/...), API
	// routes, or SCREAMING_SNAKE_CASE=value environment variables.
	hexRun, hexDig, hexLet := 0, 0, 0
	b64Run, b64Upper, b64Lower, b64Dig, b64Slash := 0, 0, 0, 0, 0
	for i := 0; i <= len(trimmed); i++ {
		var c byte
		if i < len(trimmed) {
			c = trimmed[i]
		}
		if i < len(trimmed) && isHex(c) {
			hexRun++
			if c >= '0' && c <= '9' {
				hexDig++
			} else {
				hexLet++
			}
		} else {
			if hexRun >= 32 && hexDig >= 4 && hexLet >= 4 {
				return true
			}
			hexRun, hexDig, hexLet = 0, 0, 0
		}
		isB64 := i < len(trimmed) && ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=')
		if isB64 {
			b64Run++
			switch {
			case c >= 'A' && c <= 'Z':
				b64Upper++
			case c >= 'a' && c <= 'z':
				b64Lower++
			case c >= '0' && c <= '9':
				b64Dig++
			case c == '/':
				b64Slash++
			}
		} else {
			// Real base64 blobs have mixed case + digits and low slash density
			// (unlike URL/file paths). Reject runs adjacent to '_' (snake_case).
			adjUnder := (i < len(trimmed) && c == '_') || (i-b64Run-1 >= 0 && trimmed[i-b64Run-1] == '_')
			if !adjUnder && b64Run >= 48 && b64Upper >= 4 && b64Lower >= 4 && b64Dig >= 4 && b64Slash <= b64Run/12 {
				return true
			}
			b64Run, b64Upper, b64Lower, b64Dig, b64Slash = 0, 0, 0, 0, 0
		}
	}
	return false
}

func isDigitByte(c byte) bool { return c >= '0' && c <= '9' }

func isTimestampLogLine(trimmed string) bool {
	if len(trimmed) < 8 {
		return false
	}
	// ISO date YYYY-MM-DD or Go stdlib YYYY/MM/DD (optionally bracketed)
	s := trimmed
	if s[0] == '[' && len(s) >= 10 {
		s = s[1:]
	}
	if len(s) >= 10 &&
		(s[0] == '1' || s[0] == '2') && isDigitByte(s[1]) && isDigitByte(s[2]) && isDigitByte(s[3]) &&
		((s[4] == '-' && s[7] == '-') || (s[4] == '/' && s[7] == '/')) &&
		isDigitByte(s[5]) && isDigitByte(s[6]) && isDigitByte(s[8]) && isDigitByte(s[9]) {
		return true
	}
	// HH:MM:SS or [HH:MM:SS]
	if len(s) >= 8 &&
		isDigitByte(s[0]) && isDigitByte(s[1]) && s[2] == ':' &&
		isDigitByte(s[3]) && isDigitByte(s[4]) && s[5] == ':' &&
		isDigitByte(s[6]) && isDigitByte(s[7]) {
		return true
	}
	// Syslog: "Jan 02 15:04:05 ..." or "Nov 29 14:01:03 ..."
	if len(trimmed) >= 15 && trimmed[3] == ' ' && trimmed[6] == ' ' && trimmed[9] == ':' && trimmed[12] == ':' &&
		isDigitByte(trimmed[7]) && isDigitByte(trimmed[8]) && isDigitByte(trimmed[10]) && isDigitByte(trimmed[11]) {
		switch trimmed[:3] {
		case "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec":
			return true
		}
	}
	return false
}

func isImportDecl(body string) bool {
	return hasAnyPrefix(body, importWords)
}

func isCommentLine(body string) bool {
	return strings.HasPrefix(body, "//") || strings.HasPrefix(body, "/*") ||
		strings.HasPrefix(body, "* ") || strings.HasPrefix(body, "# ") ||
		strings.HasPrefix(body, "-- ") || body == "#" || body == "*" || body == "*/"
}

func isNoiseLogLine(trimmed, lower, body string) bool {
	if containsAny(lower, errorWords) {
		return false
	}
	return containsAny(lower, noiseLogWords) || strings.HasPrefix(body, "ok\t") || strings.HasPrefix(body, "pass ")
}

func isClosingPunct(body string) bool {
	if len(body) == 0 || len(body) > 6 {
		return false
	}
	if body == "end" || body == "fi" || body == "done" {
		return true
	}
	for _, r := range body {
		if !strings.ContainsRune("{}[]();,", r) {
			return false
		}
	}
	return true
}

func hasURLOrSHA(s string) bool {
	if strings.Contains(s, "http://") || strings.Contains(s, "https://") {
		return true
	}
	// Check for 7-40 char hex commit SHA containing both digits and a-f
	run, hasD, hasA := 0, false, false
	for i := 0; i <= len(s); i++ {
		if i < len(s) && isHex(s[i]) {
			run++
			if s[i] >= '0' && s[i] <= '9' {
				hasD = true
			} else {
				hasA = true
			}
		} else {
			if run >= 7 && run <= 40 && hasD && hasA {
				// ensure boundary isn't inside a regular word
				prevOK := i-run-1 < 0 || !isAlphaNumOrUnder(s[i-run-1])
				nextOK := i >= len(s) || !isAlphaNumOrUnder(s[i])
				if prevOK && nextOK {
					return true
				}
			}
			run, hasD, hasA = 0, false, false
		}
	}
	return false
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func hasPath(s string) bool {
	if !strings.ContainsAny(s, "/\\") {
		return false
	}
	for _, fld := range strings.Fields(s) {
		fld = strings.Trim(fld, "\"'`(),;:[]")
		slash := strings.LastIndexAny(fld, "/\\")
		if slash >= 0 && slash < len(fld)-1 && strings.Contains(fld[slash:], ".") && strings.IndexFunc(fld, unicode.IsLetter) >= 0 {
			return true
		}
	}
	return false
}

func hasPathLine(s string) bool {
	for i := 1; i+1 < len(s); i++ {
		if s[i] != ':' || s[i+1] < '0' || s[i+1] > '9' {
			continue
		}
		j := i
		for j > 0 && i-j < 8 && (s[j-1] >= 'a' && s[j-1] <= 'z' || s[j-1] >= 'A' && s[j-1] <= 'Z') {
			j--
		}
		if j < i && j >= 2 && s[j-1] == '.' && s[j-2] != '.' && s[j-2] != ' ' {
			return true
		}
	}
	return false
}

func isSection(body, trimmed string) bool {
	if strings.HasPrefix(body, "[") && strings.HasSuffix(body, "]") || strings.HasPrefix(body, "==>") || strings.HasPrefix(body, "file:") {
		return true
	}
	if len(body) < 80 && strings.HasSuffix(body, ":") && !strings.ContainsAny(body, "(){}=") {
		return true
	}
	letters, uppers := 0, 0
	for _, r := range trimmed {
		if unicode.IsLetter(r) {
			letters++
			if unicode.IsUpper(r) {
				uppers++
			}
		}
	}
	return letters >= 4 && letters == uppers && len(trimmed) < 60
}

func isKeyValue(body string) bool {
	i := 0
	for i < len(body) && (body[i] == '_' || body[i] == '.' || body[i] == '-' || body[i] >= 'a' && body[i] <= 'z' || body[i] >= '0' && body[i] <= '9') {
		i++
	}
	if i == 0 {
		return false
	}
	for i < len(body) && body[i] == ' ' {
		i++
	}
	return i+1 < len(body) && (body[i] == ':' || body[i] == '=') && body[i+1] != '='
}

func numbered(body string) bool {
	i := 0
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(body) && (body[i] == '.' || body[i] == ')') && body[i+1] == ' '
}
