package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestResponsesBackgroundRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		options    string
		response   string
		mcp        bool
		record     bool
		compressed bool
	}{
		{name: "queued", options: `"background":true,`, response: `{"id":"resp_job","status":"queued","output":[]}`},
		{name: "in_progress", options: `"background" : true,`, response: `{"id":"resp_job","status":"in_progress","output":[]}`},
		{name: "synchronous", options: `"background":false,`, compressed: true},
		{name: "omitted", compressed: true},
		{name: "nested", options: `"metadata":{"background":"true"},`, compressed: true},
		{name: "mcp", options: `"background":true,`, response: `{"id":"resp_job","status":"queued","output":[]}`, mcp: true, compressed: true},
		{name: "record", options: `"background":true,`, response: `{"id":"resp_job","status":"queued","output":[]}`, record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := tc.response
			if response == "" {
				response = responsesFinalResp
			}
			var sent string
			var calls int
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				sent = string(body)
				calls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer upstream.Close()
			original := strings.Repeat("the quick brown fox jumps over the lazy dog. ", 40)
			body := `{"model":"gpt-5.5",` + tc.options + `"input":[{"role":"user","content":[{"type":"input_text","text":` + strconv.Quote(original) + `}]}]}`
			comp := &stubCompressor{out: []byte("X"), before: 400, after: 4, handle: "ccr_background"}
			sink := &captureSink{}
			srv := newCompressTestServer(t, upstream.URL, sink, comp)
			srv.recoveryViaMCP = tc.mcp
			if tc.record {
				srv.auth = stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "record"}}
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
			if rec.Code != http.StatusOK || rec.Body.String() != response || calls != 1 {
				t.Fatalf("response = %d %s, upstream calls = %d", rec.Code, rec.Body.String(), calls)
			}
			if tc.compressed {
				if comp.calls == 0 || comp.storeCalls == 0 || strings.Contains(sent, original) || !strings.Contains(sent, "<<ccr:ccr_background>>") {
					t.Fatalf("expected recoverable compression: compress=%d store=%d body=%s", comp.calls, comp.storeCalls, sent)
				}
				if strings.Contains(sent, `"name":"caveman_retrieve"`) == tc.mcp {
					t.Fatalf("server-side recovery tool does not match MCP mode: %s", sent)
				}
			} else {
				if sent != body || comp.calls != 0 || comp.storeCalls != 0 {
					t.Fatalf("background/record request must stay raw before compression: compress=%d store=%d body=%s", comp.calls, comp.storeCalls, sent)
				}
				row := sink.last(t)
				if row.RecoveryHandle != "" || row.CompressionTokensBefore != 0 || row.SavingsUSD != 0 || row.RawRequestSHA256 != row.TransformedRequestSHA256 {
					t.Fatalf("raw request claimed compression: %+v", row)
				}
				if rec.Header().Get("x-caveman-recovery-handle") != "" || rec.Header().Get("x-cave-optimization") != "none" {
					t.Fatalf("raw request disclosed an optimizer: %v", rec.Header())
				}
			}
			if comp.lastRetrieveHandle != "" {
				t.Fatalf("unexpected synchronous recovery: %q", comp.lastRetrieveHandle)
			}
		})
	}
}
