package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

// openCodeSessionID derives a local correlation key without persisting the
// native session token. Generic affinity headers can identify an entire user.
func openCodeSessionID(h http.Header) string {
	var id string
	for _, name := range []string{"X-Opencode-Session", "X-Opencode-Session-Id"} {
		for _, value := range h.Values(name) {
			v := boundedEvidenceToken(value, 256)
			if !strings.HasPrefix(v, "ses_") || len(v) == 4 || (id != "" && id != v) {
				return ""
			}
			id = v
		}
	}
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return "opencode-" + hex.EncodeToString(sum[:16])
}
