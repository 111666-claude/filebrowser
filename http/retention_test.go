package fbhttp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

var retentionPerm = users.Permissions{
	Create: true, Modify: true, Rename: true, Delete: true, Download: true,
}

// send runs one request through the real handler stack (auth, path
// canonicalization, settings load) so the test exercises the same entry point
// the web API does.
func send(method, path, body, signed string, handler handleFunc, st *storage.Storage, server *settings.Server) *httptest.ResponseRecorder {
	req, err := http.NewRequest(method, path, strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set("X-Auth", signed)
	rec := httptest.NewRecorder()
	handle(handler, "", st, server).ServeHTTP(rec, req)
	return rec
}

// TestRetentionLockDeniesTheWholeNestedSubtree pins the contract for a lock
// that lasts until released: every write entry point rejects a path inside it
// — including a nested descendant — while reads keep working and the bytes on
// disk are untouched.
func TestRetentionLockDeniesTheWholeNestedSubtree(t *testing.T) {
	freezeClock(t, retentionNow)
	st, signed, userScope, _ := retentionFixture(t, retentionNow.Add(time.Hour), retentionPerm)
	s := &settings.Server{}
	defaultCache := diskcache.NewNoOp()

	post := func(path, body, query string) *httptest.ResponseRecorder {
		return send(http.MethodPost, path+query, body, signed, resourcePostHandler(defaultCache), st, s)
	}
	put := func(path, body string) *httptest.ResponseRecorder {
		return send(http.MethodPut, path, body, signed, resourcePutHandler, st, s)
	}
	del := func(path string) *httptest.ResponseRecorder {
		return send(http.MethodDelete, path, "", signed, resourceDeleteHandler(defaultCache), st, s)
	}
	patch := func(src, dst, action string) *httptest.ResponseRecorder {
		return send(http.MethodPatch, src+"?action="+action+"&destination="+dst, "", signed, resourcePatchHandler(defaultCache), st, s)
	}

	lockedFile := filepath.Join(userScope, "quarterly", "2026", "jan.xlsx")
	nestedDir := filepath.Join(userScope, "group", "locked", "deep")
	mtimeBefore := func() time.Time {
		info, err := os.Stat(lockedFile)
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}()

	t.Run("read inside the lock is unaffected", func(t *testing.T) {
		rec := send(http.MethodGet, "/quarterly/2026/jan.xlsx", "", signed, rawHandler, st, s)
		if rec.Code != http.StatusOK || rec.Body.String() != "original" {
			t.Fatalf("locked read = %d %q; want 200 with original bytes", rec.Code, rec.Body.String())
		}
		if info, err := os.Stat(lockedFile); err != nil || !info.ModTime().Equal(mtimeBefore) {
			t.Fatalf("a read changed the file's mtime or removed it: %v", err)
		}
	})

	t.Run("PUT overwrite of a nested file", func(t *testing.T) {
		if rec := put("/quarterly/2026/jan.xlsx", "changed"); rec.Code != http.StatusLocked {
			t.Fatalf("PUT = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, lockedFile); got != "original" {
			t.Fatalf("bytes changed under lock: %q", got)
		}
	})

	t.Run("POST override of an existing file", func(t *testing.T) {
		if rec := post("/quarterly/notes.txt", "changed", "?override=true"); rec.Code != http.StatusLocked {
			t.Fatalf("POST override = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, filepath.Join(userScope, "quarterly", "notes.txt")); got != "original" {
			t.Fatalf("bytes changed under lock: %q", got)
		}
	})

	t.Run("POST create inside the lock", func(t *testing.T) {
		if rec := post("/quarterly/2026/feb.xlsx", "new", ""); rec.Code != http.StatusLocked {
			t.Fatalf("POST create = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "quarterly", "2026", "feb.xlsx"))
	})

	t.Run("POST directory creation inside a nested lock", func(t *testing.T) {
		if rec := post("/group/locked/deep/newdir/", "", ""); rec.Code != http.StatusLocked {
			t.Fatalf("POST mkdir = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(nestedDir, "newdir"))
	})

	t.Run("rename within the lock", func(t *testing.T) {
		if rec := patch("/quarterly/notes.txt", "/quarterly/renamed.txt", "rename"); rec.Code != http.StatusLocked {
			t.Fatalf("rename = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "quarterly", "renamed.txt"))
	})

	t.Run("move a locked file out of the lock", func(t *testing.T) {
		if rec := patch("/quarterly/notes.txt", "/outside/notes.txt", "rename"); rec.Code != http.StatusLocked {
			t.Fatalf("move out = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "outside", "notes.txt"))
		if _, err := os.Stat(filepath.Join(userScope, "quarterly", "notes.txt")); err != nil {
			t.Fatal("locked file disappeared")
		}
	})

	t.Run("move an outside file into the lock", func(t *testing.T) {
		if rec := patch("/other/free.txt", "/quarterly/free.txt", "rename"); rec.Code != http.StatusLocked {
			t.Fatalf("move in = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "quarterly", "free.txt"))
	})

	t.Run("move the locked ancestor directory itself", func(t *testing.T) {
		if rec := patch("/quarterly", "/outside/quarterly", "rename"); rec.Code != http.StatusLocked {
			t.Fatalf("ancestor move = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		mustNotExist(t, filepath.Join(userScope, "outside", "quarterly"))
		if _, err := os.Stat(filepath.Join(userScope, "quarterly", "2026", "jan.xlsx")); err != nil {
			t.Fatal("locked subtree disappeared")
		}
	})

	t.Run("move a parent of a locked nested directory", func(t *testing.T) {
		// /group contains the locked /group/locked; moving /group would carry
		// the protected bytes with it.
		if rec := patch("/group", "/outside/group", "rename"); rec.Code != http.StatusLocked {
			t.Fatalf("parent move = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(nestedDir, "data.txt")); err != nil {
			t.Fatal("nested locked bytes disappeared")
		}
	})

	t.Run("delete a nested descendant", func(t *testing.T) {
		if rec := del("/quarterly/2026/jan.xlsx"); rec.Code != http.StatusLocked {
			t.Fatalf("delete = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(lockedFile); err != nil {
			t.Fatal("locked file was deleted")
		}
	})

	t.Run("delete the locked directory", func(t *testing.T) {
		if rec := del("/quarterly"); rec.Code != http.StatusLocked {
			t.Fatalf("delete dir = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(lockedFile); err != nil {
			t.Fatal("locked subtree was deleted")
		}
	})

	t.Run("delete the ancestor of a nested lock", func(t *testing.T) {
		if rec := del("/group"); rec.Code != http.StatusLocked {
			t.Fatalf("delete ancestor = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(nestedDir, "data.txt")); err != nil {
			t.Fatal("nested locked bytes were deleted")
		}
	})

	t.Run("writes outside the lock still work", func(t *testing.T) {
		if rec := put("/other/free.txt", "updated"); rec.Code != http.StatusOK {
			t.Fatalf("unlocked PUT = %d; want 200 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, filepath.Join(userScope, "other", "free.txt")); got != "updated" {
			t.Fatalf("unlocked write did not land: %q", got)
		}
		if rec := del("/other/free.txt"); rec.Code != http.StatusNoContent {
			t.Fatalf("unlocked delete = %d; want 204 (body %q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("alias path cannot bypass the lock", func(t *testing.T) {
		// /alias resolves to /quarterly on disk. Both write entry points must
		// reject it despite the spelling not matching the locked path.
		if rec := put("/alias/notes.txt", "aliased"); rec.Code != http.StatusLocked {
			t.Fatalf("alias PUT = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if got := mustRead(t, filepath.Join(userScope, "quarterly", "notes.txt")); got != "original" {
			t.Fatalf("alias write changed locked bytes: %q", got)
		}
		if rec := del("/alias/2026/jan.xlsx"); rec.Code != http.StatusLocked {
			t.Fatalf("alias delete = %d; want 423 (body %q)", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(lockedFile); err != nil {
			t.Fatal("alias delete removed locked bytes")
		}
	})
}
