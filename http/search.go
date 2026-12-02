package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/filebrowser/filebrowser/v2/search"
)

const searchPingInterval = 5

// searchErrorFrame is the terminal JSON line written to a search stream when
// the filesystem walk fails after the response headers (and possibly result
// frames) have already been sent. The stream otherwise carries one JSON
// result object per line and bare newlines as heartbeats, so a client can
// recognize this frame by its "incomplete" marker and surface the failure
// instead of treating the received results as a complete search.
type searchErrorFrame struct {
	Error      string `json:"error"`
	Code       string `json:"code"`
	Incomplete bool   `json:"incomplete"`
}

// searchErrorCode maps a walk error to a stable machine-readable code so
// clients can distinguish a missing search root from a permission failure
// without parsing the localized/OS error message.
func searchErrorCode(err error) string {
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, os.ErrNotExist):
		return "not_found"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "search_failed"
	}
}

// writeSearchErrorFrame appends the terminal error frame to an already
// committed search stream. It is invoked from the handler goroutine only after
// the stream writer goroutine has exited (wg.Wait), so the ResponseWriter is
// not touched concurrently.
func writeSearchErrorFrame(w http.ResponseWriter, err error) {
	payload, marshalErr := json.Marshal(searchErrorFrame{
		Error:      err.Error(),
		Code:       searchErrorCode(err),
		Incomplete: true,
	})
	if marshalErr != nil {
		return
	}
	_, _ = w.Write(payload)
	_, _ = w.Write([]byte("\n"))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

var searchHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	response := make(chan map[string]interface{})
	ctx, cancel := context.WithCancelCause(r.Context())
	defer func() { cancel(context.Canceled) }()

	var wg sync.WaitGroup
	wg.Add(1)
	// streamCommitted is set by the writer goroutine once a frame has been
	// written successfully, which commits the HTTP 200 response. The handler
	// reads it after wg.Wait, which happens-after the writer's final write.
	var streamCommitted atomic.Bool
	go func() {
		defer wg.Done()
		// Avoid connection timeout
		timeout := time.NewTimer(searchPingInterval * time.Second)
		defer timeout.Stop()
		for {
			var err error
			var infoBytes []byte
			select {
			case info := <-response:
				if info == nil {
					return
				}
				infoBytes, err = json.Marshal(info)
			case <-timeout.C:
				// Send a heartbeat packet: an empty line, which clients
				// ignore. The timer fires once, preserving the historical
				// heartbeat behavior.
				infoBytes = nil
			case <-ctx.Done():
				return
			}
			if err != nil {
				cancel(err)
				return
			}
			_, err = w.Write(infoBytes)
			if err == nil {
				_, err = w.Write([]byte("\n"))
			}
			if err != nil {
				cancel(err)
				return
			}
			streamCommitted.Store(true)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}()
	query := r.URL.Query().Get("query")

	searchErr := search.Search(ctx, d.user.Fs, r.URL.Path, query, d, func(path string, f os.FileInfo) error {
		select {
		case <-ctx.Done():
		case response <- map[string]interface{}{
			"dir":  f.IsDir(),
			"path": path,
		}:
		}
		return context.Cause(ctx)
	})
	close(response)
	wg.Wait()

	if searchErr == nil {
		searchErr = context.Cause(ctx)
	}

	// Cancellation from a user abort or a client disconnect has no response
	// left to render; the client already knows it aborted the request.
	if searchErr != nil && errors.Is(searchErr, context.Canceled) {
		return 0, nil
	}
	if searchErr == nil {
		// Clean completion: either result frames were streamed or the walk
		// found nothing (a genuine zero-match response).
		return 0, nil
	}

	// A filesystem error interrupted the traversal. If nothing has been
	// written yet, the response is still uncommitted: return the status that
	// matches the failure (404 for a deleted/missing root, 403 for an
	// unreadable root or subtree, 500 otherwise) and let the wrapper render
	// the error.
	if !streamCommitted.Load() {
		return errToStatus(searchErr), searchErr
	}

	// Result frames (or a heartbeat) already committed the stream as 200, so
	// the HTTP status can no longer change. Terminate with a recognizable
	// error frame that reports the result set as incomplete instead of
	// ending the stream as if the search had succeeded.
	writeSearchErrorFrame(w, searchErr)
	return 0, nil
})
