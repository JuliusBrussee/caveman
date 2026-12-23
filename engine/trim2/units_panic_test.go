package trim2

import (
	"fmt"
	"strings"
	"testing"
)

// A `diff --git` header that ends in a slash leaves no basename after the last
// slash. Before the guard this indexed an empty strings.Fields slice and
// panicked on every tool output carrying such a diff.
func TestRegrDiffHeaderEndingInSlash(t *testing.T) {
	pad := strings.Repeat("line of project configuration context with build tooling settings and repo layout details ", 30)
	var b strings.Builder
	b.WriteString(pad)
	b.WriteString("\n")
	b.WriteString("diff --git a/src/app/ \nindex 1111111..2222222 100644\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "@@ -%d,2 +%d,2 @@\n-a%d\n+b%d\n c\n", i, i, i, i)
	}
	res := Compress(b.String(), "how does the app build configuration wire the project tooling in src app", Options{Point: DefaultPoint, AnnotateOmitted: true})
	if !res.Unchanged && res.Output == "" {
		t.Fatal("compression returned neither unchanged nor output")
	}
}
