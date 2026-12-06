package trash

import (
	"errors"
	"testing"
	"time"

	"github.com/spf13/afero"
)

const (
	testFileMode = 0o640
	testDirMode  = 0o750
)

// frozenClock returns a clock pinned at t0 plus a function to advance it.
func frozenClock(t0 time.Time) (func() time.Time, func(d time.Duration)) {
	frozen := t0
	return func() time.Time { return frozen }, func(d time.Duration) { frozen = frozen.Add(d) }
}

func newManager(fs afero.Fs, retention time.Duration, now func() time.Time) *Manager {
	return &Manager{
		Fs:        fs,
		Retention: retention,
		FileMode:  testFileMode,
		DirMode:   testDirMode,
		Now:       now,
	}
}

// writeTree creates /a/b/<name> with the given content: a two-level directory
// below the scope root.
func writeTree(t *testing.T, fs afero.Fs, name, content string) {
	t.Helper()
	if err := fs.MkdirAll("/a/b", testDirMode); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/a/b/"+name, []byte(content), testFileMode); err != nil {
		t.Fatal(err)
	}
}

func TestAddListRestoreRoundTrip(t *testing.T) {
	fs := afero.NewMemMapFs()
	now, _ := frozenClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newManager(fs, 7*24*time.Hour, now)

	writeTree(t, fs, "notes.txt", "original-bytes")

	entry, err := m.Add("/a/b")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if entry.Path != "/a/b" || entry.Name != "b" || !entry.IsDir {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	if want := now().Add(7 * 24 * time.Hour); !entry.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %v, want %v", entry.ExpiresAt, want)
	}

	// The original path is gone immediately after the delete.
	if _, err := fs.Stat("/a/b"); !errors.Is(err, afero.ErrFileNotFound) {
		t.Fatalf("original path still accessible after Add: %v", err)
	}

	entries, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != entry.ID {
		t.Fatalf("List = %+v, want the single entry %s", entries, entry.ID)
	}

	restored, err := m.Restore(entry.ID)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restored.Path != "/a/b" {
		t.Fatalf("restored path = %q", restored.Path)
	}

	// Final bytes at the original path must be exactly what was deleted.
	data, err := afero.ReadFile(fs, "/a/b/notes.txt")
	if err != nil {
		t.Fatalf("reading restored file: %v", err)
	}
	if string(data) != "original-bytes" {
		t.Fatalf("restored bytes = %q, want %q", data, "original-bytes")
	}

	// The entry is gone from the trash...
	if entries, err := m.List(); err != nil || len(entries) != 0 {
		t.Fatalf("trash not empty after restore: %+v, %v", entries, err)
	}
	// ...and restoring it again fails safely instead of erroring internally.
	if _, err := m.Restore(entry.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Restore = %v, want ErrNotFound", err)
	}
}

func TestRestoreNeverOverwritesSameNameFile(t *testing.T) {
	fs := afero.NewMemMapFs()
	now, _ := frozenClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newManager(fs, 7*24*time.Hour, now)

	writeTree(t, fs, "notes.txt", "original-bytes")

	entry, err := m.Add("/a/b/notes.txt")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	// A new file with the same name appears at the original location.
	if err := afero.WriteFile(fs, "/a/b/notes.txt", []byte("new-bytes"), testFileMode); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Restore(entry.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("Restore = %v, want ErrConflict", err)
	}

	// The new file is untouched and the entry stays in the trash.
	data, err := afero.ReadFile(fs, "/a/b/notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new-bytes" {
		t.Fatalf("new file was overwritten: %q", data)
	}
	if entries, err := m.List(); err != nil || len(entries) != 1 {
		t.Fatalf("entry lost after conflict: %+v, %v", entries, err)
	}

	// Once the conflicting file goes away, the restore succeeds.
	if err := fs.Remove("/a/b/notes.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restore(entry.ID); err != nil {
		t.Fatalf("Restore after clearing conflict: %v", err)
	}
	data, err = afero.ReadFile(fs, "/a/b/notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original-bytes" {
		t.Fatalf("restored bytes = %q, want %q", data, "original-bytes")
	}
}

func TestExpiryCleanupAndRestoreRetry(t *testing.T) {
	fs := afero.NewMemMapFs()
	now, advance := frozenClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newManager(fs, 7*24*time.Hour, now)

	writeTree(t, fs, "notes.txt", "original-bytes")

	entry, err := m.Add("/a/b/notes.txt")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	// One day before expiry the entry is still restorable.
	advance(6 * 24 * time.Hour)
	if entries, err := m.List(); err != nil || len(entries) != 1 {
		t.Fatalf("entry missing before expiry: %+v, %v", entries, err)
	}

	// Past the retention the entry is expired: restore purges it and fails.
	advance(2 * 24 * time.Hour)
	if _, err := m.Restore(entry.ID); !errors.Is(err, ErrExpired) {
		t.Fatalf("Restore of expired entry = %v, want ErrExpired", err)
	}
	// Retrying the same restore is safe: the entry is simply gone.
	if _, err := m.Restore(entry.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry of expired restore = %v, want ErrNotFound", err)
	}
	if _, err := fs.Stat(entryDir(entry.ID)); !errors.Is(err, afero.ErrFileNotFound) {
		t.Fatalf("expired entry not purged from trash dir: %v", err)
	}

	// Cleanup is idempotent.
	if err := m.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if err := m.Cleanup(); err != nil {
		t.Fatalf("Cleanup retry: %v", err)
	}
	if entries, err := m.List(); err != nil || len(entries) != 0 {
		t.Fatalf("List after expiry: %+v, %v", entries, err)
	}
}

func TestCleanupPurgesOnlyExpired(t *testing.T) {
	fs := afero.NewMemMapFs()
	now, advance := frozenClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newManager(fs, 24*time.Hour, now)

	writeTree(t, fs, "old.txt", "old")
	if _, err := m.Add("/a/b/old.txt"); err != nil {
		t.Fatal(err)
	}

	advance(25 * time.Hour) // old.txt expires here

	writeTree(t, fs, "new.txt", "new")
	if _, err := m.Add("/a/b/new.txt"); err != nil {
		t.Fatal(err)
	}

	entries, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "new.txt" {
		t.Fatalf("List after cleanup = %+v, want only new.txt", entries)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	fs := afero.NewMemMapFs()
	now, _ := frozenClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newManager(fs, 7*24*time.Hour, now)

	writeTree(t, fs, "notes.txt", "original-bytes")
	entry, err := m.Add("/a/b/notes.txt")
	if err != nil {
		t.Fatal(err)
	}

	if err := m.Delete(entry.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := m.Delete(entry.ID); err != nil {
		t.Fatalf("Delete retry: %v", err)
	}
	// Path traversal attempts are rejected, not resolved.
	if err := m.Delete("../../etc"); err != nil {
		t.Fatalf("Delete with traversal id: %v", err)
	}
	if _, err := m.Meta("../../etc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Meta with traversal id = %v, want ErrNotFound", err)
	}
}

func TestAddRejectsRootAndTrashItself(t *testing.T) {
	fs := afero.NewMemMapFs()
	m := newManager(fs, 7*24*time.Hour, nil)

	for _, p := range []string{"/", "/.trash", "/.trash/123-abc"} {
		if _, err := m.Add(p); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Add(%q) = %v, want ErrInvalidPath", p, err)
		}
	}
}

func TestIsTrashPath(t *testing.T) {
	for _, p := range []string{"/.trash", "/.trash/", ".trash", "/.trash/123-abc/content"} {
		if !IsTrashPath(p) {
			t.Errorf("IsTrashPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/", "/a/.trash", "/.trashy", "/a/b"} {
		if IsTrashPath(p) {
			t.Errorf("IsTrashPath(%q) = true, want false", p)
		}
	}
}
