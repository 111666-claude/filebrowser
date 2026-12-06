package fbhttp

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
)

// TestRetentionBlocksTusUploadsAndCompletion covers the second write entry
// point: while a directory is locked, no TUS POST may start an upload into it,
// no PATCH may append bytes (or finish an upload that start before the lock),
// and no TUS delete may remove the partial file. Once the frozen clock passes
// expiry the same requests succeed.
func TestRetentionBlocksTusUploadsAndCompletion(t *testing.T) {
	freezeClock(t, retentionNow)
	st, signed, userScope, _ := retentionFixture(t, retentionNow.Add(time.Hour), retentionPerm)
	s := &settings.Server{}

	t.Run("POST is denied inside a nested lock", func(t *testing.T) {
		cache := newMemoryUploadCache()
		t.Cleanup(cache.Close)
		req, _ := http.NewRequest(http.MethodPost, "/group/locked/deep/new.txt", http.NoBody)
		req.Header.Set("X-Auth", signed)
		req.Header.Set("Upload-Length", "10")
		rec := httptest.NewRecorder()
		handle(tusPostHandler(cache), "", st, s).ServeHTTP(rec, req)

		if rec.Code != http.StatusLocked {
			t.Fatalf("TUS POST = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "group", "locked", "deep", "new.txt"))
	})

	t.Run("PATCH is denied for a file under the lock", func(t *testing.T) {
		cache := newMemoryUploadCache()
		t.Cleanup(cache.Close)
		// Register an in-flight upload for the locked file, then try to write.
		uploadPath := filepath.Join(userScope, "quarterly", "notes.txt")
		cache.Register(uploadPath, 20, func() error { return nil })

		req, _ := http.NewRequest(http.MethodPatch, "/quarterly/notes.txt", strings.NewReader("XXXXXXXXXXXXXXXXXXXX"))
		req.Header.Set("X-Auth", signed)
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		req.Header.Set("Upload-Offset", "8")
		rec := httptest.NewRecorder()
		handle(tusPatchHandler(cache), "", st, s).ServeHTTP(rec, req)

		if rec.Code != http.StatusLocked {
			t.Fatalf("TUS PATCH = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, filepath.Join(userScope, "quarterly", "notes.txt")); got != "original" {
			t.Fatalf("TUS PATCH changed locked bytes: %q", got)
		}
	})

	t.Run("PATCH that completes an upload started before the lock is refused", func(t *testing.T) {
		cache := newMemoryUploadCache()
		t.Cleanup(cache.Close)
		// Upload already "in progress" from before the lock took effect.
		uploadPath := filepath.Join(userScope, "quarterly", "notes.txt")
		cache.Register(uploadPath, 24, func() error { return nil })

		// The last chunk would complete the 24-byte upload.
		req, _ := http.NewRequest(http.MethodPatch, "/quarterly/notes.txt", bytes.NewReader([]byte(strings.Repeat("Y", 16))))
		req.Header.Set("X-Auth", signed)
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		req.Header.Set("Upload-Offset", "8")
		rec := httptest.NewRecorder()
		handle(tusPatchHandler(cache), "", st, s).ServeHTTP(rec, req)

		if rec.Code != http.StatusLocked {
			t.Fatalf("TUS completion PATCH = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, uploadPath); got != "original" {
			t.Fatalf("TUS completion changed locked bytes: %q", got)
		}
	})

	t.Run("TUS DELETE is denied", func(t *testing.T) {
		cache := newMemoryUploadCache()
		t.Cleanup(cache.Close)
		uploadPath := filepath.Join(userScope, "quarterly", "notes.txt")
		cache.Register(uploadPath, 20, func() error { return nil })

		req, _ := http.NewRequest(http.MethodDelete, "/quarterly/notes.txt", http.NoBody)
		req.Header.Set("X-Auth", signed)
		rec := httptest.NewRecorder()
		handle(tusDeleteHandler(cache), "", st, s).ServeHTTP(rec, req)

		if rec.Code != http.StatusLocked {
			t.Fatalf("TUS DELETE = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(uploadPath); err != nil {
			t.Fatal("TUS DELETE removed the locked file")
		}
	})

	t.Run("unlocked directory TUS still works", func(t *testing.T) {
		cache := newMemoryUploadCache()
		t.Cleanup(cache.Close)

		reqPost, _ := http.NewRequest(http.MethodPost, "/other/upload.txt", http.NoBody)
		reqPost.Header.Set("X-Auth", signed)
		reqPost.Header.Set("Upload-Length", "4")
		recPost := httptest.NewRecorder()
		handle(tusPostHandler(cache), "", st, s).ServeHTTP(recPost, reqPost)
		if recPost.Code != http.StatusCreated {
			t.Fatalf("unlocked TUS POST = %d; want 201 (body %q)", recPost.Code, recPost.Body.String())
		}

		reqPatch, _ := http.NewRequest(http.MethodPatch, "/other/upload.txt", strings.NewReader("data"))
		reqPatch.Header.Set("X-Auth", signed)
		reqPatch.Header.Set("Content-Type", "application/offset+octet-stream")
		reqPatch.Header.Set("Upload-Offset", "0")
		recPatch := httptest.NewRecorder()
		handle(tusPatchHandler(cache), "", st, s).ServeHTTP(recPatch, reqPatch)
		if recPatch.Code != http.StatusNoContent {
			t.Fatalf("unlocked TUS PATCH = %d; want 204 (body %q)", recPatch.Code, recPatch.Body.String())
		}
		if got := mustRead(t, filepath.Join(userScope, "other", "upload.txt")); got != "data" {
			t.Fatalf("unlocked TUS bytes = %q", got)
		}
	})
}

// TestRetentionExpiryRestoresOrdinaryRules advances the frozen clock past the
// lock's expiry and asserts the previously locked paths become writable again.
func TestRetentionExpiryRestoresOrdinaryRules(t *testing.T) {
	// Lock expires one hour after retentionNow.
	expiry := retentionNow.Add(time.Hour)
	freezeClock(t, retentionNow)
	st, signed, userScope, _ := retentionFixture(t, expiry, retentionPerm)
	s := &settings.Server{}

	put := func(path, body string) *httptest.ResponseRecorder {
		return send(http.MethodPut, path, body, signed, resourcePutHandler, st, s)
	}

	lockedPath := "/quarterly/notes.txt"
	if rec := put(lockedPath, "still-locked"); rec.Code != http.StatusLocked {
		t.Fatalf("before expiry PUT = %d; want 423 (body %q)", rec.Code, rec.Body.String())
	}

	// Advance the frozen clock to the expiry instant and re-run the same
	// handler. The handler reloads settings, and the clock is consulted per
	// request, so the lock no longer applies.
	settings.SetClock(func() time.Time { return expiry })
	if rec := put(lockedPath, "after-expiry"); rec.Code != http.StatusOK {
		t.Fatalf("at expiry PUT = %d; want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if got := mustRead(t, filepath.Join(userScope, "quarterly", "notes.txt")); got != "after-expiry" {
		t.Fatalf("write at expiry did not land: %q", got)
	}

	// Deleting the directory that held the expired lock is allowed too.
	reqDel, _ := http.NewRequest(http.MethodDelete, "/quarterly", http.NoBody)
	reqDel.Header.Set("X-Auth", signed)
	recDel := httptest.NewRecorder()
	handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, s).ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("delete at expiry = %d; want 204 (body %q)", recDel.Code, recDel.Body.String())
	}
	mustNotExist(t, filepath.Join(userScope, "quarterly"))
}
