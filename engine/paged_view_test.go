package engine_test

import (
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine"
)

func TestIsPagedToolView(t *testing.T) {
	body := strings.Repeat("log line\n", 40)
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"omp footer", body + "[Showing lines 1-300 of 700. Use :301- to continue]\n", true},
		{"opencode showing", body + "(Showing lines 1-80 of 200)\n", true},
		{"opencode more lines", body + "(File has more lines. Use offset to continue)\n", true},
		{"output capped", body + "(Output capped at 50 KB)\n", true},
		{"complete file is not paged", body + "(End of file - total 40 lines)\n", false},
		{"no footer", body, false},
		{"mention in the middle is not a footer", "[Showing lines 1-300 of 700]\n" + body, false},
	}
	for _, tc := range cases {
		if got := engine.IsPagedToolView([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: IsPagedToolView = %v, want %v", tc.name, got, tc.want)
		}
	}
}
