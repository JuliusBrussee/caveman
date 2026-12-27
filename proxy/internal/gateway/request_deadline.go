package gateway

import (
	"io"
	"net/http"
	"time"
)

// deadlineRenewingBody gives every read of a request body the server's full
// ReadTimeout. http.Server.ReadTimeout is one deadline for the whole request,
// but a body streamed upstream is read only as fast as the upstream accepts it,
// so a large upload on a slow link would hit it with a healthy client. A client
// that stops sending is still cut off after ReadTimeout.
type deadlineRenewingBody struct {
	io.ReadCloser
	conn    *http.ResponseController
	timeout time.Duration
}

// renewReadDeadline wraps r.Body for a route that may stream it upstream. It
// changes nothing when the server sets no ReadTimeout.
func renewReadDeadline(w http.ResponseWriter, r *http.Request) {
	server, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if !ok || server.ReadTimeout <= 0 || r.Body == nil || r.Body == http.NoBody {
		return
	}
	r.Body = &deadlineRenewingBody{ReadCloser: r.Body, conn: http.NewResponseController(w), timeout: server.ReadTimeout}
}

func (b *deadlineRenewingBody) Read(p []byte) (int, error) {
	// A writer without deadline support keeps the server's own deadline.
	_ = b.conn.SetReadDeadline(time.Now().Add(b.timeout))
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		// The request is in; the response may take longer than ReadTimeout.
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	return n, err
}
