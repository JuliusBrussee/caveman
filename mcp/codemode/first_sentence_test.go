package codemode

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFirstSentence(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		maxLen  int
		want    string // exact result when non-empty
		wantCap bool   // result must be truncated: ends in "...", fits maxLen, valid UTF-8
	}{
		{name: "short unchanged", in: "List pull requests", maxLen: 140, want: "List pull requests"},
		{name: "first sentence cutoff", in: "List PRs. Newest first and more.", maxLen: 140, want: "List PRs."},
		{name: "newlines and spaces trimmed", in: "  line one\nline two  ", maxLen: 140, want: "line one line two"},
		{name: "ascii truncated", in: strings.Repeat("a", 200), maxLen: 140, want: strings.Repeat("a", 137) + "..."},
		{name: "exact fit unchanged", in: strings.Repeat("a", 140), maxLen: 140, want: strings.Repeat("a", 140)},
		{name: "tiny max does not panic", in: "abcdef", maxLen: 3, want: "..."},
		{name: "zero max does not panic", in: "abcdef", maxLen: 0, want: "..."},
		{name: "cjk 3-byte at 140", in: strings.Repeat("字", 100), maxLen: 140, wantCap: true},
		{name: "cjk 3-byte at 240", in: strings.Repeat("字", 200), maxLen: 240, wantCap: true},
		{name: "emoji 4-byte at 140", in: strings.Repeat("😀", 100), maxLen: 140, wantCap: true},
		{name: "emoji 4-byte at 240", in: strings.Repeat("😀", 100), maxLen: 240, wantCap: true},
		{name: "accented 2-byte at 140", in: strings.Repeat("é", 200), maxLen: 140, wantCap: true},
		{name: "accented 2-byte at 240", in: strings.Repeat("é", 200), maxLen: 240, wantCap: true},
		{name: "mixed ascii and emoji", in: "x" + strings.Repeat("😀", 100), maxLen: 140, wantCap: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := firstSentence(tt.in, tt.maxLen)
			if !tt.wantCap {
				if got != tt.want {
					t.Fatalf("firstSentence = %q, want %q", got, tt.want)
				}
				return
			}
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8 in result %q", got)
			}
			if len(got) > tt.maxLen {
				t.Fatalf("len(result) = %d, want <= %d", len(got), tt.maxLen)
			}
			if !strings.HasSuffix(got, "...") {
				t.Fatalf("result %q does not end in an ellipsis", got)
			}
		})
	}
}
