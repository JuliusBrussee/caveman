package trim2

import (
	"encoding/binary"
	"flag"
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/golden.txt")

func logContext() string {
	var b strings.Builder
	b.WriteString("$ kubectl logs deploy/checkout --since=1h\n")
	for i := range 400 {
		fmt.Fprintf(&b, "2026-10-11T03:%02d:%02dZ INFO checkout request %d served in %dms\n", i/60%60, i%60, 1000+i, 10+i%17)
		if i == 271 {
			b.WriteString("2026-10-11T03:04:31Z ERROR payment client: ledger-db timeout after 30s (order 1271)\n")
			b.WriteString("    at LedgerClient.charge (ledger/client.go:88)\n")
		}
	}
	b.WriteString("exit status 1\n")
	return b.String()
}

const logQuery = "Why did the checkout payment fail? Find the ledger error."

func TestDeterministicVerbatimInOrder(t *testing.T) {
	ctx := logContext()
	a := Compress(ctx, logQuery, Options{})
	b := Compress(ctx, logQuery, Options{})
	if a.Output != b.Output || a.KeptLines != b.KeptLines {
		t.Fatal("two calls on the same input differ")
	}
	if a.Unchanged {
		t.Fatalf("log context returned unchanged: %s", a.Reason)
	}
	if !strings.HasSuffix(a.Output, "\n") {
		t.Fatal("the context's final newline was dropped")
	}
	lines := strings.Split(strings.TrimSuffix(ctx, "\n"), "\n")
	next, kept := 0, 0
	for _, out := range strings.Split(strings.TrimSuffix(a.Output, "\n"), "\n") {
		if strings.HasPrefix(out, "… ") && strings.HasSuffix(out, " …") {
			continue
		}
		for next < len(lines) && lines[next] != out {
			next++
		}
		if next == len(lines) {
			t.Fatalf("output line %q is not a later line of the input", out)
		}
		next++
		kept++
	}
	if kept != a.KeptLines || a.KeptLines+a.RemovedLines != len(lines) {
		t.Fatalf("kept %d, result says %d kept + %d removed of %d", kept, a.KeptLines, a.RemovedLines, len(lines))
	}
	if !strings.Contains(a.Output, "ledger-db timeout") {
		t.Fatalf("the error line the query asks for was dropped:\n%s", a.Output)
	}
}

func TestRefusals(t *testing.T) {
	ctx := logContext()
	for name, tc := range map[string]struct {
		context, query string
		opts           Options
		reason         string
	}{
		"unknown point": {ctx, logQuery, Options{Point: "turbo"}, "unknown operating point"},
		"small input":   {"one line\ntwo lines\n", logQuery, Options{}, "context below the minimum size"},
		"cut too small": {ctx, logQuery, Options{Policy: &Policy{MinCut: 1}}, "cut below the minimum"},
		"blank query":   {ctx, " \n\t ", Options{}, "no query"},
		"over 8 MiB":    {strings.Repeat(ctx, maxContextBytes/len(ctx)+1), logQuery, Options{}, "context over 8 MiB"},
		"many lines":    {strings.Repeat("x\n", maxContextLines+1), logQuery, Options{}, "context over 200,000 lines"},
		"marker line":   {strings.Replace(ctx, "exit status 1", "… 3 lines …", 1), logQuery, Options{}, "context has a line that reads as an elision marker"},
	} {
		res := Compress(tc.context, tc.query, tc.opts)
		if !res.Unchanged || res.Output != tc.context || res.Reason != tc.reason {
			t.Errorf("%s: want the input back unchanged for %q, got unchanged=%v reason=%q", name, tc.reason, res.Unchanged, res.Reason)
		}
	}
}

// Only the query's last 8 KiB count: text before it changes nothing.
func TestQueryCap(t *testing.T) {
	ctx := logContext()
	tail := strings.Repeat("é", maxQueryBytes) + logQuery // the cut lands inside an "é"
	_, a := LineFeatures(ctx, "ledger payment "+tail)
	_, b := LineFeatures(ctx, "checkout timeout "+tail)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("text before the query's last 8 KiB changed the features")
	}
}

// The empty piece after a final "\n" is not a line: it is never in a marker,
// and the output keeps the final newline.
func TestFinalNewlineIsNotALine(t *testing.T) {
	lines := strings.Split("a\nb\nc\nd\n", "\n")
	p := Policy{Floor: 1, TopK: 1}
	for _, tc := range []struct {
		scores []float64
		want   string
	}{
		{[]float64{1, 0, 0, 0, 0}, "a\n… 3 lines …\n"},
		{[]float64{0, 0, 0, 1, 0}, "… 3 lines …\nd\n"},
	} {
		if out, kept := p.Apply(lines, tc.scores); out != tc.want || kept != 1 {
			t.Errorf("got %q with %d kept, want %q with 1", out, kept, tc.want)
		}
	}
}

// A CRLF context gets CRLF markers, so the output never mixes line endings.
func TestCRLFMarkers(t *testing.T) {
	lines := strings.Split("a\r\nb\r\nc\r\nd\r\n", "\n")
	p := Policy{Floor: 1, TopK: 1}
	if out, _ := p.Apply(lines, []float64{1, 0, 0, 0, 0}); out != "a\r\n… 3 lines …\r\n" {
		t.Errorf("got %q", out)
	}
	// Without a final newline the last marker is unterminated, like a last kept line.
	if out, _ := p.Apply(strings.Split("a\r\nb\r\nc", "\n"), []float64{1, 0, 0}); out != "a\r\n… 2 lines …" {
		t.Errorf("got %q", out)
	}
	res := Compress(strings.ReplaceAll(logContext(), "\n", "\r\n"), logQuery, Options{})
	if res.Unchanged {
		t.Fatalf("CRLF log context returned unchanged: %s", res.Reason)
	}
	for _, line := range strings.Split(strings.TrimSuffix(res.Output, "\n"), "\n") {
		if !strings.HasSuffix(line, "\r") {
			t.Fatalf("line %q does not end in CRLF", line)
		}
	}
}

func TestGolden(t *testing.T) {
	got := Compress(logContext(), logQuery, Options{}).Output
	path := "testdata/golden.txt"
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("output changed; run go test -update after a deliberate model or policy change\n got:\n%s", got)
	}
}

func TestModelLoads(t *testing.T) {
	if len(FeatureNames) != nFeatures {
		t.Fatalf("%d feature names, %d feature slots", len(FeatureNames), nFeatures)
	}
	if nFeatures+len(Stage2FeatureNames) != nStage2Features {
		t.Fatalf("%d+%d feature names, %d stage-2 slots", nFeatures, len(Stage2FeatureNames), nStage2Features)
	}
	m, err := model()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.roots) < 10 {
		t.Fatalf("embedded model stage-1 has %d trees", len(m.roots))
	}
	if m.stage2 == nil || len(m.stage2.roots) < 10 {
		t.Fatalf("embedded KEEP v2 model missing stage-2 forest")
	}
	if _, err := parseModel(modelBytes[:len(modelBytes)-1]); err == nil {
		t.Fatal("a truncated model parsed")
	}
}

func TestOperatingPoints(t *testing.T) {
	ctx := logContext()
	for _, pt := range []string{"conservative", "balanced", "aggressive", "max"} {
		res := Compress(ctx, logQuery, Options{Point: pt})
		if res.Unchanged {
			t.Errorf("point %q returned unchanged: %s", pt, res.Reason)
		}
		if !strings.Contains(res.Output, "ledger-db timeout") {
			t.Errorf("point %q dropped the error line:\n%s", pt, res.Output)
		}
	}
}

// Claude Code Read tool outputs prefix lines with "<spaces><num>→<body>".
// Indentation and enclosing block headers must look past the "→" gutter.
func TestClaudeReadGutterIndent(t *testing.T) {
	lines := []string{
		"     1→package auth",
		"     2→",
		"     3→func VerifyToken(tok string) error {",
		"     4→\tif tok == \"\" {",
		"     5→\t\treturn errEmpty",
		"     6→\t}",
		"     7→\treturn nil",
		"     8→}",
	}
	if got := indentOf(lines[2]); got != 0 {
		t.Fatalf("indentOf func header = %d, want 0", got)
	}
	if got := indentOf(lines[4]); got != 8 {
		t.Fatalf("indentOf nested return = %d, want 8", got)
	}
	ctx := strings.Join(lines, "\n") + "\n"
	scores := []float64{0, 0, 0, 0, 1.0, 0, 0, 0, 0}
	p := Policy{TopK: 1, Floor: 1, Headers: 2}
	out, _ := p.Apply(strings.Split(ctx, "\n"), scores)
	if !strings.Contains(out, "func VerifyToken") || !strings.Contains(out, "return errEmpty") {
		t.Fatalf("expected enclosing func header + target line, got:\n%s", out)
	}
}

func TestViterbiAvoidsWastefulMarkers(t *testing.T) {
	// Skipping a single 2-byte brace line between two kept lines costs a ~5.5-token
	// marker, so Viterbi DP must keep it instead of emitting "… 1 lines …".
	lines := []string{
		"func charge(ctx context.Context) error {",
		"    if err := validate(ctx); err != nil {",
		"        return err",
		"    }",
		"    return ledger.Commit(ctx)",
		"}",
	}
	scores := []float64{0.9, 0.85, 0.8, 0.01, 0.9, 0.01}
	p := Policy{Lambda: 0.015, ProbPower: 1.0, TokenBeta: 0.50, MarkerTokens: 5.5, Cohesion: 0.02, TopK: 1}
	out, kept := p.Apply(lines, scores)
	if strings.Contains(out, "… 1 lines …") {
		t.Fatalf("Viterbi DP emitted a wasteful 1-line marker over a short brace:\n%s", out)
	}
	if kept < 5 {
		t.Fatalf("expected Viterbi DP to keep bridging brace, kept=%d:\n%s", kept, out)
	}
}

func TestClassifyShapeAndSafetyGuards(t *testing.T) {
	code := strings.Join([]string{
		"package auth",
		"import \"errors\"",
		"func Check(tok string) error {",
		"    if tok == \"\" {",
		"        return errors.New(\"empty\")",
		"    }",
		"    return nil",
		"}",
	}, "\n") + "\n"
	if got := ClassifyShape(strings.Split(code, "\n")); got != ShapeCode {
		t.Errorf("ClassifyShape(code) = %q, want %q", got, ShapeCode)
	}
	if got := ClassifyShape(strings.Split(logContext(), "\n")); got != ShapeLog {
		t.Errorf("ClassifyShape(log) = %q, want %q", got, ShapeLog)
	}
	// Vague stopword-only query must fail closed under balanced/conservative.
	resVague := Compress(logContext(), "please check this and fix it", Options{Point: "balanced"})
	if !resVague.Unchanged || resVague.Reason != "vague query" {
		t.Errorf("expected vague query refusal, got unchanged=%v reason=%q", resVague.Unchanged, resVague.Reason)
	}
	// Exhaustive whole-file / count-all queries must fail closed verbatim.
	for _, eq := range []string{"review this whole diff carefully", "count all errors in this log", "read the entire file line by line"} {
		resEx := Compress(logContext(), eq, Options{Point: "balanced"})
		if !resEx.Unchanged || resEx.Reason != "exhaustive query" {
			t.Errorf("query %q: expected exhaustive query refusal, got unchanged=%v reason=%q", eq, resEx.Unchanged, resEx.Reason)
		}
	}
	// Small active code file (< MinCodeChars=900) must fail closed under balanced to protect Edit blocks.
	smallCode := strings.Repeat(code, 4) // ~600 bytes (>512, <900)
	resSmall := Compress(smallCode, "Why does Check return empty error in auth?", Options{Point: "balanced"})
	if !resSmall.Unchanged || resSmall.Reason != "small active code file" {
		t.Errorf("expected small active code file refusal, got unchanged=%v reason=%q", resSmall.Unchanged, resSmall.Reason)
	}
}

// A header that does not match the model's size fails before anything it
// sizes is allocated.
func TestModelHeaderBounds(t *testing.T) {
	hugeOuter := slices.Clone(modelBytes)
	binary.LittleEndian.PutUint32(hugeOuter[8:], 0xFFFFFFF0) // huge stage1 len
	hugeInner := slices.Clone(modelBytes)
	// Stage-1 KEEP v1 header starts at byte 16; trees field is at offset 16+12=28.
	binary.LittleEndian.PutUint32(hugeInner[28:], 0xFFFFFFF0)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for name, b := range map[string][]byte{
		"truncated header": modelBytes[:12],
		"header only":      modelBytes[:16],
		"huge outer len":   hugeOuter,
		"huge inner trees": hugeInner,
	} {
		if _, err := parseModel(b); err == nil {
			t.Errorf("%s parsed", name)
		}
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Fatalf("parsing bad headers allocated %d bytes", n)
	}
}

// TestPredictionParity replays precomputed reference feature vectors
// (testdata/parity.bin) and checks bit-exact raw scores for both stage-1 and
// stage-2 forests.
func TestPredictionParity(t *testing.T) {
	b, err := os.ReadFile("testdata/parity.bin")
	if err != nil {
		t.Fatal(err)
	}
	n, width := int(binary.LittleEndian.Uint32(b)), int(binary.LittleEndian.Uint32(b[4:]))
	m, err := model()
	if err != nil {
		t.Fatal(err)
	}
	if m.stage2 != nil {
		wantWidth := nStage2Features
		if width != wantWidth || len(b) != 8+n*width*4+n*16 {
			t.Fatalf("parity v2 fixture: %d rows of %d features in %d bytes", n, width, len(b))
		}
		rows := b[8 : 8+n*width*4]
		raws1 := b[8+n*width*4 : 8+n*width*4+n*8]
		raws2 := b[8+n*width*4+n*8:]
		row := make([]float32, width)
		for i := range n {
			for j := range row {
				row[j] = math.Float32frombits(binary.LittleEndian.Uint32(rows[(i*width+j)*4:]))
			}
			want1 := math.Float64frombits(binary.LittleEndian.Uint64(raws1[i*8:]))
			if got1 := m.raw(row[:nFeatures]); got1 != want1 {
				t.Fatalf("stage-1 row %d: got %v, want %v", i, got1, want1)
			}
			want2 := math.Float64frombits(binary.LittleEndian.Uint64(raws2[i*8:]))
			if got2 := m.stage2.raw(row); got2 != want2 {
				t.Fatalf("stage-2 row %d: got %v, want %v", i, got2, want2)
			}
		}
		return
	}
	if width != nFeatures || len(b) != 8+n*width*4+n*8 {
		t.Fatalf("parity fixture: %d rows of %d features in %d bytes", n, width, len(b))
	}
	rows, raws := b[8:8+n*width*4], b[8+n*width*4:]
	row := make([]float32, width)
	for i := range n {
		for j := range row {
			row[j] = math.Float32frombits(binary.LittleEndian.Uint32(rows[(i*width+j)*4:]))
		}
		want := math.Float64frombits(binary.LittleEndian.Uint64(raws[i*8:]))
		if got := m.raw(row); got != want {
			t.Fatalf("row %d: got %v, want %v", i, got, want)
		}
	}
}

func TestCodeEditSpanContiguity(t *testing.T) {
	lines := []string{
		"package billing",
		"func ProcessCharge(amount int, dryRun bool) error {",
		"\tif amount > 0 {",
		"\t\tif !dryRun {",
		"\t\t\tprevLine := prepareLedger(amount)",
		"\t\t\treturn commitLedger(prevLine)",
		"\t\t\t_ = auditTrail(amount)",
		"\t\t}",
		"\t}",
		"\treturn nil",
		"}",
	}
	// Only line 5 has a moderate score (below 0.5*best) while line 1 has bestScore.
	scores := []float64{0, 0.95, 0, 0, 0.01, 0.35, 0.01, 0, 0, 0, 0}
	for _, pt := range []string{"conservative", "balanced"} {
		p := Points[pt]
		p.Lambda = 0
		p.Floor = 0.30
		out, _ := p.Apply(lines, scores)
		wantHunk := "\t\t\tprevLine := prepareLedger(amount)\n\t\t\treturn commitLedger(prevLine)\n\t\t\t_ = auditTrail(amount)"
		if !strings.Contains(out, wantHunk) {
			t.Fatalf("%s dropped adjacent Edit anchor lines:\n%s", pt, out)
		}
		if !strings.Contains(out, "if !dryRun {") || !strings.Contains(out, "if amount > 0 {") {
			t.Fatalf("%s dropped enclosing control guards:\n%s", pt, out)
		}
	}
}

func TestSmartMaxShapeAsymmetry(t *testing.T) {
	// On source code, smart_max must produce the exact Edit-safe output of balanced.
	code := strings.Repeat(strings.Join([]string{
		"package auth",
		"func VerifyToken(tok string) error {",
		"    if tok == \"\" {",
		"        return errors.New(\"empty token\")",
		"    }",
		"    return nil",
		"}",
	}, "\n")+"\n", 15)
	query := "Why does VerifyToken return empty token error?"
	gotCode := Compress(code, query, Options{Point: "smart_max"})
	wantCode := Compress(code, query, Options{Point: "balanced"})
	if gotCode.Output != wantCode.Output || gotCode.Unchanged != wantCode.Unchanged {
		t.Fatalf("smart_max on code diverged from balanced: got unchanged=%v len=%d, want unchanged=%v len=%d",
			gotCode.Unchanged, len(gotCode.Output), wantCode.Unchanged, len(wantCode.Output))
	}

	// On non-code logs, smart_max must produce the exact max-grade cut.
	log := logContext()
	logQuery := "why did connection timeout happen?"
	gotLog := Compress(log, logQuery, Options{Point: "smart_max"})
	wantLog := Compress(log, logQuery, Options{Point: "max"})
	if gotLog.Output != wantLog.Output || gotLog.Unchanged != wantLog.Unchanged {
		t.Fatalf("smart_max on log diverged from max: got unchanged=%v len=%d, want unchanged=%v len=%d",
			gotLog.Unchanged, len(gotLog.Output), wantLog.Unchanged, len(wantLog.Output))
	}

	// Deterministic across repeated calls (required for 0 cache busts).
	gotLog2 := Compress(log, logQuery, Options{Point: "smart_max"})
	if gotLog2.Output != gotLog.Output {
		t.Fatal("smart_max output was not deterministic")
	}
}

// benchContext mixes log, code and prose lines up to about n cl100k tokens
// (four bytes a token).
func benchContext(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < 4*n; i++ {
		switch i % 4 {
		case 0:
			fmt.Fprintf(&b, "2026-10-11T03:%02d:%02dZ INFO worker-%d processed batch %d in %dms\n", i/60%60, i%60, i%7, i, 10+i%31)
		case 1:
			fmt.Fprintf(&b, "    def handle_%d(self, request, retries=%d):\n", i, i%5)
		case 2:
			fmt.Fprintf(&b, "        return self.client.fetch(request.path, timeout=%d)  # see docs/api_%d.md\n", i%30, i)
		default:
			fmt.Fprintf(&b, "The scheduler moved shard %d to node %d after the health check reported latency above budget.\n", i, i%13)
		}
	}
	return b.String()
}

func benchmarkCompress(b *testing.B, tokens int) {
	ctx := benchContext(tokens)
	Compress(ctx, logQuery, Options{})
	b.ResetTimer()
	for range b.N {
		Compress(ctx, logQuery, Options{})
	}
}

func BenchmarkCompress2k(b *testing.B)  { benchmarkCompress(b, 2000) }
func BenchmarkCompress50k(b *testing.B) { benchmarkCompress(b, 50000) }

func TestPagedViewIsUnchanged(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&b, "log line %d: something happened in the request pipeline\n", i)
	}
	b.WriteString("[Showing lines 1-300 of 700. Use :301- to continue]\n")
	res := Compress(b.String(), "what error happened in the request pipeline", Options{Point: "balanced"})
	if !res.Unchanged || res.Reason != "paged view" {
		t.Fatalf("paged OMP footer: unchanged=%v reason=%q", res.Unchanged, res.Reason)
	}
	res2 := Compress(strings.TrimSuffix(b.String(), "[Showing lines 1-300 of 700. Use :301- to continue]\n"), "what error happened in the request pipeline", Options{Point: "balanced"})
	if res2.Unchanged && res2.Reason == "paged view" {
		t.Fatalf("footer stripped still reported paged view: %q", res2.Reason)
	}
}
