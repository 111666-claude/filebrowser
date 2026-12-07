package bolt_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asdine/storm/v3"

	"github.com/filebrowser/filebrowser/v2/lease"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
)

// TestLeaseSurvivesRestart verifies that a checkout is stored in the database,
// not in memory: after the database is closed and reopened — as a process
// restart does — the same lease is still there and still blocks another user.
func TestLeaseSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	open := func() (*storm.DB, *lease.Storage) {
		t.Helper()
		db, err := storm.Open(path)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		st, err := bolt.NewStorage(db)
		if err != nil {
			t.Fatalf("storage: %v", err)
		}
		leases := st.Leases
		leases.Now = clock
		return db, leases
	}

	db, leases := open()
	if _, err := leases.Acquire("/srv/a.txt", "/a.txt", 1, "alice", "v1", time.Minute, nil); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db2, leases2 := open()
	defer func() { _ = db2.Close() }()

	got, err := leases2.Get("/srv/a.txt")
	if err != nil {
		t.Fatalf("lease lost across restart: %v", err)
	}
	if got.HolderID != 1 || got.Version != "v1" {
		t.Fatalf("unexpected lease after restart: %#v", got)
	}

	ok, err := leases2.Conflicts("/srv/a.txt", 2, false)
	if err != nil {
		t.Fatalf("conflicts: %v", err)
	}
	if !ok {
		t.Fatal("lease no longer blocks another user after restart")
	}

	// A restart must not reset the lease into something the holder cannot renew
	// or that another user can release.
	if err := leases2.Release("/srv/a.txt", 2, "v1"); err == nil {
		t.Fatal("another user released the holder's lease after restart")
	}
	if _, err := leases2.Renew("/srv/a.txt", 1, "v1", time.Minute); err != nil {
		t.Fatalf("holder could not renew after restart: %v", err)
	}
}

// TestLeaseStorageCreatesDatabaseFile is a smoke test that a brand-new database
// can hold leases without any migration step beyond the existing bolt setup.
func TestLeaseStorageCreatesDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := storm.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Leases == nil {
		t.Fatal("storage did not provide a lease store")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file missing: %v", err)
	}
}
