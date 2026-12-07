package fbhttp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/afero"
	"testing/fstest"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/search"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// shareSearchPasswordBcrypt is a bcrypt hash of "password" (same fixture
// value used by public_test.go).
const shareSearchPasswordBcrypt = "$2y$10$TFAmdCbyd/mEZDe5fUeZJu.MaJQXRTwdqb/IQV.eTn6dWrF58gCSe"

// shareSearchEnv is the two-trees fixture used by the share-search HTTP
// tests. "scope/shared" is the shared directory (link hash hdir, path
// /shared); "scope/outside" is the sibling tree reached only through the
// escaping symlink shared/link-out -> ../outside.
type shareSearchEnv struct {
	store  *storage.Storage
	scope  string
	shared string
}

func newShareSearchEnv(t *testing.T, mutate func(*share.Link)) *shareSearchEnv {
	t.Helper()

	scope := t.TempDir()
	shared := filepath.Join(scope, "shared")
	outside := filepath.Join(scope, "outside")

	mustTestMkdir(t, filepath.Join(shared, "reports"))
	mustTestMkdir(t, filepath.Join(outside, "deep"))
	mustTestWrite(t, filepath.Join(shared, "reports", "q1-report.txt"), "q1 report")
	mustTestWrite(t, filepath.Join(shared, "reports", "annual-report.md"), "annual report")
	mustTestWrite(t, filepath.Join(shared, "alpha-report.log"), "alpha report")
	mustTestWrite(t, filepath.Join(shared, "notes.txt"), "plain notes")
	mustTestWrite(t, filepath.Join(outside, "secret-report.txt"), "outside secret")
	mustTestWrite(t, filepath.Join(outside, "outside-readme.txt"), "outside readme")
	mustTestWrite(t, filepath.Join(outside, "deep", "deep-report.txt"), "deep outside")
	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(shared, "link-out")); err != nil {
		t.Skipf("cannot create symlink on this platform: %v", err)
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

	link := &share.Link{
		Hash:         "hdir",
		UserID:       1,
		Path:         "/shared",
		PasswordHash: shareSearchPasswordBcrypt, // bcrypt of "password"
		Token:        "share-token",
	}
	if mutate != nil {
		mutate(link)
	}
	if err := st.Share.Save(link); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}
	if err := st.Users.Save(&users.User{
		Username: "owner",
		Password: "pw",
		Perm:     users.Permissions{Share: true, Download: true},
	}); err != nil {
		t.Fatalf("failed to save user: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: []byte("test-key")}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}

	st.Users = &customFSUser{
		Store: st.Users,
		fs:    files.NewScopedFs(afero.NewOsFs(), scope),
	}

	return &shareSearchEnv{store: st, scope: scope, shared: shared}
}

func mustTestMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func mustTestWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func shareSearchRequest(t *testing.T, path, query string, mods ...func(*http.Request)) *http.Request {
	t.Helper()
	r := newHTTPRequest(t, func(r *http.Request) {
		r.URL.Path = path
		r.URL.RawQuery = "query=" + url.QueryEscape(query)
	})
	for _, m := range mods {
		m(r)
	}
	return r
}

func serveShareSearch(t *testing.T, env *shareSearchEnv, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handle(publicShareSearchHandler, "", env.store, &settings.Server{}).ServeHTTP(rec, r)
	return rec
}

func decodeShareReport(t *testing.T, rec *httptest.ResponseRecorder) search.ShareReport {
	t.Helper()
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var report search.ShareReport
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatalf("decode report %q: %v", string(body), err)
	}
	return report
}

func reportPathSet(report search.ShareReport) map[string]bool {
	set := make(map[string]bool, len(report.Items))
	for _, item := range report.Items {
		set[item.Path] = true
	}
	return set
}

// The end-to-end set check required by the task: two trees, one escaping
// symlink, password auth. The returned set is exactly the share-visible
// names; nothing from the outside tree (or via link-out) appears, and the
// count matches the set.
func TestPublicShareSearchResultSet(t *testing.T) {
	t.Parallel()

	env := newShareSearchEnv(t, nil)

	// Password authentication via the share header.
	rec := serveShareSearch(t, env, shareSearchRequest(t, "hdir", "report",
		func(r *http.Request) { r.Header.Set("X-SHARE-PASSWORD", "password") }))
	if rec.Code != http.StatusOK {
		body, _ := io.ReadAll(rec.Result().Body)
		t.Fatalf("expected 200, got %d: %s", rec.Code, string(body))
	}
	report := decodeShareReport(t, rec)

	want := map[string]bool{
		"alpha-report.log":         true,
		"reports":                  true,
		"reports/annual-report.md": true,
		"reports/q1-report.txt":    true,
	}
	got := reportPathSet(report)
	if len(got) != len(want) {
		t.Errorf("set size = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for p := range want {
		if !got[p] {
			t.Errorf("expected result %q missing; got %v", p, got)
		}
	}
	for p := range got {
		if !want[p] {
			t.Errorf("unexpected result %q (possible out-of-bounds leak)", p)
		}
		if filepath.IsAbs(p) || p == "link-out" || strings.Contains(p, "outside") || strings.Contains(p, "link-out") || strings.Contains(p, "secret") {
			t.Errorf("result path escapes share subtree: %q", p)
		}
	}
	if report.Count != len(want) {
		t.Errorf("count = %d, want %d", report.Count, len(want))
	}
	if report.Truncated {
		t.Errorf("small fixture must not truncate")
	}
	if report.DepthLimit != search.MaxShareSearchDepth || report.HitLimit != search.MaxShareSearchResults {
		t.Errorf("caps not echoed: depth=%d hit=%d", report.DepthLimit, report.HitLimit)
	}

	// The same set is reachable with the per-share token query parameter.
	r := shareSearchRequest(t, "hdir", "report", func(r *http.Request) {
		r.URL.RawQuery = "query=report&token=share-token"
	})
	rec = serveShareSearch(t, env, r)
	if rec.Code != http.StatusOK {
		body, _ := io.ReadAll(rec.Result().Body)
		t.Fatalf("token auth: expected 200, got %d: %s", rec.Code, string(body))
	}
	if got := reportPathSet(decodeShareReport(t, rec)); len(got) != len(want) {
		t.Errorf("token-auth set mismatch: %v", got)
	}
}

func TestPublicShareSearchAuthentication(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		mods       []func(*http.Request)
		wantStatus int
	}{
		"no credentials": {
			mods:       nil,
			wantStatus: http.StatusUnauthorized,
		},
		"wrong password": {
			mods: []func(*http.Request){func(r *http.Request) {
				r.Header.Set("X-SHARE-PASSWORD", "wrong")
			}},
			wantStatus: http.StatusUnauthorized,
		},
		"wrong token": {
			mods: []func(*http.Request){func(r *http.Request) {
				r.URL.RawQuery = "query=report&token=nope"
			}},
			wantStatus: http.StatusUnauthorized,
		},
		"correct password": {
			mods: []func(*http.Request){func(r *http.Request) {
				r.Header.Set("X-SHARE-PASSWORD", "password")
			}},
			wantStatus: http.StatusOK,
		},
	}

	for name, tc := range cases {
		name, tc := name, tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newShareSearchEnv(t, nil)
			r := shareSearchRequest(t, "hdir", "report", tc.mods...)
			rec := serveShareSearch(t, env, r)
			if rec.Code != tc.wantStatus {
				body, _ := io.ReadAll(rec.Result().Body)
				t.Errorf("expected %d, got %d: %s", tc.wantStatus, rec.Code, string(body))
			}
		})
	}
}

// Before revocation the search returns the shared set; after the share is
// deleted (the same operation the DELETE /api/share/<hash> handler performs)
// the search and every old result link are gone.
func TestPublicShareSearchRevocationClosesAccess(t *testing.T) {
	t.Parallel()

	env := newShareSearchEnv(t, func(l *share.Link) { l.PasswordHash = ""; l.Token = "" })

	auth := func(r *http.Request) {}
	r := shareSearchRequest(t, "hdir", "report", auth)
	rec := serveShareSearch(t, env, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("pre-revoke search failed: %d", rec.Code)
	}
	before := decodeShareReport(t, rec)
	if before.Count == 0 {
		t.Fatalf("expected non-empty result set before revocation")
	}

	// An old result file is still fetchable through the share download route.
	dlReq := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "hdir/reports/q1-report.txt" })
	dlRec := httptest.NewRecorder()
	handle(publicDlHandler, "", env.store, &settings.Server{}).ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("pre-revoke result download failed: %d", dlRec.Code)
	}

	if err := env.store.Share.Delete("hdir"); err != nil {
		t.Fatalf("revoke share: %v", err)
	}

	// Search now rejects the unknown hash.
	r = shareSearchRequest(t, "hdir", "report")
	rec = serveShareSearch(t, env, r)
	if rec.Code != http.StatusNotFound {
		t.Errorf("post-revoke search status = %d, want 404", rec.Code)
	}

	// Old result paths can no longer be accessed through the share either.
	dlReq = newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "hdir/reports/q1-report.txt" })
	dlRec = httptest.NewRecorder()
	handle(publicDlHandler, "", env.store, &settings.Server{}).ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Errorf("post-revoke old result download status = %d, want 404", dlRec.Code)
	}
}

// Moving the share root directory on disk invalidates the stored lexical path:
// search and old result links must fail instead of following the move.
func TestPublicShareSearchMovedRootClosesAccess(t *testing.T) {
	t.Parallel()

	env := newShareSearchEnv(t, func(l *share.Link) { l.PasswordHash = ""; l.Token = "" })

	r := shareSearchRequest(t, "hdir", "report")
	rec := serveShareSearch(t, env, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("pre-move search failed: %d", rec.Code)
	}
	if decodeShareReport(t, rec).Count == 0 {
		t.Fatalf("expected results before move")
	}

	moved := filepath.Join(env.scope, "shared-renamed")
	if err := os.Rename(env.shared, moved); err != nil {
		t.Fatalf("move share root: %v", err)
	}

	r = shareSearchRequest(t, "hdir", "report")
	rec = serveShareSearch(t, env, r)
	if rec.Code != http.StatusNotFound {
		body, _ := io.ReadAll(rec.Result().Body)
		t.Errorf("post-move search status = %d, want 404: %s", rec.Code, string(body))
	}

	dlReq := newHTTPRequest(t, func(r *http.Request) { r.URL.Path = "hdir/reports/q1-report.txt" })
	dlRec := httptest.NewRecorder()
	handle(publicShareHandler, "", env.store, &settings.Server{}).ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Errorf("post-move old listing/result status = %d, want 404", dlRec.Code)
	}
}

// A legacy single-file share must not expose subtree search.
func TestPublicShareSearchRejectsSingleFileShare(t *testing.T) {
	t.Parallel()

	scope := t.TempDir()
	mustTestWrite(t, filepath.Join(scope, "single.txt"), "just a file")

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("bolt storage: %v", err)
	}
	if err := st.Share.Save(&share.Link{Hash: "hfile", UserID: 1, Path: "/single.txt"}); err != nil {
		t.Fatalf("save share: %v", err)
	}
	if err := st.Users.Save(&users.User{
		Username: "owner", Password: "pw",
		Perm: users.Permissions{Share: true, Download: true},
	}); err != nil {
		t.Fatalf("save user: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: []byte("k")}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	st.Users = &customFSUser{Store: st.Users, fs: files.NewScopedFs(afero.NewOsFs(), scope)}

	r := shareSearchRequest(t, "hfile", "whatever")
	rec := httptest.NewRecorder()
	handle(publicShareSearchHandler, "", st, &settings.Server{}).ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		body, _ := io.ReadAll(rec.Result().Body)
		t.Errorf("single-file share search status = %d, want 400: %s", rec.Code, string(body))
	}
}

// An expired share is treated as gone by the share storage wrapper.
func TestPublicShareSearchExpiredShare(t *testing.T) {
	t.Parallel()

	env := newShareSearchEnv(t, func(l *share.Link) {
		l.Expire = time.Now().Add(-time.Hour).Unix()
	})

	r := shareSearchRequest(t, "hdir", "report", func(r *http.Request) {
		r.Header.Set("X-SHARE-PASSWORD", "password")
	})
	rec := serveShareSearch(t, env, r)
	if rec.Code != http.StatusNotFound {
		t.Errorf("expired share search status = %d, want 404", rec.Code)
	}
}

// The full router wires both documented search paths, keeps the legacy share
// prefix route working, and the authenticated DELETE /api/share/<hash>
// revocation takes effect on the search endpoint.
func TestPublicShareSearchRoutesAndHTTPRevocation(t *testing.T) {
	t.Parallel()

	env := newShareSearchEnv(t, nil)
	handler, err := NewHandler(nil, nil, nil, env.store, &settings.Server{}, fstest.MapFS{})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	do := func(method, target string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, http.NoBody)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	headers := map[string]string{"X-SHARE-PASSWORD": "password"}

	// Canonical route.
	rec := do(http.MethodGet, "/api/public/share-search/hdir?query=report", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("canonical route status = %d body=%s", rec.Code, rec.Body.String())
	}
	canonical := decodeShareReport(t, rec)
	if canonical.Count != 4 {
		t.Errorf("canonical set count = %d, want 4 (%v)", canonical.Count, reportPathSet(canonical))
	}

	// Nested alias route.
	rec = do(http.MethodGet, "/api/public/share/hdir/search?query=report", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("nested route status = %d body=%s", rec.Code, rec.Body.String())
	}
	nested := decodeShareReport(t, rec)
	if !samePathSet(reportPathSet(canonical), reportPathSet(nested)) {
		t.Errorf("alias set differs: canonical=%v nested=%v", reportPathSet(canonical), reportPathSet(nested))
	}

	// The ordinary share listing route is not shadowed.
	rec = do(http.MethodGet, "/api/public/share/hdir/", headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy share listing status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Revoke through the real authenticated management endpoint.
	jwt := mintShareTestJWT(t, []byte("test-key"), 1)
	rec = do(http.MethodDelete, "/api/share/hdir", map[string]string{"X-Auth": jwt})
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/share/hdir status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = do(http.MethodGet, "/api/public/share-search/hdir?query=report", headers)
	if rec.Code != http.StatusNotFound {
		t.Errorf("search after HTTP revocation status = %d, want 404 body=%s", rec.Code, rec.Body.String())
	}
}

func mintShareTestJWT(t *testing.T, key []byte, id uint) string {
	t.Helper()
	claims := authToken{
		User: userInfo{
			ID:   id,
			Perm: users.Permissions{Share: true, Download: true},
		},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			Issuer:    "File Browser",
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("mint jwt: %v", err)
	}
	return signed
}

func samePathSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
