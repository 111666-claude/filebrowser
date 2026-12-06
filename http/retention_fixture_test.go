package fbhttp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

// retentionNow is the instant every retention test freezes the clock to.
var retentionNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// retentionFixture builds a user scoped to a temp directory containing:
//
//	quarterly/2026/jan.xlsx    locked (inside /quarterly)
//	quarterly/notes.txt        locked
//	group/locked/deep/data.txt locked by the second lock on /group/locked
//	other/free.txt             outside every lock
//	outside/                   empty destination directory
//	alias -> quarterly         an in-scope symlink aliasing the locked dir
//
// Locks apply to user 1. expiresAt is the expiry of the /quarterly lock (pass
// retentionNow.Add(time.Hour) for an active lock, or a past instant for an
// expired one); the /group/locked lock is always active.
func retentionFixture(t *testing.T, expiresAt time.Time, perm users.Permissions) (st *storage.Storage, signed, userScope string, key []byte) {
	t.Helper()
	root := t.TempDir()
	userScope = filepath.Join(root, "user")
	for _, d := range []string{
		filepath.Join(userScope, "quarterly", "2026"),
		filepath.Join(userScope, "group", "locked", "deep"),
		filepath.Join(userScope, "other"),
		filepath.Join(userScope, "outside"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		filepath.Join(userScope, "quarterly", "2026", "jan.xlsx"),
		filepath.Join(userScope, "quarterly", "notes.txt"),
		filepath.Join(userScope, "group", "locked", "deep", "data.txt"),
		filepath.Join(userScope, "other", "free.txt"),
	} {
		if err := os.WriteFile(p, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An in-scope symlink whose target is the locked directory: a write through
	// this alias must be attributed to the lock even though its spelling is not
	// prefixed by the locked path.
	if err := os.Symlink(filepath.Join(userScope, "quarterly"), filepath.Join(userScope, "alias")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	key = []byte("test-signing-key")
	st = scopedUserStorage(t, userScope, perm, key)
	if err := st.Settings.Save(&settings.Settings{
		Key: key,
		Retention: settings.Retention{Locks: []settings.RetentionLock{
			{ID: "lock-1", UserID: 1, Path: "/quarterly", ExpiresAt: expiresAt, CreatedBy: "admin"},
			{ID: "lock-2", UserID: 1, Path: "/group/locked", CreatedBy: "admin"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	signed = signToken(t, perm, key)
	return st, signed, userScope, key
}

// freezeClock pins settings.Now() to at for the test's duration.
func freezeClock(t *testing.T, at time.Time) {
	t.Helper()
	settings.SetClock(func() time.Time { return at })
	t.Cleanup(func() { settings.SetClock(nil) })
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func mustNotExist(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); err == nil {
		t.Fatalf("expected %s not to exist", p)
	}
}
