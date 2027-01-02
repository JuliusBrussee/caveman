package gateway

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// serveWithReadTimeout runs srv behind a listener with the binary's kind of
// http.Server.ReadTimeout, which httptest.NewServer leaves unset.
func serveWithReadTimeout(t *testing.T, srv *Server, timeout time.Duration) *httptest.Server {
	t.Helper()
	proxy := httptest.NewUnstartedServer(srv.Handler())
	proxy.Config.ReadTimeout = timeout
	proxy.Start()
	t.Cleanup(proxy.Close)
	return proxy
}

// A body over CAVE_MAX_REQUEST_BYTES is read from the client only as fast as
// the upstream takes it, so a slow upload must not run into the server's
// whole-request read deadline.
func TestChatGPTOverLimitBodySurvivesUploadSlowerThanReadTimeout(t *testing.T) {
	t.Setenv("CAVE_MAX_REQUEST_BYTES", "1048576")
	const readTimeout = 400 * time.Millisecond
	body := bytes.Repeat([]byte("caveman "), 3<<20) // 24 MiB

	var got bytes.Buffer
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := io.CopyN(&got, r.Body, 1<<20); err != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		// Thinking time after the upload must not trip the deadline either.
		time.Sleep(2 * readTimeout)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	srv, _, _ := chatgptTestServer(t, upstream.URL)
	proxy := serveWithReadTimeout(t, srv, readTimeout)
	resp, err := http.Post(proxy.URL+"/chatgpt/responses", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(reply) != `{"ok":true}` {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, reply)
	}
	if !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("upstream received %d bytes, want the exact %d sent", got.Len(), len(body))
	}
}

// Renewing the deadline must not remove it: a client that stops sending is
// still cut off.
func TestChatGPTStalledClientBodyStillTimesOut(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer upstream.Close()

	srv, _, _ := chatgptTestServer(t, upstream.URL)
	proxy := serveWithReadTimeout(t, srv, 200*time.Millisecond)
	conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = fmt.Fprint(conn, "POST /chatgpt/responses HTTP/1.1\r\nHost: proxy\r\nContent-Length: 1000\r\n\r\n{")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("stalled request was not answered: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("status = %d, want an error", resp.StatusCode)
	}
}
