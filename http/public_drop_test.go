package fbhttp

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
	"github.com/spf13/afero"
)

// dropTestEnv is a storage plus the on-disk shared directory a drop-off link
// points at. The single user is rooted at scope and carries a symlink
// confining ScopedFs, exactly as in production.
type dropTestEnv struct {
	st     *storage.Storage
	scope  string
	shared string
}

func newDropTestEnv(t *testing.T, link *share.Link) *dropTestEnv {
	t.Helper()

	scope := t.TempDir()
	shared := filepath.Join(scope, "inbox")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	// A private file already present in the drop directory: visitors must
	// never be able to read, list, overwrite or delete it.
	if err := os.WriteFile(filepath.Join(shared, "private.txt"), []byte("organizer-only"), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}

	if link.Path == "" {
		link.Path = "/inbox"
	}
	if link.Hash == "" {
		link.Hash = "drop"
	}
	link.UserID = 1
	if err := st.Share.Save(link); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}
	if err := st.Users.Save(&users.User{
		Username: "organizer",
		Password: "pw",
		Perm:     users.Permissions{Share: true, Download: true, Create: true},
	}); err != nil {
		t.Fatalf("failed to save user: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: []byte("key")}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    files.NewScopedFs(afero.NewOsFs(), scope),
	}
	return &dropTestEnv{st: st, scope: scope, shared: shared}
}

func dropRequest(t *testing.T, method, urlPath, fileName string, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, urlPath, strings.NewReader(body))
	if err != nil {
		t.Fatalf("failed to construct request: %v", err)
	}
	if fileName != "" {
		req.Header.Set("X-File-Name", fileName)
	}
	return req
}

// TestDropUploadTwoAnonymousVisitors is the acceptance scenario: two visitors
// holding only the link (no account) each upload files, and the organizer's
// private file stays invisible and untouched.
func TestDropUploadTwoAnonymousVisitors(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	for i, name := range []string{"alice.txt", "bob.txt"} {
		req := dropRequest(t, http.MethodPost, "drop", name, fmt.Sprintf("visitor-%d", i+1))
		rec := httptest.NewRecorder()
		handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("visitor %d upload failed: status=%d body=%q", i+1, rec.Code, rec.Body.String())
		}
	}

	entries, err := os.ReadDir(env.shared)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the pre-existing private file plus the two uploads.
	if len(entries) != 3 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected 3 entries in drop dir, got %d: %v", len(entries), names)
	}

	for _, tc := range []struct{ name, want string }{
		{"alice.txt", "visitor-1"},
		{"bob.txt", "visitor-2"},
	} {
		got, err := os.ReadFile(filepath.Join(env.shared, tc.name))
		if err != nil {
			t.Fatalf("upload %s missing on disk: %v", tc.name, err)
		}
		if string(got) != tc.want {
			t.Fatalf("upload %s content = %q, want %q", tc.name, string(got), tc.want)
		}
	}

	// The organizer's private file is unchanged and unreadable through the
	// link (see TestDropRejectsReadRoutes for the route-level check).
	got, err := os.ReadFile(filepath.Join(env.shared, "private.txt"))
	if err != nil {
		t.Fatalf("private file disappeared: %v", err)
	}
	if string(got) != "organizer-only" {
		t.Fatalf("private file was modified: %q", string(got))
	}
}

// TestDropSameNameConflictIsDeterministic covers sequential and concurrent
// same-name submissions: exactly one file with that name must exist, exactly
// one request wins, and every loser gets 409.
func TestDropSameNameConflictIsDeterministic(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	// Sequential: the second submission is rejected, not overwriting.
	first := dropRequest(t, http.MethodPost, "drop", "same.txt", "first")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, first)
	if rec.Code != http.StatusOK {
		t.Fatalf("first upload failed: status=%d body=%q", rec.Code, rec.Body.String())
	}

	second := dropRequest(t, http.MethodPost, "drop", "same.txt", "second")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, second)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate name, got %d body=%q", rec.Code, rec.Body.String())
	}

	got, err := os.ReadFile(filepath.Join(env.shared, "same.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "first" {
		t.Fatalf("existing file was overwritten: content=%q", string(got))
	}

	// Concurrent: N goroutines race on one fresh name; exactly one 200, the
	// rest 409, and exactly one file survives with complete content.
	const n = 16
	var wg sync.WaitGroup
	statuses := make([]int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req := dropRequest(t, http.MethodPost, "drop", "race.txt", fmt.Sprintf("racer-%d", i))
			rr := httptest.NewRecorder()
			handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rr, req)
			statuses[i] = rr.Code
		}(i)
	}
	close(start)
	wg.Wait()

	var ok, conflict int
	for _, s := range statuses {
		switch s {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("unexpected status %d in race", s)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatalf("race not deterministic: winners=%d conflicts=%d", ok, conflict)
	}

	matches, err := filepath.Glob(filepath.Join(env.shared, "race.txt*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one race.txt on disk, got %v", matches)
	}
	info, err := os.Stat(filepath.Join(env.shared, "race.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 {
		t.Fatalf("winning upload is empty/partial")
	}
}

// TestDropRejectsReadRoutes proves the link cannot be used to list or read:
// the read-oriented public handlers refuse a DropOnly hash, and only POST is
// wired on the drop route.
func TestDropRejectsReadRoutes(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	cases := map[string]struct {
		handler handleFunc
		path    string
	}{
		"share listing via share handler": {publicShareHandler, "drop/"},
		"private file via share handler":  {publicShareHandler, "drop/private.txt"},
		"private file via dl handler":     {publicDlHandler, "drop/private.txt"},
		"folder archive via dl handler":   {publicDlHandler, "drop/"},
	}
	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = tc.path })
			rec := httptest.NewRecorder()
			handle(tc.handler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("VULNERABLE: drop link granted read access via %s: body=%q", name, rec.Body.String())
			}
		})
	}

	// The info endpoint must not disclose any directory contents either.
	req := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "drop" })
	rec := httptest.NewRecorder()
	handle(publicDropInfoHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("info request failed: status=%d body=%q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, secret := range []string{"private.txt", "organizer-only", "alice.txt"} {
		if strings.Contains(body, secret) {
			t.Fatalf("info response leaks %q: %s", secret, body)
		}
	}
}

// TestDropExtensionAndSizeLimits exercises the creator-configured constraints.
func TestDropExtensionAndSizeLimits(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{
		DropOnly:        true,
		MaxFileSize:     5,
		AllowExtensions: []string{".pdf", ".png"},
	})

	// Disallowed suffix.
	req := dropRequest(t, http.MethodPost, "drop", "notes.txt", "hello")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed extension, got %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(env.shared, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected upload left a file behind")
	}

	// Allowed suffix, but too large (Content-Length known up front).
	req = dropRequest(t, http.MethodPost, "drop", "big.pdf", "123456")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized upload, got %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(env.shared, "big.pdf")); !os.IsNotExist(err) {
		t.Fatalf("oversized upload left a half-file behind")
	}

	// Allowed suffix within the limit.
	req = dropRequest(t, http.MethodPost, "drop", "ok.PDF", "1234")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid upload failed: status=%d body=%q", rec.Code, rec.Body.String())
	}
}

// TestDropTruncatedUploadLeavesNoFile simulates a client abort mid-stream:
// the declared length exceeds the bytes delivered, so the partial file must be
// removed.
func TestDropTruncatedUploadLeavesNoFile(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	req, _ := http.NewRequest(http.MethodPost, "drop", io.LimitReader(strings.NewReader("short"), 3))
	req.Header.Set("X-File-Name", "truncated.bin")
	req.ContentLength = 100 // declared 100, only 3 delivered
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for truncated upload, got %d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(env.shared, "truncated.bin")); !os.IsNotExist(err) {
		t.Fatalf("truncated upload left a half-file behind")
	}
}

// TestDropRejectsPathEscape attempts to break out of the shared directory with
// traversal, encoded separators and absolute names. Nothing must be created
// outside the drop folder.
func TestDropRejectsPathEscape(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	escapeNames := []string{
		"../escape.txt",
		"../../etc/passwd",
		"sub/dir.txt",
		"/etc/passwd",
		"..",
		".",
		"",
	}
	for _, name := range escapeNames {
		name := name
		t.Run("name="+name, func(t *testing.T) {
			req := dropRequest(t, http.MethodPost, "drop", name, "x")
			rec := httptest.NewRecorder()
			handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("VULNERABLE: accepted dangerous name %q", name)
			}
		})
	}

	// A backslash is a legal POSIX filename character, but must not allow
	// traversal on any host: it is rejected outright.
	req := dropRequest(t, http.MethodPost, "drop", `..\escape.txt`, "x")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("VULNERABLE: accepted backslash traversal name")
	}

	// Only the pre-existing private file remains in the folder.
	entries, err := os.ReadDir(env.shared)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "private.txt" {
		t.Fatalf("drop folder contains unexpected entries after escape attempts")
	}
	// Nothing landed in the scope root either.
	rootEntries, err := os.ReadDir(env.scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rootEntries {
		if e.Name() != "inbox" {
			t.Fatalf("file escaped the drop directory: %s", e.Name())
		}
	}
}

// TestDropSymlinkEscape mirrors the ScopedFs guarantees: a dangling symlink in
// the drop folder pointing outside it must not be dereferenced by an upload.
func TestDropSymlinkEscape(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	outsideTarget := filepath.Join(env.scope, "created-via-link.txt")
	if err := os.Symlink(outsideTarget, filepath.Join(env.shared, "evil")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	req := dropRequest(t, http.MethodPost, "drop", "evil", "escaped")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("VULNERABLE: upload followed an escaping symlink, body=%q", rec.Body.String())
	}
	if _, err := os.Stat(outsideTarget); err == nil {
		t.Fatalf("VULNERABLE: file created outside the drop directory at %s", outsideTarget)
	}
}

// TestDropRevocationAndExpiry: deleting the link takes effect immediately, and
// an expired link is rejected (the storage layer deletes it on lookup).
func TestDropRevocationAndExpiry(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	// Revocation.
	if err := env.st.Share.Delete("drop"); err != nil {
		t.Fatal(err)
	}
	req := dropRequest(t, http.MethodPost, "drop", "late.txt", "x")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after revocation, got %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(env.shared, "late.txt")); err == nil {
		t.Fatalf("upload succeeded through a revoked link")
	}

	// Expiry.
	expiredEnv := newDropTestEnv(t, &share.Link{
		Hash:   "old",
		Expire: time.Now().Add(-time.Minute).Unix(),
	})
	req = dropRequest(t, http.MethodPost, "old", "late2.txt", "x")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", expiredEnv.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for expired link, got %d", rec.Code)
	}
}

// TestDropPasswordProtected: a password-protected link requires the share
// password (or the bypass token) before an upload is accepted.
func TestDropPasswordProtected(t *testing.T) {
	t.Parallel()
	const passwordBcrypt = "$2y$10$TFAmdCbyd/mEZDe5fUeZJu.MaJQXRTwdqb/IQV.eTn6dWrF58gCSe"
	env := newDropTestEnv(t, &share.Link{
		Hash:         "secure",
		DropOnly:     true,
		PasswordHash: passwordBcrypt,
		Token:        "tok",
	})

	// No credentials.
	req := dropRequest(t, http.MethodPost, "secure", "f.txt", "x")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without password, got %d", rec.Code)
	}

	// Wrong password.
	req = dropRequest(t, http.MethodPost, "secure", "f.txt", "x")
	req.Header.Set("X-SHARE-PASSWORD", "nope")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong password, got %d", rec.Code)
	}

	// Correct password.
	req = dropRequest(t, http.MethodPost, "secure", "f.txt", "x")
	req.Header.Set("X-SHARE-PASSWORD", "password")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with correct password, got %d body=%q", rec.Code, rec.Body.String())
	}
}

// TestDropInfoExposesConstraints checks the info payload the upload page
// relies on, including case-insensitive normalized extension storage.
func TestDropInfoExposesConstraints(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{
		Hash:            "meta",
		DropOnly:        true,
		MaxFileSize:     1024,
		AllowExtensions: []string{".pdf"},
	})

	req := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "meta" })
	rec := httptest.NewRecorder()
	handle(publicDropInfoHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("info failed: status=%d body=%q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"maxFileSize":1024`) || !strings.Contains(body, ".pdf") {
		t.Fatalf("info payload missing constraints: %s", body)
	}
	if strings.Contains(body, "private") {
		t.Fatalf("info payload leaks directory contents: %s", body)
	}
}

// TestDropRegularShareHashRejectedOnDropRoute: a read/share hash must not work
// as an upload endpoint.
func TestDropRegularShareHashRejectedOnDropRoute(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{Hash: "read", DropOnly: false})

	req := dropRequest(t, http.MethodPost, "read", "x.txt", "x")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 using a regular share on the drop route, got %d", rec.Code)
	}
}

// TestSanitizeDropName covers the filename validator directly.
func TestSanitizeDropName(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"report.pdf":      true,
		" report 2 .pdf ": true,
		"../evil":         false,
		"a/b":             false,
		"/abs":            false,
		"..":              false,
		".":               false,
		"":                false,
		"plain name.txt":  true,
	}
	for raw, ok := range cases {
		got, status, err := sanitizeDropName(raw)
		if ok {
			if err != nil || status != 0 || got == "" {
				t.Errorf("expected %q accepted, got err=%v status=%d", raw, err, status)
			}
		} else if err == nil {
			t.Errorf("expected %q rejected", raw)
		}
	}

	if _, _, err := sanitizeDropName(strings.Repeat("a", 256) + ".txt"); err == nil {
		t.Fatalf("256-byte name must be rejected")
	}
	if _, _, err := sanitizeDropName(strings.Repeat("a", 250) + ".txt"); err != nil {
		t.Fatalf("254-byte name must be accepted: %v", err)
	}
}

// TestNormalizeAllowExtensions covers creation-time suffix canonicalization.
func TestNormalizeAllowExtensions(t *testing.T) {
	t.Parallel()

	out, status, err := normalizeAllowExtensions(true, []string{"PDF", ".png", "pdf", " .JPG "})
	if err != nil || status != 0 {
		t.Fatalf("unexpected error: %v status=%d", err, status)
	}
	want := []string{".pdf", ".png", ".jpg"}
	if strings.Join(out, ",") != strings.Join(want, ",") {
		t.Fatalf("normalized = %v, want %v", out, want)
	}

	if _, _, err := normalizeAllowExtensions(false, []string{".pdf"}); err == nil {
		t.Fatalf("extensions on a regular share must be rejected")
	}
	if _, _, err := normalizeAllowExtensions(true, []string{"a/b"}); err == nil {
		t.Fatalf("separator in extension must be rejected")
	}
}

// Ensure an empty body still produces a valid (zero-byte) upload and that the
// response reports the persisted name and size.
func TestDropEmptyFileUpload(t *testing.T) {
	t.Parallel()
	env := newDropTestEnv(t, &share.Link{DropOnly: true})

	req := dropRequest(t, http.MethodPost, "drop", "empty.txt", "")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", env.st, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty upload failed: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"size":0`)) {
		t.Fatalf("response should report size 0: %s", rec.Body.String())
	}
	info, err := os.Stat(filepath.Join(env.shared, "empty.txt"))
	if err != nil {
		t.Fatalf("empty file not persisted: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("expected zero-byte file, got %d", info.Size())
	}
}

// TestDropRespectsOwnerRules: a deny rule on the owner's scope must block an
// upload through the drop-off link just as it would an authenticated upload.
func TestDropRespectsOwnerRules(t *testing.T) {
	t.Parallel()

	scope := t.TempDir()
	shared := filepath.Join(scope, "inbox")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := st.Share.Save(&share.Link{Hash: "ruled", UserID: 1, Path: "/inbox", DropOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.Users.Save(&users.User{
		Username: "organizer",
		Password: "pw",
		Perm:     users.Permissions{Share: true, Download: true},
		Rules: []rules.Rule{
			{Allow: false, Path: "/inbox/forbidden.txt"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: []byte("key")}); err != nil {
		t.Fatal(err)
	}
	st.Users = &customFSUser{
		Store: st.Users,
		fs:    files.NewScopedFs(afero.NewOsFs(), scope),
	}

	blocked := dropRequest(t, http.MethodPost, "ruled", "forbidden.txt", "x")
	rec := httptest.NewRecorder()
	handle(publicDropUploadHandler, "", st, &settings.Server{}).ServeHTTP(rec, blocked)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 from owner deny rule, got %d", rec.Code)
	}

	allowed := dropRequest(t, http.MethodPost, "ruled", "allowed.txt", "x")
	rec = httptest.NewRecorder()
	handle(publicDropUploadHandler, "", st, &settings.Server{}).ServeHTTP(rec, allowed)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a path the rules allow, got %d body=%q", rec.Code, rec.Body.String())
	}
}
