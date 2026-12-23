package gateway

import (
	"bytes"
	"strings"
)

// Background Responses continue after the initial HTTP response, outside the
// synchronous retrieve loop. Only independent MCP recovery can recover content.
func isBackgroundResponsesRequest(routePath string, body []byte) bool {
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(routePath)), "/responses") {
		return false
	}
	root, ok := gatewayRootObjectSpan(body)
	if !ok {
		return false
	}
	background, ok := gatewayFindObjectField(body, root, "background")
	return ok && bytes.Equal(body[background.start:background.end], []byte("true"))
}
