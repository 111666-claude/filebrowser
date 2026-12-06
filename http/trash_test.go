package fbhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/trash"
	"github.com/filebrowser/filebrowser/v2/users"
)

// freezeTrashClock pins the clock the trash handlers use and returns a
// function to advance it.
func freezeTrashClock(t *testing.T, t0 time.Time) func(d time.Duration) {
	t.Helper()
	frozen := t0
	old := trashClock
	trashClock = func() time.Time { return frozen }
	t.Cleanup(func() { trashClock = old })
	return func(d time.Duration) { frozen = frozen.Add(d) }
}

func trashTestSetup(t *testing.T, perm users.Permissions) (st *storage.Storage, userScope string, key []byte) {
	t.Helper()
	userScope = filepath.Join(t.TempDir(), "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	key = []byte("test-signing-key")
	st = scopedUserStorage(t, userScope, perm, key)
	if err := st.Settings.Save(&settings.Settings{
		Key:      key,
		FileMode: settings.DefaultFileMode,
		DirMode:  settings.DefaultDirMode,
		Trash:    settings.TrashSettings{Enabled: true, RetentionDays: 7},
	}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	return st, userScope, key
}

func doRequest(t *testing.T, handler http.Handler, method, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest(method, target, http.NoBody)
	req.Header.Set("X-Auth", token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func trashList(t *testing.T, st *storage.Storage, token string) []*trash.Entry {
	t.Helper()
	rec := doRequest(t, handle(trashListHandler, "", st, &settings.Server{}), http.MethodGet, "/", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list status = %d, body=%q", rec.Code, rec.Body.String())
	}
	var entries []*trash.Entry
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("failed to decode trash list: %v", err)
	}
	return entries
}

// End-to-end: deleting a two-level directory moves it to the user's trash,
// the original path becomes inaccessible immediately, a same-name file
// created afterwards is never overwritten by the restore, and the deleted
// share link does not come back to life.
func TestTrashDeleteRestoreFlow(t *testing.T) {
	perm := users.Permissions{Create: true, Modify: true, Delete: true, Download: true, Share: true}
	st, userScope, key := trashTestSetup(t, perm)
	signed := signToken(t, perm, key)
	server := &settings.Server{}

	// Two-level directory tree: /projects/alpha/notes.txt.
	notesPath := filepath.Join(userScope, "projects", "alpha", "notes.txt")
	if err := os.MkdirAll(filepath.Dir(notesPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notesPath, []byte("original-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A share link exists for the file being deleted.
	if err := st.Share.Save(&share.Link{Hash: "deadbeef", Path: "/projects/alpha/notes.txt", UserID: 1}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	// DELETE moves the directory into the trash.
	rec := doRequest(t, handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server), http.MethodDelete, "/projects/alpha", signed)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body=%q", rec.Code, rec.Body.String())
	}

	// The original path is inaccessible right away...
	rec = doRequest(t, handle(resourceGetHandler, "", st, server), http.MethodGet, "/projects/alpha", signed)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get deleted path status = %d, want 404", rec.Code)
	}
	// ...on disk too.
	if _, err := os.Stat(filepath.Join(userScope, "projects", "alpha")); !os.IsNotExist(err) {
		t.Fatalf("deleted tree still on disk: %v", err)
	}

	// The share is gone with the delete.
	if _, err := st.Share.GetByHash("deadbeef"); err == nil {
		t.Fatal("share survived the delete")
	}

	// The trash is hidden from normal listings and direct access.
	rec = doRequest(t, handle(resourceGetHandler, "", st, server), http.MethodGet, "/", signed)
	if rec.Code != http.StatusOK {
		t.Fatalf("root listing status = %d", rec.Code)
	}
	if got := rec.Body.String(); json.Valid([]byte(got)) && containsName(got, trash.DirName) {
		t.Fatalf("trash directory leaked into root listing: %s", got)
	}
	rec = doRequest(t, handle(resourceGetHandler, "", st, server), http.MethodGet, "/"+trash.DirName, signed)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("direct trash access status = %d, want 403", rec.Code)
	}

	// The trash endpoint lists the entry with its original path.
	entries := trashList(t, st, signed)
	if len(entries) != 1 || entries[0].Path != "/projects/alpha" || !entries[0].IsDir {
		t.Fatalf("trash entries = %+v", entries)
	}
	id := entries[0].ID

	// A same-name file appears at the original location in the meantime.
	if err := os.MkdirAll(filepath.Join(userScope, "projects", "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notesPath, []byte("new-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Restore conflicts and must not overwrite the new file.
	rec = doRequest(t, handle(trashRestoreHandler, "", st, server), http.MethodPost, "/?id="+id, signed)
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore over existing path status = %d, want 409", rec.Code)
	}
	if data, err := os.ReadFile(notesPath); err != nil || string(data) != "new-bytes" {
		t.Fatalf("new file clobbered by restore: %q, %v", data, err)
	}
	if entries := trashList(t, st, signed); len(entries) != 1 {
		t.Fatalf("entry lost after conflicting restore: %+v", entries)
	}

	// Remove the obstacle (permanently, out of band) and restore for real.
	if err := os.RemoveAll(filepath.Join(userScope, "projects", "alpha")); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, handle(trashRestoreHandler, "", st, server), http.MethodPost, "/?id="+id, signed)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status = %d, body=%q", rec.Code, rec.Body.String())
	}

	// The final bytes at the original path are exactly the deleted ones.
	if data, err := os.ReadFile(notesPath); err != nil || string(data) != "original-bytes" {
		t.Fatalf("restored bytes = %q, %v; want original-bytes", data, err)
	}
	if entries := trashList(t, st, signed); len(entries) != 0 {
		t.Fatalf("trash not empty after restore: %+v", entries)
	}

	// The old share link did not revive with the restore.
	if _, err := st.Share.GetByHash("deadbeef"); err == nil {
		t.Fatal("share link revived by restore")
	}

	// Repeating the restore is a safe no-op, not an error.
	rec = doRequest(t, handle(trashRestoreHandler, "", st, server), http.MethodPost, "/?id="+id, signed)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("repeated restore status = %d, want 404", rec.Code)
	}
}

// Retention: with a frozen clock, entries past their retention are purged by
// the lazy cleanup and can no longer be restored.
func TestTrashExpiryWithFrozenClock(t *testing.T) {
	perm := users.Permissions{Create: true, Modify: true, Delete: true, Download: true}
	st, userScope, key := trashTestSetup(t, perm)
	signed := signToken(t, perm, key)
	server := &settings.Server{}

	advance := freezeTrashClock(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	if err := os.MkdirAll(filepath.Join(userScope, "projects", "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "projects", "alpha", "notes.txt"), []byte("original-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server), http.MethodDelete, "/projects/alpha", signed)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	entries := trashList(t, st, signed)
	if len(entries) != 1 {
		t.Fatalf("trash entries = %+v", entries)
	}
	id := entries[0].ID
	if want := 7 * 24 * time.Hour; entries[0].ExpiresAt.Sub(entries[0].DeletedAt) != want {
		t.Fatalf("retention = %v, want %v", entries[0].ExpiresAt.Sub(entries[0].DeletedAt), want)
	}

	// Eight days later the retention has elapsed.
	advance(8 * 24 * time.Hour)

	// Restoring the expired entry fails and purges it...
	rec = doRequest(t, handle(trashRestoreHandler, "", st, server), http.MethodPost, "/?id="+id, signed)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired restore status = %d, want 410", rec.Code)
	}
	// ...the cleanup is idempotent...
	if entries := trashList(t, st, signed); len(entries) != 0 {
		t.Fatalf("expired entry still listed: %+v", entries)
	}
	// ...and the purge reached the disk.
	if _, err := os.Stat(filepath.Join(userScope, trash.DirName, id)); !os.IsNotExist(err) {
		t.Fatalf("expired entry left on disk: %v", err)
	}
	// Nothing was restored.
	if _, err := os.Stat(filepath.Join(userScope, "projects", "alpha")); !os.IsNotExist(err) {
		t.Fatalf("expired entry restored anyway: %v", err)
	}
}

// Restore re-verifies permissions: a user who may delete but not create
// cannot restore.
func TestTrashRestoreRequiresCreatePermission(t *testing.T) {
	perm := users.Permissions{Delete: true, Download: true}
	st, userScope, key := trashTestSetup(t, perm)
	signed := signToken(t, perm, key)
	server := &settings.Server{}

	if err := os.WriteFile(filepath.Join(userScope, "notes.txt"), []byte("original-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server), http.MethodDelete, "/notes.txt", signed)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	entries := trashList(t, st, signed)
	if len(entries) != 1 {
		t.Fatalf("trash entries = %+v", entries)
	}

	rec = doRequest(t, handle(trashRestoreHandler, "", st, server), http.MethodPost, "/?id="+entries[0].ID, signed)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("restore without create permission status = %d, want 403", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(userScope, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("entry restored despite missing permission: %v", err)
	}
}

// When the admin has not enabled the trash, deletes stay permanent and the
// trash endpoints refuse to serve.
func TestTrashDisabledByDefault(t *testing.T) {
	perm := users.Permissions{Create: true, Delete: true, Download: true}
	userScope := filepath.Join(t.TempDir(), "user")
	if err := os.MkdirAll(userScope, 0o755); err != nil {
		t.Fatal(err)
	}
	key := []byte("test-signing-key")
	st := scopedUserStorage(t, userScope, perm, key)
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatal(err)
	}
	signed := signToken(t, perm, key)
	server := &settings.Server{}

	if err := os.WriteFile(filepath.Join(userScope, "notes.txt"), []byte("original-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server), http.MethodDelete, "/notes.txt", signed)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(userScope, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("file not permanently deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(userScope, trash.DirName)); !os.IsNotExist(err) {
		t.Fatalf("trash directory created while disabled: %v", err)
	}

	rec = doRequest(t, handle(trashListHandler, "", st, server), http.MethodGet, "/", signed)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("trash list while disabled status = %d, want 403", rec.Code)
	}
}

func containsName(listingJSON, name string) bool {
	var f struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(listingJSON), &f); err != nil {
		return false
	}
	for _, item := range f.Items {
		if item.Name == name {
			return true
		}
	}
	return false
}
