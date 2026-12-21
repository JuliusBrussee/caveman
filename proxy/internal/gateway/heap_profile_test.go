package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JuliusBrussee/caveman/proxy/providers"
	"github.com/JuliusBrussee/caveman/proxy/providers/anthropic"
)

func heapProbeServer(cfg Config) *Server {
	cfg.Adapters = []providers.Adapter{anthropic.New("https://upstream.test")}
	cfg.Auth = stubAuth{rc: RequestContext{Label: "local", RuntimeMode: "record"}}
	cfg.Creds = stubCreds{key: "sk-byok"}
	cfg.Sink = &captureSink{}
	return New(cfg)
}

// TestHeapProfileIsOffUnlessEnabled pins that a diagnostic endpoint is not
// reachable by default: an operator must opt in, because a heap profile
// describes live request data.
func TestHeapProfileIsOffUnlessEnabled(t *testing.T) {
	srv := heapProbeServer(Config{})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/heap", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled /debug/heap status = %d, want 404", rec.Code)
	}
}

// TestHeapProfileRequiresTheMetricsToken pins that enabling the endpoint does
// not widen who can read it: it shares the /metrics gate.
func TestHeapProfileRequiresTheMetricsToken(t *testing.T) {
	srv := heapProbeServer(Config{HeapProfile: true, MetricsToken: "s3cret"})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/heap", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /debug/heap status = %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/debug/heap", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-token /debug/heap status = %d, want 401", rec.Code)
	}
}

// TestHeapProfileRefusesWithoutAnyToken pins the fail-closed half: /metrics may
// be open on a loopback proxy, but a heap profile must never be.
func TestHeapProfileRefusesWithoutAnyToken(t *testing.T) {
	// A developer shell may export a token; pin the tokenless case explicitly.
	t.Setenv("CAVEMAN_METRICS_TOKEN", "")
	srv := heapProbeServer(Config{HeapProfile: true})

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/heap", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tokenless /debug/heap status = %d, want 403", rec.Code)
	}
}

// TestHeapProfileServesAProfile pins that the enabled endpoint returns a real,
// non-empty heap profile an operator can hand to `go tool pprof`.
func TestHeapProfileServesAProfile(t *testing.T) {
	srv := heapProbeServer(Config{HeapProfile: true, MetricsToken: "s3cret"})

	req := httptest.NewRequest(http.MethodGet, "/debug/heap", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("/debug/heap status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("/debug/heap returned an empty profile")
	}
	if ct := rec.Header().Get("content-type"); ct != "application/octet-stream" {
		t.Fatalf("content-type = %q, want application/octet-stream", ct)
	}
	// A pprof profile is gzipped protobuf: check the gzip magic rather than
	// trusting the length alone.
	if body := rec.Body.Bytes(); len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Fatalf("profile does not start with the gzip magic: % x", rec.Body.Bytes()[:min(4, rec.Body.Len())])
	}
}
