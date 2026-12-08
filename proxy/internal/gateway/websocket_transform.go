package gateway

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"strings"
	"sync"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/jsonsplice"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
	"github.com/JuliusBrussee/caveman/shared/platform/env"
)

var wsOpenAIAdapter = openai.Adapter{}

// wsClientFrameRewriter wraps the upstream duplex connection of a Responses API
// WebSocket (/v1/responses, /openai/v1/responses, /chatgpt/responses) and
// inspects client->upstream RFC 6455 text frames.
//
// Complete unfragmented masked text frames carrying `"type":"response.create"`
// are routed through the same ZoneHead (canonical tool order) + ZoneLive
// (trim-2 / PrefixCache / CCR archival) compression pipeline used on HTTP.
// Any binary, control, RSV-compressed, fragmented, oversized, non-create, or
// non-shrinking frame is forwarded verbatim byte-for-byte (fail-closed).
type wsClientFrameRewriter struct {
	io.ReadWriteCloser
	srv        *Server
	endpoint   string
	sessionID  string
	canonical  bool
	maxPayload int

	mu                 sync.Mutex
	buf                []byte
	oversizedRemaining int64
}

func newWSClientFrameRewriter(
	inner io.ReadWriteCloser,
	srv *Server,
	endpoint string,
	sessionID string,
	canonical bool,
) io.ReadWriteCloser {
	maxBytes := env.Int("CAVE_MAX_REQUEST_BYTES", 33554432)
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	return &wsClientFrameRewriter{
		ReadWriteCloser: inner,
		srv:             srv,
		endpoint:        endpoint,
		sessionID:       sessionID,
		canonical:       canonical,
		maxPayload:      maxBytes,
	}
}

func (w *wsClientFrameRewriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf = append(w.buf, p...)
	for len(w.buf) > 0 {
		if w.oversizedRemaining > 0 {
			n := min(int64(len(w.buf)), w.oversizedRemaining)
			if err := writeAll(w.ReadWriteCloser, w.buf[:n]); err != nil {
				w.oversizedRemaining = 0
				w.buf = w.buf[:0]
				return 0, err
			}
			w.oversizedRemaining -= n
			copy(w.buf, w.buf[n:])
			w.buf = w.buf[:len(w.buf)-int(n)]
			continue
		}
		frameLen, headerLen, fin, rsv, opcode, masked, maskKey, payloadLen, needMore := parseWSFrameHeader(w.buf)
		if needMore {
			break
		}
		if payloadLen > int64(w.maxPayload) {
			// Forward exactly this frame, retaining its boundary across writes.
			n := min(int64(len(w.buf)), frameLen)
			if err := writeAll(w.ReadWriteCloser, w.buf[:n]); err != nil {
				w.buf = w.buf[:0]
				return 0, err
			}
			w.oversizedRemaining = frameLen - n
			copy(w.buf, w.buf[n:])
			w.buf = w.buf[:len(w.buf)-int(n)]
			continue
		}
		if int64(len(w.buf)) < frameLen {
			break
		}
		rawFrame := w.buf[:frameLen]
		var outFrame []byte
		if fin && rsv == 0 && opcode == 1 && masked && payloadLen > 0 {
			payload := make([]byte, payloadLen)
			copy(payload, rawFrame[headerLen:frameLen])
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
			if transformed, changed := w.transformCreatePayload(payload); changed {
				outFrame = encodeMaskedWSTextFrame(transformed)
			}
		}
		if len(outFrame) == 0 {
			outFrame = rawFrame
		}
		if err := writeAll(w.ReadWriteCloser, outFrame); err != nil {
			w.buf = w.buf[:0]
			return 0, err
		}
		remaining := len(w.buf) - int(frameLen)
		if remaining > 0 {
			copy(w.buf, w.buf[frameLen:])
		}
		w.buf = w.buf[:remaining]
	}
	return len(p), nil
}

func (w *wsClientFrameRewriter) transformCreatePayload(payload []byte) ([]byte, bool) {
	if w.srv == nil || w.srv.compressor == nil {
		return nil, false
	}
	root, ok := jsonsplice.Root(payload)
	if !ok {
		return nil, false
	}
	typ, ok := jsonsplice.StringField(payload, root, "type")
	if !ok || typ != "response.create" {
		return nil, false
	}
	model, _ := jsonsplice.StringField(payload, root, "model")
	meta := providers.RequestMetadata{
		Provider: "openai",
		Endpoint: w.endpoint,
		Model:    model,
	}
	transform := providers.TransformResult{Body: payload}
	changed := false
	if w.canonical {
		if applyZoneHeadCanonicalTools(&transform, meta, true, nil) {
			changed = true
		}
	}
	comp := w.srv.rewriteRequest(wsOpenAIAdapter, transform.Body, meta, &transform, "ws-responses", nil, true, w.sessionID)
	if comp != nil && len(transform.Body) > 0 && !bytes.Equal(transform.Body, payload) {
		changed = true
	}
	if !changed || len(transform.Body) == 0 || !json.Valid(transform.Body) {
		return nil, false
	}
	if bytes.Equal(transform.Body, payload) {
		return nil, false
	}
	return transform.Body, true
}

func parseWSFrameHeader(buf []byte) (frameLen int64, headerLen int, fin bool, rsv byte, opcode byte, masked bool, maskKey [4]byte, payloadLen int64, needMore bool) {
	if len(buf) < 2 {
		return 0, 0, false, 0, 0, false, maskKey, 0, true
	}
	b0, b1 := buf[0], buf[1]
	fin = (b0 & 0x80) != 0
	rsv = (b0 >> 4) & 0x07
	opcode = b0 & 0x0f
	masked = (b1 & 0x80) != 0
	n := int64(b1 & 0x7f)
	offset := 2
	switch n {
	case 126:
		if len(buf) < offset+2 {
			return 0, 0, false, 0, 0, false, maskKey, 0, true
		}
		n = int64(binary.BigEndian.Uint16(buf[offset : offset+2]))
		offset += 2
	case 127:
		if len(buf) < offset+8 {
			return 0, 0, false, 0, 0, false, maskKey, 0, true
		}
		n = int64(binary.BigEndian.Uint64(buf[offset : offset+8]))
		offset += 8
	}
	if masked {
		if len(buf) < offset+4 {
			return 0, 0, false, 0, 0, false, maskKey, 0, true
		}
		copy(maskKey[:], buf[offset:offset+4])
		offset += 4
	}
	return int64(offset) + n, offset, fin, rsv, opcode, masked, maskKey, n, false
}

func encodeMaskedWSTextFrame(payload []byte) []byte {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		mask = [4]byte{0x12, 0x34, 0x56, 0x78}
	}
	n := len(payload)
	var header [14]byte
	headerLen := 2
	header[0] = 0x81 // FIN=1, opcode=1 (text)
	switch {
	case n < 126:
		header[1] = 0x80 | byte(n)
	case n <= 65535:
		header[1] = 0x80 | 126
		header[2] = byte(n >> 8)
		header[3] = byte(n)
		headerLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		headerLen = 10
	}
	copy(header[headerLen:headerLen+4], mask[:])
	headerLen += 4
	var out bytes.Buffer
	_, _ = out.Write(header[:headerLen])
	_, _ = out.Write(payload)
	raw := out.Bytes()
	for i := 0; i < n; i++ {
		raw[headerLen+i] ^= mask[i&3]
	}
	return raw
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func wsResponseHasDeflate(extHeader string) bool {
	return strings.Contains(strings.ToLower(extHeader), "permessage-deflate")
}
