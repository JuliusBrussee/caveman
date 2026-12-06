package gateway

import "testing"

func TestRequestDeclaresRecoveryTool(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"empty tools", `{"tools":[{"type":"function","function":{"name":"read"}}]}`, false},
		{"bare retrieve", `{"tools":[{"type":"function","function":{"name":"caveman_retrieve"}}]}`, true},
		{"omp mcp spelling", `{"tools":[{"type":"function","function":{"name":"mcp__caveman_retrieve"}}]}`, true},
		{"namespaced mcp", `{"tools":[{"name":"mcp__caveman__caveman_retrieve"}]}`, true},
		{"codex additional_tools", `{"input":[{"type":"additional_tools","tools":[{"name":"mcp__caveman__caveman_retrieve"}]}]}`, true},
	}
	for _, tc := range cases {
		if got := requestDeclaresRecoveryTool([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestToolResultsBelowFloor(t *testing.T) {
	small := `{"messages":[{"role":"tool","content":"ok"}]}`
	has, all := toolResultsBelowFloor([]byte(small))
	if !has || !all {
		t.Fatalf("small tool result: has=%v allBelow=%v, want true/true", has, all)
	}
	large := `{"messages":[{"role":"tool","content":"` + string(make([]byte, 600)) + `"}]}`
	// invalid json if content has zero bytes; use spaces
	large = `{"messages":[{"role":"tool","content":"` + string(make([]rune, 600)) + `"}]}`
	// rune zeros also bad. use 'x'
	large = `{"messages":[{"role":"tool","content":"` + repeat("x", 600) + `"}]}`
	has, all = toolResultsBelowFloor([]byte(large))
	if !has || all {
		t.Fatalf("large tool result: has=%v allBelow=%v, want true/false", has, all)
	}
	none := `{"messages":[{"role":"user","content":"hi"}]}`
	has, all = toolResultsBelowFloor([]byte(none))
	if has || all {
		t.Fatalf("no tool result: has=%v allBelow=%v, want false/false", has, all)
	}
}

func TestCompressionSkipAccOrder(t *testing.T) {
	got := compressionSkipAcc{recoveryAbsent: true, paged: true, belowFloor: true}.String()
	want := "recovery_tool_absent,paged_view,below_floor"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func repeat(s string, n int) string {
	b := make([]byte, 0, n*len(s))
	for i := 0; i < n; i++ {
		b = append(b, s...)
	}
	return string(b)
}
