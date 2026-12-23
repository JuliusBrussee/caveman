package engine

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func TestUnwrapFileWrapper(t *testing.T) {
	goSrc := []byte("package main\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n")
	wrapped := []byte(" \n" + `<file name="C:\x\a>b.go">` + "\n" + string(goSrc) + "\n</file>\n\t")

	inner, w := unwrapFileWrapper(wrapped)
	if !w.present {
		t.Fatal("wrapper not detected")
	}
	if !bytes.Equal(bytes.TrimSpace(inner), bytes.TrimSpace(goSrc)) {
		t.Fatalf("inner mismatch:\n%s", inner)
	}
	rewrapped := w.rewrap([]byte("compressed"))
	want := []byte(" \n" + `<file name="C:\x\a>b.go">compressed</file>` + "\n\t")
	if !bytes.Equal(rewrapped, want) {
		t.Fatalf("rewrap lost wrapper bytes:\n got %q\nwant %q", rewrapped, want)
	}

	// Non-wrapper inputs must pass through untouched.
	for _, in := range [][]byte{
		[]byte("plain text"),
		[]byte("package main\nfunc f() {}\n"),
		[]byte(`<html><body>x</body></html>`),
		// Whitespace-only input: trimming from both ends used to compute
		// start > end and panic slicing input[start:end] (#1508).
		[]byte(""),
		[]byte(" "),
		[]byte("   \n\t  \n"),
		[]byte(`<file>` + "\n" + string(goSrc) + "\n</file>\n<file>second</file>"),
		[]byte(`<file name="a">`),
		[]byte(`</file>`),
		[]byte(`<files>x</files>`),
		// Open tag never terminated: the only `>` belongs to the closing tag.
		[]byte(`<file name="x"</file>`),
		[]byte(`<file name='a>b'` + "\nsome prose about a file\n</file>"),
	} {
		got, ww := unwrapFileWrapper(in)
		if ww.present {
			t.Fatalf("false positive wrapper on %q", in)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("no-op path changed bytes: %q", in)
		}
	}
}

func TestUnwrapInputNumberedListingEmptyLines(t *testing.T) {
	// Issue #1508: `seq 1 10` piped to `caveman-engine compress` panicked.
	// unwrapListing strips the bare-number gutters and leaves a body that
	// is only whitespace; unwrapFileWrapper then sliced input[start:end]
	// with start > end. The listing must unwrap without panicking and the
	// whitespace-only body must pass through untouched.
	input := []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n")
	body, wrappers := unwrapInput(input)
	if got := string(body); got != "\n\n\n\n\n\n\n\n\n\n" {
		t.Fatalf("listing body mismatch: %q", got)
	}
	if len(wrappers) != 1 {
		t.Fatalf("expected 1 wrapper (the listing), got %d", len(wrappers))
	}
}

func TestDetectSeesThroughFileWrapper(t *testing.T) {
	eng := New(nil, nil)
	input := []byte(`<file name="main.go">
package main

func alpha() int { return 1 }
func beta() int { return 2 }
func gamma() int { return 3 }
</file>`)
	if got := eng.Detect(input); got != TypeCode {
		t.Fatalf("wrapped source detected as %q, want %q", got, TypeCode)
	}
}

func TestNestedFileAndListingWrappers(t *testing.T) {
	eng := New(nil, nil)
	source := `package sample

import "fmt"

func alpha(a int) int {
	total := a * 3
	fmt.Println(total)
	return total
}

func beta(b int) int {
	total := b * 5
	fmt.Println(total)
	return total
}
`
	cases := map[string][]byte{
		"file outside listing": []byte("<file name=\"sample.go\">\n" + gutterLines(source) + "</file>"),
		"listing outside file": []byte(gutterLines("<file name=\"sample.go\">\n" + source + "</file>\n")),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			res := eng.Simulate(input, Options{Mode: ModeCompress})
			if res.ContentType != TypeCode {
				t.Fatalf("nested wrapped source detected as %q, want %q", res.ContentType, TypeCode)
			}
			if res.TokensSaved == 0 {
				t.Fatal("nested wrapped source compressed nothing")
			}
		})
	}
}

func TestCompressFileWrappedGo(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatalf("memory store: %v", err)
	}
	defer store.Close()
	eng := New(store, nil)
	input := []byte(`<file name="main.go">
package main

import "fmt"

func handler000(w *Widget) string {
	body := fmt.Sprintf("widget %s costs %.2f", w.Name, w.Price)
	if w.Price > 100.0 {
		body += " (expensive)"
	}
	return fmt.Sprintf("000: %s", body)
}

func handler001(w *Widget) string {
	body := fmt.Sprintf("widget %s costs %.2f", w.Name, w.Price)
	if w.Price > 100.0 {
		body += " (expensive)"
	}
	return fmt.Sprintf("001: %s", body)
}
</file>`)
	res, err := eng.Compress(input, Options{Mode: ModeCompress})
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if res.TokensAfter >= res.TokensBefore {
		t.Fatalf("wrapped Go did not compress: before=%d after=%d", res.TokensBefore, res.TokensAfter)
	}
	if !bytes.HasPrefix(res.Output, []byte("<file")) || !bytes.HasSuffix(res.Output, []byte("</file>")) {
		t.Fatalf("compressed output lost wrapper: %q", res.Output[:60])
	}
	if !bytes.Contains(res.Output, []byte("func handler000")) || !bytes.Contains(res.Output, []byte("func handler001")) {
		t.Fatalf("compressed output lost signatures: %q", res.Output)
	}
	if res.RecoveryHandle == "" {
		t.Fatal("no recovery handle minted")
	}
	got, err := eng.Retrieve(res.RecoveryHandle)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if !bytes.Equal(got, input) {
		t.Fatal("retrieved bytes differ from wrapped original")
	}
}

func TestUTF8BOMDoesNotHideContentType(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatalf("memory store: %v", err)
	}
	defer store.Close()
	eng := New(store, nil)
	var body bytes.Buffer
	body.WriteString("[\n")
	for i := range 60 {
		if i > 0 {
			body.WriteString(",\n")
		}
		fmt.Fprintf(&body, `  {"id": %d, "name": "user%d", "role": "member", "active": true}`, i, i)
	}
	body.WriteString("\n]\n")
	input := append([]byte("\xef\xbb\xbf"), body.Bytes()...)

	if got := eng.Detect(input); got != TypeJSON {
		t.Fatalf("Detect(BOM + JSON) = %q, want %q", got, TypeJSON)
	}
	res, err := eng.Compress(input, Options{Mode: ModeCompress})
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if res.TokensAfter >= res.TokensBefore {
		t.Fatalf("BOM-prefixed JSON did not compress: before=%d after=%d", res.TokensBefore, res.TokensAfter)
	}
	if !bytes.HasPrefix(res.Output, []byte("\xef\xbb\xbf")) {
		t.Fatalf("compressed output dropped the BOM: %q", res.Output[:16])
	}
	got, err := eng.Retrieve(res.RecoveryHandle)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if !bytes.Equal(got, input) {
		t.Fatal("retrieved bytes differ from BOM-prefixed original")
	}
}
