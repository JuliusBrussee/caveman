package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/engine/pixel"
)

// The agent emits the compact TOON form; downstream recovers JSON. The two must
// be semantically identical so nothing the agent omits gets corrupted on the way
// back to a program that needs JSON.
func TestTOONEncodeDecodeRoundTrip(t *testing.T) {
	cases := [][]byte{
		[]byte(`{"users":[{"id":1,"name":"ana"},{"id":2,"name":"sam"}],"team":"hikers"}`),
		[]byte(`["ana","luis","sam"]`),
		[]byte(`{"rows":[{"id":1,"value":"a,b"},{"id":2,"value":"true"},{"id":3,"value":""}]}`),
		[]byte(`42`),
	}
	for _, in := range cases {
		toon, err := toonEncodeBytes(in)
		if err != nil {
			t.Fatalf("encode %s: %v", in, err)
		}
		back, err := toonDecodeBytes(toon)
		if err != nil {
			t.Fatalf("decode %s: %v", toon, err)
		}
		if !jsonEqual(t, in, back) {
			t.Fatalf("round-trip mismatch\nin=%s\ntoon=%s\nback=%s", in, toon, back)
		}
	}
}

// Both verbs fail closed: encode refuses shapes it cannot prove round-trip, and
// decode refuses malformed input, rather than emitting a lossy/guessed result.
func TestTOONVerbsFailClosed(t *testing.T) {
	// Non-uniform array of objects is outside the lossless subset.
	if out, err := toonEncodeBytes([]byte(`{"rows":[{"id":1,"name":"a"},{"id":2,"label":"b"}]}`)); err == nil {
		t.Fatalf("expected encode error on non-uniform shape, got %s", out)
	}
	// Invalid JSON.
	if _, err := toonEncodeBytes([]byte(`{"bad":[1,2,`)); err == nil {
		t.Fatal("expected encode error on invalid JSON")
	}
	// Tabular header claims 2 rows but only 1 follows — the structural-validation
	// check TOON advertises must fail closed rather than return a short array.
	if _, err := toonDecodeBytes([]byte("users[2]{id,name}:\n  1,ana")); err == nil {
		t.Fatal("expected decode error on row-count mismatch")
	}
}

// The summary line is what `caveman convert` gates on: it must count both
// sides (text vs. rendered image estimate) and total the per-page estimates
// exactly, so the smaller-or-pass-through decision is made on honest numbers.
func TestPixelRenderReportsSummary(t *testing.T) {
	input := []byte("# Skill body\n\nRespond terse like smart caveman. All technical substance stay.\nOnly fluff die. Keep code blocks verbatim.\n")
	images, err := pixel.RenderTextToPNGs(string(input), pixel.DefaultCols, pixel.RenderStyle{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(images) == 0 {
		t.Fatal("expected at least one rendered page")
	}
	reports, summary := pixelRenderReports(images, input, pixel.DensityConservative)
	if len(reports) != len(images) {
		t.Fatalf("got %d reports for %d images", len(reports), len(images))
	}
	if !summary.Summary || summary.Pages != len(images) {
		t.Fatalf("summary line malformed: %+v", summary)
	}
	if summary.Density != "conservative" {
		t.Fatalf("summary density = %q, want conservative", summary.Density)
	}
	for _, r := range reports {
		if r.Density != "conservative" {
			t.Fatalf("page density = %q, want conservative", r.Density)
		}
	}
	if summary.TextEstTokens <= 0 {
		t.Fatalf("textEstTokens must be counted, got %d", summary.TextEstTokens)
	}
	sum := 0
	for _, r := range reports {
		if r.EstTokens <= 0 {
			t.Fatalf("page estTokens must be positive: %+v", r)
		}
		sum += r.EstTokens
	}
	if summary.ImageEstTokens != sum {
		t.Fatalf("imageEstTokens %d != sum of pages %d", summary.ImageEstTokens, sum)
	}
}

func simulateLogInput() []byte {
	var logs strings.Builder
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&logs, "2026-12-23T10:00:%02dZ INFO worker %d processed request id=%d status=200 path=/api/v1/items\n", i%60, i%4, i)
	}
	return []byte(logs.String())
}

func simulateJSONInput() []byte {
	var b strings.Builder
	b.WriteString("[\n")
	for i := 0; i < 60; i++ {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, `  {"id": %d, "status": "ok", "message": "processed request item", "region": "us-east-1"}`, i)
	}
	b.WriteString("\n]")
	return []byte(b.String())
}

func TestParseSimulateArgs(t *testing.T) {
	opts, err := parseSimulateArgs([]string{"--type", "json", "--query", "billing totals"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if opts.forcedType != "json" || opts.query != "billing totals" {
		t.Fatalf("opts = %+v, want type=json query=billing totals", opts)
	}
	opts, err = parseSimulateArgs([]string{"--type", "auto"})
	if err != nil || opts.forcedType != "" {
		t.Fatalf("--type auto = %+v, %v; want empty forced type", opts, err)
	}
	if _, err := parseSimulateArgs([]string{"--bogus"}); err == nil || !strings.Contains(err.Error(), "unknown simulate flag: --bogus") {
		t.Fatalf("unknown flag error = %v", err)
	}
	for _, args := range [][]string{{"--type"}, {"--query"}} {
		if _, err := parseSimulateArgs(args); err == nil || !strings.Contains(err.Error(), "usage: caveman-engine simulate") {
			t.Fatalf("%v error = %v, want usage", args, err)
		}
	}
}

// `simulate` runs the real detect→compress→count pipeline without opening a
// CCR store: it must report the reduction it found, label it inferred, and
// never claim a lossy transform is recoverable without recovery configured.
func TestSimulateReportsReductionWithoutStore(t *testing.T) {
	sim := simulateBytes(simulateLogInput(), simulateOptions{})
	if sim.Basis != engine.BasisInferred {
		t.Fatalf("basis = %q, want inferred", sim.Basis)
	}
	if sim.ContentType != engine.TypeLog {
		t.Fatalf("content_type = %q, want log", sim.ContentType)
	}
	if sim.TokensBefore <= 0 || sim.TokensSaved <= 0 || sim.TokensAfter != sim.TokensBefore-sim.TokensSaved {
		t.Fatalf("token accounting inconsistent: %+v", sim)
	}
	if sim.Ratio <= 0 || sim.Compressor == "" || sim.SafetyClass == "" {
		t.Fatalf("simulate did not report a routed transform: %+v", sim)
	}
	if sim.RequiresCCR && sim.Recoverable {
		t.Fatalf("lossy simulate without a store must not claim recoverable: %+v", sim)
	}
	if sim.Recoverable != !sim.RequiresCCR {
		t.Fatalf("no-store simulate must report Recoverable=!RequiresCCR: %+v", sim)
	}
}

func TestSimulateForcedTypeAndJSONReport(t *testing.T) {
	input := simulateJSONInput()
	sim := simulateBytes(input, simulateOptions{forcedType: "json", query: "us-east-1"})
	if sim.ContentType != "json" {
		t.Fatalf("content_type = %q, want forced json", sim.ContentType)
	}
	if sim.TokensSaved <= 0 || sim.TokensAfter >= sim.TokensBefore {
		t.Fatalf("expected JSON reduction, got %+v", sim)
	}
	if sim.Basis != engine.BasisInferred {
		t.Fatalf("basis = %q", sim.Basis)
	}

	var report bytes.Buffer
	if err := writeSimReport(&report, sim); err != nil {
		t.Fatalf("writeSimReport: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(report.Bytes(), &decoded); err != nil {
		t.Fatalf("simulate report is not valid JSON: %v\n%s", err, report.String())
	}
	for _, key := range []string{"content_type", "tokens_before", "tokens_after", "tokens_saved", "ratio", "lossy", "requires_ccr", "recoverable", "basis"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("simulate report missing %q: %s", key, report.String())
		}
	}
	if _, ok := decoded["recovery_handle"]; ok {
		t.Errorf("dry-run report must not carry a recovery_handle: %s", report.String())
	}
	if decoded["basis"] != engine.BasisInferred {
		t.Errorf("report basis = %v, want inferred", decoded["basis"])
	}
}

func TestPixelRenderDefaultsToReflowWithOptOut(t *testing.T) {
	file := filepath.Join(t.TempDir(), "short-lines.txt")
	if err := os.WriteFile(file, []byte(strings.Repeat("x\n", 40)), 0o644); err != nil {
		t.Fatal(err)
	}

	defaultOut := captureStdout(t, func() {
		runPixelRender([]string{"--cols", "10", file})
	})
	noReflowOut := captureStdout(t, func() {
		runPixelRender([]string{"--cols", "10", "--no-reflow", file})
	})
	defaultReport := firstPixelRenderReport(t, defaultOut)
	noReflowReport := firstPixelRenderReport(t, noReflowOut)
	if defaultReport.Height >= noReflowReport.Height {
		t.Fatalf("default render did not reflow: default height=%d no-reflow height=%d", defaultReport.Height, noReflowReport.Height)
	}
}

func TestPixelUsageDocumentsNoReflow(t *testing.T) {
	got := captureStderr(t, pixelUsage)
	if !strings.Contains(got, "--no-reflow") || !strings.Contains(got, "reflows by default") {
		t.Fatalf("pixel usage missing reflow opt-out: %s", got)
	}
}

func firstPixelRenderReport(t *testing.T, out string) pixelRenderReport {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(out))
	var report pixelRenderReport
	if err := dec.Decode(&report); err != nil {
		t.Fatalf("decode first render report: %v\n%s", err, out)
	}
	return report
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("unmarshal a: %v", err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("unmarshal b: %v", err)
	}
	return reflect.DeepEqual(av, bv)
}

func TestEmitCompressResultPassesOriginalThroughWhenCCRBudgetIsFull(t *testing.T) {
	input := []byte("original bytes")
	res := engine.Result{
		Output:       append([]byte(nil), input...),
		TokensBefore: 3,
		TokensAfter:  3,
		Basis:        engine.BasisInferred,
	}
	var stdout, stderr bytes.Buffer
	if err := emitCompressResult(input, res, ccr.ErrBudgetExceeded, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stdout.Bytes(), input) {
		t.Fatalf("stdout = %q, want original", stdout.Bytes())
	}
	var report map[string]any
	if err := json.Unmarshal(stderr.Bytes(), &report); err != nil {
		t.Fatalf("report is not JSON: %v", err)
	}
	if report["error"] != "cave_ccr_budget_exceeded" || report["ratio"] != float64(0) {
		t.Fatalf("report = %#v", report)
	}
}

func TestEmitCompressResultRejectsTransformedBytesOnCCRError(t *testing.T) {
	input := []byte("original bytes")
	res := engine.Result{Output: []byte("smaller"), TokensBefore: 3, TokensAfter: 2, Ratio: 1.0 / 3.0}
	if err := emitCompressResult(input, res, ccr.ErrBudgetExceeded, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("unsafe transformed result must fail")
	}
}
