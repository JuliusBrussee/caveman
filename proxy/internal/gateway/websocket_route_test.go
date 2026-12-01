package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/openai"
)

const websocketTestKey = "dGhlIHNhbXBsZSBub25jZQ=="

func websocketRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", websocketTestKey)
	req.Header.Set("Sec-WebSocket-Version", "13")
	return req
}

func dialWebSocket(t *testing.T, req *http.Request) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", req.URL.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	return conn, reader, resp
}

func upgradeWebSocket(t *testing.T, w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter) {
	t.Helper()
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return nil, nil
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	accept := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: responses\r\nX-Request-Id: upstream-ws\r\nX-Cave-Private: drop\r\n\r\n", base64.StdEncoding.EncodeToString(accept[:]))
	if err := rw.Flush(); err != nil {
		t.Error(err)
	}
	return conn, rw
}

func maskedWebSocketFrame(opcode byte, payload string) []byte {
	mask := []byte{1, 2, 3, 4}
	frame := append([]byte{0x80 | opcode, 0x80 | byte(len(payload))}, mask...)
	for i := range payload {
		frame = append(frame, payload[i]^mask[i%4])
	}
	return frame
}

func websocketServer(upstream string, client *http.Client) *Server {
	return New(Config{
		Adapters: []providers.Adapter{openai.New(upstream)},
		Auth:     stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "compress"}},
		Creds:    stubCreds{key: "sk-byok"}, HTTPClient: client,
	})
}

func waitWebSocketDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("WebSocket handler did not exit")
	}
}

func TestResponsesWebSocketTransparentDuplex(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/openai/v1/responses", "/w/codex/openai/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			captureDir := t.TempDir()
			t.Setenv("CAVE_CAPTURE_DIR", captureDir)
			requestFrame := maskedWebSocketFrame(1, `{"type":"response.create","input":"unchanged"}`)
			// Fragmented text, a ping, binary bytes, and a close frame all stay opaque.
			responseFrames := []byte{0x01, 2, 'o', 'k', 0x80, 1, '!', 0x89, 1, '?', 0x82, 3, 0, 255, 1, 0x88, 2, 3, 232}
			backendDone := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(backendDone)
				if r.URL.RequestURI() != "/v1/responses?test=a%2Fb" || r.Header.Get("Authorization") != "Bearer sk-byok" {
					t.Errorf("wrong upstream route/auth: %s %q", r.URL, r.Header.Get("Authorization"))
				}
				for _, name := range []string{"OpenAI-Organization", "OpenAI-Project", "OpenAI-Beta", "Sec-WebSocket-Protocol"} {
					if r.Header.Get(name) != "responses" {
						t.Errorf("missing %s: %q", name, r.Header.Get(name))
					}
				}
				for _, name := range []string{"X-Cave-Private", "X-Forwarded-For", "Cookie", "X-Secret-Hop"} {
					if r.Header.Get(name) != "" {
						t.Errorf("private header forwarded: %s", name)
					}
				}
				conn, rw := upgradeWebSocket(t, w, r)
				if conn == nil {
					return
				}
				defer conn.Close()
				got := make([]byte, len(requestFrame))
				if _, err := io.ReadFull(rw, got); err != nil || !bytes.Equal(got, requestFrame) {
					t.Errorf("client frame changed: %x err=%v", got, err)
					return
				}
				_, _ = conn.Write(responseFrames)
			}))
			defer upstream.Close()
			var roundTrips atomic.Int32
			transport := http.DefaultTransport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			srv := websocketServer(upstream.URL, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				roundTrips.Add(1)
				return transport.RoundTrip(r)
			})})
			comp, sink := &liveZoneCompressor{}, &captureSink{}
			srv.compressor, srv.sink = comp, sink
			defer srv.Close()
			handlerDone := make(chan struct{})
			frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerDone)
				srv.Handler().ServeHTTP(w, r)
			}))
			defer frontend.Close()
			req := websocketRequest(t, frontend.URL+path+"?test=a%2Fb")
			req.Header.Set("Connection", "Upgrade, X-Secret-Hop, Authorization")
			for _, name := range []string{"OpenAI-Organization", "OpenAI-Project", "OpenAI-Beta", "Sec-WebSocket-Protocol"} {
				req.Header.Set(name, "responses")
			}
			for _, name := range []string{"X-Cave-Private", "X-Forwarded-For", "Cookie", "X-Secret-Hop", "Authorization"} {
				req.Header.Set(name, "must-not-forward")
			}
			conn, reader, resp := dialWebSocket(t, req)
			if resp.StatusCode != 101 || resp.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || resp.Header.Get("Sec-WebSocket-Protocol") != "responses" || resp.Header.Get("X-Request-Id") != "upstream-ws" || resp.Header.Get("X-Cave-Private") != "" {
				t.Fatalf("invalid relayed handshake: %d %v", resp.StatusCode, resp.Header)
			}
			if _, err := conn.Write(requestFrame); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(responseFrames))
			if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, responseFrames) {
				t.Fatalf("server frames changed: %x err=%v", got, err)
			}
			if _, err := reader.ReadByte(); err == nil {
				t.Fatal("upstream close did not reach client")
			}
			waitWebSocketDone(t, backendDone)
			waitWebSocketDone(t, handlerDone)
			files, err := os.ReadDir(captureDir)
			if err != nil || len(files) != 0 || comp.calls != 0 || len(sink.rows) != 0 || roundTrips.Load() != 1 || srv.inflight.Load() != 0 {
				t.Fatalf("WebSocket entered capture/transform/accounting/retry path: files=%d calls=%d rows=%d trips=%d inflight=%d err=%v", len(files), comp.calls, len(sink.rows), roundTrips.Load(), srv.inflight.Load(), err)
			}
		})
	}
}

func TestResponsesWebSocketClientCloseAndServerShutdown(t *testing.T) {
	for _, closeServer := range []bool{false, true} {
		t.Run(fmt.Sprintf("server_close=%v", closeServer), func(t *testing.T) {
			backendDone, handlerDone := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(backendDone)
				conn, rw := upgradeWebSocket(t, w, r)
				if conn != nil {
					defer conn.Close()
					_, _ = io.Copy(io.Discard, rw)
				}
			}))
			defer upstream.Close()
			srv := websocketServer(upstream.URL, upstream.Client())
			defer srv.Close()
			frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerDone)
				srv.Handler().ServeHTTP(w, r)
			}))
			defer frontend.Close()
			conn, reader, resp := dialWebSocket(t, websocketRequest(t, frontend.URL+"/v1/responses"))
			if resp.StatusCode != 101 {
				t.Fatalf("handshake failed: %d", resp.StatusCode)
			}
			if closeServer {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := frontend.Config.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				closed := make(chan struct{})
				go func() { _ = srv.Close(); close(closed) }()
				waitWebSocketDone(t, closed)
				if _, err := reader.ReadByte(); err == nil {
					t.Fatal("shutdown left client connection open")
				}
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, websocketRequest(t, "/v1/responses"))
				if rec.Code != http.StatusServiceUnavailable {
					t.Errorf("closed server admitted upgrade: %d", rec.Code)
				}
			} else {
				_ = conn.Close()
			}
			waitWebSocketDone(t, backendDone)
			waitWebSocketDone(t, handlerDone)
			if srv.inflight.Load() != 0 {
				t.Fatal("WebSocket handler leaked")
			}
		})
	}
}

func TestResponsesWebSocketRejectedHandshake(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "12")
				w.Header().Set("X-Request-Id", "rejected-upgrade")
				w.Header().Set("X-Cave-Private", "drop")
				w.Header().Set("Location", "/must-not-follow")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"provider rejection"}`)
			}))
			defer upstream.Close()
			srv := websocketServer(upstream.URL, upstream.Client())
			defer srv.Close()
			frontend := httptest.NewServer(srv.Handler())
			defer frontend.Close()
			_, _, resp := dialWebSocket(t, websocketRequest(t, frontend.URL+"/v1/responses"))
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != status || string(body) != `{"error":"provider rejection"}` || resp.Header.Get("Retry-After") != "12" || resp.Header.Get("X-Request-Id") != "rejected-upgrade" || resp.Header.Get("X-Cave-Private") != "" || calls.Load() != 1 {
				t.Fatalf("provider rejection changed/replayed: status=%d headers=%v body=%s calls=%d err=%v", resp.StatusCode, resp.Header, body, calls.Load(), err)
			}
		})
	}
}

func TestResponsesWebSocketExactAuthenticatedRoutes(t *testing.T) {
	rt := &captureTransport{}
	srv := websocketServer("https://upstream.test", &http.Client{Transport: rt})
	creds := &websocketCredentialCounter{}
	srv.creds = creds
	defer srv.Close()
	for _, path := range []string{"/v1/responses/", "/v1/responses/input_tokens", "/v1/chat/completions", "/compat/openai-compatible/v1/responses", "/anthropic/v1/responses", "/v1/%72esponses"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, websocketRequest(t, path))
		if rec.Code != http.StatusNotFound {
			t.Errorf("unexpected WebSocket route %s: %d", path, rec.Code)
		}
	}
	srv.auth = rejectingAuth{}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, websocketRequest(t, "/v1/responses"))
	if rec.Code != http.StatusUnauthorized || len(rt.bodies) != 0 {
		t.Fatalf("WebSocket bypassed local auth/route gates: %d trips=%d", rec.Code, len(rt.bodies))
	}
	// A non-upgrade GET must not become inference, and malformed upgrade input
	// must not consume provider credentials or open an upstream connection.
	srv.auth = stubAuth{}
	for _, name := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode"} {
		req := websocketRequest(t, "/v1/responses")
		req.Header.Set(name, "https://untrusted.example")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || creds.calls != 0 {
			t.Errorf("browser handshake borrowed provider authority: status=%d credentials=%d", rec.Code, creds.calls)
		}
	}
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") },
		func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "12") },
		func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("x")); r.ContentLength = 1 },
	} {
		req := websocketRequest(t, "/v1/responses")
		mutate(req)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("malformed WebSocket handshake admitted: %d", rec.Code)
		}
	}
	if len(rt.bodies) != 0 || creds.calls != 0 {
		t.Fatal("rejected handshake reached upstream")
	}
}

type websocketCredentialCounter struct{ calls int }

func (c *websocketCredentialCounter) Resolve(string, *http.Request) providers.Credential {
	c.calls++
	return providers.Credential{Mode: "ephemeral_header", Key: "sk-byok"}
}

func TestResponsesWebSocketCloseUnblocksStalledClient(t *testing.T) {
	front, client := net.Pipe()
	back, provider := net.Pipe()
	defer client.Close()
	defer provider.Close()
	blockedWrite := make(chan struct{}, 1)
	conn := &websocketNotifyWriteConn{Conn: front, writes: blockedWrite}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 101, Header: http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}, Body: back, Request: r}, nil
	})
	srv := websocketServer("https://upstream.test", &http.Client{Transport: rt})
	defer srv.Close()
	writer := &websocketPipeWriter{ResponseRecorder: httptest.NewRecorder(), conn: conn}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(writer, websocketRequest(t, "/v1/responses"))
	}()
	if _, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodGet}); err != nil {
		t.Fatal(err)
	}
	conn.notify.Store(true)
	providerDone := make(chan struct{})
	go func() {
		defer close(providerDone)
		_, _ = provider.Write(bytes.Repeat([]byte("opaque frame bytes"), 1<<16))
	}()
	select {
	case <-blockedWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture never blocked writing to unread frontend")
	}
	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	waitWebSocketDone(t, closed)
	waitWebSocketDone(t, done)
	waitWebSocketDone(t, providerDone)
}

type websocketPipeWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w *websocketPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

type websocketNotifyWriteConn struct {
	net.Conn
	notify atomic.Bool
	writes chan<- struct{}
}

func (c *websocketNotifyWriteConn) Write(b []byte) (int, error) {
	if c.notify.Load() {
		select {
		case c.writes <- struct{}{}:
		default:
		}
	}
	return c.Conn.Write(b)
}

func TestResponsesWebSocketCloseCancelsPendingHandshake(t *testing.T) {
	started, backendDone := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		defer close(backendDone)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	srv := websocketServer(upstream.URL, upstream.Client())
	defer srv.Close()
	frontend := httptest.NewServer(srv.Handler())
	defer frontend.Close()
	clientDone := make(chan struct{})
	req := websocketRequest(t, frontend.URL+"/v1/responses")
	go func() {
		defer close(clientDone)
		resp, err := frontend.Client().Do(req)
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Errorf("canceled handshake status=%d", resp.StatusCode)
			}
		}
	}()
	waitWebSocketDone(t, started)
	closed := make(chan struct{})
	go func() { _ = srv.Close(); close(closed) }()
	waitWebSocketDone(t, closed)
	waitWebSocketDone(t, backendDone)
	waitWebSocketDone(t, clientDone)
}

func TestChatGPTResponsesWebSocketRelayAndOriginGuard(t *testing.T) {
	var seenAuth, seenAccount, seenAgent string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "bad upgrade", http.StatusBadRequest)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		seenAccount = r.Header.Get("ChatGPT-Account-ID")
		seenAgent = r.Header.Get("x-cave-agent")
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack upstream: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	defer upstream.Close()

	srv := New(Config{
		Auth:            stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "compress"}},
		ChatGPTUpstream: upstream.URL,
		HTTPClient:      upstream.Client(),
	})
	defer srv.Close()

	// Browser-origin upgrades must be rejected before dialing upstream.
	browserReq := websocketRequest(t, "/chatgpt/responses")
	browserReq.Header.Set("Origin", "https://evil.example")
	browserRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(browserRec, browserReq)
	if browserRec.Code != http.StatusForbidden {
		t.Fatalf("browser origin status = %d, want 403", browserRec.Code)
	}

	// Native Codex OAuth upgrade relays opaque frames and preserves OAuth headers.
	frontend := httptest.NewServer(srv.Handler())
	defer frontend.Close()
	req := websocketRequest(t, frontend.URL+"/chatgpt/responses")
	req.Header.Set("Authorization", "Bearer chatgpt-oauth-token")
	req.Header.Set("ChatGPT-Account-ID", "acct_codex_ws")
	req.Header.Set("x-cave-agent", "codex")
	resp, err := frontend.Client().Do(req)
	if err != nil {
		t.Fatalf("chatgpt websocket dial: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	duplex, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatal("response body is not duplex")
	}
	const payload = "codex-ws-frame"
	if _, err := io.WriteString(duplex, payload); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(duplex, got); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("echoed %q, want %q", got, payload)
	}
	if seenAuth != "Bearer chatgpt-oauth-token" || seenAccount != "acct_codex_ws" || seenAgent != "" {
		t.Fatalf("upstream headers auth=%q account=%q agent=%q", seenAuth, seenAccount, seenAgent)
	}

	// Pi 1.6.0 (/w/pi/codex/responses) and OpenCode 2.x (/w/opencode/v1/responses
	// and /w/opencode/openai/v1/responses) ChatGPT OAuth WebSocket upgrades must
	// also route to the ChatGPT upstream instead of 404ing or hitting OpenAI PAYG.
	for _, tc := range []struct {
		name  string
		path  string
		agent string
	}{
		{name: "pi codex ws", path: "/w/pi/codex/responses", agent: "pi"},
		{name: "opencode wrap ws", path: "/w/opencode/v1/responses", agent: "opencode"},
		{name: "opencode native ws", path: "/w/opencode/openai/v1/responses", agent: "opencode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seenAuth, seenAccount, seenAgent = "", "", ""
			r := websocketRequest(t, frontend.URL+tc.path)
			r.Header.Set("Authorization", "Bearer chatgpt-oauth-token")
			r.Header.Set("ChatGPT-Account-ID", "acct_"+tc.agent)
			r.Header.Set("x-cave-agent", tc.agent)
			res, err := frontend.Client().Do(r)
			if err != nil {
				t.Fatalf("websocket dial %s: %v", tc.path, err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("%s status = %d, want 101", tc.path, res.StatusCode)
			}
			if seenAuth != "Bearer chatgpt-oauth-token" || seenAccount != "acct_"+tc.agent || seenAgent != "" {
				t.Fatalf("%s upstream headers auth=%q account=%q agent=%q", tc.path, seenAuth, seenAccount, seenAgent)
			}
		})
	}
}

func TestResponsesWebSocketSubscriptionCompressionGate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw := upgradeWebSocket(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		// Echo the wire bytes so the client can inspect the frame the proxy sent.
		_, _ = io.Copy(conn, rw)
	}))
	defer upstream.Close()

	for _, tc := range []struct {
		name, path, mode string
		recovery, cache  bool
		toolRecovery     bool
		wantCompressed   bool
	}{
		{name: "off", path: "/chatgpt/responses", mode: "off", recovery: true, cache: true},
		{name: "no recovery", path: "/chatgpt/responses", mode: "live_zone", cache: true},
		{name: "no prefix cache", path: "/chatgpt/responses", mode: "live_zone", recovery: true},
		{name: "wrap recovery", path: "/chatgpt/responses", mode: "live_zone", recovery: true, cache: true, wantCompressed: true},
		{name: "frame recovery tool", path: "/chatgpt/responses", mode: "live_zone", toolRecovery: true, cache: true, wantCompressed: true},
		{name: "PAYG", path: "/v1/responses", mode: "off", wantCompressed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Adapters: []providers.Adapter{openai.New(upstream.URL)},
				Auth: stubAuth{rc: RequestContext{
					Label: "local", RuntimeMode: "compress",
					Optimizers: map[string]bool{providers.CanonicalToolOrderOptimizerID: true},
				}},
				Creds:                stubCreds{key: "sk-byok"},
				ChatGPTUpstream:      upstream.URL,
				HTTPClient:           upstream.Client(),
				Compressor:           &liveZoneCompressor{},
				SubscriptionCompress: tc.mode,
				RecoveryViaMCP:       tc.recovery,
			}
			if tc.cache {
				cfg.PrefixCache = newTestPrefixCache()
			}
			srv := New(cfg)
			defer srv.Close()
			frontend := httptest.NewServer(srv.Handler())
			defer frontend.Close()

			req := websocketRequest(t, frontend.URL+tc.path)
			req.Header.Set("Authorization", "Bearer test-token")
			conn, reader, resp := dialWebSocket(t, req)
			defer conn.Close()
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}
			tools := `{"type":"function","name":"z_tool"},{"type":"function","name":"a_tool"}`
			if tc.toolRecovery {
				tools += `,{"type":"function","name":"mcp__caveman__caveman_retrieve","parameters":{"type":"object"}}`
			}
			payload := `{"type":"response.create","model":"gpt-5.4","tools":[` + tools + `],"input":[` +
				`{"type":"function_call","call_id":"call_1","name":"z_tool","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call_1","output":"` + strings.Repeat("worker log line ", 80) + `"}]}`
			frame := encodeMaskedWSTextFrame([]byte(payload))
			if _, err := conn.Write(frame); err != nil {
				t.Fatal(err)
			}
			header, err := reader.Peek(14) // Maximum RFC 6455 frame header length.
			if err != nil {
				t.Fatal(err)
			}
			frameLen, _, _, _, _, _, _, _, _ := parseWSFrameHeader(header)
			got := make([]byte, frameLen)
			if _, err := io.ReadFull(reader, got); err != nil {
				t.Fatal(err)
			}
			gotPayload := decodeMaskedWSTextFrame(t, got)
			if tc.wantCompressed {
				if len(gotPayload) >= len(payload) || !strings.Contains(gotPayload, "<<ccr:") {
					t.Fatal("eligible frame did not receive a CCR replacement")
				}
			} else if !bytes.Equal(got, frame) {
				t.Errorf("frame changed: sent %d bytes, received %d bytes, CCR replacement = %t", len(frame), len(got), strings.Contains(gotPayload, "<<ccr:"))
			}
		})
	}
}
