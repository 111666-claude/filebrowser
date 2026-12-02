package fbhttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// faultSearchFs is a fault-injection afero.Fs backed by an in-memory tree.
// Tests inject errors at specific paths or install blocking hooks to exercise
// the search handler's error and cancellation paths deterministically. It does
// not implement afero.Lstater, so afero.Walk uses the overridden Stat.
type faultSearchFs struct {
	afero.Fs

	mu       sync.Mutex
	statErr  map[string]error
	openErr  map[string]error
	statHook func(name string)
}

func newFaultSearchFs() *faultSearchFs {
	return &faultSearchFs{
		Fs:      afero.NewMemMapFs(),
		statErr: map[string]error{},
		openErr: map[string]error{},
	}
}

func (f *faultSearchFs) Stat(name string) (os.FileInfo, error) {
	f.mu.Lock()
	hook := f.statHook
	injected := f.statErr[name]
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	if injected != nil {
		return nil, injected
	}
	return f.Fs.Stat(name)
}

func (f *faultSearchFs) Open(name string) (afero.File, error) {
	f.mu.Lock()
	injected := f.openErr[name]
	f.mu.Unlock()
	if injected != nil {
		return nil, injected
	}
	return f.Fs.Open(name)
}

// newSearchTestStorage wires the same bolt storage + JWT harness used by the
// other HTTP tests, but injects the fault filesystem directly as the user's
// Fs (customFSUser with followExternal leaves cu.fs untouched).
func newSearchTestStorage(t *testing.T, fs afero.Fs, key []byte) *storage.Storage {
	t.Helper()

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := st.Users.Save(&users.User{Username: "u", Password: "pw"}); err != nil {
		t.Fatalf("failed to save user: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	st.Users = &customFSUser{Store: st.Users, fs: fs, followExternal: true}
	return st
}

func newSearchRequest(t *testing.T, targetPath, query string, key []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, targetPath, http.NoBody)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	q := req.URL.Query()
	q.Set("query", query)
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", signToken(t, users.Permissions{}, key))
	return req
}

func serveSearch(t *testing.T, st *storage.Storage, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handle(searchHandler, "", st, &settings.Server{}).ServeHTTP(rec, req)
	return rec
}

type searchResultFrame struct {
	Dir  bool   `json:"dir"`
	Path string `json:"path"`
}

type searchStreamErrorFrame struct {
	Error      string `json:"error"`
	Code       string `json:"code"`
	Incomplete bool   `json:"incomplete"`
}

// parseSearchStream splits the newline-delimited stream into result frames
// and at most one terminal error frame.
func parseSearchStream(t *testing.T, body string) ([]searchResultFrame, *searchStreamErrorFrame) {
	t.Helper()

	var results []searchResultFrame
	var errFrame *searchStreamErrorFrame
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			continue // heartbeat or trailing newline
		}
		var probe struct {
			Incomplete *bool `json:"incomplete"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Fatalf("stream line is not JSON (%q): %v", line, err)
		}
		if probe.Incomplete != nil {
			var frame searchStreamErrorFrame
			if err := json.Unmarshal([]byte(line), &frame); err != nil {
				t.Fatalf("invalid error frame %q: %v", line, err)
			}
			errFrame = &frame
			continue
		}
		var result searchResultFrame
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatalf("invalid result frame %q: %v", line, err)
		}
		results = append(results, result)
	}
	return results, errFrame
}

// TestSearchHTTPRootErrors verifies that a failure at request start — the
// search root being deleted or unreadable — is answered with the matching HTTP
// status instead of a 200 empty stream.
func TestSearchHTTPRootErrors(t *testing.T) {
	t.Parallel()

	key := []byte("search-root-error-key")

	t.Run("deleted root returns 404", func(t *testing.T) {
		t.Parallel()

		fs := newFaultSearchFs()
		fs.statErr["/deleted-dir"] = os.ErrNotExist
		st := newSearchTestStorage(t, fs, key)

		rec := serveSearch(t, st, newSearchRequest(t, "/deleted-dir", "anything", key))

		if rec.Code != http.StatusNotFound {
			t.Fatalf("want 404 for deleted root, got %d (body=%q)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "incomplete") {
			t.Fatalf("pre-stream error must be rendered as an HTTP error, not an in-band frame: %q",
				rec.Body.String())
		}
	})

	t.Run("unreadable root returns 403", func(t *testing.T) {
		t.Parallel()

		fs := newFaultSearchFs()
		fs.statErr["/locked-dir"] = os.ErrPermission
		st := newSearchTestStorage(t, fs, key)

		rec := serveSearch(t, st, newSearchRequest(t, "/locked-dir", "anything", key))

		if rec.Code != http.StatusForbidden {
			t.Fatalf("want 403 for unreadable root, got %d (body=%q)", rec.Code, rec.Body.String())
		}
	})
}

// TestSearchHTTPSubtreeErrorAfterResults verifies that once result frames have
// been streamed (200 committed), a mid-traversal filesystem failure ends the
// stream with a recognizable incomplete error frame and keeps the earlier
// results.
func TestSearchHTTPSubtreeErrorAfterResults(t *testing.T) {
	t.Parallel()

	key := []byte("search-subtree-error-key")
	fs := newFaultSearchFs()
	if err := fs.MkdirAll("/bad-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/aaa-match.txt", []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/bad-dir/secret-match.txt", []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The unreadable subtree fails while its entries are listed.
	fs.openErr["/bad-dir"] = os.ErrPermission

	st := newSearchTestStorage(t, fs, key)
	rec := serveSearch(t, st, newSearchRequest(t, "/", "match", key))

	if rec.Code != http.StatusOK {
		t.Fatalf("stream already started with 200; got status %d body=%q", rec.Code, rec.Body.String())
	}

	results, errFrame := parseSearchStream(t, rec.Body.String())
	if len(results) != 1 || results[0].Path != "aaa-match.txt" {
		t.Fatalf("earlier matching result must be preserved, got %+v (body=%q)", results, rec.Body.String())
	}
	if errFrame == nil {
		t.Fatalf("expected a terminal error frame reporting incompleteness, body=%q", rec.Body.String())
	}
	if !errFrame.Incomplete {
		t.Fatalf("error frame must mark the result set incomplete: %+v", errFrame)
	}
	if errFrame.Code != "permission_denied" {
		t.Fatalf("expected permission_denied code, got %q (frame=%+v)", errFrame.Code, errFrame)
	}
	if errFrame.Error == "" {
		t.Fatal("error frame must carry the underlying error message")
	}
	if strings.Contains(rec.Body.String(), "secret-match") {
		t.Fatalf("entries inside the failed subtree must not be streamed: %q", rec.Body.String())
	}
}

// TestSearchHTTPSubtreeErrorBeforeStreamReturnsStatus verifies that a traversal
// failure encountered before any frame is written still maps to an HTTP status
// rather than a fake empty 200.
func TestSearchHTTPSubtreeErrorBeforeStreamReturnsStatus(t *testing.T) {
	t.Parallel()

	key := []byte("search-subtree-early-key")
	fs := newFaultSearchFs()
	if err := fs.MkdirAll("/bad-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/bad-dir/secret-match.txt", []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs.openErr["/bad-dir"] = os.ErrPermission

	st := newSearchTestStorage(t, fs, key)
	// No matching entry exists before the failing directory (lexically the
	// bad subtree is the first root entry and its own name does not match).
	rec := serveSearch(t, st, newSearchRequest(t, "/", "match", key))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403 for early subtree permission failure, got %d (body=%q)",
			rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"incomplete"`) {
		t.Fatalf("uncommitted stream must use an HTTP error status, not an error frame: %q",
			rec.Body.String())
	}
}

// TestSearchHTTPZeroMatchesIsCleanSuccess proves a genuine no-match walk ends
// with 200 and an empty stream — no error frame, no fabricated entries.
func TestSearchHTTPZeroMatchesIsCleanSuccess(t *testing.T) {
	t.Parallel()

	key := []byte("search-zero-key")
	fs := newFaultSearchFs()
	if err := afero.WriteFile(fs, "/apple.txt", []byte("apple"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/banana.md", []byte("banana"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fs.MkdirAll("/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/sub/cherry.log", []byte("cherry"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newSearchTestStorage(t, fs, key)
	rec := serveSearch(t, st, newSearchRequest(t, "/", "zzz-no-such-term", key))

	if rec.Code != http.StatusOK {
		t.Fatalf("zero-match search must return 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	results, errFrame := parseSearchStream(t, rec.Body.String())
	if len(results) != 0 {
		t.Fatalf("zero-match search must stream no results, got %+v", results)
	}
	if errFrame != nil {
		t.Fatalf("zero-match search must not emit an error frame, got %+v", errFrame)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("zero-match stream should be empty (no heartbeat within the fast test), got %q",
			rec.Body.String())
	}
}

// TestSearchHTTPPathRulesStillApply ensures the error-handling rework did not
// change rule filtering: a disallowed subtree's matches are still excluded.
func TestSearchHTTPPathRulesStillApply(t *testing.T) {
	t.Parallel()

	key := []byte("search-rules-key")
	fs := newFaultSearchFs()
	if err := afero.WriteFile(fs, "/keep-match.txt", []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fs.MkdirAll("/secret-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/secret-dir/hidden-match.txt", []byte("hidden"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newSearchTestStorage(t, fs, key)
	current, err := st.Settings.Get()
	if err != nil {
		t.Fatal(err)
	}
	current.Rules = []rules.Rule{{Path: "/secret-dir", Allow: false}}
	if err := st.Settings.Save(current); err != nil {
		t.Fatal(err)
	}

	rec := serveSearch(t, st, newSearchRequest(t, "/", "match", key))
	if rec.Code != http.StatusOK {
		t.Fatalf("rule-filtered search must return 200, got %d body=%q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "keep-match.txt") {
		t.Fatalf("allowed match must be streamed, body=%q", body)
	}
	if strings.Contains(body, "hidden-match") || strings.Contains(body, "secret-dir") {
		t.Fatalf("rule-denied subtree must be filtered from search results, body=%q", body)
	}
}

// TestSearchHTTPRealFilesystemUnreadableSubtree exercises the production
// on-disk ScopedFs path with a mode-000 subdirectory (the fault-injection
// tests cover the same classification deterministically; this confirms real
// OS permission errors traverse the ScopedFs guard and are classified).
func TestSearchHTTPRealFilesystemUnreadableSubtree(t *testing.T) {
	// The permission precondition only holds for an unprivileged user; root
	// bypasses directory permission bits.
	if os.Geteuid() == 0 {
		t.Skip("running as root; chmod 000 does not deny directory reads")
	}
	t.Parallel()

	root := t.TempDir()
	userScope := filepath.Join(root, "user")
	noRead := filepath.Join(userScope, "no-read")
	if err := os.MkdirAll(noRead, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userScope, "aaa-match.txt"), []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noRead, "secret-match.txt"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noRead, 0o000); err != nil {
		t.Fatal(err)
	}
	// Restore permissions before t.TempDir's recursive cleanup runs (cleanup
	// funcs execute LIFO, so this one runs first).
	t.Cleanup(func() { _ = os.Chmod(noRead, 0o755) })

	key := []byte("search-realfs-perm-key")
	st := scopedUserStorage(t, userScope, users.Permissions{}, key)

	rec := serveSearch(t, st, newSearchRequest(t, "/", "match", key))
	if rec.Code != http.StatusOK {
		t.Fatalf("stream should be 200 after an earlier result; got %d body=%q", rec.Code, rec.Body.String())
	}

	results, errFrame := parseSearchStream(t, rec.Body.String())
	if len(results) != 1 || results[0].Path != "aaa-match.txt" {
		t.Fatalf("expected only the pre-error match, got %+v body=%q", results, rec.Body.String())
	}
	if errFrame == nil || !errFrame.Incomplete || errFrame.Code != "permission_denied" {
		t.Fatalf("expected permission_denied incomplete frame, got %+v body=%q", errFrame, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-match") {
		t.Fatalf("unreadable subtree contents must not leak into the stream: %q", rec.Body.String())
	}
}

// TestSearchHTTPCancellationUnwinds verifies that aborting the request context
// while the fault filesystem is stuck inside a root stat lets the handler
// return promptly, emits no error/incomplete frame, and leaves no goroutine
// hanging.
func TestSearchHTTPCancellationUnwinds(t *testing.T) {
	t.Parallel()

	key := []byte("search-cancel-key")
	fs := newFaultSearchFs()
	if err := afero.WriteFile(fs, "/aaa-match.txt", []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fs.statHook = func(name string) {
		if name != "/" {
			return
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // block the walk until the test cancels the request
	}

	st := newSearchTestStorage(t, fs, key)
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := newSearchRequest(t, "/", "match", key).WithContext(reqCtx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		handle(searchHandler, "", st, &settings.Server{}).ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("fault-injected root stat was never reached")
	}

	cancel() // simulate the client aborting the fetch
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("search handler did not return after client cancellation (goroutine leak/deadlock)")
	}

	body := rec.Body.String()
	if strings.Contains(body, `"incomplete"`) || strings.Contains(body, `"error"`) {
		t.Fatalf("canceled search must not emit a terminal error frame, body=%q", body)
	}
	if strings.Contains(body, "aaa-match") {
		t.Fatalf("no result may be streamed while the root walk is blocked, body=%q", body)
	}
}
