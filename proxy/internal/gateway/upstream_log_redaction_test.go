package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

func TestUpstreamRetryLogRemovesURLCredentials(t *testing.T) {
	var logs bytes.Buffer
	attempts := 0
	// An injected logger need not have the application's redaction hook.
	s := New(Config{Logger: slog.New(slog.NewJSONHandler(&logs, nil)), HTTPClient: &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}),
	}})
	_, err := s.doUpstream(context.Background(), func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, "https://provider.test?key=%41%49%7a%61encoded-credential&%24key=another-credential", strings.NewReader(`{}`))
	})
	if err == nil || attempts != 3 {
		t.Fatalf("retry behavior changed: attempts=%d error=%v", attempts, err)
	}
	if strings.Contains(logs.String(), "credential") || strings.Contains(logs.String(), "%41%49%7a%61") {
		t.Fatalf("retry log leaked credential: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "connection refused") || !strings.Contains(logs.String(), "retrying") {
		t.Fatalf("retry log lost diagnostics: %s", logs.String())
	}
}

func TestUpstreamPostConnectFailureLogsRedactedCauseWithRequestID(t *testing.T) {
	t.Run("provider route logs post-connect 502 cause with request_id", func(t *testing.T) {
		var logs bytes.Buffer
		srv := New(Config{
			Adapters: []providers.Adapter{anthropic.New("https://upstream.test?key=secret-cred")},
			Auth:     stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "record"}},
			Creds:    passthroughTestCreds{},
			Sink:     &captureSink{},
			Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: io.ErrUnexpectedEOF}
				}),
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"ping"}]}`))
		req.Header.Set("x-api-key", "sk-test")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body %s)", rec.Code, rec.Body.String())
		}
		reqID := rec.Header().Get("x-cave-request-id")
		out := logs.String()
		if !strings.Contains(out, "unexpected EOF") {
			t.Fatalf("expected 502 log to include upstream error cause, got: %s", out)
		}
		if reqID == "" || !strings.Contains(out, reqID) {
			t.Fatalf("expected 502 log to include request_id %q, got: %s", reqID, out)
		}
		if strings.Contains(out, "secret-cred") {
			t.Fatalf("502 log leaked URL credential: %s", out)
		}
	})

	t.Run("chatgpt route logs post-connect 502 cause with request_id", func(t *testing.T) {
		logs := &bytes.Buffer{}
		srv := New(Config{
			Auth:            stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "record"}},
			Sink:            &captureSink{},
			ChatGPTUpstream: "https://chatgpt.test?key=secret-cred",
			Logger:          slog.New(slog.NewJSONHandler(logs, nil)),
			HTTPClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: io.ErrUnexpectedEOF}
				}),
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/chatgpt/responses", strings.NewReader(`{"model":"gpt-5","input":"hi"}`))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body %s)", rec.Code, rec.Body.String())
		}
		reqID := rec.Header().Get("x-cave-request-id")
		out := logs.String()
		if !strings.Contains(out, "unexpected EOF") {
			t.Fatalf("expected chatgpt 502 log to include upstream error cause, got: %s", out)
		}
		if reqID == "" || !strings.Contains(out, reqID) {
			t.Fatalf("expected chatgpt 502 log to include request_id %q, got: %s", reqID, out)
		}
		if strings.Contains(out, "secret-cred") {
			t.Fatalf("chatgpt 502 log leaked URL credential: %s", out)
		}
	})
}
