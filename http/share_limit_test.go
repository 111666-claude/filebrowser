package fbhttp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/asdine/storm/v3"
	"github.com/spf13/afero"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// newShareLimitStorage opens a bolt-backed storage and provisions a user (ID 1)
// with share/download permissions plus a filesystem rooted at scope. It mutates
// only this database, so it can be called again against the same file to
// simulate a restart.
func newShareLimitStorage(t *testing.T, db *storm.DB, scope afero.Fs) *storage.Storage {
	t.Helper()

	s, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := s.Users.Save(&users.User{
		Username: "username",
		Password: "pw",
		Perm:     users.Permissions{Share: true, Download: true},
	}); err != nil && !errors.Is(err, fberrors.ErrExist) {
		// ErrExist is expected when reopening an already-provisioned database
		// to simulate a restart.
		t.Fatalf("failed to save user: %v", err)
	}
	if err := s.Settings.Save(&settings.Settings{Key: []byte("key")}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	s.Users = &customFSUser{Store: s.Users, fs: scope}
	return s
}

func newShareScope(t *testing.T) afero.Fs {
	t.Helper()

	scope := files.NewScopedFs(afero.NewOsFs(), t.TempDir())
	if err := scope.MkdirAll("/projects/public", 0o755); err != nil {
		t.Fatalf("failed to create dir: %v", err)
	}
	if err := afero.WriteFile(scope, "/projects/public/readme.txt", []byte("hello"), 0o600); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}
	return scope
}

// TestPublicDownloadLimitConcurrentSingleSlot drives many simultaneous public
// downloads at a one-slot share. Exactly one may succeed; the rest must be
// rejected, so the last slot cannot be claimed twice.
func TestPublicDownloadLimitConcurrentSingleSlot(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "db")
	db, err := storm.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st := newShareLimitStorage(t, db, newShareScope(t))
	if err := st.Share.Save(&share.Link{
		Hash:         "h",
		UserID:       1,
		Path:         "/projects",
		MaxDownloads: 1,
	}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	handler := handle(publicDlHandler, "", st, &settings.Server{})

	const workers = 16
	var granted, rejected int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			req, err := http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
			if err != nil {
				t.Error(err)
				return
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			switch rec.Code {
			case http.StatusOK:
				atomic.AddInt32(&granted, 1)
			case http.StatusGone:
				atomic.AddInt32(&rejected, 1)
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	wg.Wait()

	if granted != 1 {
		t.Fatalf("granted = %d, want exactly 1", granted)
	}
	if rejected != workers-1 {
		t.Fatalf("rejected = %d, want %d", rejected, workers-1)
	}

	stored, err := st.Share.GetByHash("h")
	if err != nil {
		t.Fatalf("get share: %v", err)
	}
	if stored.Downloads != 1 {
		t.Fatalf("Downloads = %d, want 1", stored.Downloads)
	}
}

// TestPublicDownloadLimitFailedTransferDoesNotCount simulates a client writer
// that fails mid-body. The slot must be released rather than counted, so a
// subsequent download still succeeds on a one-slot link.
func TestPublicDownloadLimitFailedTransferDoesNotCount(t *testing.T) {
	t.Parallel()

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st := newShareLimitStorage(t, db, newShareScope(t))
	if err := st.Share.Save(&share.Link{
		Hash:         "h",
		UserID:       1,
		Path:         "/projects",
		MaxDownloads: 1,
	}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	handler := handle(publicDlHandler, "", st, &settings.Server{})

	req, _ := http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	failing := &failingWriter{headers: make(http.Header)}
	handler.ServeHTTP(failing, req)

	stored, err := st.Share.GetByHash("h")
	if err != nil {
		t.Fatalf("get share: %v", err)
	}
	if stored.Downloads != 0 {
		t.Fatalf("failed transfer counted: Downloads = %d, want 0", stored.Downloads)
	}

	// The released slot is still claimable.
	rec := httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("download after failed transfer = %d, want 200", rec.Code)
	}
}

// TestPublicDownloadLimitPersistsAcrossRestart downloads a one-slot link, then
// reopen the database with a fresh storage and confirms the link is exhausted.
func TestPublicDownloadLimitPersistsAcrossRestart(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "db")
	scopeRoot := t.TempDir()

	scope := func() afero.Fs {
		fs := files.NewScopedFs(afero.NewOsFs(), scopeRoot)
		if err := fs.MkdirAll("/projects/public", 0o755); err != nil {
			t.Fatalf("failed to create dir: %v", err)
		}
		if err := afero.WriteFile(fs, "/projects/public/readme.txt", []byte("hello"), 0o600); err != nil {
			t.Fatalf("failed to write file: %v", err)
		}
		return fs
	}()

	db, err := storm.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	st := newShareLimitStorage(t, db, scope)
	if err := st.Share.Save(&share.Link{
		Hash:         "h",
		UserID:       1,
		Path:         "/projects",
		MaxDownloads: 1,
	}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	handler := handle(publicDlHandler, "", st, &settings.Server{})
	rec := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first download = %d, want 200", rec.Code)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("failed to close db: %v", err)
	}

	// Restart: reopen the same database file.
	db2, err := storm.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to reopen db: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	st2 := newShareLimitStorage(t, db2, scope)

	stored, err := st2.Share.GetByHash("h")
	if err != nil {
		t.Fatalf("get share after restart: %v", err)
	}
	if stored.Downloads != 1 {
		t.Fatalf("Downloads after restart = %d, want 1", stored.Downloads)
	}

	rec = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	handle(publicDlHandler, "", st2, &settings.Server{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusGone {
		t.Fatalf("download after restart = %d, want 410", rec.Code)
	}
}

// TestPublicDownloadLimitWrongPasswordDoesNotCount ensures a failed
// password check never claims or consumes a slot.
func TestPublicDownloadLimitWrongPasswordDoesNotCount(t *testing.T) {
	t.Parallel()

	const passwordBcrypt = "$2y$10$TFAmdCbyd/mEZDe5fUeZJu.MaJQXRTwdqb/IQV.eTn6dWrF58gCSe"

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st := newShareLimitStorage(t, db, newShareScope(t))
	if err := st.Share.Save(&share.Link{
		Hash:         "h",
		UserID:       1,
		Path:         "/projects",
		MaxDownloads: 1,
		PasswordHash: passwordBcrypt,
		Token:        "123",
	}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	handler := handle(publicDlHandler, "", st, &settings.Server{})

	req, _ := http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	req.Header.Set("X-SHARE-PASSWORD", "wrong-password")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", rec.Code)
	}

	stored, err := st.Share.GetByHash("h")
	if err != nil {
		t.Fatalf("get share: %v", err)
	}
	if stored.Downloads != 0 {
		t.Fatalf("wrong-password attempt counted: Downloads = %d", stored.Downloads)
	}

	// The slot remains available to an authenticated request.
	req, _ = http.NewRequest(http.MethodGet, "h/public/readme.txt", http.NoBody)
	req.URL.RawQuery = "token=123"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated download after failure = %d, want 200", rec.Code)
	}
}

// TestShareResponseReportsRemaining validates the owner-facing view of quota.
func TestShareResponseReportsRemaining(t *testing.T) {
	t.Parallel()

	db, err := storm.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st := newShareLimitStorage(t, db, newShareScope(t))
	if err := st.Share.Save(&share.Link{Hash: "h", UserID: 1, Path: "/projects", MaxDownloads: 3, Downloads: 1}); err != nil {
		t.Fatalf("failed to save share: %v", err)
	}

	resp := toShareResponse(
		&share.Link{Hash: "h", UserID: 1, Path: "/projects", MaxDownloads: 3, Downloads: 1},
		st.Share.InFlight("h"),
	)
	if resp.MaxDownloads != 3 || resp.Downloads != 1 || resp.RemainingDownloads != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Unlimited keeps the legacy sentinel value.
	unlimited := toShareResponse(&share.Link{Hash: "u", UserID: 1, Path: "/x"}, 0)
	if unlimited.RemainingDownloads != -1 {
		t.Fatalf("RemainingDownloads for unlimited = %d, want -1", unlimited.RemainingDownloads)
	}
}

// failingWriter fails every body write, standing in for a client that
// disconnects before receiving any content.
type failingWriter struct {
	headers http.Header
	status  int
}

func (w *failingWriter) Header() http.Header { return w.headers }

func (w *failingWriter) WriteHeader(status int) { w.status = status }

func (w *failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("client write failed")
}
