package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func TestRetrieveQueryHandlesClaudeReadGutters(t *testing.T) {
	st, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := New(st, nil)

	var raw strings.Builder
	ln := 1
	write := func(s string) {
		fmt.Fprintf(&raw, "%6d→%s\n", ln, s)
		ln++
	}
	write("package service")
	write("")
	for i := 0; i < 15; i++ {
		write(fmt.Sprintf("func helper%02d(x int) int {", i))
		write("\treturn x + 1")
		write("}")
		write("")
	}
	write("func PaginateItems(items []string, start, count int) []string {")
	write("\tstop := start + count")
	write("\tfor idx := start; idx <= stop; idx++ {")
	write("\t\t_ = items[idx]")
	write("\t}")
	write("\treturn nil")
	write("}")

	handle, err := st.Put(ccr.Recovery{ContentType: "code", Compressor: "test", Original: []byte(raw.String())})
	if err != nil {
		t.Fatal(err)
	}
	got, err := eng.RetrieveQuery(handle, "PaginateItems")
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if !strings.Contains(s, "func PaginateItems(") || !strings.Contains(s, "for idx := start; idx <= stop; idx++") {
		t.Fatalf("RetrieveQuery returned partial fragment instead of complete guttered function:\n%s", s)
	}
	if strings.Contains(s, "func helper05(") {
		t.Fatalf("RetrieveQuery failed to narrow guttered Go file:\n%s", s)
	}
}
