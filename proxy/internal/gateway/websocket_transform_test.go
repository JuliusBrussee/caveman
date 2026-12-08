package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
)

type memReadWriteCloser struct {
	written bytes.Buffer
}

func (m *memReadWriteCloser) Read(p []byte) (int, error)  { return 0, io.EOF }
func (m *memReadWriteCloser) Write(p []byte) (int, error) { return m.written.Write(p) }
func (m *memReadWriteCloser) Close() error                { return nil }

func decodeMaskedWSTextFrame(t *testing.T, raw []byte) string {
	t.Helper()
	frameLen, headerLen, fin, rsv, opcode, masked, maskKey, payloadLen, needMore := parseWSFrameHeader(raw)
	if needMore || int64(len(raw)) != frameLen {
		t.Fatalf("incomplete frame: needMore=%v len=%d frameLen=%d", needMore, len(raw), frameLen)
	}
	if !fin || rsv != 0 || opcode != 1 || !masked {
		t.Fatalf("unexpected frame header: fin=%v rsv=%d op=%d masked=%v", fin, rsv, opcode, masked)
	}
	payload := make([]byte, payloadLen)
	copy(payload, raw[headerLen:frameLen])
	for i := range payload {
		payload[i] ^= maskKey[i&3]
	}
	return string(payload)
}

func TestWebSocketResponsesFrameCompressionAndPassthrough(t *testing.T) {
	store, err := ccr.Open(":memory:")
	if err != nil {
		t.Fatalf("open ccr: %v", err)
	}
	defer store.Close()

	srv := New(Config{
		Compressor:  &dedupTestCompressor{eng: engine.New(store, nil), store: store},
		PrefixCache: newMemPrefixCache(),
	})

	var logLines strings.Builder
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&logLines, "2026-04-01T10:00:%02dZ INFO worker/pool processing batch item=%d status=ok latency=2ms\n", i%60, i)
	}
	logLines.WriteString("2026-04-01T10:02:00Z ERROR worker/pool panic: connection reset on shard-7\n")

	reqObj := map[string]any{
		"type":  "response.create",
		"model": "gpt-5.4",
		"tools": []any{
			map[string]any{"type": "function", "name": "z_tool", "parameters": map[string]any{"type": "object"}},
			map[string]any{"type": "function", "name": "a_tool", "parameters": map[string]any{"type": "object"}},
		},
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "why did shard-7 fail?"}}},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "bash", "arguments": `{"command":"cat worker.log"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": logLines.String()},
		},
	}
	rawPayload, _ := json.Marshal(reqObj)
	frame := encodeMaskedWSTextFrame(rawPayload)

	sink := &memReadWriteCloser{}
	rw := newWSClientFrameRewriter(sink, srv, "/v1/responses", "ws-sess-1", true)
	// Deliver split across two partial writes to exercise frame reassembly.
	if _, err := rw.Write(frame[:17]); err != nil {
		t.Fatalf("write part 1: %v", err)
	}
	if _, err := rw.Write(frame[17:]); err != nil {
		t.Fatalf("write part 2: %v", err)
	}

	gotText := decodeMaskedWSTextFrame(t, sink.written.Bytes())
	if len(gotText) >= len(rawPayload) {
		t.Fatalf("expected compressed WS response.create payload (< %d bytes), got %d bytes", len(rawPayload), len(gotText))
	}
	if !strings.Contains(gotText, "<<ccr:") {
		t.Fatalf("expected CCR recovery handle in compressed WS output: %s", gotText)
	}
	if !strings.Contains(gotText, "shard-7") {
		t.Fatalf("expected error line preserved in compressed WS output: %s", gotText)
	}
	// Verify ZoneHead canonical tool ordering ran too (a_tool before z_tool).
	if strings.Index(gotText, `"a_tool"`) > strings.Index(gotText, `"z_tool"`) {
		t.Fatalf("expected canonical tool order a_tool before z_tool in WS payload")
	}

	// Small/non-create frames must pass through byte-for-byte.
	smallFrame := maskedWebSocketFrame(1, `{"type":"response.create","input":"unchanged"}`)
	smallSink := &memReadWriteCloser{}
	smallRW := newWSClientFrameRewriter(smallSink, srv, "/v1/responses", "ws-sess-2", false)
	if _, err := smallRW.Write(smallFrame); err != nil {
		t.Fatalf("write small: %v", err)
	}
	if !bytes.Equal(smallSink.written.Bytes(), smallFrame) {
		t.Fatalf("small response.create frame should pass through byte-identically")
	}

	// Ping control frame passes through untouched.
	pingFrame := maskedWebSocketFrame(9, "ping")
	pingSink := &memReadWriteCloser{}
	pingRW := newWSClientFrameRewriter(pingSink, srv, "/v1/responses", "ws-sess-3", false)
	if _, err := pingRW.Write(pingFrame); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	if !bytes.Equal(pingSink.written.Bytes(), pingFrame) {
		t.Fatalf("control frame should pass through byte-identically")
	}
}

func TestWebSocketOversizedFramePassthroughPreservesFrameSync(t *testing.T) {
	for _, split := range []bool{true, false} {
		t.Run(fmt.Sprintf("split=%v", split), func(t *testing.T) {
			sink := &memReadWriteCloser{}
			rw := newWSClientFrameRewriter(sink, nil, "/v1/responses", "", false).(*wsClientFrameRewriter)
			rw.maxPayload = 32
			oversized := encodeMaskedWSTextFrame(bytes.Repeat([]byte{0xff}, 256))
			next := maskedWebSocketFrame(1, `{"type":"done"}`)
			write := func(p []byte) {
				t.Helper()
				if n, err := rw.Write(p); err != nil || n != len(p) {
					t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, len(p))
				}
			}
			start := 0
			if split {
				start = len(oversized) / 2
				write(oversized[:start])
				if !bytes.Equal(sink.written.Bytes(), oversized[:start]) {
					t.Fatal("partial oversized frame was not forwarded verbatim")
				}
			}
			// An incomplete following header must remain buffered at the frame boundary.
			write(append(append(append([]byte{}, oversized[start:]...), next...), next[:1]...))
			complete := append(append([]byte{}, oversized...), next...)
			if !bytes.Equal(sink.written.Bytes(), complete) {
				t.Fatal("oversized frame must pass through verbatim without flushing the following header")
			}
			write(next[1:])
			want := append(append([]byte{}, complete...), next...)
			if !bytes.Equal(sink.written.Bytes(), want) {
				t.Fatal("following frame was not parsed and forwarded intact")
			}
			if len(rw.buf) != 0 {
				t.Fatalf("following frame left %d buffered bytes", len(rw.buf))
			}
		})
	}
}
