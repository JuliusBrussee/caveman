package gateway

import (
	"net/http"
	"strings"
	"testing"
)

func TestOpenCodeSessionID(t *testing.T) {
	const key = "X-Opencode-Session"
	const alias = "X-Opencode-Session-Id"
	const token = "ses_first"
	id := openCodeSessionID(http.Header{key: {token}})
	if !strings.HasPrefix(id, "opencode-") || strings.Contains(id, token) {
		t.Fatal("expected pseudonymous session")
	}
	if openCodeSessionID(http.Header{alias: {token}}) != id || openCodeSessionID(http.Header{key: {token}, alias: {token}}) != id {
		t.Fatal("aliases should agree")
	}
	if other := openCodeSessionID(http.Header{key: {"ses_second"}}); other == "" || other == id {
		t.Fatal("distinct conversations grouped")
	}
	for _, h := range []http.Header{
		nil, {"X-Session-Id": {token}}, {key: {"ses_"}}, {key: {"other"}}, {key: {"ses_invalid value"}}, {key: {"ses_" + strings.Repeat("a", 253)}},
		{key: {token, "ses_second"}}, {key: {token}, alias: {"ses_second"}}, {key: {token}, alias: {""}},
	} {
		if got := openCodeSessionID(h); got != "" {
			t.Errorf("unexpected correlation for %v", h)
		}
	}
}
