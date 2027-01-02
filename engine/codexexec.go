package engine

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Codex in code mode runs commands from a JavaScript cell, and a command's
// result comes back to the model as one JSON line per call after a few header
// lines:
//
//	Total output lines: 2
//
//	{"chunk_id":"7ae69c","wall_time_seconds":0.0003,"exit_code":0,"original_token_count":18480,"output":"INFO …\nINFO …\n"}
//
// The command's output is the content; the JSON around it is presentation, like
// a file wrapper. Left in place, the whole result reads as text with one long
// line and nothing compresses. This unwraps the largest `output` string so the
// compressor sees the real lines, and puts the JSON back around what it returns.
type codexExecWrapper struct {
	prefix  []byte
	suffix  []byte
	present bool
}

var (
	codexOutputKey = []byte(`"output":"`)
	codexLineKeys  = [][]byte{[]byte(`"exit_code":`), []byte(`"chunk_id":`)}
)

// unwrapCodexExec finds the result line with the largest `output` string. A line
// qualifies when it is a JSON object ending in its `output` string (Codex's
// field order), names `exit_code` or `chunk_id` before it, and that string
// decodes. That covers a bare result and one fulfilled `Promise.allSettled`
// entry (`{"status":"fulfilled","value":{...,"output":"..."}}`), which ends in
// `"}}`. A single-element array of settled entries (`[{...}]`) qualifies too.
// Codex may cut a long result in the middle, so the rest of the line need not
// parse, but the string itself must. Anything else is left as it is.
func unwrapCodexExec(input []byte) ([]byte, codexExecWrapper) {
	var (
		best      []byte
		bestStart int
		bestEnd   int
	)
	for start := 0; start < len(input); {
		end := bytes.IndexByte(input[start:], '\n')
		if end < 0 {
			end = len(input)
		} else {
			end += start
		}
		line := bytes.TrimRight(input[start:end], " 	\r")
		if (bytes.HasPrefix(line, []byte(`{"`)) || bytes.HasPrefix(line, []byte(`[{`))) &&
			bytes.Contains(line, codexOutputKey) {
			if raw, rawStart, rawEnd, ok := codexLineOutput(line); ok && len(raw) > len(best) {
				best, bestStart, bestEnd = raw, start+rawStart, start+rawEnd
			}
		}
		start = end + 1
	}
	if best == nil {
		return input, codexExecWrapper{}
	}
	return best, codexExecWrapper{prefix: input[:bestStart], suffix: input[bestEnd:], present: true}
}

// codexLineOutput finds the decoded output string in one Codex result line. It
// accepts a bare object and a settled entry (both objects whose output is the
// last field) and a one-element array wrapping a settled entry. A multi-result
// array is left closed: this wrapper carries one output, and duplicate
// detection (#1743) must see every result before either is collapsed.
func codexLineOutput(line []byte) ([]byte, int, int, bool) {
	isArray := bytes.HasPrefix(line, []byte(`[{`))
	if isArray && !singleElementArray(line) {
		return nil, 0, 0, false
	}
	var (
		best      string
		bestStart int
		bestEnd   int
		found     bool
	)
	for i := 0; i < len(line); {
		if line[i] != '"' {
			i++
			continue
		}
		if bytes.HasPrefix(line[i:], codexOutputKey) && hasCodexKey(line[:i]) {
			valueStart := i + len(codexOutputKey)
			valueEnd, ok := jsonStringEnd(line, valueStart)
			if !ok {
				// Codex cut inside the output string (or inside the key, which
				// has no value at all): this is not a wrapper.
				return nil, 0, 0, false
			}
			if !onlyClosingBraces(line[valueEnd+1:]) {
				// A field follows the output: not Codex's field order.
				return nil, 0, 0, false
			}
			var value string
			quoted := append(append([]byte{'"'}, line[valueStart:valueEnd]...), '"')
			// A whitespace-only output is not content: unwrapping to it hands
			// the compressor nothing and leaves the JSON line unexamined.
			if json.Unmarshal(quoted, &value) == nil && strings.TrimSpace(value) != "" && len(value) > len(best) {
				best, bestStart, bestEnd, found = value, valueStart, valueEnd, true
			}
			i = valueEnd + 1
			continue
		}
		end, ok := jsonStringEnd(line, i+1)
		if !ok {
			return nil, 0, 0, false
		}
		i = end + 1
	}
	if !found {
		return nil, 0, 0, false
	}
	return []byte(best), bestStart, bestEnd, true
}

// jsonStringEnd returns the index of the closing quote of the JSON string whose
// content starts at start, honoring backslash escapes.
func jsonStringEnd(line []byte, start int) (int, bool) {
	for i := start; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++
		case '"':
			return i, true
		}
	}
	return 0, false
}

func onlyClosingBraces(rest []byte) bool {
	if len(rest) == 0 {
		return false
	}
	for _, b := range rest {
		if b != '}' && b != ']' {
			return false
		}
	}
	return true
}

func singleElementArray(line []byte) bool {
	var items []json.RawMessage
	return json.Unmarshal(line, &items) == nil && len(items) == 1
}

func hasCodexKey(head []byte) bool {
	for _, key := range codexLineKeys {
		if bytes.Contains(head, key) {
			return true
		}
	}
	return false
}

// rewrap encodes the compressed output back into the JSON string it came from,
// so the line stays valid JSON (no HTML escaping, as Codex writes it).
func (w codexExecWrapper) rewrap(out []byte) []byte {
	if !w.present {
		return out
	}
	var encoded bytes.Buffer
	enc := json.NewEncoder(&encoded)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(string(out)) // a string always encodes
	quoted := bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
	var b bytes.Buffer
	b.Grow(len(w.prefix) + len(quoted) + len(w.suffix))
	b.Write(w.prefix)
	b.Write(quoted[1 : len(quoted)-1])
	b.Write(w.suffix)
	return b.Bytes()
}
