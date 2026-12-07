package fbhttp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

// requestIDHeader is the request-id header accepted from clients and echoed
// back on every API response.
const requestIDHeader = "X-Request-ID"

type requestIDContextKey struct{}

// newRequestID generates a random, collision-resistant request identifier
// with the "fb-" prefix that distinguishes server-generated IDs.
func newRequestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is not recoverable in practice; fall back to
		// a non-empty value rather than an empty request id.
		return "fb-unknown"
	}
	return "fb-" + hex.EncodeToString(b)
}

// sanitizeRequestID validates a client-supplied request id: it must be short
// and contain no control characters (in particular no CR/LF that could enable
// header injection).
func sanitizeRequestID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > 128 {
		return ""
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return id
}

// withRequestID resolves the request id for r: a context value installed by
// the handle wrapper wins; otherwise a valid client X-Request-ID is reused;
// otherwise a fresh id is generated. The returned request carries the id in
// its context and the response header is set.
func withRequestID(w http.ResponseWriter, r *http.Request) *http.Request {
	id := sanitizeRequestID(r.Header.Get(requestIDHeader))
	if id == "" {
		id = newRequestID()
	}
	w.Header().Set(requestIDHeader, id)
	return r.WithContext(context.WithValue(r.Context(), requestIDContextKey{}, id))
}

// requestIDFromContext returns the request id installed by withRequestID, or
// "" when the request did not pass through the handle wrapper.
func requestIDFromContext(r *http.Request) string {
	id, _ := r.Context().Value(requestIDContextKey{}).(string)
	return id
}
