package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func codexSettledLog() string {
	var log strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&log, "INFO worker ok line %d\n", i)
	}
	log.WriteString("ERROR worker 7 failed: connection refused\n")
	return log.String()
}

// Codex's Promise.allSettled command results nest the exec result inside a
// settled entry, or wrap one in an array. The outer JSON line has one physical
// line and must still be unwrapped, compressed, and rewrapped as valid JSON.
func TestCodexSettledExecShapes(t *testing.T) {
	out, _ := json.Marshal(codexSettledLog())
	exec := `{"chunk_id":"7ae69c","wall_time_seconds":0.01,"exit_code":0,"original_token_count":2800,"output":` + string(out) + `}`
	settled := `{"status":"fulfilled","value":` + exec + `}`
	for _, c := range []struct{ name, in string }{
		{"bare result", exec},
		{"one settled entry", settled},
		{"allSettled array", `[` + settled + `]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			inner, wrapper := unwrapCodexExec([]byte(c.in))
			if !wrapper.present {
				t.Fatal("did not unwrap the Codex result")
			}
			if got := string(wrapper.rewrap(inner)); got != c.in {
				t.Fatal("unwrap then rewrap changed the line bytes")
			}

			store, err := ccr.OpenMemory()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			res, err := New(store, nil).Compress([]byte(c.in), Options{Mode: ModeCompress})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%d -> %d tokens", res.TokensBefore, res.TokensAfter)
			if res.TokensAfter >= res.TokensBefore {
				t.Fatalf("not compressed: %d -> %d", res.TokensBefore, res.TokensAfter)
			}
			var parsed struct {
				Status string `json:"status"`
				Value  struct {
					ChunkID string `json:"chunk_id"`
					Exit    int    `json:"exit_code"`
					Output  string `json:"output"`
				} `json:"value"`
				ChunkID string `json:"chunk_id"`
				Output  string `json:"output"`
			}
			var parsedArray []struct {
				Value struct {
					Output string `json:"output"`
				} `json:"value"`
			}
			if strings.HasPrefix(c.in, "[") {
				if err := json.Unmarshal(res.Output, &parsedArray); err != nil {
					t.Fatalf("rewrapped output is not valid JSON array: %v\n%s", err, res.Output)
				}
				if len(parsedArray) != 1 || !strings.Contains(parsedArray[0].Value.Output, "ERROR worker 7 failed") {
					t.Fatalf("rewrapped array lost the error line: %s", res.Output)
				}
				return
			}
			if err := json.Unmarshal(res.Output, &parsed); err != nil {
				t.Fatalf("rewrapped output is not valid JSON: %v\n%s", err, res.Output)
			}
			gotOut := parsed.Value.Output
			if gotOut == "" {
				gotOut = parsed.Output
			}
			if !strings.Contains(gotOut, "ERROR worker 7 failed") {
				t.Fatalf("rewrapped output lost the error line: %q", gotOut)
			}
		})
	}
}

// A multi-result array is left untouched by this single-output wrapper: duplicate
// detection (#1743) must still see every result before one can be collapsed.
func TestCodexMultiResultArrayStaysWhole(t *testing.T) {
	a := `{"status":"fulfilled","value":{"chunk_id":"a","exit_code":0,"output":"` + strings.Repeat("line\\n", 40) + `"}}`
	b := `{"status":"fulfilled","value":{"chunk_id":"b","exit_code":1,"output":"deploy failed"}}`
	in := []byte(`[` + a + `,` + b + `]`)
	body, wrapper := unwrapCodexExec(in)
	if wrapper.present || !bytes.Equal(body, in) {
		t.Fatalf("multi-result array was unwrapped: %q", body)
	}
}
