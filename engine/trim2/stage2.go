package trim2

import (
	"math"
	"slices"
	"sort"
	"strings"
)

// Stage2FeatureNames are the 40 sequence-, block-, template-, budget-, and
// 2-hop anchor-aware contextual features computed from Stage-1 forest scores
// across the entire context. They enable Stage-2 to propagate relevance across
// code blocks, bridge multi-hop entities/symbols, crush repetitive templates,
// and calibrate probabilities against the document's byte & probability budget.
var Stage2FeatureNames = []string{
	// Core 18 Stage-2 features
	"s1_prob", "s1_raw", "s1_rel_max", "s1_rank", "s1_zscore", "s1_mass_share",
	"s1_ctx_mean", "s1_ctx_max", "s1_ctx_std", "s1_ctx_p90",
	"s1_prev1", "s1_next1", "s1_prev2", "s1_next2",
	"s1_nb3_max", "s1_nb3_mean", "s1_hdr_prob", "s1_block_max",
	// v3 Distribution & budget-quantile features (8)
	"s1_cum_mass_above", "s1_cum_bytes_above", "s1_entropy", "s1_top3_mean",
	"s1_top10_ratio", "s1_p50", "s1_rel_p90", "s1_delta_nbr",
	// v3 Multi-scale spatial & peak proximity features (5)
	"s1_nb7_max", "s1_nb7_mean", "s1_nb15_mean", "s1_dist_to_peak", "s1_dist_to_hot",
	// v3 Hierarchical scope & template-cluster outlier features (5)
	"s1_sec_max", "s1_sec_mean", "s1_block_mean", "s1_tmpl_max", "s1_tmpl_rel_max",
	// v3 2-hop Stage-1 anchor-symbol propagation features (4)
	"s2_hop2_idf_sum", "s2_hop2_norm", "s2_hop2_hits", "s2_hop2_nb3_max",
}

const nStage2Extra = 40
const nStage2Features = nFeatures + nStage2Extra

// BuildStage2Rows augments baseRows with 40 contextual Stage-2 features.
// Prefer BuildStage2RowsWithAux when Stage2Aux from LineFeaturesWithAux is available.
func BuildStage2Rows(lines []string, baseRows [][]float32, raw1 []float64) [][]float32 {
	return BuildStage2RowsWithAux(lines, baseRows, raw1, nil)
}

// BuildStage2RowsWithAux augments baseRows with 40 contextual Stage-2 features
// reusing Stage-1's tokenized terms, templates, sections, and block headers.
func BuildStage2RowsWithAux(lines []string, baseRows [][]float32, raw1 []float64, aux *Stage2Aux) [][]float32 {
	n := len(lines)
	p1 := make([]float64, n)
	var blank []bool
	var headers []int
	var secID []int
	var tmplKeys []string
	if aux != nil {
		blank = aux.Blank
		headers = aux.Headers
		secID = aux.SecID
		tmplKeys = aux.TmplKeys
	} else {
		blank = make([]bool, n)
		indent := make([]int, n)
		tmplKeys = make([]string, n)
		secID = make([]int, n)
		curSec := -1
		for i, line := range lines {
			t := strings.TrimSpace(line)
			blank[i] = t == ""
			indent[i] = indentOf(line)
			body, _ := stripLineNumberInfo(line)
			tb := strings.TrimSpace(body)
			if !blank[i] {
				tmplKeys[i] = template(tb)
			}
			isSec := false
			if i < len(baseRows) && len(baseRows[i]) > fKSection {
				isSec = baseRows[i][fKHeading] == 1 || baseRows[i][fKDiff] == 1 || baseRows[i][fKSection] == 1
			} else {
				isSec = hasAnyPrefix(tb, sectionPrefixes) || len(tb) < 120 && strings.HasPrefix(tb, "[") && strings.HasSuffix(tb, "]")
			}
			if isSec {
				curSec = i
			}
			secID[i] = curSec
		}
		headers = blockHeaders(indent, blank)
	}

	var sumP, sqP, maxP float64
	peakIdx := -1
	nbCnt := 0
	totBytes := 0.0
	nbOrder := make([]int, 0, n)
	for i, line := range lines {
		if !blank[i] {
			pr := 1.0 / (1.0 + exp(-raw1[i]))
			p1[i] = pr
			sumP += pr
			sqP += pr * pr
			if pr > maxP || peakIdx < 0 {
				maxP = pr
				peakIdx = i
			}
			nbCnt++
			totBytes += float64(len(strings.TrimSuffix(line, "\r")) + 1)
			nbOrder = append(nbOrder, i)
		}
	}
	meanP := sumP / float64(max(1, nbCnt))
	stdP := math.Sqrt(max(0.0, sqP/float64(max(1, nbCnt))-meanP*meanP))

	// Sort non-blank lines descending by p1 (deterministic tie-break by index)
	sort.SliceStable(nbOrder, func(a, b int) bool { return p1[nbOrder[a]] > p1[nbOrder[b]] })

	var p90, p50, top3Mean, top10Val, entropy float64
	cumMassAbove := make([]float64, n)
	cumBytesAbove := make([]float64, n)
	if len(nbOrder) > 0 {
		// nbOrder is descending: index 0 is max, len-1 is min
		m := len(nbOrder)
		p90 = p1[nbOrder[int(float64(m-1)*0.10)]]
		p50 = p1[nbOrder[m/2]]
		k3 := min(3, m)
		for k := range k3 {
			top3Mean += p1[nbOrder[k]]
		}
		top3Mean /= float64(k3)
		top10Val = p1[nbOrder[min(9, m-1)]]

		// Cumulative probability mass & byte share strictly above each line, plus normalized entropy
		runMass := 0.0
		runBytes := 0.0
		var ent float64
		for k, idx := range nbOrder {
			if k > 0 && p1[idx] == p1[nbOrder[k-1]] {
				cumMassAbove[idx] = cumMassAbove[nbOrder[k-1]]
				cumBytesAbove[idx] = cumBytesAbove[nbOrder[k-1]]
			} else {
				cumMassAbove[idx] = ratio(runMass, sumP)
				cumBytesAbove[idx] = ratio(runBytes, totBytes)
			}
			runMass += p1[idx]
			runBytes += float64(len(strings.TrimSuffix(lines[idx], "\r")) + 1)
			if sumP > 0 && p1[idx] > 0 {
				q := p1[idx] / sumP
				ent -= q * math.Log(q)
			}
		}
		if m > 1 {
			entropy = ent / math.Log(float64(m))
		}
	}

	ranks := rankFrac(p1)

	// Hot-anchor proximity (O(N) forward + backward)
	hotThresh := max(0.25, 0.40*maxP)
	isHot := make([]bool, n)
	for i := range n {
		if !blank[i] && p1[i] >= hotThresh {
			isHot[i] = true
		}
	}
	distHot := nearestProximity(isHot)

	// Block-level, Section-level, and Template-cluster Stage-1 aggregations
	blockMax := make([]float64, n)
	blockSum := make([]float64, n)
	blockCnt := make([]int, n)
	secMax := make([]float64, n)
	secSum := make([]float64, n)
	secCnt := make([]int, n)
	tmplMax := map[string]float64{}
	for i := range n {
		if blank[i] {
			continue
		}
		pr := p1[i]
		if h := headers[i]; h >= 0 {
			if pr > blockMax[h] {
				blockMax[h] = pr
			}
			blockSum[h] += pr
			blockCnt[h]++
		}
		if s := secID[i]; s >= 0 {
			if pr > secMax[s] {
				secMax[s] = pr
			}
			secSum[s] += pr
			secCnt[s]++
		}
		if tk := tmplKeys[i]; tk != "" && pr > tmplMax[tk] {
			tmplMax[tk] = pr
		}
	}

	// 2-hop Stage-1 anchor-symbol propagation (pure Go O(N), zero extra tokenization!)
	hop2Sum := make([]float64, n)
	hop2Hits := make([]float64, n)
	hop2Max := 0.0
	if aux != nil && len(aux.DF) > 0 && len(nbOrder) > 0 {
		anchorK := min(8, max(3, n/25))
		anchorK = min(anchorK, len(nbOrder))
		anchorMinP := 0.15 * maxP
		maxDF := max(3, int32(n/10))
		anchorW := make([]float64, len(aux.DF))
		hasAnchorTerm := false
		for k := range anchorK {
			ai := nbOrder[k]
			if p1[ai] < anchorMinP {
				break
			}
			for _, id := range aux.LineTerms[ai] {
				if !aux.InQuery[id] && aux.DF[id] >= 2 && aux.DF[id] <= maxDF {
					w := p1[ai] * aux.IDF[id]
					if w > anchorW[id] {
						anchorW[id] = w
						hasAnchorTerm = true
					}
				}
			}
		}
		if hasAnchorTerm {
			for i := range n {
				if blank[i] {
					continue
				}
				var s float64
				var hits float64
				for _, id := range aux.LineTerms[i] {
					if anchorW[id] > 0 {
						s += anchorW[id]
						hits++
					}
				}
				hop2Sum[i] = s
				hop2Hits[i] = hits
				if s > hop2Max {
					hop2Max = s
				}
			}
		}
	}
	hop2Norm := make([]float64, n)
	if hop2Max > 0 {
		for i := range n {
			hop2Norm[i] = hop2Sum[i] / hop2Max
		}
	}

	// Prefix sums for O(1) wide-window means (±7, ±15)
	prefP := make([]float64, n+1)
	for i := range n {
		prefP[i+1] = prefP[i] + p1[i]
	}

	out := make([][]float32, n)
	flat := make([]float32, n*nStage2Features)
	for i := range n {
		r := flat[i*nStage2Features : (i+1)*nStage2Features]
		copy(r[:nFeatures], baseRows[i])
		s := r[nFeatures:]
		pr := p1[i]
		// Core 18
		s[0] = f(pr)
		s[1] = f(raw1[i])
		s[2] = f(ratio(pr, maxP))
		s[3] = f(ranks[i])
		s[4] = f((pr - meanP) / (stdP + 0.01))
		s[5] = f(ratio(pr, sumP))
		s[6] = f(meanP)
		s[7] = f(maxP)
		s[8] = f(stdP)
		s[9] = f(p90)
		var prev1, next1 float64
		if i >= 1 {
			prev1 = p1[i-1]
			s[10] = f(prev1)
		}
		if i+1 < n {
			next1 = p1[i+1]
			s[11] = f(next1)
		}
		if i >= 2 {
			s[12] = f(p1[i-2])
		}
		if i+2 < n {
			s[13] = f(p1[i+2])
		}
		var nb3Max, nb3Sum, hop2Nb3Max float64
		cnt3 := 0
		for j := max(0, i-3); j <= min(n-1, i+3); j++ {
			if j == i {
				continue
			}
			if p1[j] > nb3Max {
				nb3Max = p1[j]
			}
			nb3Sum += p1[j]
			if hop2Norm[j] > hop2Nb3Max {
				hop2Nb3Max = hop2Norm[j]
			}
			cnt3++
		}
		s[14] = f(nb3Max)
		if cnt3 > 0 {
			s[15] = f(nb3Sum / float64(cnt3))
		}
		if h := headers[i]; h >= 0 {
			s[16] = f(p1[h])
			s[17] = f(blockMax[h])
		} else {
			s[17] = f(blockMax[i])
		}

		// v3 Distribution & budget-quantile (8: indices 18..25)
		s[18] = f(cumMassAbove[i])
		s[19] = f(cumBytesAbove[i])
		s[20] = f(entropy)
		s[21] = f(top3Mean)
		s[22] = f(pr / (top10Val + 1e-4))
		s[23] = f(p50)
		s[24] = f(pr / (p90 + 1e-4))
		s[25] = f(pr - 0.5*(prev1+next1))

		// v3 Multi-scale spatial & peak proximity (5: indices 26..30)
		lo7, hi7 := max(0, i-7), min(n-1, i+7)
		var nb7Max float64
		for j := lo7; j <= hi7; j++ {
			if j != i && p1[j] > nb7Max {
				nb7Max = p1[j]
			}
		}
		s[26] = f(nb7Max)
		cnt7 := hi7 - lo7
		if cnt7 > 0 {
			s[27] = f((prefP[hi7+1] - prefP[lo7] - pr) / float64(cnt7))
		}
		lo15, hi15 := max(0, i-15), min(n-1, i+15)
		cnt15 := hi15 - lo15
		if cnt15 > 0 {
			s[28] = f((prefP[hi15+1] - prefP[lo15] - pr) / float64(cnt15))
		}
		if peakIdx >= 0 {
			d := i - peakIdx
			if d < 0 {
				d = -d
			}
			s[29] = f(1.0 / (1.0 + float64(d)))
		}
		s[30] = f(distHot[i])

		// v3 Hierarchical scope & template-cluster outlier (5: indices 31..35)
		if sc := secID[i]; sc >= 0 {
			s[31] = f(secMax[sc])
			if secCnt[sc] > 0 {
				s[32] = f(secSum[sc] / float64(secCnt[sc]))
			}
		}
		if h := headers[i]; h >= 0 && blockCnt[h] > 0 {
			s[33] = f(blockSum[h] / float64(blockCnt[h]))
		} else if blockCnt[i] > 0 {
			s[33] = f(blockSum[i] / float64(blockCnt[i]))
		}
		if tk := tmplKeys[i]; tk != "" {
			tm := tmplMax[tk]
			s[34] = f(tm)
			s[35] = f(pr / (tm + 1e-4))
		}

		// v3 2-hop Stage-1 anchor-symbol propagation (4: indices 36..39)
		s[36] = f(math.Log1p(hop2Sum[i]))
		s[37] = f(hop2Norm[i])
		s[38] = f(math.Log1p(hop2Hits[i]))
		s[39] = f(hop2Nb3Max)

		out[i] = r
	}
	return out
}

func percentileFloat(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	idx := int(float64(len(v)-1) * p)
	return v[idx]
}
