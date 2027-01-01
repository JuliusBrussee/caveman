package trim2

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	annZeroErrRe  = regexp.MustCompile(`(?i)\b0\s+(?:errors?|warnings?|failures?|failed|timed out)\b`)
	annErrWordRe  = regexp.MustCompile(`(?i)(?:\blevel=(?:error|fatal|panic)\b|"level"\s*:\s*"(?:error|fatal|panic)"|\[(?:error|fatal|crit)\]|\b(?:error|fatal|panic|exception|traceback|failed|failure)\b|status[=:]\s*5\d\d\b)`)
	annWarnWordRe = regexp.MustCompile(`(?i)(?:\blevel=warn(?:ing)?\b|"level"\s*:\s*"warn(?:ing)?"|\[warn(?:ing)?\]|\bwarn(?:ing)?\b)`)
	annLogfmtKVRe = regexp.MustCompile(`\b(level|status|svc)=([^\s,"}]+)`)
	annJSONKVRe   = regexp.MustCompile(`"(level|status|svc)"\s*:\s*"?([^",\s}]+)"?`)
	annYAMLKeyRe  = regexp.MustCompile(`^([A-Za-z0-9_.-]+):\s*(.*)$`)
	annYAMLNameRe = regexp.MustCompile(`^-\s+name:\s*([A-Za-z0-9_./-]+)`)
)

// formatOmittedMarker returns either the canonical bare marker (`… N lines …`)
// or, when annotate is true and the omitted run yields a verified structural
// summary, a compact verified digest (`… N lines (verified: ...) …`) so agents
// can trust elided runs without speculative CCR recovery calls.
func formatOmittedMarker(lines []string, start, end int, shape string, annotate bool) string {
	n := end - start
	if !annotate || n < 3 {
		return marker(n)
	}
	summary := summarizeOmittedRun(lines[start:end], shape)
	if summary == "" {
		return marker(n)
	}
	if len(summary) > 120 {
		summary = summary[:117] + "..."
	}
	if n == 1 {
		return fmt.Sprintf("… 1 line (%s) …", summary)
	}
	return fmt.Sprintf("… %d lines (%s) …", n, summary)
}

func summarizeOmittedRun(run []string, shape string) string {
	switch shape {
	case ShapeLog:
		return summarizeOmittedLog(run)
	case ShapeCode:
		return summarizeOmittedCode(run)
	case ShapeDiff:
		return summarizeOmittedDiff(run)
	case ShapeProse:
		return summarizeOmittedProse(run)
	case ShapeStructured:
		return summarizeOmittedStructured(run)
	case ShapeGrep:
		return summarizeOmittedGrep(run)
	default:
		return ""
	}
}

func summarizeOmittedLog(run []string) string {
	nonBlank := 0
	errCnt := 0
	warnCnt := 0
	infoCnt := 0
	passCnt := 0
	normalCnt := 0 // lines that say themselves that nothing went wrong
	status200Cnt := 0
	kvConst := map[string]string{}
	kvVary := map[string]bool{}
	kvSeen := map[string]int{}
	kvOrder := []string{"level", "status", "svc"}

	for _, raw := range run {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(raw, "\r"))
		ln := strings.TrimSpace(body)
		if ln == "" {
			continue
		}
		nonBlank++
		cleaned := annZeroErrRe.ReplaceAllString(ln, "")
		isErr := criticalErrPinRe.MatchString(cleaned) || annErrWordRe.MatchString(cleaned) || softErrPinRe.MatchString(cleaned)
		isWarn := !isErr && annWarnWordRe.MatchString(cleaned)
		if isErr {
			errCnt++
		} else if isWarn {
			warnCnt++
		}
		low := strings.ToLower(ln)
		info, pass, status200 := infoCnt, passCnt, status200Cnt
		if strings.Contains(low, " info ") || strings.Contains(low, "[info]") ||
			strings.Contains(low, "level=info") || strings.Contains(low, `"level":"info"`) ||
			strings.Contains(low, " normal ") {
			infoCnt++
		}
		if strings.HasPrefix(ln, "PASS ") || strings.Contains(ln, " PASSED ") ||
			strings.Contains(low, "0 errors") || strings.Contains(low, "cached") ||
			strings.Contains(low, "... ok") {
			passCnt++
		}
		if strings.Contains(low, "status=200") || strings.Contains(low, `"status":200`) {
			status200Cnt++
		}
		if infoCnt > info || passCnt > pass || status200Cnt > status200 {
			normalCnt++
		}
		// Extract deterministic constant logfmt/JSON fields.
		found := map[string]string{}
		for _, m := range annLogfmtKVRe.FindAllStringSubmatch(ln, -1) {
			found[m[1]] = strings.ToLower(m[2])
		}
		if len(found) == 0 && strings.HasPrefix(ln, "{") {
			for _, m := range annJSONKVRe.FindAllStringSubmatch(ln, -1) {
				found[m[1]] = strings.ToLower(m[2])
			}
		}
		for _, k := range kvOrder {
			v, ok := found[k]
			if !ok {
				continue
			}
			kvSeen[k]++
			if prev, exists := kvConst[k]; !exists {
				kvConst[k] = v
			} else if prev != v {
				kvVary[k] = true
			}
		}
	}
	if nonBlank == 0 {
		return ""
	}
	if errCnt > 0 || warnCnt > 0 {
		parts := make([]string, 0, 2)
		if errCnt > 0 {
			parts = append(parts, fmt.Sprintf("%d error/fail", errCnt))
		}
		if warnCnt > 0 {
			parts = append(parts, fmt.Sprintf("%d warn", warnCnt))
		}
		return strings.Join(parts, ", ")
	}
	var constFacts []string
	for _, k := range kvOrder {
		if !kvVary[k] && kvSeen[k] == nonBlank && kvConst[k] != "" {
			constFacts = append(constFacts, k+"="+kvConst[k])
		}
	}
	// "0 errors" is a claim about every line. Matching no error word does not
	// prove it ("worker 7 gave up"), so each line has to read as normal too.
	if normalCnt < nonBlank {
		if len(constFacts) > 0 {
			return "all " + strings.Join(constFacts, " ")
		}
		return ""
	}
	if len(constFacts) > 0 {
		return "verified: 0 errors/warnings; all " + strings.Join(constFacts, " ")
	}
	if infoCnt == nonBlank && status200Cnt == nonBlank {
		return "verified: 0 errors/warnings; all INFO status=200"
	}
	if infoCnt == nonBlank {
		return "verified: 0 errors/warnings; all INFO/Normal"
	}
	if passCnt == nonBlank {
		return "verified: 0 errors/warnings; all PASS/ok/cached"
	}
	if infoCnt+passCnt == nonBlank {
		return "verified: 0 errors/warnings; all INFO/PASS/ok"
	}
	return "verified: 0 errors/warnings"
}

func summarizeOmittedCode(run []string) string {
	var names []string
	seen := map[string]bool{}
	for _, raw := range run {
		noCR := strings.TrimSuffix(raw, "\r")
		body, _ := stripLineNumberInfo(noCR)
		if indentOf(noCR) > 4 {
			continue
		}
		tb := strings.TrimSpace(body)
		if tb == "" {
			continue
		}
		if name, ok := extractDeclName(tb); ok && name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return compactNameList("decls", names)
}

func summarizeOmittedDiff(run []string) string {
	var files []string
	seen := map[string]bool{}
	for _, raw := range run {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(raw, "\r"))
		tb := strings.TrimSpace(body)
		if strings.HasPrefix(tb, "diff --git a/") {
			rest := strings.TrimPrefix(tb, "diff --git a/")
			if sp := strings.IndexByte(rest, ' '); sp > 0 {
				f := rest[:sp]
				if !seen[f] {
					seen[f] = true
					files = append(files, f)
				}
			}
		}
	}
	if len(files) == 0 {
		return ""
	}
	return compactNameList("files", files)
}

func summarizeOmittedProse(run []string) string {
	var headings []string
	seen := map[string]bool{}
	for _, raw := range run {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(raw, "\r"))
		tb := strings.TrimSpace(body)
		if strings.HasPrefix(tb, "#") && strings.HasPrefix(strings.TrimLeft(tb, "#"), " ") {
			h := strings.TrimSpace(strings.TrimLeft(tb, "#"))
			if len(h) > 36 {
				h = h[:33] + "..."
			}
			if h != "" && !seen[h] {
				seen[h] = true
				headings = append(headings, h)
			}
		}
	}
	if len(headings) == 0 {
		return ""
	}
	return compactNameList("sections", headings)
}

func summarizeOmittedStructured(run []string) string {
	var items []string
	seen := map[string]bool{}
	for _, raw := range run {
		noCR := strings.TrimSuffix(raw, "\r")
		body, _ := stripLineNumberInfo(noCR)
		ind := indentOf(noCR)
		tb := strings.TrimSpace(body)
		if tb == "" {
			continue
		}
		if m := annYAMLNameRe.FindStringSubmatch(tb); len(m) == 2 {
			if !seen[m[1]] {
				seen[m[1]] = true
				items = append(items, m[1])
			}
			continue
		}
		if ind <= 2 {
			if m := annYAMLKeyRe.FindStringSubmatch(tb); len(m) == 3 && !seen[m[1]] {
				seen[m[1]] = true
				items = append(items, m[1])
			}
		}
	}
	if len(items) == 0 {
		return ""
	}
	return compactNameList("keys", items)
}

func summarizeOmittedGrep(run []string) string {
	matches := 0
	var files []string
	seen := map[string]bool{}
	for _, raw := range run {
		body, _ := stripLineNumberInfo(strings.TrimSuffix(raw, "\r"))
		tb := strings.TrimSpace(body)
		if tb == "" {
			continue
		}
		matches++
		if c := strings.IndexByte(tb, ':'); c > 0 && c < 120 {
			f := tb[:c]
			if strings.Contains(f, "/") || strings.Contains(f, ".") {
				if !seen[f] {
					seen[f] = true
					files = append(files, f)
				}
			}
		}
	}
	if matches == 0 || len(files) == 0 {
		return ""
	}
	return fmt.Sprintf("%d matches in %s", matches, compactNameList("files", files))
}

func digitStrippedStem(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteByte('#')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// compactNameList renders a bounded deterministic summary of omitted symbols,
// collapsing numbered boilerplate families (e.g. handleRoutineTask00..59) into
// `first..last` ranges so the marker stays tiny and crystal-clear.
func compactNameList(kind string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	// Group consecutive names sharing the same digit-stripped stem when >= 3.
	var parts []string
	for i := 0; i < len(names); {
		stem := digitStrippedStem(names[i])
		j := i + 1
		if strings.Contains(stem, "#") {
			for j < len(names) && digitStrippedStem(names[j]) == stem {
				j++
			}
		}
		if j-i >= 3 {
			parts = append(parts, fmt.Sprintf("%s..%s (%d)", names[i], names[j-1], j-i))
		} else {
			for k := i; k < j; k++ {
				parts = append(parts, names[k])
			}
		}
		i = j
	}
	maxShow := 4
	if len(parts) > maxShow {
		extra := len(parts) - maxShow
		return fmt.Sprintf("%d %s: %s, +%d more", len(names), kind, strings.Join(parts[:maxShow], ", "), extra)
	}
	return fmt.Sprintf("%d %s: %s", len(names), kind, strings.Join(parts, ", "))
}
