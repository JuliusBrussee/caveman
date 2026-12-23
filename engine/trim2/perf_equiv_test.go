package trim2

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// TestRawRowsMatchesRaw checks the blocked evaluator against raw, bit for
// bit, on real feature rows for both stages, including a skip mask and a
// short row.
func TestRawRowsMatchesRaw(t *testing.T) {
	m, err := model()
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []string{logContext(), benchContext(3000)} {
		lines, rows, aux := LineFeaturesWithAux(ctx, logQuery)
		rows = append(rows, rows[0][:3]) // short row: raw's early exit
		skip := make([]bool, len(rows))
		for i := range skip {
			skip[i] = i%7 == 3
		}
		got := make([]float64, len(rows))
		m.rawRows(rows, skip, got)
		for i, row := range rows {
			if want := m.raw(row); !skip[i] && got[i] != want {
				t.Fatalf("stage-1 row %d: rawRows %v, raw %v", i, got[i], want)
			}
			if skip[i] && got[i] != 0 {
				t.Fatalf("stage-1 skipped row %d was written", i)
			}
		}
		rows2 := BuildStage2RowsWithAux(lines, rows[:len(lines)], got[:len(lines)], aux)
		got2 := make([]float64, len(rows2))
		m.stage2.rawRows(rows2, nil, got2)
		for i, row := range rows2 {
			if want := m.stage2.raw(row); got2[i] != want {
				t.Fatalf("stage-2 row %d: rawRows %v, raw %v", i, got2[i], want)
			}
		}
	}
}

// TestCriticalErrPinPrefilter checks isCriticalErrPin against the bare
// regexp on lines built to hit and miss every alternative.
func TestCriticalErrPinPrefilter(t *testing.T) {
	cases := []string{
		"", "plain info line", "Error: boom", "ERROR db down", "error", "x ERRORS",
		"level=fatal", `"level": "panic"`, "[CRIT] disk", "Exception: x", "Traceback (most recent call last):",
		"panic: nil map", "fatal: not a git repository", "KeyError 'a'", "NullPointerException",
		"OOMKilled", "ECONNREFUSED", "etimedout", "SIGSEGV", "segfault at 0", "status=503", "status: 502 ",
		"--- FAIL: TestX", "FAIL\tpkg", "failed tests", "FAIL pkg", "  fail\tx",
		"tracebacK here", "ſegfault", "ſtatus=500", "levelK", "über error:",
		"stat us=500", "faIl", "crITical",
	}
	r := rand.New(rand.NewPCG(1, 2))
	words := []string{"error", "Err", "level", "=", ":", " ", "\t", "5", "0", "fail", "FAIL", "status", "[", "]", "crit", "seg", "fault", "x", "K", "ſ", "panic", "-", "\""}
	for range 20000 {
		var b strings.Builder
		for range r.IntN(8) {
			b.WriteString(words[r.IntN(len(words))])
		}
		cases = append(cases, b.String())
	}
	for _, s := range cases {
		if got, want := isCriticalErrPin(s), criticalErrPinRe.MatchString(s); got != want {
			t.Fatalf("isCriticalErrPin(%q) = %v, regexp says %v", s, got, want)
		}
	}
}
