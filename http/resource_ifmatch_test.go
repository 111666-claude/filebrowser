package fbhttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

// ifMatchHookStorage returns a scoped storage whose settings log every
// delete/rename hook event (one "$TRIGGER" line per event) to logPath, so
// tests can assert that a rejected precondition fires no hooks at all and a
// successful operation fires exactly its own before/after pair.
func ifMatchHookStorage(t *testing.T, userScope string, perm users.Permissions, key, logPath []byte) *storage.Storage {
	t.Helper()
	st := scopedUserStorage(t, userScope, perm, key)
	if len(logPath) == 0 {
		return st
	}

	logCmd := `echo "$TRIGGER" >> ` + string(logPath)
	if err := st.Settings.Save(&settings.Settings{
		Key:   key,
		Shell: []string{"/bin/sh", "-c"},
		Commands: map[string][]string{
			"before_delete": {logCmd},
			"after_delete":  {logCmd},
			"before_rename": {logCmd},
			"after_rename":  {logCmd},
		},
	}); err != nil {
		t.Fatalf("failed to save hook settings: %v", err)
	}
	return st
}

func hookEvents(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("failed to read hook log: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

// getETag GETs path through the resource handler and returns its ETag header.
func getETag(t *testing.T, st *storage.Storage, server *settings.Server, signed, path string) (string, int) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, path, http.NoBody)
	req.Header.Set("X-Auth", signed)
	rec := httptest.NewRecorder()
	handle(resourceGetHandler, "", st, server).ServeHTTP(rec, req)
	return rec.Header().Get("ETag"), rec.Code
}

func doIfMatch(t *testing.T, handler http.Handler, method, target, ifMatch, signed string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest(method, target, body)
	req.Header.Set("X-Auth", signed)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func writeScopeFile(t *testing.T, userScope, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(userScope, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readScopeFile(t *testing.T, userScope, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(userScope, name))
	if err != nil {
		t.Fatalf("expected %s to exist: %v", name, err)
	}
	return string(data)
}

// Two editors read the same file; one replaces it externally (twice); the
// other's stale page must not be able to delete the new content.
func TestResourceIfMatchDeleteAfterExternalReplacements(t *testing.T) {
	userScope := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "hooks.log")
	writeScopeFile(t, userScope, "file.txt", "v1")

	key := []byte("test-signing-key")
	perm := users.Permissions{Delete: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, []byte(logPath))
	signed := signToken(t, perm, key)
	server := &settings.Server{EnableExec: true}
	deleteHandler := handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server)

	etag1, code := getETag(t, st, server, signed, "/file.txt")
	if code != http.StatusOK || etag1 == "" {
		t.Fatalf("expected GET to return an ETag, got status=%d etag=%q", code, etag1)
	}

	// First external replacement: the stale tag must be rejected without
	// touching the file or firing hooks.
	writeScopeFile(t, userScope, "file.txt", "v2 replaced externally")
	rec := doIfMatch(t, deleteHandler, http.MethodDelete, "/file.txt", etag1, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for stale If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "v2 replaced externally" {
		t.Fatalf("rejected delete modified the file: %q", got)
	}
	if events := hookEvents(t, logPath); len(events) != 0 {
		t.Fatalf("rejected delete fired hooks: %v", events)
	}

	etag2, _ := getETag(t, st, server, signed, "/file.txt")
	if etag2 == etag1 {
		t.Fatal("expected ETag to change after external replacement")
	}

	// Second external replacement: the tag captured after the first
	// replacement is now stale as well.
	writeScopeFile(t, userScope, "file.txt", "v3")
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/file.txt", etag2, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for second stale If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "v3" {
		t.Fatalf("rejected delete modified the file: %q", got)
	}

	// A fresh tag deletes, firing exactly the delete hooks.
	etag3, _ := getETag(t, st, server, signed, "/file.txt")
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/file.txt", etag3, signed, http.NoBody)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for matching If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(userScope, "file.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected file to be deleted, stat err=%v", err)
	}
	if events := hookEvents(t, logPath); len(events) != 2 || events[0] != "before_delete" || events[1] != "after_delete" {
		t.Fatalf("expected exactly the delete hook pair, got %v", events)
	}

	// Legacy clients (no If-Match) keep the original semantics.
	writeScopeFile(t, userScope, "file.txt", "v4")
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/file.txt", "", signed, http.NoBody)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for unconditional delete, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// A stale page must not be able to move a file that was replaced since the
// page loaded.
func TestResourceIfMatchMoveAfterExternalReplacement(t *testing.T) {
	userScope := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "hooks.log")
	writeScopeFile(t, userScope, "file.txt", "move-v1")

	key := []byte("test-signing-key")
	perm := users.Permissions{Rename: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, []byte(logPath))
	signed := signToken(t, perm, key)
	server := &settings.Server{EnableExec: true}
	patchHandler := handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, server)

	etag1, _ := getETag(t, st, server, signed, "/file.txt")

	writeScopeFile(t, userScope, "file.txt", "move-v2 replaced externally")
	rec := doIfMatch(t, patchHandler, http.MethodPatch, "/file.txt?action=rename&destination=/moved.txt", etag1, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for stale If-Match move, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "move-v2 replaced externally" {
		t.Fatalf("rejected move touched the source: %q", got)
	}
	if _, err := os.Stat(filepath.Join(userScope, "moved.txt")); !os.IsNotExist(err) {
		t.Fatal("rejected move created the destination")
	}
	if events := hookEvents(t, logPath); len(events) != 0 {
		t.Fatalf("rejected move fired hooks: %v", events)
	}

	etag2, _ := getETag(t, st, server, signed, "/file.txt")
	rec = doIfMatch(t, patchHandler, http.MethodPatch, "/file.txt?action=rename&destination=/moved.txt", etag2, signed, http.NoBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching If-Match move, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "moved.txt"); got != "move-v2 replaced externally" {
		t.Fatalf("moved content mismatch: %q", got)
	}
	if events := hookEvents(t, logPath); len(events) != 2 || events[0] != "before_rename" || events[1] != "after_rename" {
		t.Fatalf("expected exactly the rename hook pair, got %v", events)
	}
}

// A directory whose listing was previewed must not be recursively deleted
// once a new child has appeared behind the client's back.
func TestResourceIfMatchDirectoryRejectsAfterChildAdded(t *testing.T) {
	userScope := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "hooks.log")
	if err := os.MkdirAll(filepath.Join(userScope, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeScopeFile(t, userScope, "dir/a.txt", "old child")

	key := []byte("test-signing-key")
	perm := users.Permissions{Delete: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, []byte(logPath))
	signed := signToken(t, perm, key)
	server := &settings.Server{EnableExec: true}
	deleteHandler := handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server)

	etag1, code := getETag(t, st, server, signed, "/dir/")
	if code != http.StatusOK || etag1 == "" {
		t.Fatalf("expected directory GET to return an ETag, got status=%d etag=%q", code, etag1)
	}

	// A new child arrives after the preview; the recursive delete must be
	// refused rather than silently removing the new file.
	writeScopeFile(t, userScope, "dir/new.txt", "new child")
	rec := doIfMatch(t, deleteHandler, http.MethodDelete, "/dir/", etag1, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for stale directory If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "dir/new.txt"); got != "new child" {
		t.Fatalf("rejected delete removed the new child: %q", got)
	}
	if got := readScopeFile(t, userScope, "dir/a.txt"); got != "old child" {
		t.Fatalf("rejected delete removed the old child: %q", got)
	}
	if events := hookEvents(t, logPath); len(events) != 0 {
		t.Fatalf("rejected directory delete fired hooks: %v", events)
	}

	etag2, _ := getETag(t, st, server, signed, "/dir/")
	if etag2 == etag1 {
		t.Fatal("expected directory ETag to change after a child was added")
	}
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/dir/", etag2, signed, http.NoBody)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for matching directory If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(userScope, "dir")); !os.IsNotExist(err) {
		t.Fatalf("expected directory to be deleted, stat err=%v", err)
	}
}

// A symlink used as a path alias must not bypass the comparison: the tag is
// evaluated against the file the path currently resolves to, not the entry
// the client happened to preview.
func TestResourceIfMatchSymlinkAliasCannotBypass(t *testing.T) {
	userScope := t.TempDir()
	realPath := filepath.Join(userScope, "real.txt")
	otherPath := filepath.Join(userScope, "other.txt")
	aliasPath := filepath.Join(userScope, "alias")

	// Same size and same timestamps: only the file identity distinguishes
	// the two files.
	sameTime := time.Unix(1600000000, 0)
	for _, p := range []string{realPath, otherPath} {
		if err := os.WriteFile(p, []byte("DATA"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, sameTime, sameTime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(otherPath, aliasPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	key := []byte("test-signing-key")
	perm := users.Permissions{Delete: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, nil)
	signed := signToken(t, perm, key)
	server := &settings.Server{}
	deleteHandler := handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server)

	realTag, _ := getETag(t, st, server, signed, "/real.txt")
	otherTag, _ := getETag(t, st, server, signed, "/alias")
	if realTag == "" || otherTag == "" {
		t.Fatalf("expected ETags for both paths, got real=%q alias=%q", realTag, otherTag)
	}
	if realTag == otherTag {
		t.Fatal("expected distinct ETags for distinct files with identical size and timestamps")
	}

	// Deleting through the alias with the tag of a *different* file must
	// fail, even though the alias itself is a valid path.
	rec := doIfMatch(t, deleteHandler, http.MethodDelete, "/alias", realTag, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for aliased If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(otherPath); err != nil {
		t.Fatal("rejected aliased delete removed the symlink target")
	}
	if _, err := os.Lstat(aliasPath); err != nil {
		t.Fatal("rejected aliased delete removed the symlink")
	}

	// Retargeting the alias invalidates the tag captured through it.
	if err := os.Remove(aliasPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPath, aliasPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/alias", otherTag, signed, http.NoBody)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 after alias retargeting, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(realPath); err != nil {
		t.Fatal("rejected aliased delete removed the retargeted file")
	}

	// The matching tag still works through the alias and removes only the
	// link, not its target.
	rec = doIfMatch(t, deleteHandler, http.MethodDelete, "/alias", realTag, signed, http.NoBody)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for matching aliased If-Match, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Lstat(aliasPath); !os.IsNotExist(err) {
		t.Fatal("expected the symlink to be deleted")
	}
	if got := readScopeFile(t, userScope, "real.txt"); got != "DATA" {
		t.Fatalf("deleting the symlink removed its target: %q", got)
	}
}

// Concurrent conditional MOVE and DELETE on the same file: exactly one may
// win, the loser gets an explicit conflict, the content ends up consistent
// with the winner, and only the winner's hooks fire.
func TestResourceIfMatchConcurrentMoveAndDelete(t *testing.T) {
	userScope := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "hooks.log")

	key := []byte("test-signing-key")
	perm := users.Permissions{Delete: true, Rename: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, []byte(logPath))
	signed := signToken(t, perm, key)
	server := &settings.Server{EnableExec: true}
	deleteHandler := handle(resourceDeleteHandler(diskcache.NewNoOp()), "", st, server)
	patchHandler := handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, server)

	for round := 0; round < 5; round++ {
		content := "race-content-" + strings.Repeat("x", round)
		writeScopeFile(t, userScope, "race.txt", content)
		etag, _ := getETag(t, st, server, signed, "/race.txt")

		var wg sync.WaitGroup
		codes := make([]int, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			rec := doIfMatch(t, deleteHandler, http.MethodDelete, "/race.txt", etag, signed, http.NoBody)
			codes[0] = rec.Code
		}()
		go func() {
			defer wg.Done()
			rec := doIfMatch(t, patchHandler, http.MethodPatch, "/race.txt?action=rename&destination=/moved.txt", etag, signed, http.NoBody)
			codes[1] = rec.Code
		}()
		wg.Wait()

		successes := 0
		for _, code := range codes {
			switch {
			case code == http.StatusNoContent || code == http.StatusOK:
				successes++
			case code == http.StatusPreconditionFailed || code == http.StatusNotFound:
				// The loser must see an explicit conflict, never succeed.
			default:
				t.Fatalf("round %d: unexpected status %d", round, code)
			}
		}
		if successes != 1 {
			t.Fatalf("round %d: expected exactly one winner, got statuses %v", round, codes)
		}

		// Content and state must match the winning operation.
		if _, err := os.Stat(filepath.Join(userScope, "race.txt")); !os.IsNotExist(err) {
			t.Fatalf("round %d: race.txt survived both operations (err=%v)", round, err)
		}
		won := "delete"
		if data, err := os.ReadFile(filepath.Join(userScope, "moved.txt")); err == nil {
			won = "rename"
			if string(data) != content {
				t.Fatalf("round %d: moved content mismatch: %q", round, string(data))
			}
			if err := os.Remove(filepath.Join(userScope, "moved.txt")); err != nil {
				t.Fatal(err)
			}
		}

		// Exactly the winner's before/after hook pair may have fired.
		events := hookEvents(t, logPath)
		if len(events) != 2*(round+1) {
			t.Fatalf("round %d: expected %d hook events, got %v", round, 2*(round+1), events)
		}
		if events[2*round] != "before_"+won || events[2*round+1] != "after_"+won {
			t.Fatalf("round %d: expected the %s hook pair, got %v", round, won, events[2*round:])
		}
	}
}

// Conditional writes: PUT and POST override honor If-Match, a non-existent
// target cannot match "*", and the ETag returned by a write is usable for the
// next conditional request.
func TestResourceIfMatchPutAndPostOverride(t *testing.T) {
	userScope := t.TempDir()
	writeScopeFile(t, userScope, "file.txt", "put-v1")

	key := []byte("test-signing-key")
	perm := users.Permissions{Create: true, Modify: true, Download: true}
	st := ifMatchHookStorage(t, userScope, perm, key, nil)
	signed := signToken(t, perm, key)
	server := &settings.Server{}
	putHandler := handle(resourcePutHandler, "", st, server)
	postHandler := handle(resourcePostHandler(diskcache.NewNoOp()), "", st, server)

	etag1, _ := getETag(t, st, server, signed, "/file.txt")

	writeScopeFile(t, userScope, "file.txt", "put-v2 replaced externally")
	rec := doIfMatch(t, putHandler, http.MethodPut, "/file.txt", etag1, signed, strings.NewReader("put-v3"))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for stale If-Match PUT, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "put-v2 replaced externally" {
		t.Fatalf("rejected PUT modified the file: %q", got)
	}

	etag2, _ := getETag(t, st, server, signed, "/file.txt")
	rec = doIfMatch(t, putHandler, http.MethodPut, "/file.txt", etag2, signed, strings.NewReader("put-v3"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching If-Match PUT, got %d body=%q", rec.Code, rec.Body.String())
	}
	etag3 := rec.Header().Get("ETag")
	if etag3 == "" || etag3 == etag2 {
		t.Fatalf("expected a fresh ETag on the PUT response, got %q", etag3)
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "put-v3" {
		t.Fatalf("PUT content mismatch: %q", got)
	}

	// The tag returned by the write authorizes the next conditional request.
	rec = doIfMatch(t, postHandler, http.MethodPost, "/file.txt?override=true", etag1, signed, strings.NewReader("post-v4"))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for stale If-Match POST override, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "put-v3" {
		t.Fatalf("rejected POST override modified the file: %q", got)
	}
	rec = doIfMatch(t, postHandler, http.MethodPost, "/file.txt?override=true", etag3, signed, strings.NewReader("post-v4"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching If-Match POST override, got %d body=%q", rec.Code, rec.Body.String())
	}
	if got := readScopeFile(t, userScope, "file.txt"); got != "post-v4" {
		t.Fatalf("POST override content mismatch: %q", got)
	}

	// "*" requires an existing resource.
	rec = doIfMatch(t, postHandler, http.MethodPost, "/newfile.txt", "*", signed, strings.NewReader("x"))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 for If-Match * on a missing file, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(userScope, "newfile.txt")); !os.IsNotExist(err) {
		t.Fatal("rejected POST created the file")
	}

	// Legacy clients keep unconditional writes.
	rec = doIfMatch(t, putHandler, http.MethodPut, "/file.txt", "", signed, strings.NewReader("legacy"))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for unconditional PUT, got %d body=%q", rec.Code, rec.Body.String())
	}
}
